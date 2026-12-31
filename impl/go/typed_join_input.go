package jed

// A projection of a complete join can expose its columns to a
// caller under the same retention rules as a materialized CTE. Bind
// projections by logical slot, irrespective of the physical join order.
func joinProjection(p *selectPlan) bool {
	if p.isAgg || p.hasWindow || p.distinct || p.distinctOn != 0 || p.limit != nil ||
		p.offset != nil || len(p.order) != 0 || p.whereContradiction() {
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
// build a spillable hash. Later probes read the hash or walk an index.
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
	if f == nil || f.existence == nil || f.existence.anti != anti || f.existence.target != nil {
		return nil
	}
	return f.existence
}

// Gather only the probe and residual slots into reusable scratch. Keep
// one bitmap over the original columns, even for repeated inner keys.
func (r *typedReader) selectMembership(j *existenceJoin, m *costMeter) error {
	exists := r.plan.postJoinFilter()
	if j.anti {
		exists = exists.operand
	}
	needed := make([]bool, len(r.source.types))
	collectTouched(exists.subPlan.sel.filter, 1, needed)
	probe := newTypedRowScratch(needed)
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
			hit, err := j.probe(exists.subPlan.sel, probe.load(b, i), r.env, m)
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
