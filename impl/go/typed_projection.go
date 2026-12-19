package jed

// A nil projection root uses the ordinary evaluator on the current row.
// Only its input columns need Values. The output can outlive this scratch.
type mixedProjection struct {
	row     storedRow
	inputs  []int
	charges []*[typedBatchRows]int64
}

func (r *typedReader) bindOutputs(types []colType) bool {
	outputs := r.plan.projections
	if len(outputs) > maxTypedSlots {
		return false
	}
	var touched []bool
	var conditional uint64
	for j, e := range outputs {
		// A failed bind may have allocated child slots or added branch costs.
		// Restore the shared inputs and slot budget for subsequent siblings.
		saved := r.typedExpressions
		x := r.bindProjection(e, types, r.env)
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
	mixed := &mixedProjection{row: make(storedRow, len(types))}
	for i, used := range touched {
		if used {
			mixed.inputs = append(mixed.inputs, i)
		}
	}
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
	for _, c := range mix.inputs {
		mix.row[c] = b.columns[c].value(i)
	}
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
				cols[j].put(at, v)
			} else {
				out[j] = v
			}
			continue
		}
		cost := x.cost
		if mix.charges != nil && mix.charges[j] != nil {
			cost += mix.charges[j][i]
		}
		m.Charge(cost)
		c := &p.batch.columns[x.slot]
		if dest != nil {
			cols[j].retain(at, c, i)
		} else {
			out[j] = c.value(i)
		}
	}
	if dest != nil {
		return nil, dest.admitLast(m)
	}
	return out, nil
}
