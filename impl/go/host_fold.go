package jed

import "math"

// Fixed-cost folds can share a single meter update across the common
// prefetched prefix. The scan still owns its row and page charges.
type hostFoldRun struct {
	bound   int64 // maximum units per input row, zero disables this run
	end     int   // exclusive, zero while inactive
	filter  int64
	fold    int64
	skipped int64 // cumulative FILTER rejections across all windows
}

// Every key must be a stored word with no payload charge. Every
// transition must consume an already prepared result, with no dynamic
// work except a bounded exact addition (cost.md §6.1).
func (b *hostBatch) foldBound(specs []aggSpec, types []colType, keys []int, filtered bool) int64 {
	if len(b.outputs) == 0 || filtered && b.filter == nil {
		return 0
	}
	for _, c := range keys {
		if c >= len(types) || !(leafIntegerLayout(&types[c]) || leafBool(&types[c]) || leafFloatType(&types[c])) {
			return 0
		}
	}
	bound := b.branchBound
	if b.filter != nil {
		bound = satAddInt64(bound, satAddInt64(b.filter.maxCost, b.filter.branchBound))
	}
	for i := range b.outputs {
		out := &b.outputs[i]
		if !out.fixed {
			return 0
		}
		bound = satAddInt64(bound, out.units)
		if specs[i].plan == planSumDecimal || specs[i].plan == planAvg {
			// Integer inputs need at most ten coefficient groups. A
			// fixed decimal can also align the initial zero up to its
			// display scale. The transition already includes one group.
			groups := int64(10)
			if op := specs[i].operand; op != nil && op.kind == reColumn {
				t := &types[op.index]
				groups = max(decimalPrefixGroups(t), decGroups(uint32(max(t.DecScale, 0))))
			}
			bound = satAddInt64(bound, (groups-1)*costs.DecimalWork)
		}
	}
	if bound > math.MaxInt64/typedBatchRows {
		return 0
	}
	return bound
}

// Start after the prefetch, never across a refill or scan checkpoint.
// A disabled slot can invoke host code, so it cannot be in this run.
func (r *hostFoldRun) start(b *hostBatch, row, visited int, m *costMeter) {
	if r.bound == 0 || b.windowOnly || b.filter != nil && !b.filter.bound {
		return
	}
	end := row + typedBatchRows - (visited-1)%typedBatchRows
	for i := range b.slots {
		s := &b.slots[i]
		if s.disabled {
			r.bound = 0
			return
		}
		end = min(end, s.base+s.valid)
	}
	if !m.pendingTrips(int64(end-row) * r.bound) {
		r.end = end
	}
}

// Strict NULLs and deferred arguments must enter ordinary evaluation
// before any of the sibling results are consumed.
func (b *hostBatch) foldReady(row int) bool {
	for j := range b.slots {
		s := &b.slots[j]
		if s.member[row-s.base] < 0 {
			return false
		}
	}
	return true
}

func (r *hostFoldRun) settle(m *costMeter, foldLive *int64) {
	m.Charge(r.fold + r.filter)
	*foldLive += r.fold
	r.end, r.fold, r.filter = 0, 0, 0
}

// Admit every operand before changing any accumulator. A miss leaves
// the selection and all prefetched prefixes for the record visitor,
// which resolves errors in row and expression order.
func (b *hostBatch) prepareWindow(n *pnode, first, end int, env *evalEnv, m *costMeter, bound int64, w *hostFoldWindow) (kept int, filterCost int64, ok bool) {
	rows := end - first
	if m.pendingTrips(int64(rows) * bound) {
		return 0, 0, false
	}
	kept = rows
	if s := b.filter; s != nil {
		if !s.prepare(first, rows, false, 0) {
			s.bound = false
			return 0, 0, false
		}
		kept = selectedCount(&s.batch.selected)
		for _, units := range s.charges[:rows] {
			filterCost += units
		}
		if kept == 0 {
			return 0, filterCost, true
		}
	}
	if w != nil && !w.prepareInputs(b, n.packed.dirs, first, rows, kept) {
		return 0, 0, false
	}
	b.prefetchInput(first, nil, n, end, env, m, true)
	for i := range b.slots {
		s := &b.slots[i]
		count := kept
		if s.filtered {
			count = selectedCount(&b.selections[s.operand].selected)
		}
		if s.disabled || s.err != nil || s.valid != rows || s.answered != count && !s.strictNulls(n.packed) {
			b.detachResults()
			return 0, 0, false
		}
	}
	return kept, filterCost, true
}

