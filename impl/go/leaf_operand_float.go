package jed

import (
	"encoding/binary"
	"math"
	"simd"
)

// A real column may feed both real and double precision expressions.
// Share the decoded slots within each result width. Widening is exact.
type floatInputKey struct {
	col, width int
}

type floatOperandInput struct {
	col    int
	narrow []float32
	wide   []float64
	nulls  [4]uint64
}

type floatOperandPair struct {
	op          binaryOp
	left, right *floatOperandInput
	out         *batchColumn
}

func (b *operandBatch) bindFloatPair(e *rExpr, out *batchColumn, inputs map[floatInputKey]*floatOperandInput, env *evalEnv) (int64, bool) {
	if e.kind != reArith || (e.op != opAdd && e.op != opSub && e.op != opMul && e.op != opDiv) {
		return 0, false
	}
	// Bind constants per execution. Validate both arguments before adding
	// any shared sources, since a nested tree may use the general evaluator.
	width := e.result.classBodyWidth()
	charge := operatorCost(e.op.catalogName())
	args := [2]*rExpr{e.lhs, e.rhs}
	var src [2]*floatOperandInput
	for i, arg := range args {
		// A widening cast and a mixed-width operator use the same
		// decoder. Only an explicit cast owes an extra operator.
		if arg.kind == reCast && arg.kreg == nil && arg.castElem == nil &&
			arg.result.isClass(layoutFloat64) && width == 8 && arg.operand.kind == reColumn {
			arg = arg.operand
			args[i] = arg
			charge += costs.OperatorEval
		}
		if arg.kind == reColumn {
			t := &b.types[arg.index]
			if !leafFloatType(t) || t.Scalar.classBodyWidth() > width {
				return 0, false
			}
			continue
		}
		v, cost, ok := floatOperandConstant(arg, env)
		if !ok || !v.isFloat() || width == 4 && v.kind != ValFloat32 {
			return 0, false
		}
		charge += cost
		src[i] = newFloatOperandInput(-1, width)
		if width == 4 {
			for j := range src[i].narrow {
				src[i].narrow[j] = math.Float32frombits(uint32(v.num))
			}
		} else {
			for j := range src[i].wide {
				src[i].wide[j] = v.asF64()
			}
		}
	}
	for i, arg := range args {
		if arg.kind != reColumn {
			continue
		}
		key := floatInputKey{arg.index, width}
		if inputs[key] == nil {
			inputs[key] = newFloatOperandInput(arg.index, width)
			b.floatSources = append(b.floatSources, inputs[key])
		}
		src[i] = inputs[key]
	}
	b.floatPairs = append(b.floatPairs, floatOperandPair{op: e.op, left: src[0], right: src[1], out: out})
	return charge, true
}

// A numeric literal in an aggregate may still carry its cast. Evaluate
// that closed node once and replay the charge for every use. A failed cast
// stays with record evaluation, where WHERE can make it unreachable.
func floatOperandConstant(e *rExpr, env *evalEnv) (Value, int64, bool) {
	switch e.kind {
	case reConstFloat32, reConstFloat64, reParam:
		return constantOperand(e, env)
	case reCast:
		if e.kreg == nil && e.castElem == nil && e.result.IsFloat() {
			switch e.operand.kind {
			case reConstInt, reConstDecimal, reConstFloat32, reConstFloat64:
				m := newMeterWithLimit(foldCostLimit)
				v, err := e.eval(nil, env, m)
				return v, m.Accrued, err == nil
			}
		}
	}
	return Value{}, 0, false
}

func newFloatOperandInput(col, width int) *floatOperandInput {
	in := &floatOperandInput{col: col}
	if width == 4 {
		in.narrow = make([]float32, typedBatchRows)
	} else {
		in.wide = make([]float64, typedBatchRows)
	}
	return in
}

func (in *floatOperandInput) load(r *paxRegion, first, end int) {
	if in.narrow != nil {
		r.unpackReal(first, in.narrow[:end-first])
	} else {
		r.unpackFloats(first, in.wide[:end-first])
	}
	for i := 0; i < end-first; i += 64 {
		in.nulls[i/64] = leafBitmapWord(r.bitmap, first+i)
	}
}

