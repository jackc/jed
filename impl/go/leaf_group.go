package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// Each distinct key needs a comparison and up to one reduction per value
// column. Bound that work and the scratch space independently of table size.
const maxLeafGroups = 16

func leafGroupKey(t *colType) bool {
	return leafIntegerType(t) && t.Scalar.usesClassEquality() || leafFloatType(t) || leafTextKey(t) || leafBool(t)
}

// Every key in a scan has the same type. Float equality collapses both
// zero signs and all NaNs. Keep the first spelling separately from this lookup word.
func laneGroupKey(v Value) int64 {
	if v.isFloat() {
		return int64(float64OrderWord(math.Float64bits(v.asF64())))
	}
	return v.num
}

func packedGroupWord(v Value, width int) uint64 {
	if v.kind == ValBool || v.isFloat() {
		return uint64(laneGroupKey(v))
	}
	return integerWord(v.num, width)
}

type groupMask struct {
	key   Value
	index int // -1 for a new group
	count int
	match [32]byte
}

type groupFold struct {
	leafFilter
	key                  int
	types                []colType
	specs                []aggSpec
	operands             *operandBatch
	extrema              *pendingReductions
	decimalGrowth        int64
	text                 *textGroups
	wordKey              bool
	wordClass            layoutClass
	keyBytes, hashCharge int64
	floatKeys            *[256]uint64 // normalized once before partitioning or promotion
	// Bind the existing group accumulators once, including groups that
	// the record callback created on an earlier, unpacked leaf.
	folds          [maxLeafGroups]*multiFold
	masks          [maxLeafGroups]groupMask
	dense          *denseGroups
	floatValues    bool
	n, added, kept int
	charge         int64
	tuple          *tupleGroups
	nativeKeys     *packedGroupKeys
	reuse          aggregateReuse
}

func (p *groupFold) pendingGroup(j int) laneGroup {
	if p.tuple == nil {
		return laneGroup{key: p.dense.pending[j]}
	}
	keys := p.tuple.pending[j]
	if len(keys) == 1 {
		return laneGroup{key: keys[0]}
	}
	return laneGroup{tuple: keys}
}

func (p *groupFold) eligible(l *paxLeaf) bool {
	if p.extrema != nil && !p.extrema.source.accepts(l) {
		return false
	}
	regions := l.regions
	if p.nativeKeys != nil {
		if !p.nativeKeys.accepts(l) {
			return false
		}
	} else if p.tuple != nil {
		if !p.tuple.bind(l) {
			return false
		}
	} else if p.text != nil {
		if !p.text.bind(&regions[p.key], l.dw) {
			return false
		}
	} else if !regions[p.key].canFoldInteger() && !regions[p.key].boolRegion() {
		return false
	}
	if !p.bindFilter(l) || p.operands != nil && !p.operands.bind(l) {
		return false
	}
	for i := range p.specs {
		op := p.specs[i].operand
		if op == nil || op.index >= len(regions) || p.operands.column(op.index) != nil {
			continue
		}
		t := &p.types[op.index]
		// A staged integer total can read an elided primary key through
		// its typed input, already checked by accepts above.
		if regions[op.index].elided && p.extrema != nil && p.extrema.handles(i) {
			continue
		}
		if fixedDecimalColumn(t) {
			if !l.acceptsTyped(op.index, layoutDecimal) {
				return false
			}
		} else if !regions[op.index].canFoldInteger() && !regions[op.index].boolRegion() && !leafTextKey(t) {
			return false
		}
	}
	return true
}

func (p *groupFold) accumulate(l *paxLeaf, first, end int, groups []laneGroup, m *costMeter) error {
	m.Charge(p.charge)
	if p.dense != nil {
		if p.kept != 0 {
			return p.dense.accumulate(l.regions, first, end, m)
		}
		return nil
	}
	for i := range p.n {
		g := &p.masks[i]
		a := p.folds[g.index]
		if a == nil {
			// WHERE was applied before partitioning. Even aggregates on
			// the predicate column must now use the group's own mask.
			plan := leafPlan{specs: p.specs, types: p.types, operands: p.operands, leafFilter: leafFilter{predicate: -1}}
			a = plan.multi(groups[g.index].accs)
			p.folds[g.index] = a
		}
		if err := a.accumulate(l.regions, first, end, &g.match, g.count, m); err != nil {
			return err
		}
	}
	return nil
}

