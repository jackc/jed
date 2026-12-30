package jed

import (
	"bytes"
	"cmp"
	"maps"
	"math"
)

// A membership result owns either the producer's blocks or the values
// required by a row comparison or conversion. Point bounds and estimators
// can read a scalar without first flattening the entire result.
type membershipList struct {
	native *typedRelation
	flat   []Value
	// Only reusable equality probes get a nonzero index budget.
	walked int
	budget int64
	index  *membershipIndex
}

func (l membershipList) len() int {
	if l.native != nil {
		return l.native.n
	}
	return len(l.flat)
}

func (l membershipList) at(i int) Value {
	if l.native == nil {
		return l.flat[i]
	}
	c, j := l.native.slot(i, 0)
	return c.value(j)
}

// Conversions must still run over the whole result at the original
// evaluation site, even if a quantified probe would stop on its first row.
func (r relationBuffer) membership(db *engine, e *rExpr) (membershipList, int64, error) {
	if r.native != nil && !e.rowValued && e.floatConv == nil && e.hostElemMode == 0 &&
		len(r.native.types) == 1 && r.native.types[0].DecSlot == 0 && !retainedBinary(&r.native.types[0]) &&
		(e.collation == nil || e.op == opEq || e.op == opNe) {
		db.laneTools().typed.membership++
		l := membershipList{native: r.native}
		if e.kind == reInitPlan && r.native.n >= 64 && db.MaxQueryMemoryBytes() == 0 &&
			(e.subKind == sqIn || e.op == opEq && !e.quantAll || e.op == opNe && e.quantAll) {
			l.budget = 1 << 20
			if limit := db.session.workMem; limit > 0 {
				l.budget = min(l.budget, int64(limit))
			}
		}
		return l, 0, nil
	}
	values := r.values(e.rowValued)
	cost, err := convertMembershipValues(db, e, values)
	return membershipList{flat: values}, cost, err
}

func (l *membershipList) probe(e *rExpr, lhs Value, m *costMeter) (Value, error) {
	if l.native != nil {
		if lhs.kind != ValDecimal {
			return l.probeMembership(e, lhs, m)
		}
		// A decimal on the left can meet an integer column. Its cost
		// depends on both values. Switch to the general fold once, even
		// if the first few probes had NULL on the left.
		l.flat = (relationBuffer{native: l.native}).values(false)
		l.native, l.index = nil, nil
	}
	if e.subKind == sqIn {
		return inMembership(lhs, l.flat, e.negated, m)
	}
	return quantifiedMembership(e.op, e.quantAll, e.rowValued, lhs, l.flat, e.collation, m)
}

// Pay for a logically visited prefix, including guard and poll boundaries.
// A lookup can skip the comparisons but cannot skip their checkpoints.
func chargeMembership(m *costMeter, rows int) error {
	for rows > 0 {
		n := m.stepsBeforeCheckpoint(rows, costs.OperatorEval)
		if n > 0 {
			m.chargeStepsBeforeCheckpoint(n, int64(n)*costs.OperatorEval)
			rows -= n
			continue
		}
		m.Charge(costs.OperatorEval)
		if err := m.Step(); err != nil {
			return err
		}
		rows--
	}
	return nil
}

// One-based ordinals distinguish a miss from a match in the first slot.
// Only index positions reached by an actual probe. An early hit leaves
// a partial index that a later miss can extend in result order.
type membershipIndex struct {
	words   map[uint64]int
	text    map[string]int
	rows    int
	unknown bool
}

func (idx *membershipIndex) lookup(class layoutClass, lhs Value) int {
	switch class {
	case layoutVarbytes:
		return idx.text[lhs.stringView()]
	case layoutFloat32, layoutFloat64:
		return idx.words[float64OrderWord(math.Float64bits(lhs.asF64()))]
	default:
		return idx.words[uint64(lhs.num)]
	}
}

const membershipEntry = memoryEntry + 2*memoryValue

