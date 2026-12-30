package jed

// A bare projection of a complete join can expose its columns to a
// caller under the same retention rules as a materialized CTE. Bind
// projections by logical slot, irrespective of the physical join order.
func joinProjection(p *selectPlan) bool {
	if p.isAgg || p.hasWindow || p.distinct || p.distinctOn != 0 || p.limit != nil ||
		p.offset != nil || len(p.order) != 0 || !projectsOnlyColumns(p) || p.whereContradiction() {
		return false
	}
	if len(p.rels) == 1 {
		return membershipInput(p) != nil
	}
	if len(p.rels) < 2 || len(p.joins)+1 != len(p.rels) || p.postJoinFilter() != nil || p.rels[0].lateral {
		return false
	}
	for i, j := range p.joins {
		if p.rels[i+1].lateral || j.kind != joinInner && j.kind != joinLeft && j.kind != joinCross {
			return false
		}
	}
	return true
}

// The qualifying EXISTS is the entire filter. The first probe can
// build a spillable hash. Later probes read that set or walk a key-only
// index and cannot observe admissions to the destination spool.
func membershipInput(p *selectPlan) *existenceJoin {
	if len(p.phys.existence) != 1 || len(p.rels) != 1 || p.rels[0].derived != nil ||
		p.rels[0].cte != nil || p.rels[0].lateral || p.rels[0].srf != nil ||
		p.phys.relBounds[0].needsEagerScan() || p.distinct || p.distinctOn != 0 || p.hasWindow {
		return nil
	}
	f := p.postJoinFilter()
	anti := f != nil && f.kind == reNot
	if anti {
		f = f.operand
	}
	if f == nil || f.existence == nil || f.existence.anti != anti || f.existence.index != nil && !f.existence.indexOnly() {
		return nil
	}
	return f.existence
}

// Hash and indexed first-match probes need only the outer key slots.
// Keep one bitmap over the original columns. In particular a repeated
// inner key must never duplicate an outer position.
func (r *typedReader) selectMembership(j *existenceJoin, m *costMeter) error {
	key := make(storedRow, len(j.outer))
	slots := make([]int, len(key))
	for i := range slots {
		slots[i] = i
	}
	if j.index != nil {
		// Index existence has a single outer-column equality. Bind it
		// to slot zero of the key tuple without mutating the cached plan.
		probe, index, eq := *j, *j.index, j.index.eqCols[0]
		src := *eq.srcs[0]
		src.index = 0
		eq.srcs = []*rExpr{&src}
		index.eqCols = []indexEqCol{eq}
		probe.outer, probe.index = slots, &index
		j = &probe
	}
	exists := r.plan.postJoinFilter()
	if j.anti {
		exists = exists.operand
	}
	r.selected = make([][4]uint64, len(r.source.blocks))
	r.count = 0
	for k := range r.source.blocks {
		b := &r.source.blocks[k]
		for i := range b.rows {
			if err := m.PollStep(); err != nil {
				return err
			}
			if j.anti {
				if err := m.Guard(); err != nil {
					return err
				}
				m.Charge(operatorCost("not"))
			}
			if err := m.Guard(); err != nil {
				return err
			}
			m.Charge(costs.OperatorEval)
			for c, slot := range exists.existence.outer {
				key[c] = b.columns[slot].value(i)
			}
			var hit Value
			var err error
			if j.index != nil {
				hit, err = j.probeIndex(exists.subPlan.sel, key, r.env, m)
			} else {
				hit, err = j.probeHash(exists.subPlan.sel, key, slots, r.env, m)
			}
			if err != nil {
				return err
			}
			if hit.isTrue() != j.anti {
				r.selected[k][i/64] |= uint64(1) << (63 - i%64)
				r.count++
			}
		}
	}
	paths := r.env.exec.paths
	paths.join(j.index == nil, j.index != nil, int64(r.source.n))
	paths.add("join/typed", int64(r.count), 0, -1)
	paths.add("filter/typed", int64(r.source.n), 0, -1)
	return nil
}
