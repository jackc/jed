package jed

import (
	"math"
	"math/bits"
)

// The scan block has already been charged. Reserve the one empty group
// before reading input, then trade it for its synthetic result row.
func (p *inlinePipeline) aggregate() (emitter, error) {
	defer p.child.close()
	if len(p.plan.groupKeys) > 0 {
		return p.grouped()
	}
	m := p.child.meter
	db := p.env.exec
	state := m.stateCharge()
	defer state.releaseAll()
	if err := state.reserve(m, memEntryBytes(nil)); err != nil {
		return emitter{}, err
	}
	accs := newAccsForSpecs(p.plan.aggSpecs, db.session.timeZone)
	if err := p.foldBatches(accs, nil); err != nil {
		return emitter{}, err
	}
	// Resume at the first uncommitted record. This is also the complete
	// path for nonnumeric inputs, guarded folds and EXPLAIN ANALYZE.
	for !p.child.done {
		ok, err := p.nextInput()
		if err != nil {
			return emitter{}, err
		}
		if !ok {
			break
		}
		if err := m.Step(); err != nil {
			return emitter{}, err
		}
		if err := foldPipelineRow(p.plan, accs, p.input, p.env, m); err != nil {
			return emitter{}, err
		}
	}
	p.record(db.explainActual)
	row, err := finalizeGroup(nil, accs)
	if err != nil {
		return emitter{}, err
	}
	state.releaseAll()
	if err := m.admitRow(row); err != nil {
		return emitter{}, err
	}
	return orderAggSyntheticRows(p.plan, []storedRow{row}, p.env, m)
}

func foldPipelineRow(plan *selectPlan, accs []*acc, row storedRow, env *evalEnv, m *costMeter) error {
	for j, spec := range plan.aggSpecs {
		m.Charge(costs.AggregateAccumulate)
		v := NullValue()
		if spec.operand != nil {
			var err error
			v, err = spec.operand.eval(row, env, m)
			if err != nil {
				return err
			}
		}
		if err := accs[j].fold(v, m); err != nil {
			return err
		}
	}
	return nil
}

// Prepare both sides before advancing the leaf cursor. A speculative
// expression trap leaves this window untouched for ordered row pulls.
func (p *inlinePipeline) foldBatches(accs []*acc, groups *pipelineGroups) error {
	c := &p.child
	m := c.meter
	if c.done || c.profile != nil || !m.canBatchCosts() || c.eng.laneTools().relationsOff || c.scan.store.paging == nil {
		return nil
	}
	scan := compileTypedScan(c.plan, c.scan.store, c.env, c.offset)
	if scan == nil {
		c.eng.laneTools().typed.declinedExpression++
		return nil
	}
	chain := p.bindChain(scan, groups)
	if chain == nil {
		c.eng.laneTools().typed.declinedExpression++
		return nil
	}
	r := chain[len(chain)-1].reader
	cur := c.scan.cur
	for c.limit == nil || c.produced < *c.limit {
		demand := p.demand(typedBatchRows)
		if demand == 0 {
			break
		}
		fr, err := cur.nextLeaf()
		if err != nil {
			return err
		}
		if fr == nil {
			break
		}
		if scan.node != fr.node {
			scan.node = fr.node
			if !scan.acceptsLeaf(fr.node) {
				c.eng.laneTools().typed.declinedLayout++
				return nil
			}
		}
		// End each batch on one side of OFFSET. The remaining LIMIT
		// bounds physical reads even if every position passes WHERE.
		n := min(demand, fr.hi-fr.lo)
		skipping := c.passed < c.offset
		if skipping {
			n = int(min(int64(n), c.offset-c.passed))
		} else if c.limit != nil {
			n = int(min(int64(n), *c.limit-c.produced))
		}
		first := fr.lo
		if cur.reverse {
			first = fr.hi - n
		}
		if !scan.prepare(first, n, cur.reverse, c.passed) {
			c.eng.laneTools().typed.replayed++
			return nil
		}
		passed := int64(selectedCount(&scan.batch.selected))
		produced := passed
		if skipping {
			produced = 0
		}
		var active [4]uint64
		charge := int64(n)*costs.StorageRowRead + produced*(costs.RowProduced+scan.projectCost)
		if produced > 0 {
			// Above this bound an i32 SUM needs a checked prefix per row.
			if c.produced+produced > math.MaxUint32 {
				return nil
			}
			active = scan.batch.selected
			count := int(produced)
			for i := range chain {
				link := &chain[i]
				if !link.prepare(&active, n, count, i == 0 && cur.reverse) {
					c.eng.laneTools().typed.replayed++
					return nil
				}
				charge += link.cost
				count = link.produced
			}
			if count > 0 && groups != nil && !groups.evaluateKeys(r, &active) {
				return nil
			}
			if count > 0 && !r.evaluate(&active) {
				c.eng.laneTools().typed.replayed++
				return nil
			}
		}
		kept := selectedCount(&active)
		if groups != nil && kept != 0 && !groups.prepare(r, active, kept) {
			c.eng.laneTools().typed.declinedBudget++
			return nil
		}
		for _, cost := range scan.charges[:n] {
			if err := m.PollStep(); err != nil {
				return err
			}
			charge += cost
		}
		m.Charge(charge)
		if produced > 0 {
			for i := range p.stages {
				link := &chain[i]
				for range link.produced {
					if err := m.PollStep(); err != nil {
						return err
					}
				}
				link.stage.skip -= int64(link.skipped)
				if link.stage.left >= 0 {
					link.stage.left -= int64(link.produced)
				}
			}
		}
		c.passed += passed
		c.produced += produced
		if cur.reverse {
			fr.hi -= n
		} else {
			fr.lo += n
		}
		c.eng.laneTools().pipelineBatches++
		if kept != 0 {
			if groups != nil {
				err = groups.accumulate(r, kept)
			} else {
				err = r.reduceBatch(accs, &active, kept, m)
			}
			if err != nil {
				return err
			}
		}
	}
	c.done = true
	return nil
}

