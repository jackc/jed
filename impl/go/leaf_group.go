package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// Each distinct key needs a comparison and up to one reduction per value
// column. Bound that work and the scratch space independently of table size.
const maxLeafGroups32 = 16

func leafGroupKey32(t *colType) bool {
	return leafInt32Type(t) && t.Scalar.usesClassEquality()
}

type groupMask32 struct {
	key   Value
	index int // -1 for a new group
	count int
	match [32]byte
}

type groupFold32 struct {
	leafPlan32
	key   int
	types []colType
	specs []aggSpec
	// Bind the existing group accumulators once, including groups that
	// the record callback created on an earlier, unpacked leaf.
	folds          [maxLeafGroups32]*multiFold32
	masks          [maxLeafGroups32]groupMask32
	dense          *denseGroups32
	n, added, kept int
	charge         int64
}

func (p *groupFold32) eligible(regions []paxRegion) bool {
	if !regions[p.key].canFold32() || !p.filterEligible(regions) {
		return false
	}
	for i := range p.specs {
		if op := p.specs[i].operand; op != nil && !regions[op.index].canFold32() {
			return false
		}
	}
	return true
}

func (p *groupFold32) accumulate(l *paxLeaf, first, end int, groups []laneGroup, m *costMeter) error {
	m.Charge(p.charge)
	if p.dense != nil {
		if p.kept != 0 {
			p.dense.accumulate(l.regions, first, end, len(groups))
		}
		return nil
	}
	for i := range p.n {
		g := &p.masks[i]
		a := p.folds[g.index]
		if a == nil {
			// WHERE was applied before partitioning. Even aggregates on
			// the predicate column must now use the group's own mask.
			a = newMultiFold32(p.specs, groups[g.index].accs, p.types, leafPlan32{predicate: -1})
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
func (p *groupFold32) prepare(l *paxLeaf, first, end int, groups []laneGroup, index map[int64]int, nullGI int, m *costMeter) bool {
	rows := end - first
	f := p.selection
	if !f.canFold(rows, nil, m) {
		return false
	}
	var selected [32]byte
	p.n, p.added, p.kept, p.charge = 0, 0, rows, 0
	switch {
	case p.logic != nil:
		p.kept, p.charge = p.logic.selectRows(l.regions, first, rows, &selected)
	case f.filtered:
		c := crossLeaf32{filter: &l.regions[p.predicate]}
		p.kept, _ = c.selectRows(first, rows, f, nil, &selected)
		p.charge = int64(rows) * f.charge
	}
	if p.kept == 0 {
		return true
	}
	var survivors [4]uint64
	for j := 0; j < rows; j += 64 {
		if f.filtered {
			survivors[j/64] = binary.BigEndian.Uint64(selected[j/8:])
		} else {
			survivors[j/64] = uint64(math.MaxUint64) << (64 - min(64, rows-j))
		}
	}
	if p.dense != nil || len(groups) > maxLeafGroups32 {
		return p.prepareDense(l, first, end, groups, survivors)
	}

	// The first set bit fixes insertion order. NULL keys form a separate
	// group even when their placeholder bytes match a real key.
	r := &l.regions[p.key]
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
		if p.n == len(p.masks) {
			return p.prepareDense(l, first, end, groups, survivors)
		}
		g := &p.masks[p.n]
		*g = groupMask32{key: NullValue(), index: nullGI}
		p.n++
		row := first + 64*at + bits.LeadingZeros64(remaining[at])
		null := l.isNull(p.key, row)
		if !null {
			x := l.fixedU64(r, row)
			key, err := forValue(&p.types[p.key], 4, x)
			if err != nil {
				return false
			}
			g.key = key
			var ok bool
			if g.index, ok = index[key.num]; !ok {
				g.index = -1
			}
			r.matchRows32(first, rows, rangeFold32{start: uint32(x)}, &g.match)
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
			if len(groups)+p.added > maxLeafGroups32 {
				return p.prepareDense(l, first, end, groups, survivors)
			}
		} else if f.sum && !f.canFold(g.count, groups[g.index].accs, m) {
			return false
		}
	}
	return true
}
