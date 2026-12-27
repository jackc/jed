package jed

// A mutationInput yields matching original rows for phase one. Access paths
// that gather candidates keep their existing eager batch. A simple sequential
// predicate can instead pull slots in key order (planner.md §5.5).
type mutationInput struct {
	store                *tableStore
	mask                 []bool
	filter               *rExpr
	entries              []entry
	selected             *mutationSelection
	read                 int
	scanCost, filterCost int64
}

// openMutationInput keeps the in-hand SET batch and keyed referential actions
// on their ordinary paths. MERGE has its own target-matching semantics.
func (db *engine) openMutationInput(scope *string, table *catTable, store *tableStore, filter *rExpr, contradiction bool, fk *fkKeyedTarget, prefetch bool, params []Value, env *evalEnv, meter *costMeter, mask []bool) (mutationInput, bool, error) {
	in := mutationInput{store: store, mask: mask, filter: filter}
	before := meter.Accrued
	var batch mutationScanBatch
	var err error
	if fk != nil {
		batch, err = db.fkKeyedScan(fk, table.Name, mask)
	} else {
		plan := db.planMutationScan(scope, table, filter, contradiction)
		if !prefetch && !plan.contradiction && plan.bound == nil {
			in.selected = selectMutationSlots(store, filter, env, mask)
		}
		if in.selected != nil {
			batch.pages = store.NodeCount()
		} else {
			batch, err = db.executeMutationScan(plan, table.Name, params, env, meter, mask)
		}
	}
	if err != nil {
		return mutationInput{}, false, err
	}
	in.entries = batch.entries
	block := costs.PageRead*int64(batch.pages) + costs.ValueDecompress*int64(batch.slabs) + costs.IndexFetch*int64(batch.fetches)
	in.scanCost = meter.Accrued - before + block
	in.filterCost = in.scanCost
	meter.Charge(block)
	return in, batch.empty, nil
}

// Return both the stored version (including deferred values for carried
// columns) and the resolved row used for evaluation.
func (in *mutationInput) next(env *evalEnv, m *costMeter) (entry, storedRow, bool, error) {
	if s := in.selected; s != nil {
		e, n, ok, err := s.next(m)
		in.read += n
		in.scanCost += int64(n) * costs.StorageRowRead
		in.filterCost += int64(n) * (costs.StorageRowRead + s.test.charge)
		if !ok || err != nil {
			return entry{}, nil, false, err
		}
		row, err := in.store.resolveColumns(e.Row, in.mask)
		return e, row, true, err
	}
	for in.read < len(in.entries) {
		if err := m.Step(); err != nil {
			return entry{}, nil, false, err
		}
		e := in.entries[in.read]
		in.read++
		m.Charge(costs.StorageRowRead)
		in.scanCost += costs.StorageRowRead
		in.filterCost += costs.StorageRowRead
		row, err := in.store.resolveColumns(e.Row, in.mask)
		if err != nil {
			return entry{}, nil, false, err
		}
		if in.filter != nil {
			before := m.Accrued
			keep, err := in.filter.evalFilter(row, env, m)
			if err != nil {
				return entry{}, nil, false, err
			}
			in.filterCost += m.Accrued - before
			if !keep {
				continue
			}
		}
		return e, row, true, nil
	}
	return entry{}, nil, false, nil
}

type mutationSelection struct {
	cursor  *rangeCursor
	column  int
	divisor int64 // zero for a direct comparison
	test    wordTest
}

// Bind only total, fixed-charge integer operations. A trapping constant
// must still be evaluated by the ordinary path only when a row reaches it.
func selectMutationSlots(store *tableStore, filter *rExpr, env *evalEnv, mask []bool) *mutationSelection {
	if filter == nil || filter.kind != reCompare || filter.kreg != nil || filter.collation != nil || store.anySpillableTouched(mask) {
		return nil
	}
	x, bound, op := filter.lhs, filter.rhs, filter.op
	if integerBound(x) {
		x, bound, op = bound, x, flipCompare(op)
	}
	if !integerBound(bound) {
		return nil
	}
	v, cost, ok := wordOperand(bound, env)
	if !ok || v.kind != ValInt {
		return nil
	}
	test, ok := integerPredicate(op, v.num, 8)
	if !ok {
		return nil
	}
	test.charge = cost + operatorCost(filter.op.catalogName())
	var divisor int64
	if x.kind == reArith && x.op == opMod && x.kreg == nil && x.result.IsInteger() && integerBound(x.rhs) {
		d, extra, ok := wordOperand(x.rhs, env)
		if !ok || d.kind != ValInt || d.num == 0 || d.num == -1 || !x.result.InRange(d.num) {
			return nil
		}
		divisor = d.num
		test.charge += extra + operatorCost(x.op.catalogName())
		x = x.lhs
	}
	if x.kind != reColumn || x.index < 0 || x.index >= len(store.colTypes) {
		return nil
	}
	t := &store.colTypes[x.index]
	if !leafIntegerLayout(t) || !t.Scalar.IsInteger() || t.Host != nil || !t.Scalar.usesClassEquality() {
		return nil
	}
	return &mutationSelection{
		cursor:  store.rows.rangeCursor(unboundedBound(), store.scanSrc(), false),
		column:  x.index,
		divisor: divisor,
		test:    test,
	}
}

// Stop at the first match so UPDATE assignments and their errors precede
// the next comparison. Debit rejected prefixes in bounded runs. On the
// step crossing a limit, the comparison's final guard precedes any write.
func (s *mutationSelection) next(m *costMeter) (entry, int, bool, error) {
	units := costs.StorageRowRead + s.test.charge
	read := 0
	for {
		fr, err := s.cursor.nextLeaf()
		if err != nil || fr == nil {
			return entry{}, read, false, err
		}
		start := fr.lo
		n := m.stepsBeforeCheckpoint(min(256, fr.hi-start), units)
		if n == 0 {
			if err := m.Step(); err != nil {
				return entry{}, read, false, err
			}
			m.Charge(units)
			if err := m.Guard(); err != nil {
				return entry{}, read, false, err
			}
		}
		end := start + max(n, 1)
		keep := false
		for fr.lo < end {
			x, valid := fr.node.indexInteger(fr.lo, s.column)
			fr.lo++
			if !valid {
				continue
			}
			if s.divisor != 0 {
				x %= s.divisor
			}
			if integerWord(x, 8)-s.test.start <= s.test.span {
				keep = true
				break
			}
		}
		taken := fr.lo - start
		if n > 0 {
			m.chargeStepsBeforeCheckpoint(taken, int64(taken)*units)
		}
		read += taken
		if keep {
			at := fr.lo - 1
			row, err := fr.node.rowAt(at)
			if err != nil {
				return entry{}, read, false, err
			}
			return entry{Key: fr.node.keyAt(at), Row: row}, read, true, nil
		}
	}
}
