package jed

import (
	"bytes"
	"cmp"
)

// A membership result owns either the producer's blocks or the values
// required by a row comparison or conversion. Point bounds and estimators
// can read a scalar without first flattening the entire result.
type membershipList struct {
	native *typedRelation
	flat   []Value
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
		len(r.native.types) == 1 && r.native.types[0].DecSlot == 0 &&
		(e.collation == nil || e.op == opEq || e.op == opNe) {
		db.laneTools().typed.membership++
		return membershipList{native: r.native}, 0, nil
	}
	values := r.values(e.rowValued)
	cost, err := convertMembershipValues(db, e, values)
	return membershipList{flat: values}, cost, err
}

func (l *membershipList) probe(e *rExpr, lhs Value, m *costMeter) (Value, error) {
	if l.native != nil {
		if lhs.kind != ValDecimal {
			return l.native.probeMembership(e, lhs, m)
		}
		// A decimal on the left can meet an integer column. Its cost
		// depends on both values. Switch to the general fold once, even
		// if the first few probes had NULL on the left.
		l.flat = (relationBuffer{native: l.native}).values(false)
		l.native = nil
	}
	if e.subKind == sqIn {
		return inMembership(lhs, l.flat, e.negated, m)
	}
	return quantifiedMembership(e.op, e.quantAll, e.rowValued, lhs, l.flat, e.collation, m)
}

// IN visits every element. ANY and ALL stop on the first decisive
// comparison. Batch only the prefix before the next guard or poll, and
// pay for exactly the visited prefix on a short circuit.
func (r *typedRelation) probeMembership(e *rExpr, lhs Value, m *costMeter) (Value, error) {
	in := e.subKind == sqIn
	op, all := e.op, e.quantAll
	if in {
		op, all = opEq, false
	}
	var text []byte
	if lhs.isStringKind() {
		text = []byte(lhs.stringView())
	}
	var matched, unknown bool
	for k := range r.blocks {
		b := &r.blocks[k]
		c := &b.columns[0]
		for start := 0; start < b.rows; {
			n := m.stepsBeforeCheckpoint(b.rows-start, costs.OperatorEval)
			if n == 0 {
				m.Charge(costs.OperatorEval)
				if err := m.Step(); err != nil {
					return Value{}, err
				}
			}
			end := start + max(1, n)
			for i := start; i < end; i++ {
				if lhs.IsNull() || c.missing(i) {
					unknown = true
					continue
				}
				var order int
				switch c.class {
				case layoutBool:
					order = cmp.Compare(uint64(lhs.num), c.bit(i))
				case layoutVarbytes:
					order = bytes.Compare(text, c.text[i])
				case layoutFloat32, layoutFloat64:
					order = floatTotalCmp(lhs.asF64(), c.number(i))
				default:
					order = cmp.Compare(lhs.num, c.integer(i))
				}
				if typedMatch(op, order) != all {
					if !in {
						visited := min(n, i-start+1)
						m.chargeStepsBeforeCheckpoint(visited, int64(visited)*costs.OperatorEval)
						return BoolValue(!all), nil
					}
					matched = true
				}
			}
			m.chargeStepsBeforeCheckpoint(n, int64(n)*costs.OperatorEval)
			start = end
		}
	}
	if matched {
		return BoolValue(!e.negated), nil
	}
	if unknown {
		return NullValue(), nil
	}
	return BoolValue(all || in && e.negated), nil
}
