package jed

// One-based sources, zero for an independent slot. Equal calls share a
// result. SUM and COUNT can read AVG's state and produce separate results.
type aggregateReuse []struct {
	result, fold uint8
	extra        uint8 // additional calls that owe the same prefix work
}

// Only called after the plain reduction and operand checks. Packed scans
// have already assigned a column index to each distinct bound expression.
// Pipeline inputs use the producing slot, not the position in the SELECT.
func sharedAggregates(specs []aggSpec, roots []*typedExpr, m *costMeter, grouped bool) aggregateReuse {
	if len(specs) < 2 || len(specs) > maxTypedSlots || m.cancel != nil || m.queryMemoryActive() {
		return nil
	}
	// Only packed scans can discard a reordered fold and replay from
	// the meter checkpoint when a statement or lifetime ceiling trips.
	if roots != nil && !m.canBatchCosts() {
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
	}
	for i := range specs {
		s := &specs[i]
		// Whole-table batches share exact additions and the AVG count.
		if !grouped && s.plan != planSumDecimal && s.plan != planAvg && s.plan != planCount {
			continue
		}
		var result, fold uint8
		if grouped || s.plan != planCount {
			for j := 0; j < i; j++ {
				if s.plan == specs[j].plan && inputs[i] == inputs[j] && s.collation == specs[j].collation {
					result = uint8(j + 1)
					fold = result
					if reuse.skipFold(j) {
						fold = reuse[j].fold
					}
					break
				}
			}
		}
		// Prefer AVG even when it comes later. Only AVG holds both
		// the total and its non-NULL count across row/batch boundaries.
		if result == 0 && (s.plan == planSumDecimal || s.plan == planCount) {
			for j := range specs {
				if inputs[i] != inputs[j] || s.collation != specs[j].collation {
					continue
				}
				plan := specs[j].plan
				if plan == planAvg || s.plan == planCount && (plan == planAvgFloat32 || plan == planAvgFloat64) {
					fold = uint8(j + 1)
					break
				}
			}
		}
		if fold != 0 {
			if reuse == nil {
				reuse = make(aggregateReuse, len(specs))
			}
			reuse[i].result, reuse[i].fold = result, fold
			// COUNT owes no work on the decimal coefficient.
			if s.plan != planCount {
				reuse[fold-1].extra++
			}
		}
	}
	return reuse
}

func (r aggregateReuse) duplicate(i int) bool { return r != nil && r[i].result != 0 }

func (r aggregateReuse) skipFold(i int) bool { return r != nil && r[i].fold != 0 }

func (r aggregateReuse) extra(i int) int64 {
	if r == nil {
		return 0
	}
	return int64(r[i].extra)
}

// Each extra SUM or AVG would see the same prefix. Compute the price
// once per batch, then check every addition before expanding the total.
// Counts borrowed from AVG owe no prefix work.
func decimalWorkCost(extra int64) int64 {
	return costs.DecimalWork * (1 + extra)
}

// Once row execution resumes, every logical slot folds independently.
// In particular the mutable floating total cannot be aliased.
func (r aggregateReuse) restore(accs []*acc) {
	for j, slot := range r {
		if slot.fold == 0 {
			continue
		}
		a, b := accs[j], accs[slot.fold-1]
		if a.plan == planCount {
			a.count = b.count
			if b.floatSum != nil {
				a.count = b.floatSum.count
			}
			continue
		}
		if a.plan == planSumDecimal && b.plan == planAvg {
			a.sumDec, a.seen = b.sumDec, b.count != 0
			continue
		}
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
	for j, slot := range r {
		if slot.result == 0 {
			continue
		}
		for _, b := range dst.blocks {
			cols := b.columns[keys:]
			cols[j] = cols[slot.result-1]
		}
	}
}
