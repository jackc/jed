package jed

import (
	"encoding/binary"
	"math"
)

// rangeFold32 selects a single interval of sign-flipped int32 words. The
// unsigned subtraction x-start wraps, so even <> fits one comparison.
type rangeFold32 struct {
	start, span uint32
	charge      int64
	sum         bool
	filtered    bool // even a full-width comparison rejects NULLs
}

// compileRangeFold32 runs after vectorizedAggEligible and operand bounds checks.
// A column of -1 means only COUNT(*) with no filter, so no region is needed.
func compileRangeFold32(plan *selectPlan, types []colType, env *evalEnv) (int, rangeFold32, bool) {
	c := -1
	f := rangeFold32{span: math.MaxUint32}
	if plan.filter != nil {
		var ok bool
		c, f, ok = compileComparison32(plan.filter, types, env)
		if !ok {
			return 0, rangeFold32{}, false
		}
	}
	for i := range plan.aggSpecs {
		s := &plan.aggSpecs[i]
		switch s.plan {
		case planCountStar:
			continue
		case planCount, planSumInt:
			if s.operand.kind != reColumn || c >= 0 && s.operand.index != c {
				return 0, rangeFold32{}, false
			}
			c = s.operand.index
			f.sum = f.sum || s.plan == planSumInt
		default:
			return 0, rangeFold32{}, false
		}
	}
	return c, f, c < 0 || leafInt32Type(&types[c])
}

// Bind the comparison once per execution, since the same plan can run with
// different parameters.
func compileComparison32(e *rExpr, types []colType, env *evalEnv) (int, rangeFold32, bool) {
	if e.kind != reCompare || e.collation != nil {
		return 0, rangeFold32{}, false
	}
	col, other, op := e.lhs, e.rhs, e.op
	if col.kind != reColumn {
		col, other, op = other, col, flipCompare(op)
	}
	c := col.index
	if col.kind != reColumn || c < 0 || c >= len(types) || !types[c].Scalar.usesClassEquality() {
		return 0, rangeFold32{}, false
	}
	switch other.kind {
	case reConstInt, reConstHost, reParam:
	default:
		return 0, rangeFold32{}, false
	}
	v, charge, ok := constantOperand(other, env)
	if !ok || v.num < math.MinInt32 || v.num > math.MaxInt32 {
		return 0, rangeFold32{}, false
	}
	// Only compare values that the evaluator orders by their signed integer.
	h := types[c].Host
	switch {
	case h == nil && v.kind == ValInt:
	case h != nil && h.valueKind != 0 && v.kind == h.valueKind:
	case h != nil && v.kind == ValHost && v.hostIsInt() && v.hostType() == h:
	default:
		return 0, rangeFold32{}, false
	}
	f, ok := rangePredicate32(op, uint32(v.num)^1<<31)
	if !ok {
		return 0, rangeFold32{}, false
	}
	f.charge = operatorCost(e.op.catalogName()) + charge
	f.filtered = true
	return c, f, true
}

func rangePredicate32(op binaryOp, k uint32) (rangeFold32, bool) {
	const top = math.MaxUint32
	switch op {
	case opEq:
		return rangeFold32{start: k}, true
	case opNe:
		return rangeFold32{start: k + 1, span: top - 1}, true
	case opLt:
		return rangeFold32{span: k - 1}, k != 0
	case opLe:
		return rangeFold32{span: k}, true
	case opGt:
		return rangeFold32{start: k + 1, span: top - k - 1}, k != top
	case opGe:
		return rangeFold32{start: k, span: top - k}, true
	}
	return rangeFold32{}, false
}

// fold consumes the present slots of at most 256 rows. Decline before charging or
// mutating any accumulator if a guard or any intermediate SUM could trap.
// The ordinary loop then sees exactly the same prefix, including the case
// where a later value would have canceled a transient overflow.
func (f rangeFold32) fold(run *leafRun32, rows int, accs []*acc, m *costMeter) (int, bool) {
	n := int64(run.n)
	charge := int64(rows) * f.charge
	if f.filtered && m.pendingTrips(charge) {
		return 0, false
	}
	if f.sum {
		for _, a := range accs {
			if a.plan == planSumInt && (a.sumInt < math.MinInt64-n*math.MinInt32 || a.sumInt > math.MaxInt64-n*math.MaxInt32) {
				return 0, false
			}
		}
	}
	var count int
	var sum int64
	if !f.filtered && !f.sum {
		count = run.n
	} else if run.width == 4 {
		count, sum = leafRange32(run.body, f)
	} else {
		count, sum = run.offsetCountSum(f)
	}
	kept := rows
	if f.filtered {
		m.Charge(charge)
		kept = count
	}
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
	return kept, true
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