// A whole-table fold can pass each compact result to its reduction directly.
func (b *hostBatch) reduceWindow(n *pnode, first, end int, accs []*acc, env *evalEnv, m *costMeter, bound int64, foldLive *int64) (kept int, ok bool, err error) {
	if !narrowSumsFit(int64(end-first), accs) {
		return 0, false, nil
	}
	kept, filterCost, ok := b.prepareWindow(n, first, end, env, m, bound, nil)
	if !ok || kept == 0 {
		m.Charge(filterCost)
		return 0, ok, nil
	}
	var fold int64
	from := 0
	for i := range b.outputs {
		s := b.outputs[i].direct
		// The declared charge applies to every selected row, including
		// strict NULLs omitted from the result lane.
		fold += int64(kept) * s.typed.cost
		if err = m.Poll(); err != nil {
			break
		}
		if s.answered != 0 {
			// One comparison pass produces both extrema. Apply each
			// winner to its own state, preserving ties and prior windows.
			if i+1 < len(accs) && s.origin != nil && b.outputs[i+1].direct.origin == s.origin &&
				(accs[i].plan == planMin || accs[i].plan == planMax) &&
				(accs[i+1].plan == planMin || accs[i+1].plan == planMax) {
				continue
			}
			if err = s.windowResult().reduceLane(accs[from:i+1], m, &fold); err != nil {
				break
			}
		}
		from = i + 1
	}
	m.Charge(filterCost + fold)
	*foldLive += fold
	b.reset()
	return kept, true, err
}

// A missing position can also mean a deferred argument. Only skip it
// when every argument is available without I/O or validation, including
// any later argument a strict gather stopped before reading.
func (s *hostBatchSlot) strictNulls(p *packedLeaf) bool {
	if !s.strictPacked {
		return false
	}
	for _, a := range s.node.sargs {
		if a.kind == reOuterColumn {
			return false
		}
		if a.kind == reColumn {
			t := &p.colTypes[a.index]
			if !(foldIntegerType(t) || leafFloatType(t)) || p.dirs.regions[a.index].lazy != nil {
				return false
			}
		}
	}
	return true
}

// Lane outputs are dense, typed slices. Borrow them as the same batch
// columns as SQL expressions. Exact sums keep the ordered prefix and
// contribute the actual decimal work to the window's single debit.
func (s *hostBatchSlot) reduceLane(accs []*acc, m *costMeter, fold *int64) error {
	a, count := accs[0], s.answered
	switch a.plan {
	case planCount:
		a.count += int64(count)
		return nil
	case planSumFloat64, planAvgFloat64:
		// Present results are already compact and in scan order.
		if s.typed.laneResult.class == layoutFloat64 {
			addFloatRun[float64](a.floatSum, s.lanes.out.Float64[:count])
			return nil
		}
	case planSumDecimal, planAvg:
		var units int64
		for i := range count {
			work, _ := a.sumDec.addInteger(s.integer(i))
			units += work
		}
		if a.plan == planAvg {
			a.count += int64(count)
		} else {
			a.seen = true
		}
		*fold += costs.DecimalWork * units
		return m.pollBatch(count)
	}
	out := &s.lanes.out
	col := batchColumn{class: s.typed.laneResult.class, i16: out.Int16, i32: out.Int32, i64: out.Int64, f32: out.Float32, f64: out.Float64}
	t := s.typed.result.colType()
	extrema := a.plan == planMin || a.plan == planMax
	c := multiColumn{ty: &t, accs: accs, sum: !extrema, extrema: extrema}
	return c.foldBatch(&col, count, nil, m)
}

