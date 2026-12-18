package jed

// inlinePipeline connects two SELECT windows without retaining the input
// relation. The child is the same pull scan used by Query, including typed
// evaluation and bitmap selection. Both operators share the statement meter.
type inlinePipeline struct {
	child      streamingCursor
	plan       *selectPlan
	env        *evalEnv
	skip, left int64
	input      []Value
	pipelineCosts
}

type pipelineCosts struct {
	scanCost, filterCost, producerCost, consumerFilter int64
}

func pipelineBlock(p *selectPlan) bool {
	if len(p.rels) != 1 || len(p.joins) != 0 || p.hasWindow ||
		p.distinct || p.distinctOn != 0 || p.phys.nearest != nil ||
		p.whereContradiction() || !discardSafe(p.filter) || callsHostFunction(p) {
		return false
	}
	if p.isAgg {
		if len(p.groupSets) != 1 || len(p.groupingSpecs) != 0 || len(p.aggSpecs) == 0 {
			return false
		}
		set := &p.groupSets[0]
		if len(set.keyCols) != len(p.groupKeys) || len(set.slotSrc) != len(p.groupKeys) {
			return false
		}
		for i, col := range p.groupKeys {
			if col != set.keyCols[i] || set.slotSrc[i] != i {
				return false
			}
			types := p.rels[0].derived.sel.columnTypes
			if col < len(types) {
				if !groupLaneResult(types[col]) {
					return false
				}
			} else if j := col - len(types); j >= len(p.groupExprs) || !groupLaneResult(p.groupExprTypes[j]) || !discardSafe(p.groupExprs[j]) {
				return false
			}
		}
		for i := range p.aggSpecs {
			if !vectorizedSpecEligible(&p.aggSpecs[i]) {
				return false
			}
		}
		return true
	}
	for _, expr := range p.projections {
		if !discardSafe(expr) {
			return false
		}
	}
	return true
}

func (db *engine) openPipeline(plan *selectPlan, env *evalEnv, m *costMeter) (*inlinePipeline, error) {
	if len(plan.rels) != 1 || !plan.isAgg && (plan.limit == nil || len(plan.order) > 0) {
		return nil, nil
	}
	rel := plan.rels[0]
	if rel.derived == nil || rel.derived.sel == nil || rel.lateral {
		return nil, nil
	}
	body := rel.derived.sel
	if _, pushed := plan.pushedFilter(0); pushed != nil || !pipelineBlock(plan) || body.isAgg || !pipelineBlock(body) || len(body.order) > 0 && !body.phys.pkOrdered {
		return nil, nil
	}
	base, bound := body.rels[0], body.phys.relBounds[0]
	if base.srf != nil || base.cte != nil || base.derived != nil || bound != nil && bound.pk == nil {
		return nil, nil
	}
	inner := *env
	if rel.cte != nil {
		i := *rel.cte
		if env.ctes.modes[i] != cteInline || env.ctes.bindings[i].refs != 1 {
			return nil, nil
		}
		inner.outer = env.ctes.outers[i]
	}
	p := &inlinePipeline{plan: plan, env: env}
	p.child = streamingCursor{eng: db, plan: body, env: &inner, meter: m, limit: body.limit}
	if !plan.isAgg {
		p.left = *plan.limit
		if p.left == 0 {
			return p, nil
		}
		if plan.offset != nil {
			p.skip = *plan.offset
		}
	}
	if body.offset != nil {
		p.child.offset = *body.offset
	}
	start := m.Accrued
	if err := db.runBlockBoundInits(body, env.params, env.ctes, m); err != nil {
		return nil, err
	}
	b, empty := unboundedBound(), false
	if bound != nil {
		b, empty = db.buildKeyBound(bound.pk, env.params, inner.outer, nil)
	}
	p.child.done = empty
	if !empty {
		store := db.relationSnap(base.db, base.tableName).store(base.tableName)
		pages, slabs, err := store.OverlapScanUnits(b, body.relMasks[0])
		if err != nil {
			return nil, err
		}
		m.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(store.pointFetches(b)))
		p.child.scan = store.storeScan(b, body.phys.pkReverse)
		p.input = make([]Value, len(body.projections))
		if db.explainActual != nil {
			p.child.profile = &p.pipelineCosts
		} else {
			p.child.trySelection = !db.laneTools().relationsOff && (body.filter != nil || !projectsOnlyColumns(body))
		}
	}
	p.scanCost = m.Accrued - start
	p.producerCost = p.scanCost
	return p, nil
}

// nextInput leaves the next passing producer row in p.input.
func (p *inlinePipeline) nextInput() (bool, error) {
	m := p.child.meter
	for {
		start := m.Accrued
		_, ok, err := p.child.nextProjected(p.input)
		p.producerCost += m.Accrued - start
		if err != nil || !ok {
			return false, err
		}
		if f := p.plan.postJoinFilter(); f != nil {
			before := m.Accrued
			keep, err := f.evalFilter(p.input, p.env, m)
			p.consumerFilter += m.Accrued - before
			if err != nil {
				return false, err
			}
			if !keep {
				continue
			}
		}
		return true, nil
	}
}

func (p *inlinePipeline) next() ([]Value, bool, error) {
	m := p.child.meter
	for p.left > 0 {
		if ok, err := p.nextInput(); err != nil || !ok {
			return nil, false, err
		}
		if p.skip > 0 {
			p.skip--
			continue
		}
		p.left--
		if err := m.Step(); err != nil {
			return nil, false, err
		}
		m.Charge(costs.RowProduced)
		out := make([]Value, len(p.plan.projections))
		for i, expr := range p.plan.projections {
			v, err := expr.eval(p.input, p.env, m)
			out[i] = v
			if err != nil {
				return nil, false, err
			}
		}
		return out, true, nil
	}
	return nil, false, nil
}

func (p *inlinePipeline) record(profile *actualCostProfile) {
	if profile == nil {
		return
	}
	body := p.child.plan
	profile.beginFrame()
	root, scan := selectActualRootNode(body), selectActualRelNode(body.rels[0])
	if root != scan {
		profile.record(scan, p.scanCost)
	}
	if body.filter != nil && root != "Filter" {
		profile.recordParent("Filter", p.scanCost+p.filterCost)
	}
	profile.recordParent(root, p.producerCost)
	profile.endFrame()
	profile.record(selectActualRelNode(p.plan.rels[0]), p.producerCost)
	if p.plan.postJoinFilter() != nil {
		profile.recordParent("Filter", p.producerCost+p.consumerFilter)
	}
}
