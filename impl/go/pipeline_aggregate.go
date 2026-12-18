package jed

import "math"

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
	types := numericSchema(c.plan.columnTypes)
	if types == nil {
		return nil
	}
	r := bindTypedReader(p.plan, p.env, types)
	if r == nil {
		return nil
	}
	scan := compileTypedScan(c.plan, c.scan.store, c.env, c.offset)
	if scan == nil {
		return nil
	}
	if groups != nil && !groups.bind(r, types) {
		return nil
	}
	cur := c.scan.cur
	for c.limit == nil || c.produced < *c.limit {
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
				return nil
			}
		}
		// End each batch on one side of OFFSET. The remaining LIMIT
		// bounds physical reads even if every position passes WHERE.
		n := min(typedBatchRows, fr.hi-fr.lo)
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
			return nil
		}
		passed := int64(selectedCount(&scan.batch.selected))
		produced := passed
		if skipping {
			produced = 0
		}
		var active [4]uint64
		var filterCost int64
		if produced > 0 {
			// Above this bound an i32 SUM needs a checked prefix per row.
			if c.produced+produced > math.MaxUint32 {
				return nil
			}
			active = r.borrowScan(scan, cur.reverse)
			if r.filter != nil {
				b := predicateBatch{native: &r.batch, rows: n}
				active = r.filter.eval(&b, &active, int(produced)).yes
				if b.failed {
					return nil
				}
				filterCost = b.charge
			}
			if groups != nil && !groups.evaluateKeys(r, &active) {
				return nil
			}
			if !r.evaluate(&active) {
				return nil
			}
		}
		kept := selectedCount(&active)
		if groups != nil && kept != 0 && !groups.prepare(r, active, kept) {
			return nil
		}
		charge := int64(n)*costs.StorageRowRead + produced*(costs.RowProduced+scan.projectCost) + filterCost
		for _, cost := range scan.charges[:n] {
			if err := m.PollStep(); err != nil {
				return err
			}
			charge += cost
		}
		m.Charge(charge)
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

// The common case borrows the producer's slot slices and NULL bits.
// A descending scan or a widened literal uses the consumer's existing
// scratch so that ordered sums and first-wins ties see SQL input order.
func (r *typedReader) borrowScan(s *typedScan, reverse bool) [4]uint64 {
	n := s.batch.rows
	r.batch.rows = n
	active := s.batch.selected
	if reverse {
		active = [4]uint64{}
		for i := range n {
			j := n - 1 - i
			if s.batch.selected[j/64]&(uint64(1)<<(63-j%64)) != 0 {
				active[i/64] |= uint64(1) << (63 - i%64)
			}
		}
	}
	for _, in := range r.inputs {
		dst := &r.batch.columns[in.expr.slot]
		src := &s.batch.columns[s.output[in.column].expr.slot]
		if !reverse && dst.class == src.class {
			*dst = *src
			continue
		}
		clear(dst.nulls[:])
		for i := range n {
			j := i
			if reverse {
				j = n - 1 - i
			}
			dst.copySlot(i, src, j)
		}
	}
	return active
}