// A projected pair uses the same checked SIMD operations as a packed
// pair. Borrow the slots directly unless SQL promotes real to double.
func (x *typedExpr) evalFloatPair(out, a, b *batchColumn, rows int, selected [4]uint64) *batchColumn {
	left := floatOperandInput{narrow: a.f32, wide: a.f64}
	right := floatOperandInput{narrow: b.f32, wide: b.f64}
	for i := 0; i < rows; i += 64 {
		left.nulls[i/64] = binary.BigEndian.Uint64(a.nulls[i/8:])
		right.nulls[i/64] = binary.BigEndian.Uint64(b.nulls[i/8:])
	}
	if out.class == layoutFloat64 {
		if a.class == layoutFloat32 {
			var tmp [typedBatchRows]float64
			left.wide = a.floats(tmp[:rows])
		}
		if b.class == layoutFloat32 {
			var tmp [typedBatchRows]float64
			right.wide = b.floats(tmp[:rows])
		}
	}
	p := floatOperandPair{op: x.op, left: &left, right: &right, out: out}
	if !p.compute(rows, selected) {
		return nil
	}
	return out
}

func (p *floatOperandPair) compute(rows int, selected [4]uint64) bool {
	for i := 0; i < rows; i += 64 {
		missing := p.left.nulls[i/64] | p.right.nulls[i/64]
		binary.BigEndian.PutUint64(p.out.nulls[i/8:], missing)
		selected[i/64] &^= missing
	}
	if p.out.class == layoutFloat32 {
		return p.compute32(rows, &selected)
	}
	return p.compute64(rows, &selected)
}

// Round each operation at its SQL width and store it before any addition
// to a running sum. Only a non-finite result or a product/quotient rounded
// to zero can trap. Recheck only flagged slots with the ordinary SQL operators.
func (p *floatOperandPair) compute32(rows int, selected *[4]uint64) bool {
	var zero simd.Float32s
	var flags [256]int32
	inf := simd.BroadcastUint32s(0x7f800000)
	i, n := 0, zero.Len()
	for ; i+n <= rows; i += n {
		x := simd.LoadFloat32s(p.left.narrow[i:])
		y := simd.LoadFloat32s(p.right.narrow[i:])
		var z simd.Float32s
		switch p.op {
		case opAdd:
			z = x.Add(y)
		case opSub:
			z = x.Sub(y)
		case opMul:
			z = x.Mul(y)
		case opDiv:
			z = x.Div(y)
		}
		check := z.Abs().ToBits().GreaterEqual(inf)
		if p.op == opMul || p.op == opDiv {
			check = check.Or(z.Equal(zero).And(x.NotEqual(zero)).And(y.NotEqual(zero)))
		}
		z.Store(p.out.f32[i:])
		if check.Any() {
			check.ToInt32s().Store(flags[:n])
			for j, flag := range flags[:n] {
				if flag != 0 && !p.checked(i+j, i+j+1, selected) {
					return false
				}
			}
		}
	}
	return p.checked(i, rows, selected)
}

func (p *floatOperandPair) compute64(rows int, selected *[4]uint64) bool {
	var zero simd.Float64s
	var flags [256]int64
	inf := simd.BroadcastUint64s(0x7ff0000000000000)
	i, n := 0, zero.Len()
	for ; i+n <= rows; i += n {
		x := simd.LoadFloat64s(p.left.wide[i:])
		y := simd.LoadFloat64s(p.right.wide[i:])
		var z simd.Float64s
		switch p.op {
		case opAdd:
			z = x.Add(y)
		case opSub:
			z = x.Sub(y)
		case opMul:
			z = x.Mul(y)
		case opDiv:
			z = x.Div(y)
		}
		check := z.Abs().ToBits().GreaterEqual(inf)
		if p.op == opMul || p.op == opDiv {
			check = check.Or(z.Equal(zero).And(x.NotEqual(zero)).And(y.NotEqual(zero)))
		}
		z.Store(p.out.f64[i:])
		if check.Any() {
			check.ToInt64s().Store(flags[:n])
			for j, flag := range flags[:n] {
				if flag != 0 && !p.checked(i+j, i+j+1, selected) {
					return false
				}
			}
		}
	}
	return p.checked(i, rows, selected)
}

// The same check covers the short tail. On error the untouched batch
// resumes in record order, preserving the first error and its exact cost.
func (p *floatOperandPair) checked(first, end int, selected *[4]uint64) bool {
	for i := first; i < end; i++ {
		if selected[i/64]&(uint64(1)<<(63-i%64)) == 0 {
			continue
		}
		if p.out.class == layoutFloat32 {
			x, y := p.left.narrow[i], p.right.narrow[i]
			z, err := float32Op(p.op, x, y)
			if err != nil {
				return false
			}
			p.out.f32[i] = z
		} else {
			z, err := float64Op(p.op, p.left.wide[i], p.right.wide[i])
			if err != nil {
				return false
			}
			p.out.f64[i] = z
		}
	}
	return true
}
