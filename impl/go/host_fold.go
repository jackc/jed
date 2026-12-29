package jed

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
func (out *hostFoldOutput) fold(a *acc, n *pnode, row int, m *costMeter) (bool, error) {
	var x int64
	var host *hostTypeEntry
	if slot := out.direct; slot != nil {
		k, err := slot.takeForFold(slot.typed, row, m)
		if err != nil || k < 0 {
			return err != nil, err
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
		if out.root == nil {
			return false, nil
		}
		// A strict NULL, deferred argument or abandoned prefetch requires
		// ordinary evaluation. Decline before consuming any sibling or cost.
		for i := range out.calls {
			s := &out.calls[i]
			if s.disabled || s.member[row-s.base] < 0 {
				return false, nil
			}
		}
		// A fixed operand can settle all reached work together. Dynamic
		// charges and boundary rows keep their regular checks. Never
		// restart after consuming even one callback result.
		var pending int64
		var debit *int64
		if out.fixed && !m.pendingTrips(out.units) {
			debit = &pending
		}
		v, present, err := out.root.read(n, row, m, debit)
		if debit != nil {
			m.Charge(pending)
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
