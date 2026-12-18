package jed

import (
	"encoding/binary"
	"math/bits"
)

// One lane per distinct projected column, in table order. The emitter's
// projection list handles repeated columns and output order.
type projectionLanes struct {
	cols   [][]Value
	gather []int
	reuse  []bool
	rows   int
}

// Only the record filter can have decoded a projected value into scratch.
// Bitmap selection works on stored bytes and leaves the scratch row stale.
func (g *projectionLanes) appendRow(n *pnode, i int, scratch *scratchRow) error {
	for _, c := range g.gather {
		var v Value
		var err error
		if scratch != nil && g.reuse[c] {
			v, err = scratch.read(n, i, c)
		} else {
			v, err = readLeafColumn(n, i, c)
		}
		if err != nil {
			return err
		}
		g.cols[c] = append(g.cols[c], v)
	}
	g.rows++
	return nil
}

type leafProjection struct {
	leafFilter
	checkInline []int
}

func compileLeafProjection(plan *selectPlan, types []colType, unitCols []int, env *evalEnv) *leafProjection {
	if plan.filter == nil {
		return nil
	}
	filter, ok := compileLeafFilter(plan, types, env)
	if !ok {
		return nil
	}
	return filter.withInlineChecks(unitCols)
}

func (filter leafFilter) withInlineChecks(unitCols []int) *leafProjection {
	p := &leafProjection{leafFilter: filter}
	for _, c := range unitCols {
		if !filter.coversBytes(c) {
			p.checkInline = append(p.checkInline, c)
		}
	}
	return p
}

func (p *leafProjection) bind(pk *packedLeaf) bool {
	if pk == nil || !p.bindFilter(pk.dirs) {
		return false
	}
	// Even rejected rows owe any storage units for output columns.
	// Leave that accounting to the record callback when needed.
	for _, c := range p.checkInline {
		if !pk.inlineColumn(c) {
			return false
		}
	}
	return true
}

// Consume a single checkpoint window. Decline before changing the
// meter or lanes if a predicate could reach a cost ceiling.
func (p *leafProjection) gatherBatch(n *pnode, first, end int, g *projectionLanes, m *costMeter) (int, error) {
	rows := end - first
	if !p.selection.canFold(rows, nil, m) {
		return 0, nil
	}
	l := n.packed.dirs
	var match [32]byte
	kept, charge, ok := p.selectRows(l, first, rows, &match)
	if !ok {
		return 0, nil
	}
	for j := 0; kept > 0; j += 64 {
		word := binary.BigEndian.Uint64(match[j/8:])
		for word != 0 {
			k := bits.LeadingZeros64(word)
			word &^= uint64(1) << 63 >> k
			i := first + j + k
			if err := g.appendRow(n, i, nil); err != nil {
				// The ordinary walk stops at the failing value. Recompute
				// only that prefix's filter cost without reading outputs again.
				done := i - first + 1
				_, cost, _ := p.selectRows(l, first, done, &[32]byte{})
				m.Charge(cost)
				return done, err
			}
			kept--
		}
	}
	m.Charge(charge)
	return rows, nil
}