// A direct fold prepares WHERE once per packed window. The scan consumes
// the predicate costs in order, and every callback sees the same true bits.
// On a failed probe the row evaluator retains responsibility for errors.
func (s *typedScan) keepForFold(i, end int, m *costMeter) (keep, handled bool) {
	if i >= s.first+s.left {
		if !s.prepare(i, min(end-i, typedBatchRows), false, 0) {
			s.bound = false
			return false, false
		}
	}
	if !m.tryCharge(s.charges[i-s.first]) {
		// Let WHERE observe its own guards on a boundary row.
		return false, false
	}
	return s.selectedAt(i), true
}

// Generic results and type-specific validation keep the ordinary
// evaluator. Lane elements have their exact declared width.
func (f *hostFuncEntry) typedResult(op *rExpr) bool {
	if f.laneKernel == nil || op.hostRes != nil {
		return false
	}
	if h := f.result.host; h != nil {
		if h.storedValid != nil || h.stringInput != nil || h.class() != f.laneResult.class {
			return false
		}
	} else if op.result != f.result.scalar {
		return false
	}
	c := f.laneResult.class
	return layoutClasses[c].integer || c == layoutFloat32 || c == layoutFloat64 || c == layoutBool
}

func (f *hostFuncEntry) canFoldLane(op *rExpr, plan aggPlan) bool {
	if !f.typedResult(op) {
		return false
	}
	class := f.laneResult.class
	integer := layoutClasses[class].integer
	floating := class == layoutFloat32 || class == layoutFloat64
	switch plan {
	case planCount:
		return true
	case planSumInt, planSumDecimal, planAvg:
		return integer
	case planSumFloat32, planSumFloat64, planAvgFloat32, planAvgFloat64:
		return floating
	case planMin, planMax:
		t := f.result.colType()
		return integer && leafIntegerLayout(&t) || floating && leafFloatType(&t)
	}
	return false
}

// The result is normally already in our buffer. A host may replace an
// output slice, in which case copy the checked prefix before another host
// call can reuse it. copy on identical slices leaves them in place.
func (f *hostFuncEntry) runTypedLanes(ctx *HostContext, n int, ls *hostLaneScratch) (int, error) {
	out, answered, err := f.invokeLanes(ctx, n, ls)
	switch f.laneResult.class {
	case layoutBool:
		copy(ls.out.Bool[:answered], out.Bool)
	case layoutInt16:
		copy(ls.out.Int16[:answered], out.Int16)
	case layoutInt32:
		copy(ls.out.Int32[:answered], out.Int32)
	case layoutInt64:
		copy(ls.out.Int64[:answered], out.Int64)
	case layoutFloat32:
		copy(ls.out.Float32[:answered], out.Float32)
	case layoutFloat64:
		copy(ls.out.Float64[:answered], out.Float64)
	}
	return answered, err
}

// Consume a prefetched result at its ordinary evaluation point. A missing
// argument (including strict NULL) still goes through eval.
func (slot *hostBatchSlot) takeForFold(f *hostFuncEntry, row int, m *costMeter) (int, error) {
	if slot.disabled {
		return -1, nil
	}
	i := row - slot.base
	k := int(slot.member[i])
	if k < 0 {
		return -1, nil
	}
	slot.member[i] = -1
	if err := m.chargeCheckpoint(f.cost); err != nil {
		return -1, err
	}
	var size int64
	if f.perByte > 0 {
		size = slot.sizes[k]
	}
	if err := slot.node.settleHostCall(f, size, m); err != nil {
		return -1, err
	}
	if k == slot.answered {
		return -1, slot.err
	}
	return k, m.Poll()
}