// Charge the private budget for a key and its ordinal, plus owned text.
// Exhaustion discards the index permanently and leaves the scan intact.
func (l *membershipList) record(c *batchColumn, i int) {
	idx := l.index
	// If the first block is mostly distinct, avoid repeatedly growing a
	// large fixed-width map. Require room even if every key is unique.
	if idx.rows == typedBatchRows && len(idx.words) >= 3*typedBatchRows/4 &&
		l.native.n > 2*typedBatchRows && int64(l.native.n-len(idx.words)) <= l.budget/membershipEntry {
		words := make(map[uint64]int, l.native.n)
		maps.Copy(words, idx.words)
		idx.words = words
	}
	idx.rows++
	if c.missing(i) {
		idx.unknown = true
		return
	}
	var word uint64
	switch c.class {
	case layoutVarbytes:
		key := c.textAt(i)
		if idx.text[string(key)] != 0 {
			return
		}
		l.budget -= membershipEntry + int64(len(key))
		if l.budget >= 0 {
			idx.text[string(key)] = idx.rows
			return
		}
		l.index = nil
		return
	case layoutFloat32, layoutFloat64:
		word = float64OrderWord(math.Float64bits(c.number(i)))
	case layoutBool:
		word = c.bit(i)
	default:
		word = uint64(c.integer(i))
	}
	if idx.words[word] == 0 {
		l.budget -= membershipEntry
		if l.budget < 0 {
			l.index = nil
			return
		}
		idx.words[word] = idx.rows
	}
}

func (l *membershipList) probeMembership(e *rExpr, lhs Value, m *costMeter) (Value, error) {
	r := l.native
	op, all := e.op, e.quantAll
	negative := all
	if e.subKind == sqIn {
		op, all, negative = opEq, false, e.negated
	}
	if lhs.IsNull() && r.n > 0 {
		if err := chargeMembership(m, r.n); err != nil {
			return Value{}, err
		}
		return NullValue(), nil
	}
	var unknown bool
	first := 0
	// Defer allocation until the comparisons have paid for several
	// scans. Small lists, single uses and repeated early hits stay cheap.
	if l.index == nil && l.budget >= membershipEntry && l.walked >= 8*r.n {
		l.index = &membershipIndex{}
		if r.blocks[0].columns[0].class == layoutVarbytes {
			l.index.text = make(map[string]int)
		} else {
			l.index.words = make(map[uint64]int)
		}
	}
	if l.index != nil {
		class := r.blocks[0].columns[0].class
		if pos := l.index.lookup(class, lhs); pos != 0 {
			if err := chargeMembership(m, pos); err != nil {
				return Value{}, err
			}
			return BoolValue(!negative), nil
		}
		first, unknown = l.index.rows, l.index.unknown
		if err := chargeMembership(m, first); err != nil {
			return Value{}, err
		}
	}
	var text []byte
	if lhs.isStringKind() {
		text = []byte(lhs.stringView())
	}
	for k := first / typedBatchRows; k < len(r.blocks); k++ {
		b := &r.blocks[k]
		c := &b.columns[0]
		for start := max(0, first-k*typedBatchRows); start < b.rows; {
			n := m.stepsBeforeCheckpoint(b.rows-start, costs.OperatorEval)
			if n == 0 {
				m.Charge(costs.OperatorEval)
				if err := m.Step(); err != nil {
					return Value{}, err
				}
			}
			end := start + max(1, n)
			for i := start; i < end; i++ {
				if l.index != nil {
					l.record(c, i)
				}
				if c.missing(i) {
					unknown = true
					continue
				}
				var order int
				switch c.class {
				case layoutBool:
					order = cmp.Compare(uint64(lhs.num), c.bit(i))
				case layoutVarbytes:
					order = bytes.Compare(text, c.textAt(i))
				case layoutFloat32, layoutFloat64:
					order = floatTotalCmp(lhs.asF64(), c.number(i))
				default:
					order = cmp.Compare(lhs.num, c.integer(i))
				}
				if typedMatch(op, order) != all {
					visited := min(n, i-start+1)
					m.chargeStepsBeforeCheckpoint(visited, int64(visited)*costs.OperatorEval)
					l.walked += k*typedBatchRows + i + 1 - first
					return BoolValue(!negative), nil
				}
			}
			m.chargeStepsBeforeCheckpoint(n, int64(n)*costs.OperatorEval)
			start = end
		}
	}
	l.walked += r.n - first
	if unknown {
		return NullValue(), nil
	}
	return BoolValue(negative), nil
}
