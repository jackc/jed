package jed

// ginSlots follows a posting stream on this snapshot. Charge a full
// logical descent and all touched overflow units even on leaf hits.
type ginSlots struct {
	store   *tableStore
	src     leafSource
	leaf    *pnode
	height  int
	reverse bool
	mask    []bool
	spill   []int
}

func (s *tableStore) ginSlots(mask []bool, reverse bool) *ginSlots {
	return &ginSlots{store: s, src: s.leafSrc(), mask: mask, spill: spillUnitCols(s.colTypes, mask), reverse: reverse}
}

func (g *ginSlots) locate(key []byte) (*pnode, int, int, int, error) {
	// Postings are monotonic, so only search the old leaf when its
	// far edge still covers this key. Always verify the complete key.
	slot := -1
	if n := g.leaf; n != nil {
		if g.reverse && n.compareKeyAt(0, key) <= 0 || !g.reverse && n.compareKeyAt(n.keyLen()-1, key) >= 0 {
			if i, ok := n.search(key); ok {
				slot = i
			}
		}
	}
	if slot < 0 {
		var err error
		g.leaf, slot, g.height, err = g.store.rows.pointSlot(key, g.src)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		if slot < 0 {
			return nil, 0, 0, 0, newError(DataCorrupted, "a GIN entry references a stored row")
		}
	}
	pages, slabs := 0, 0
	if len(g.spill) != 0 {
		pages, slabs = g.leaf.recordScanUnitsCols(slot, g.spill, g.store.colTypes, g.store.cap, g.mask)
	}
	return g.leaf, slot, g.height + pages, slabs, nil
}

// ginReader runs a streaming recheck directly on the located slot. The
// filter starts a new scratch generation. A projection can reuse its
// values, but never needs to resolve columns for rejected candidates.
type ginReader struct {
	n       *pnode
	slot    int
	filter  *laneFilter
	scratch *scratchRow
	lengths []*arrayLength
	cols    []int
}

func newGinReader(plan *selectPlan, types []colType, env *evalEnv) *ginReader {
	mask := plan.relMasks[0]
	r := &ginReader{
		filter:  compileLaneFilter(plan.filter, types, mask, env),
		scratch: newScratchRow(len(types)),
		lengths: make([]*arrayLength, len(plan.projections)),
	}
	touched := make([]bool, len(types))
	for j, p := range plan.projections {
		if p.kind == reColumn && p.level == 0 {
			continue
		}
		r.lengths[j] = cardinalityReader(p, types, mask)
		if r.lengths[j] == nil {
			collectTouched(p, 0, touched)
		}
	}
	for c, t := range touched {
		if t && mask[c] {
			r.cols = append(r.cols, c)
		}
	}
	return r
}

func (r *ginReader) project(projections []*rExpr, out []Value, env *evalEnv, m *costMeter) error {
	for _, c := range r.cols {
		if err := r.scratch.ensure(r.n, r.slot, c); err != nil {
			return err
		}
	}
	for j, p := range projections {
		var err error
		switch {
		case r.lengths[j] != nil:
			out[j], err = r.lengths[j].read(r.n, r.slot, r.scratch, m)
		case p.kind == reColumn && p.level == 0:
			if err := m.Guard(); err != nil {
				return err
			}
			out[j], err = r.scratch.read(r.n, r.slot, p.index)
		default:
			out[j], err = p.eval(r.scratch.vals, env, m)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *ginReader) materialized() bool {
	for _, stamp := range r.scratch.stamp {
		if stamp == r.scratch.generation {
			return true
		}
	}
	return false
}