// The group index needs a tagged value. Typed output lanes enforce the
// declared width. Boxed results still need their ordinary result checks.
func (slot *hostBatchSlot) groupKey(f *hostFuncEntry, row int, m *costMeter) (Value, bool, error) {
	k, err := slot.takeForFold(f, row, m)
	if err != nil || k < 0 {
		return Value{}, false, err
	}
	if slot.typed != nil {
		return f.laneResultValue(&slot.lanes.out, k), true, nil
	}
	v, err := slot.node.checkHostOut(f, slot.results[k])
	return v, true, err
}

func (slot *hostBatchSlot) integer(k int) int64 {
	o := &slot.lanes.out
	switch slot.typed.laneResult.class {
	case layoutInt16:
		return int64(o.Int16[k])
	case layoutInt32:
		return int64(o.Int32[k])
	default:
		return o.Int64[k]
	}
}

// Keep direct and composed results on the same accumulator update.
// A direct call needs only its slot lookup and the update per row.
func (out *hostFoldOutput) fold(a *acc, n *pnode, row int, m *costMeter, run *int64) (bool, error) {
	var x int64
	var host *hostTypeEntry
	if slot := out.direct; slot != nil {
		var k int
		if run != nil {
			i := row - slot.base
			k, slot.member[i] = int(slot.member[i]), -1
			*run += slot.typed.cost
			if m.cancel != nil {
				if err := m.Poll(); err != nil {
					return true, err
				}
			}
			if k == slot.answered {
				return true, slot.err
			}
		} else {
			var err error
			k, err = slot.takeForFold(slot.typed, row, m)
			if err != nil || k < 0 {
				return err != nil, err
			}
		}
		if a.plan == planCount {
			a.count++
			return true, nil
		}
		o := &slot.lanes.out
		f := slot.typed
		class := f.laneResult.class
		if class == layoutFloat32 || class == layoutFloat64 {
			var x float64
			if class == layoutFloat32 {
				x = float64(o.Float32[k])
			} else {
				x = o.Float64[k]
			}
			if a.plan == planMin || a.plan == planMax {
				a.mergeFloatExtremum(layoutClasses[class].bodyWidth, x)
			} else {
				a.floatSum.addNumber(x)
			}
			return true, nil
		}
		x, host = slot.integer(k), f.result.host
	} else {
		if out.root == nil || out.root.node.result.IsFloat() {
			// A floating expression that declined a whole window needs
			// ordered SQL evaluation over its still-live call slots.
			return false, nil
		}
		// A strict NULL, deferred argument or abandoned prefetch requires
		// ordinary evaluation. Decline before consuming any sibling or cost.
		if run == nil {
			for i := range out.calls {
				s := &out.calls[i]
				if s.disabled || s.member[row-s.base] < 0 {
					return false, nil
				}
			}
		}
		// A fixed operand can settle all reached work together. Dynamic
		// charges and boundary rows keep their regular checks. Never
		// restart after consuming even one callback result.
		var pending int64
		debit := run
		if debit == nil && out.fixed && !m.pendingTrips(out.units) {
			debit = &pending
		}
		v, present, err := out.root.read(n, row, m, debit)
		if debit != nil {
			if run == nil {
				m.Charge(pending)
			}
			if err == nil && m.cancel != nil {
				err = m.Poll()
			}
		}
		if err != nil || !present {
			return true, err
		}
		x, host = v, out.root.host
	}
	switch a.plan {
	case planCount:
		a.count++
	case planSumInt:
		return true, a.addInt(x)
	case planSumDecimal, planAvg:
		work, _ := a.sumDec.addInteger(x)
		a.markDecimal()
		if run != nil {
			*run += costs.DecimalWork * work
			return true, m.PollStep()
		}
		return true, m.chargeStep(costs.DecimalWork * work)
	case planMin, planMax:
		if !a.hasCur || a.plan == planMin && x < a.cur.num || a.plan == planMax && x > a.cur.num {
			a.cur, a.hasCur = IntValue(x), true
			if host != nil {
				a.cur = hostIntValueOf(host, x)
			}
		}
	}
	return true, nil
}
