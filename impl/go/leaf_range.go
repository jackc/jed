package jed

import (
	"encoding/binary"
	"math"
	"slices"
)

// One mode field keeps the slice and rangeFold32 arguments to leafRange32
// within the Go amd64 register budget.
type leafAgg32 uint8

const (
	leafCountSum leafAgg32 = iota
	leafExtrema
	leafMixed
	leafMulti
)

// rangeFold32 selects a single interval of sign-flipped int32 words. The
// unsigned subtraction x-start wraps, so even <> fits one comparison.
type rangeFold32 struct {
	start, span uint32
	charge      int64
	sum         bool
	mode        leafAgg32
	filtered    bool // even a full-width comparison rejects NULLs
}

type leafPlan struct {
	specs         []aggSpec
	types         []colType
	operands      *operandBatch
	extrema       *pendingReductions
	decimalGrowth int64
	column        int // -1 for folds that consume the selection independently
	leafFilter
}

func narrowAverage(plan aggPlan, t *colType) bool {
	return plan == planAvg && !fixedDecimalColumn(t) && !t.Scalar.isClass(layoutInt64)
}

// compileRangeFold runs after vectorizedAggEligible and operand bounds checks.
// Bind WHERE once. Only a single numeric comparison can fuse directly
// into a value run. Every other test produces a shared selection.
func compileRangeFold(plan *selectPlan, types []colType, unitCols []int, env *evalEnv) (leafPlan, bool) {
	return compileGroupRangeFold(plan, types, unitCols, env, nil, false)
}

func compileGroupRangeFold(plan *selectPlan, types []colType, unitCols []int, env *evalEnv, keyCols []int, stageTotals bool) (leafPlan, bool) {
	filter, ok := compileLeafFilter(plan, types, env)
	if !ok {
		return leafPlan{}, false
	}
	specs := plan.aggSpecs
	var operands *operandBatch
	if hasExpressionOperand(plan) {
		operands, specs, types = bindLeafOperands(specs, types, env)
		if operands == nil {
			return leafPlan{}, false
		}
		filter.selection.mode = leafMulti
	}
	var pending *pendingReductions
	c := -1
	f := &filter.selection
	if filter.logic != nil {
		f.mode = leafMulti
	}
	var count, extrema bool
	var decimalGrowth int64
	for i := range specs {
		s := &specs[i]
		switch s.plan {
		case planCountStar:
			count = true
			continue
		case planCount, planSumInt, planSumDecimal, planAvg, planMin, planMax,
			planSumFloat32, planSumFloat64, planAvgFloat32, planAvgFloat64:
			if s.operand == nil || s.operand.kind != reColumn {
				return leafPlan{}, false
			}
			t := &types[s.operand.index]
			// A nullable byte key's group ordinal supplies COUNT(key)
			// even though the arithmetic lanes don't bind this carrier.
			if s.plan == planCount && leafBinaryKey(t) && operands.column(s.operand.index) == nil && slices.Contains(plan.groupKeys, s.operand.index) {
				continue
			}
			if !batchReduction(s, t) {
				return leafPlan{}, false
			}
			total := s.plan == planSumDecimal || s.plan == planAvg
			if total && !stageTotals {
				decimalGrowth += decimalPrefixBytes(t)
				f.mode = leafMulti
				if fixedDecimalColumn(t) {
					continue
				}
			}
			if total && stageTotals || leafTextKey(t) || typedHostSpan(t) || fixedDecimalColumn(t) {
				// Only stored keys can supply COUNT here. Computed operands
				// and computed keys have separate sets of synthetic ordinals.
				col := operands.column(s.operand.index)
				if col == nil && s.plan == planCount && slices.Contains(plan.groupKeys, s.operand.index) {
					continue
				}
				if pending == nil {
					pending = &pendingReductions{source: &typedExpressions{}}
				}
				if len(pending.ops) >= maxTypedSlots {
					return leafPlan{}, false
				}
				if col != nil {
					pending.add(i, 0, s.plan).computed = col
				} else {
					x := pending.source.bindProjection(s.operand, types, env)
					if x == nil {
						return leafPlan{}, false
					}
					pending.add(i, x.slot, s.plan)
				}
				f.mode = leafMulti
				continue
			}
			if leafFloatType(t) || leafBool(t) {
				f.mode = leafMulti
				continue
			}
			if c != s.operand.index {
				if t.keyAt != 0 {
					// A key member may have no value region. Read it through
					// the operand loader, leaving the original ordinal intact.
					if operands == nil {
						operands = &operandBatch{types: types, leafExpressions: &leafExpressions{}}
					}
					if !operands.bindKey(s.operand.index) {
						return leafPlan{}, false
					}
					f.mode = leafMulti
				}
				if c >= 0 || t.Scalar.isClass(layoutInt64) {
					f.mode = leafMulti
				}
			}
			c = s.operand.index
			count = count || s.plan == planCount
			f.sum = f.sum || s.plan == planSumInt
			extrema = extrema || s.plan == planMin || s.plan == planMax
		default:
			return leafPlan{}, false
		}
	}
	// Group keys and expression inputs validate their own spans before the first batch.
	isSpanKey := func(c int) bool { return slices.Contains(plan.groupKeys, c) && leafSpanKey(&types[c]) }
	for _, c := range unitCols {
		if !filter.coversBytes(c) && !isSpanKey(c) && (pending == nil || pending.source.boundInput(c) == nil) &&
			!slices.Contains(keyCols, c) &&
			(operands == nil || !slices.Contains(operands.cols, c) && operands.formulas.boundInput(c) == nil) {
			return leafPlan{}, false
		}
	}
	// A grouped scan needs the WHERE selection before it can fold any
	// operand, even when the comparison and aggregate use the same column.
	if f.mode == leafMulti || len(plan.groupKeys) != 0 {
		f.mode = leafMulti
		return leafPlan{specs: specs, types: types, operands: operands, extrema: pending, decimalGrowth: decimalGrowth, column: -1, leafFilter: filter}, true
	}
	if extrema {
		f.mode = leafExtrema
		if count || f.sum {
			f.mode = leafMixed
		}
	}
	// Only standalone extrema use a separate selection on a shared column.
	if c < 0 || c == filter.predicate && f.mode != leafExtrema {
		c, filter.predicate = filter.predicate, -1
	}
	return leafPlan{column: c, leafFilter: filter}, true
}

