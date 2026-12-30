package jed

import (
	"math"
	"math/bits"
)

// The scan block has already been charged. Reserve the one empty group
// before reading input, then trade it for its synthetic result row.
func (p *inlinePipeline) aggregate() (emitter, error) {
	defer p.child.close()
	saved := p.env.hostBatch
	defer func() { p.env.hostBatch = saved }()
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
	if err := p.runBatches(accs, nil, nil); err != nil {
		return emitter{}, err
	}
	// Resume at the first uncommitted record. This is also the complete
	// path for unsupported inputs and boundary folds.
	batched := p.consumerPassed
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
	p.recordRowFold(batched)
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

// The producer may still fetch batches while the consumer folds rows.
// Use the consumer's own post-filter count to attribute only the suffix.
func (p *inlinePipeline) recordRowFold(batched int64) {
	paths := p.child.eng.paths
	if paths == nil || p.consumerPassed == batched {
		return
	}
	grouped := len(p.plan.groupKeys) != 0
	if batched > 0 {
		paths.fallback(grouped)
	}
	paths.rowAggregate(grouped, p.consumerPassed-batched)
}

// On an ordered handover, FILTER is still evaluated before its
// operand and transition, including COUNT(*) with no operand.
func pipelineOperand(spec *aggSpec, row storedRow, env *evalEnv, m *costMeter) (Value, bool, error) {
	if spec.filter != nil {
		pass, err := spec.filter.eval(row, env, m)
		if err != nil || !pass.isTrue() {
			return Value{}, false, err
		}
	}
	m.Charge(costs.AggregateAccumulate)
	v := NullValue()
	if spec.operand != nil {
		var err error
		v, err = spec.operand.eval(row, env, m)
		if err != nil {
			return Value{}, false, err
		}
	}
	return v, true, nil
}

func foldPipelineRow(plan *selectPlan, accs []*acc, row storedRow, env *evalEnv, m *costMeter) error {
	for j, spec := range plan.aggSpecs {
		v, keep, err := pipelineOperand(&spec, row, env, m)
		if err != nil {
			return err
		}
		if !keep {
			continue
		}
		if err := accs[j].fold(v, m); err != nil {
			return err
		}
	}
	return nil
}

// Drive one consumer: an aggregate, a group table or an owned projection.
// Prepare the entire chain before advancing the leaf cursor so ordered
// pulls can resume at the first uncommitted record.
func (p *inlinePipeline) runBatches(accs []*acc, groups *pipelineGroups, dest *typedRelation) error {
	c := &p.child
	m := c.meter
	tools := c.eng.laneTools()
	if c.done || p.left == 0 || c.scan.store.paging == nil ||
		tools.relationsOff || tools.ceilingOff && !m.canBatchCosts() {
		return nil
	}
	scan := compileTypedScan(c.plan, c.scan.store, c.env, c.offset, p.bindDemand())
	if scan == nil {
		tools.typed.declinedExpression++
		return nil
	}
	chain := p.bindChain(scan, groups)
	if chain == nil {
		tools.typed.declinedExpression++
		return nil
	}
	// Only lazy pulls need a per-position cost prefix. This producer
	// always admits its complete window or advances nothing.
	scan.batch.perRow = nil
	r := chain[len(chain)-1].reader
	if r.hasCallbacks() {
		defer func() {
			if p.pending != nil {
				p.pending.host.detachResults()
			}
		}()
	}
	var reuse aggregateReuse
	if accs != nil {
		reuse = sharedAggregates(r.plan.aggSpecs, r.roots, m, false)
		if !m.canBatchCosts() {
			r.stagePipelineTotals(accs)
		}
	}
	cur := c.scan.cur
	for c.limit == nil || c.produced < *c.limit {
		demand := p.demand(typedBatchRows)
		if demand == 0 {
			break
		}
		// Never speculate beyond the remaining number of payable reads.
		left, limited := m.headroom()
		if !limited {
			left = math.MaxInt64
		} else if left <= costs.StorageRowRead {
			return nil
		} else {
			demand = int(min(int64(demand), (left-1)/costs.StorageRowRead))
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
				tools.typed.declinedLayout++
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
			tools.typed.replayed++
			return nil
		}
		passed := int64(selectedCount(&scan.batch.selected))
		produced := passed
		if skipping {
			produced = 0
		}
		var active [4]uint64
		charge := int64(n)*costs.StorageRowRead + produced*(costs.RowProduced+scan.projectCost) + scan.batch.extra
		producerCharge := charge
		if charge >= left {
			tools.typed.replayed++
			return nil
		}
		if produced > 0 {
			// Above this bound an i32 SUM needs a checked prefix per row.
			if dest == nil && c.produced+produced > math.MaxUint32 {
				return nil
			}
			active = scan.batch.selected
			count := int(produced)
			for i := range chain {
				link := &chain[i]
				if !link.prepare(&active, n, count, i == 0 && cur.reverse) {
					tools.typed.replayed++
					return nil
				}
				charge += link.cost
				if charge >= left {
					tools.typed.replayed++
					return nil
				}
				count = link.produced
			}
			if count > 0 && groups != nil && !groups.evaluateKeys(r, &active) {
				return nil
			}
			if dest == nil && count > 0 {
				// If a later probe declines this window, the ordered reader
				// inherits the answers without repeating the callbacks.
				if r.hasCallbacks() {
					p.pending = r.consumer
				}
				if !r.evaluateAggregates(&active, m, left-charge) {
					tools.typed.replayed++
					return nil
				}
			}
		}
		// The consumer settles its own charges. Include them in the proof
		// before publishing any groups, owned slots or window positions.
		kept := selectedCount(&active)
		left -= charge
		if kept != 0 && dest == nil {
			left -= r.expressionCost(kept)
			if left <= 0 {
				tools.typed.replayed++
				return nil
			}
		}
		if kept != 0 {
			switch {
			case dest != nil:
				if m.queryMemoryActive() && !r.reserveOutput(dest, &active, kept, m.query) {
					tools.typed.declinedBudget++
					return nil
				}
			case groups != nil:
				if !groups.prepare(r, active, kept, left) {
					tools.typed.declinedBudget++
					return nil
				}
			case r.extrema != nil && !r.extrema.probe(active, accs, nil, left):
				tools.typed.replayed++
				return nil
			}
		}
		p.pending = nil
		if err := m.pollBatch(n); err != nil {
			return err
		}
		m.Charge(charge)
		if produced > 0 {
			for i := range chain {
				link := &chain[i]
				if link.window == nil {
					break
				}
				if err := m.pollBatch(link.produced); err != nil {
					return err
				}
				link.window.skip -= int64(link.skipped)
				if link.window.left >= 0 {
					link.window.left -= int64(link.produced)
				}
			}
		}
		if c.profile != nil {
			p.producerCost += producerCharge
			p.addScan(n, producerCharge-produced*(costs.RowProduced+scan.projectCost))
			if produced > 0 {
				for i := range p.stages {
					p.stages[i].passed += int64(chain[i].skipped + chain[i].produced)
					p.stages[i].produced += int64(chain[i].produced)
					p.stages[i].filterCost += chain[i].filterCost
					p.stages[i].cost += chain[i].cost - chain[i].filterCost
				}
				p.consumerFilter += chain[len(chain)-1].filterCost
				p.consumerPassed += int64(chain[len(chain)-1].skipped + chain[len(chain)-1].produced)
			}
		}
		c.passed += passed
		c.produced += produced
		if cur.reverse {
			fr.hi -= n
		} else {
			fr.lo += n
		}
		if c.eng.paths != nil && dest == nil {
			if groups != nil {
				c.eng.paths.add("group/typed", int64(kept), 0, -1)
			} else {
				c.eng.paths.add("aggregate/typed", int64(kept), 0, -1)
			}
		}
		tools.pipelineBatches++
		if kept != 0 {
			switch {
			case dest != nil:
				r.appendSelection(dest, &active)
			case groups != nil:
				err = groups.accumulate(r, kept)
			default:
				err = r.reduceBatch(accs, &active, kept, m, reuse)
			}
			if err != nil {
				return err
			}
		}
	}
	c.done = true
	return nil
}

// A whole fold needs one provisional total per exact sum. Immutable wide
// digits let the probe copy the running prefix without copying its limbs.
func (r *typedReader) stagePipelineTotals(accs []*acc) {
	for j, a := range accs {
		if a.plan != planSumDecimal && a.plan != planAvg {
			continue
		}
		if r.extrema == nil {
			r.extrema = &pendingReductions{source: &r.typedExpressions}
		}
		r.extrema.ops = append(r.extrema.ops, pendingReduction{
			spec: j, slot: r.roots[j].slot, plan: a.plan, whole: new(acc),
		})
	}
}

// Each link borrows just the slots its reader references. Window changes
// stay provisional until every downstream expression and group probe succeeds.
type batchLink struct {
	filterCost        int64
	reader            *typedReader
	inputs            []*batchColumn
	window            *pipelineWindow // nil for the final aggregate reader
	skipped, produced int
	cost              int64
}

func (p *inlinePipeline) bindChain(scan *typedScan, groups *pipelineGroups) []batchLink {
	source := &scan.batch
	roots := make([]*typedExpr, len(scan.output))
	for i, o := range scan.output {
		roots[i] = o.expr
	}
	producer := p.child.plan
	chain := make([]batchLink, len(p.stages)+1)
	for i := range chain {
		// The batch can still replay. Its bound slots are sufficient even
		// when no fixed width can be guaranteed for every possible row.
		types := batchSchema(producer, roots, func(j int) (uint8, int16) {
			c := &source.columns[roots[j].slot]
			if len(c.i64) > typedBatchRows {
				return 16, c.decScale
			}
			return 8, c.decScale
		})
		if types == nil {
			return nil
		}
		link := &chain[i]
		plan, env := p.plan, p.env
		var demand projectionDemand
		if i < len(p.stages) {
			stage := &p.stages[i]
			link.window = &stage.pipelineWindow
			demand = stage.outputs
			plan, env = stage.plan, stage.env
		} else if !plan.isAgg {
			link.window = &p.pipelineWindow
		}
		r := bindStageReader(plan, env, types, demand)
		// A residual needs ordered pulls across all stages. A block-wide
		// pass could expose a later predicate error before an earlier fold.
		if r == nil || r.mixed != nil || r.needsOrderedFilter(plan.postJoinFilter()) {
			return nil
		}
		if link.window == nil && groups != nil && !groups.bind(r, types) {
			return nil
		}
		link.reader = r
		for _, in := range r.inputs {
			if roots[in.column] == nil {
				return nil
			}
			src := &source.columns[roots[in.column].slot]
			dst := &r.batch.columns[in.expr.slot]
			// Reverse reads and widened constants gather into scratch
			// instead of borrowing the producer's input lanes.
			if r.borrowInputs && (i == 0 && p.child.scan.cur.reverse || dst.class != src.class) &&
				dst.class != layoutDecimal && dst.class != layoutVarbytes && !dst.init(dst.class) {
				return nil
			}
			link.inputs = append(link.inputs, src)
		}
		if i < len(p.stages) {
			producer, source, roots = plan, &r.batch, r.roots
		}
	}
	return chain
}

func (link *batchLink) prepare(active *[4]uint64, n, count int, reverse bool) bool {
	link.filterCost = 0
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
		link.filterCost = link.cost
		r.batch.extra = 0
		count = selectedCount(active)
	}
	link.produced = count
	if link.window == nil {
		return true
	}
	// demand already capped the batch at every remaining LIMIT.
	if link.window.skip > 0 {
		link.skipped = int(min(link.window.skip, int64(count)))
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
	if r.batch.text != nil {
		r.batch.text.reset(nil, 0)
	}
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
