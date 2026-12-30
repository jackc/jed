package jed

import "slices"

type pipelineWindow struct {
	skip, left int64 // -1 left means unlimited
}

// A single pull scan feeds the stages in producer order. Each stage
// owns its window and output scratch until the next pull.
type pipelineStage struct {
	plan    *selectPlan
	env     *evalEnv
	row     storedRow
	outputs projectionDemand
	pipelineWindow
	filterCost, cost int64
	passed, produced int64
}

// Demand is local to the physical pipeline. Never change the plan's
// touched masks: they still determine page and decompression charges.
type projectionDemand []bool

func (d projectionDemand) unused(j int, e *rExpr) bool {
	return j < len(d) && !d[j] && e.kind == reColumn
}

// Walk back through permutations and aliases. Each filter and every
// computed projection still runs, even with no downstream reader.
func (p *inlinePipeline) bindDemand() projectionDemand {
	needed := projectionDemand(p.plan.relMasks[0])
	for i := len(p.stages) - 1; i >= 0; i-- {
		stage := &p.stages[i]
		stage.outputs = needed
		plan := stage.plan
		if !slices.Contains(needed, false) {
			needed = plan.relMasks[0]
			continue
		}
		inputs := make([]bool, len(plan.relMasks[0]))
		collectTouched(plan.filter, 0, inputs)
		for j, e := range plan.projections {
			if !needed.unused(j, e) {
				collectTouched(e, 0, inputs)
			}
		}
		needed = inputs
	}
	return needed
}

// The consumer reads the last stage's output, or the scan itself.
type inlinePipeline struct {
	child   streamingCursor
	stages  []pipelineStage
	scanRow storedRow
	plan    *selectPlan
	env     *evalEnv
	pipelineWindow
	input   []Value
	pending *aggregateConsumer
	pipelineCosts
}

func (p *pipelineCosts) addScan(n int, charge int64) {
	p.scanned += int64(n)
	p.batched += int64(n)
	read := int64(n) * costs.StorageRowRead
	p.scanCost += read
	p.filterCost += charge - read
}