// Each link borrows just the slots its reader references. Window changes
// stay provisional until every downstream expression and group probe succeeds.
type batchLink struct {
	reader            *typedReader
	inputs            []*batchColumn
	stage             *pipelineStage // nil for the final aggregate reader
	skipped, produced int
	cost              int64
}

func (p *inlinePipeline) bindChain(scan *typedScan, groups *pipelineGroups) []batchLink {
	source := &scan.batch
	types := batchSchema(p.child.plan.columnTypes)
	roots := make([]*typedExpr, len(scan.output))
	for i, o := range scan.output {
		if o.expr == nil {
			return nil
		}
		roots[i] = o.expr
	}
	chain := make([]batchLink, len(p.stages)+1)
	for i := range chain {
		if types == nil {
			return nil
		}
		link := &chain[i]
		plan, env := p.plan, p.env
		if i < len(p.stages) {
			link.stage = &p.stages[i]
			plan, env = link.stage.plan, link.stage.env
		}
		r := bindTypedReader(plan, env, types)
		if r == nil {
			return nil
		}
		if link.stage == nil && groups != nil && !groups.bind(r, types) {
			return nil
		}
		link.reader = r
		for _, in := range r.inputs {
			link.inputs = append(link.inputs, &source.columns[roots[in.column].slot])
		}
		if link.stage != nil {
			types = batchSchema(plan.columnTypes)
			source, roots = &r.batch, r.roots
		}
	}
	return chain
}

func (link *batchLink) prepare(active *[4]uint64, n, count int, reverse bool) bool {
	link.skipped, link.produced, link.cost = 0, 0, 0
	if count == 0 {
		return true
	}
	link.borrow(active, n, reverse)
	link.reader.batch.extra = 0
	r := link.reader
	if r.filter != nil {
		b := predicateBatch{native: &r.batch, rows: n}
		*active = r.filter.eval(&b, active, count).yes
		if b.failed {
			return false
		}
		link.cost = b.charge + r.batch.extra
		r.batch.extra = 0
		count = selectedCount(active)
	}
	link.produced = count
	if link.stage == nil {
		return true
	}
	// demand already capped the batch at every remaining LIMIT.
	if link.stage.skip > 0 {
		link.skipped = int(min(link.stage.skip, int64(count)))
		link.produced -= link.skipped
		left := link.skipped
		for i, w := range active {
			if left == 0 {
				break
			}
			for w != 0 && left > 0 {
				w &^= uint64(1) << (63 - bits.LeadingZeros64(w))
				left--
			}
			active[i] = w
		}
	}
	if link.produced == 0 {
		return true
	}
	link.cost += int64(link.produced) * (costs.RowProduced + r.cost)
	ok := r.evaluate(active)
	link.cost += r.batch.extra
	return ok
}

// Reverse once at the scan edge. Widened constants also need a copy into
// the reader's declared layout. All other links share the payload slices.
func (link *batchLink) borrow(active *[4]uint64, n int, reverse bool) {
	r := link.reader
	r.batch.rows = n
	if reverse {
		before := *active
		*active = [4]uint64{}
		for i := range n {
			j := n - 1 - i
			if before[j/64]&(uint64(1)<<(63-j%64)) != 0 {
				active[i/64] |= uint64(1) << (63 - i%64)
			}
		}
	}
	for k, in := range r.inputs {
		dst := &r.batch.columns[in.expr.slot]
		src := link.inputs[k]
		if !reverse && dst.class == src.class {
			*dst = *src
			continue
		}
		clear(dst.nulls[:])
		if dst.class == layoutVarbytes {
			dst.resetText(n)
		}
		for i := range n {
			j := i
			if reverse {
				j = n - 1 - i
			}
			dst.copySlot(i, src, j)
		}
	}
}
