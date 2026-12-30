package jed

// A row expression indexes the original schema, but only its referenced
// cells need Values. One scratch row lasts for the reader's lifetime.
type typedRowScratch struct {
	row    storedRow
	inputs []int
}

func newTypedRowScratch(touched []bool) typedRowScratch {
	s := typedRowScratch{row: make(storedRow, len(touched))}
	for j, used := range touched {
		if used {
			s.inputs = append(s.inputs, j)
		}
	}
	return s
}

func (s *typedRowScratch) load(b *typedBlock, i int) storedRow {
	for _, j := range s.inputs {
		s.row[j] = b.columns[j].value(i)
	}
	return s.row
}

// A nil projection root uses the ordinary evaluator on the current row.
// Only its input columns need Values. The output can outlive this scratch.
type mixedProjection struct {
	typedRowScratch
	charges []*[typedBatchRows]int64
}

func (r *typedReader) bindOutputs(types []colType, demand projectionDemand) bool {
	outputs := r.plan.projections
	if len(outputs) > maxTypedSlots {
		return false
	}
	var touched []bool
	var conditional uint64
	for j, e := range outputs {
		if demand.unused(j, e) {
			r.roots = append(r.roots, nil)
			continue
		}
		// A failed bind may have allocated child slots or added branch costs.
		// Restore the shared inputs and slot budget for subsequent siblings.
		saved := r.typedExpressions
		x := r.bindProjection(e, types, r.env)
		// A bare result can pass through unchanged. Its per-group scale
		// cannot be used as a fixed-scale arithmetic input.
		if x == nil && r.plan.isAgg && e.kind == reColumn && e.kreg == nil && variableDecimal(&types[e.index]) {
			x = r.input(e.index, layoutDecimal)
		}
		if x == nil {
			if len(r.plan.order) == 0 {
				return false
			}
			r.typedExpressions = saved
			if touched == nil {
				touched = make([]bool, len(types))
			}
			collectTouched(e, 0, touched)
		} else {
			r.cost += x.cost
			if r.branchBound != saved.branchBound {
				conditional |= 1 << j
			}
		}
		r.roots = append(r.roots, x)
	}
	if touched == nil {
		return true
	}
	// Preserve the host kernel prefetch contract of the buffered row drive.
	if newHostBatch(outputs, r.env.exec.session.env.hosts) != nil {
		return false
	}
	mixed := &mixedProjection{typedRowScratch: newTypedRowScratch(touched)}
	// A residual expression may fail between native outputs. Charge only
	// branches reached by each preceding output, never the whole row at once.
	if conditional != 0 {
		mixed.charges = make([]*[typedBatchRows]int64, len(outputs))
		for j := range outputs {
			if conditional&(1<<j) != 0 {
				mixed.charges[j] = new([typedBatchRows]int64)
			}
		}
	}
	r.mixed = mixed
	return true
}

// The caller has already charged row production. Consume prepared slots
// and evaluate remaining expressions left to right on this pull alone.
func (p *typedProjection) emitMixed(b *typedBlock, i int, m *costMeter, dest *typedRelation) ([]Value, error) {
	mix := p.mixed
	p.env.exec.laneTools().typed.mixedProjectionRows++
	mix.load(b, i)
	var out []Value
	var cols []batchColumn
	var at int
	if dest != nil {
		cols, at = dest.appendSlot()
	} else {
		out = make([]Value, len(p.roots))
	}
	for j, x := range p.roots {
		if x == nil {
			v, err := p.plan.projections[j].eval(mix.row, p.env, m)
			if err != nil {
				return nil, err
			}
			if dest != nil {
				dest.put(&cols[j], at, v)
			} else {
				out[j] = v
			}
			continue
		}
		cost := x.cost
		if mix.charges != nil && mix.charges[j] != nil {
			cost += mix.charges[j][i]
		}
		// Earlier residuals may already have run. Recover evaluator
		// checkpoints only for the native expression at the boundary.
		if !m.canBatchCosts() && m.pendingTrips(cost) {
			if _, err := p.plan.projections[j].eval(b.row(i), p.env, m); err != nil {
				return nil, err
			}
		} else {
			m.Charge(cost)
		}
		c := &p.batch.columns[x.slot]
		if dest != nil {
			cols[j].transfer(at, c, i, &dest.text)
		} else {
			out[j] = c.value(i)
		}
	}
	if dest != nil {
		return nil, dest.admitLast(m)
	}
	return out, nil
}