// Prepare a batch without advancing the meter or group table. A decline
// leaves the first row available for ordinary execution, including spill.
func (p *groupFold) prepare(l *paxLeaf, first, end int, groups []laneGroup, index map[int64]int, nullGI int, m *costMeter) bool {
	rows := end - first
	f := p.selection
	if !f.canFold(rows, nil, m) {
		return false
	}
	var survivors [4]uint64
	p.n, p.added = 0, 0
	p.keyBytes, p.hashCharge = 0, 0
	var ok bool
	p.kept, p.charge, ok = p.selectWords(l, first, rows, &survivors)
	p.filterCost = p.charge
	if !ok {
		return false
	}
	if p.kept == 0 {
		return true
	}
	if p.operands != nil {
		cost, ok := p.operands.prepare(l, first, end, survivors, p.kept, m)
		p.charge += cost
		if !ok || m.pendingTrips(p.charge) {
			return false
		}
	}
	if p.nativeKeys != nil || p.tuple != nil || p.text != nil {
		if k := p.nativeKeys; k != nil {
			p.charge += int64(p.kept) * k.keys.cost
			if m.pendingTrips(p.charge) {
				return false
			}
			k.loadMeasured(l, first, rows, k.coverage)
			if p.dense != nil && p.kept == rows && p.dense.knownBuckets(k) {
				p.dense.selected = survivors
				return true
			}
			if !k.keys.evaluate(&k.batch, &survivors) {
				return false
			}
			p.charge += k.batch.extra
			if p.dense == nil {
				p.startDense(groups, l.regions)
			}
			p.dense.selected = survivors
			if !p.probeBatchKeys(&k.keys, &k.batch) {
				return false
			}
		} else if p.tuple != nil {
			if !p.prepareTuple(l, first, end, groups, survivors, m) {
				return false
			}
		} else {
			p.prepareText(l, first, end, groups, survivors)
		}
		p.charge += p.hashCharge
		return !m.pendingTrips(p.charge)
	}
	r := &l.regions[p.key]
	if leafFloatType(&p.types[p.key]) {
		if p.floatKeys == nil {
			p.floatKeys = new([256]uint64)
		}
		r.floatWords(first, rows, p.floatKeys)
	}
	// Decimal state grows with each prefix. Float state needs one
	// decode per operand regardless of the number of groups.
	if r.width == 1 || p.floatValues || p.decimalGrowth != 0 || p.extrema != nil || p.dense != nil || len(groups) > maxLeafGroups {
		return p.prepareDense(l, first, end, groups, survivors)
	}

	// The first set bit fixes insertion order. NULL keys form a separate
	// group even when their placeholder bytes match a real key.
	remaining := survivors
	var missing [4]uint64
	for j := 0; j < rows; j += 64 {
		missing[j/64] = leafBitmapWord(r.bitmap, first+j)
	}
	for at := 0; at < 4; {
		if remaining[at] == 0 {
			at++
			continue
		}
		// A mask for each additional key costs another pass over
		// every value column. Switch to one ordinal per survivor
		// sooner when sharing several integer reductions.
		if p.n == len(p.masks) || (p.n == 5 && len(p.specs) > 1 && p.floatKeys == nil) {
			return p.prepareDense(l, first, end, groups, survivors)
		}
		g := &p.masks[p.n]
		*g = groupMask{key: NullValue(), index: nullGI}
		p.n++
		row := first + 64*at + bits.LeadingZeros64(remaining[at])
		null := l.isNull(p.key, row)
		if !null {
			var lookup int64
			if p.floatKeys != nil {
				word := p.floatKeys[row-first]
				lookup = int64(word)
				matchWide(p.floatKeys[:rows], wordTest{start: word}, &g.match)
			} else {
				x := l.fixedU64(r, row)
				key, err := forValue(&p.types[p.key], r.width, x)
				if err != nil {
					return false
				}
				g.key = key
				lookup = key.num
				r.matchInteger(first, rows, wordTest{start: x + uint64(r.bias32())}, &g.match)
			}
			var ok bool
			if g.index, ok = index[lookup]; !ok {
				g.index = -1
				if p.floatKeys != nil {
					// Only a newly selected group needs the original IEEE slot.
					g.key = r.floatKey(row)
				}
			}
		}
		for j := range remaining {
			word := missing[j]
			if !null {
				word = binary.BigEndian.Uint64(g.match[j*8:]) &^ word
			}
			word &= remaining[j]
			remaining[j] &^= word
			binary.BigEndian.PutUint64(g.match[j*8:], word)
			g.count += bits.OnesCount64(word)
		}
		if g.index < 0 {
			p.added++
			if len(groups)+p.added > maxLeafGroups {
				return p.prepareDense(l, first, end, groups, survivors)
			}
		} else if f.sum && !f.canFold(g.count, groups[g.index].accs, m) {
			return false
		}
	}
	return true
}