// A parameter-only arithmetic bound, such as $1 + 15, is constant for
// this execution. Probe only engine integer arithmetic. A trap declines
// the binding so a short circuit or an empty scan can still hide it.
func integerBound(e *rExpr) bool {
	switch e.kind {
	case reConstInt, reConstHost, reParam:
		return true
	case reNeg:
		return e.result.IsInteger() && integerBound(e.operand)
	case reArith:
		return e.result.IsInteger() && integerBound(e.lhs) && integerBound(e.rhs)
	}
	return false
}

func wordOperand(e *rExpr, env *evalEnv) (Value, int64, bool) {
	switch e.kind {
	case reConstInt, reConstHost, reConstFloat32, reConstFloat64, reParam:
		return constantOperand(e, env)
	case reNeg, reArith:
		if integerBound(e) {
			m := newMeterWithLimit(foldCostLimit)
			v, err := e.eval(nil, env, m)
			return v, m.Accrued, err == nil
		}
	}
	return Value{}, 0, false
}

// Bind the comparison once per execution, since the same plan can run with
// different parameters.
func compileWordComparison(e *rExpr, types []colType, env *evalEnv) (int, wordTest, bool) {
	if e.kind != reCompare || e.collation != nil {
		return 0, wordTest{}, false
	}
	col, other, op := e.lhs, e.rhs, e.op
	if col.kind != reColumn {
		col, other, op = other, col, flipCompare(op)
	}
	c := col.index
	if col.kind != reColumn || c < 0 || c >= len(types) {
		return 0, wordTest{}, false
	}
	v, charge, ok := wordOperand(other, env)
	if !ok {
		return 0, wordTest{}, false
	}
	charge += operatorCost(e.op.catalogName())
	if v.isFloat() && leafFloatType(&types[c]) {
		f, ok := floatPredicate(op, v.asF64())
		f.charge = charge
		return c, f, ok
	}
	// keyAt is one-based. Only the first key member is sorted on its own.
	if types[c].keyAt > 1 || !leafIntegerLayout(&types[c]) || !types[c].Scalar.usesClassEquality() {
		return 0, wordTest{}, false
	}
	width := types[c].Scalar.classBodyWidth()
	if width < 8 && (v.num < math.MinInt32 || v.num > math.MaxInt32) {
		return 0, wordTest{}, false
	}
	// Only compare values that the evaluator orders by their signed integer.
	h := types[c].Host
	switch {
	case h == nil && v.kind == ValInt:
	case h != nil && h.valueKind != 0 && v.kind == h.valueKind:
	case h != nil && v.kind == ValHost && v.hostIsInt() && v.hostType() == h:
	default:
		return 0, wordTest{}, false
	}
	f, ok := integerPredicate(op, v.num, width)
	f.charge = charge
	return c, f, ok
}