type pipelineCosts struct {
	scanned, batched, duplicates, consumerPassed                   int64
	scanCost, filterCost, producerCost, consumerFilter, outputCost int64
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

func pipelineBase(body *selectPlan) bool {
	base, bound := body.rels[0], body.phys.relBounds[0]
	return base.derived == nil && base.srf == nil && base.cte == nil && (bound == nil || bound.pk != nil) && (len(body.order) == 0 || body.phys.pkOrdered)
}

func (db *engine) openPipeline(plan *selectPlan, env *evalEnv, m *costMeter) (*inlinePipeline, error) {
	if len(plan.rels) != 1 || plan.rels[0].derived == nil || !plan.isAgg && (plan.limit == nil || len(plan.order) > 0) {
		return nil, nil
	}
	// Validate every edge before running any initializer or charging the scan.
	var stages []pipelineStage
	body, inner := plan, env
	for {
		rel := body.rels[0]
		if rel.derived == nil || rel.derived.sel == nil || rel.lateral {
			return nil, nil
		}
		if _, pushed := body.pushedFilter(0); pushed != nil {
			return nil, nil
		}
		if rel.cte != nil {
			i := *rel.cte
			if env.ctes.modes[i] != cteInline || env.ctes.bindings[i].refs != 1 {
				return nil, nil
			}
			frame := *inner
			frame.outer = env.ctes.outers[i]
			inner = &frame
		}
		body = rel.derived.sel
		if body.isAgg || !pipelineBlock(body) {
			return nil, nil
		}
		if body.rels[0].derived == nil {
			break
		}
		if len(body.order) != 0 {
			return nil, nil
		}
		stage := pipelineStage{plan: body, env: inner}
		stage.left = -1
		if body.limit != nil {
			stage.left = *body.limit
		}
		if body.offset != nil {
			stage.skip = *body.offset
		}
		stages = append(stages, stage)
	}
	if !pipelineBase(body) || !pipelineBlock(plan) {
		return nil, nil
	}
	base, bound := body.rels[0], body.phys.relBounds[0]
	slices.Reverse(stages)
	p := &inlinePipeline{
		plan: plan, env: env, stages: stages,
		child: streamingCursor{eng: db, plan: body, env: inner, meter: m, limit: body.limit},
	}
	p.left = -1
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
	for i := len(p.stages) - 1; i >= 0; i-- {
		stage := &p.stages[i]
		start := m.Accrued
		if err := db.runBlockBoundInits(stage.plan, env.params, env.ctes, m); err != nil {
			return nil, err
		}
		stage.cost = m.Accrued - start
		stage.row = make(storedRow, len(stage.plan.projections))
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
		p.scanRow = make(storedRow, len(body.projections))
		if db.explainActual != nil || db.paths != nil {
			p.child.profile = &p.pipelineCosts
		}
		p.child.trySelection = !db.laneTools().relationsOff && (body.filter != nil || !projectsOnlyColumns(body))
	}
	p.scanCost = m.Accrued - start
	p.producerCost = p.scanCost
	return p, nil
}

// Every projected input consumes at most one position per stage. This
// also bounds speculative reads by the smallest remaining window.
func (p *inlinePipeline) demand(n int) int {
	if p.left >= 0 && p.left < int64(n) {
		n = int(p.left)
	}
	for i := range p.stages {
		if left := p.stages[i].left; left >= 0 && left < int64(n) {
			n = int(left)
		}
	}
	return n
}

func (s *pipelineStage) project(row storedRow, m *costMeter) (bool, error) {
	start := m.Accrued
	if f := s.plan.postJoinFilter(); f != nil {
		keep, err := f.evalFilter(row, s.env, m)
		s.filterCost += m.Accrued - start
		if err != nil || !keep {
			return false, err
		}
	}
	s.passed++
	if s.skip > 0 {
		s.skip--
		return false, nil
	}
	if s.left > 0 {
		s.left--
	}
	start = m.Accrued
	if err := m.Step(); err != nil {
		return false, err
	}
	m.Charge(costs.RowProduced)
	for i, expr := range s.plan.projections {
		v, err := expr.eval(row, s.env, m)
		if err != nil {
			return false, err
		}
		s.row[i] = v
	}
	s.cost += m.Accrued - start
	s.produced++
	return true, nil
}

// nextInput leaves the next passing producer row in p.input.
func (p *inlinePipeline) nextInput() (bool, error) {
	m := p.child.meter
next:
	for p.demand(1) > 0 {
		start := m.Accrued
		row, ok, err := p.child.nextProjected(p.scanRow)
		p.producerCost += m.Accrued - start
		if err != nil || !ok {
			return false, err
		}
		for i := range p.stages {
			stage := &p.stages[i]
			keep, err := stage.project(row, m)
			if err != nil {
				return false, err
			}
			if !keep {
				continue next
			}
			row = stage.row
		}
		p.input = row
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
		p.consumerPassed++
		if p.pending != nil {
			p.env.hostBatch = p.pending.nextAnswer()
		}
		return true, nil
	}
	return false, nil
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

// A collecting caller can keep a typed prefix even when the remaining
// input requires ordered pulls. Only the final output owns storage.
func (p *inlinePipeline) drain(dest *typedRelation) ([][]Value, error) {
	defer p.child.close()
	if dest != nil {
		if err := p.runBatches(nil, nil, dest); err != nil {
			return nil, err
		}
	}
	var out [][]Value
	for !p.child.done {
		row, ok, err := p.next()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if err := p.child.meter.admitRow(row); err != nil {
			return nil, err
		}
		if dest != nil {
			dest.appendRow(row)
		} else {
			out = append(out, row)
		}
	}
	p.record(p.child.eng.explainActual)
	return out, nil
}

func (p *inlinePipeline) record(profile *actualCostProfile) {
	if profile == nil {
		return
	}
	for range p.stages {
		profile.beginFrame()
	}
	total := p.producerCost
	profile.beginFrame()
	recordPipelineBlock(profile, p.child.plan, p.scanCost, p.filterCost, total, p.scanned, p.child.passed, p.child.produced)
	rows := p.child.produced
	for i := range p.stages {
		stage := &p.stages[i]
		child := total
		total += stage.filterCost + stage.cost
		recordPipelineBlock(profile, stage.plan, child, stage.filterCost, total, rows, stage.passed, stage.produced)
		rows = stage.produced
	}
	profile.selection(rows, p.consumerPassed)
	profile.record(selectActualRelNode(p.plan.rels[0]), total)
	if p.plan.postJoinFilter() != nil {
		profile.recordParent("Filter", total+p.consumerFilter)
	}
}

func recordPipelineBlock(profile *actualCostProfile, plan *selectPlan, child, filter, total, scanned, passed, produced int64) {
	profile.startSelect(plan)
	profile.selection(scanned, passed)
	if selectActualRootNode(plan) == "Limit" {
		profile.output("Limit", produced)
	}
	root, rel := selectActualRootNode(plan), selectActualRelNode(plan.rels[0])
	if root != rel {
		profile.record(rel, child)
	}
	if plan.postJoinFilter() != nil && root != "Filter" {
		profile.recordParent("Filter", child+filter)
	}
	profile.recordParent(root, total)
	profile.endFrame()
}
