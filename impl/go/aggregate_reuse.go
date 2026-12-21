package jed

// Each nonzero entry names an earlier aggregate slot (one based).
// The planner and the logical row schema still contain every occurrence.
type aggregateReuse []uint8

// Only called after the plain reduction and operand checks. Packed scans
// have already assigned a column index to each distinct bound expression.
// Pipeline inputs use the producing slot, not the position in the SELECT.
func sharedAggregates(specs []aggSpec, roots []*typedExpr, m *costMeter) aggregateReuse {
	if len(specs) < 2 || len(specs) > maxTypedSlots || !m.canBatchCosts() || m.cancel != nil || m.queryMemoryActive() {
		return nil
	}
	var reuse aggregateReuse
	var inputs [maxTypedSlots]int
	for i := range specs {
		s := &specs[i]
		if s.plan != planCountStar {
			if roots != nil {
				inputs[i] = roots[i].slot
			} else {
				inputs[i] = s.operand.index
			}
		}
		for j := 0; j < i; j++ {
			if s.plan == specs[j].plan && inputs[i] == inputs[j] && s.collation == specs[j].collation {
				if reuse == nil {
					reuse = make(aggregateReuse, len(specs))
				}
				reuse[i] = uint8(j + 1)
				break
			}
		}
	}
	return reuse
}

func (r aggregateReuse) duplicate(i int) bool {
	return r != nil && r[i] != 0
}

func (r aggregateReuse) extra(i int) int64 {
	var n int64
	for _, source := range r {
		if int(source) == i+1 {
			n++
		}
	}
	return n
}

// Once row execution resumes, every logical slot folds independently.
// In particular the mutable floating total cannot be aliased.
func (r aggregateReuse) restore(accs []*acc) {
	for j, source := range r {
		if source == 0 {
			continue
		}
		a, b := accs[j], accs[source-1]
		a.count, a.seen, a.sumInt, a.sumDec = b.count, b.seen, b.sumInt, b.sumDec
		a.cur, a.hasCur = b.cur, b.hasCur
		if b.floatSum != nil {
			*a.floatSum = *b.floatSum
		}
	}
}

// Copy the completed headers only after the inline NULL bits are final.
// Each logical reference still participates in size and key accounting.
func (r aggregateReuse) publish(dst *typedRelation, keys int) {
	for j, source := range r {
		if source == 0 {
			continue
		}
		for _, b := range dst.blocks {
			cols := b.columns[keys:]
			cols[j] = cols[source-1]
		}
	}
}