// Work in the comparison's unsigned ring. Narrow only at the int32 kernel boundary.
type wordTest struct {
	start, span uint64
	charge      int64
}

func (t wordTest) narrow() rangeFold32 {
	return rangeFold32{start: uint32(t.start), span: uint32(t.span), charge: t.charge, filtered: true}
}

func integerWord(value int64, width int) uint64 {
	sign := uint64(1) << (8*width - 1)
	return (uint64(value) ^ sign) & (2*sign - 1)
}

func integerPredicate(op binaryOp, value int64, width int) (wordTest, bool) {
	// int16 comparisons use the same domain as the offset reductions.
	width = max(width, 4)
	k := integerWord(value, width)
	top := uint64(1)<<(8*width) - 1
	return wordPredicate(op, k, top)
}

func wordPredicate(op binaryOp, k, top uint64) (wordTest, bool) {
	switch op {
	case opEq:
		return wordTest{start: k}, true
	case opNe:
		return wordTest{start: (k + 1) & top, span: top - 1}, true
	case opLt:
		return wordTest{span: k - 1}, k != 0
	case opLe:
		return wordTest{span: k}, true
	case opGt:
		return wordTest{start: k + 1, span: top - k - 1}, k != top
	case opGe:
		return wordTest{start: k, span: top - k}, true
	}
	return wordTest{}, false
}

// canFold checks at most 256 rows. Decline before charging or
// mutating any accumulator if a guard or any intermediate SUM could trap.
// The ordinary loop then sees exactly the same prefix, including the case
// where a later value would have canceled a transient overflow.
func (f rangeFold32) canFold(rows int, accs []*acc, m *costMeter) bool {
	n := int64(rows)
	if f.filtered && m.pendingTrips(n*f.charge) {
		return false
	}
	return !f.sum || narrowSumsFit(n, accs)
}

func narrowSumsFit(n int64, accs []*acc) bool {
	for _, a := range accs {
		if a.plan == planSumInt && (a.sumInt < math.MinInt64-n*math.MinInt32 || a.sumInt > math.MaxInt64-n*math.MaxInt32) {
			return false
		}
	}
	return true
}

func (f rangeFold32) fold(run *leafRun32, nulls []byte, first int, accs []*acc, m *costMeter) (int, bool) {
	rows := run.n
	if !f.canFold(rows, accs, m) {
		return 0, false
	}
	var count int
	var sum int64
	if nulls != nil {
		count, sum = run.nullableCountSum(f, nulls, first)
	} else if !f.filtered && !f.sum {
		count = run.n
	} else if run.width == 4 {
		count, sum = leafRange32(run.body, f)
	} else {
		count, sum = run.offsetCountSum(f)
	}
	kept := rows
	if f.filtered {
		m.Charge(int64(rows) * f.charge)
		kept = count
	}
	addCountsAndSum(accs, kept, count, sum)
	return kept, true
}

// kept includes every row passing WHERE. Only count of them have a value.
func addCountsAndSum(accs []*acc, kept, count int, sum int64) {
	if kept != 0 {
		for _, a := range accs {
			switch a.plan {
			case planCountStar:
				a.count += int64(kept)
			case planCount:
				a.count += int64(count)
			case planSumInt:
				if count != 0 {
					a.seen = true
					a.sumInt += sum
				}
			}
		}
	}
}

func scalarRange32(body []byte, f rangeFold32) (count int, sum int64) {
	if f.span == math.MaxUint32 {
		count = len(body) / 4
		if f.sum {
			for len(body) >= 4 {
				sum += int64(binary.BigEndian.Uint32(body))
				body = body[4:]
			}
			sum -= int64(count) << 31
		}
		return count, sum
	}
	for len(body) >= 4 {
		x := binary.BigEndian.Uint32(body)
		match := 0
		if x-f.start <= f.span {
			match = 1
		}
		count += match
		if f.sum {
			sum += int64(match) * (int64(x) - 1<<31)
		}
		body = body[4:]
	}
	return count, sum
}
