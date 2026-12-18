package jed

import (
	"encoding/binary"
	"math"
	"simd"
)

type operandInput32 struct {
	col   int
	words [256]uint32
}

type operandPair32 struct {
	op          binaryOp
	left, right *operandInput32
	out         *paxRegion
}

// Each such expression charges exactly one operator per survivor, even
// for NULL arguments. More general trees use the shared expression evaluator.
func pairOperand32(e *rExpr, types []colType) bool {
	if e.kind != reArith || e.kreg != nil || !e.result.isClass(layoutInt32) ||
		(e.op != opMul && e.op != opAdd && e.op != opSub) {
		return false
	}
	input := func(arg *rExpr) bool {
		if arg.kind != reColumn {
			return false
		}
		t := &types[arg.index]
		return leafIntegerType(t) && t.Host == nil && t.Scalar.IsInteger() && t.Scalar.classBodyWidth() <= 4
	}
	return input(e.lhs) && input(e.rhs)
}

// The inputs can have different frame bases, NULLs and exception positions.
// Unpack both into the signed int32 order domain before combining them.
func (p *operandPair32) compute(regions []paxRegion, first, end int, selected [4]uint64) bool {
	a, b := &p.left.words, &p.right.words
	left, right := &regions[p.left.col], &regions[p.right.col]
	out := p.out
	rows := end - first
	for j := 0; j < rows; j += 64 {
		missing := leafBitmapWord(left.bitmap, first+j) | leafBitmapWord(right.bitmap, first+j)
		binary.BigEndian.PutUint64(out.bitmap[j/8:], missing)
		selected[j/64] &^= missing
	}

	const sign = 1 << 31
	bias := simd.BroadcastUint32s(sign)
	// Products in this square always fit. Check wider inputs exactly below.
	limit := simd.BroadcastUint32s(46340)
	i, n := 0, bias.Len()
	for ; i+n <= rows; i += n {
		x := simd.LoadUint32s(a[i:]).Xor(bias)
		y := simd.LoadUint32s(b[i:]).Xor(bias)
		var z simd.Uint32s
		switch p.op {
		case opMul:
			if x.Add(limit).Greater(limit.Add(limit)).Or(y.Add(limit).Greater(limit.Add(limit))).Any() {
				goto checked
			}
			z = x.Mul(y)
		case opAdd:
			z = x.Add(y)
			if x.Xor(z).And(y.Xor(z)).GreaterEqual(bias).Any() {
				goto checked
			}
		case opSub:
			z = x.Sub(y)
			if x.Xor(y).And(x.Xor(z)).GreaterEqual(bias).Any() {
				goto checked
			}
		}
		z.Xor(bias).RotateAllLeft(16).ReshapeToUint16s().RotateAllLeft(8).ReshapeToUint8s().Store(out.body[4*i:])
	}
checked:
	// Process the tail and potentially overflowing lanes in int64. Only a
	// reached, non-NULL overflow requires replay at the record boundary.
	for ; i < rows; i++ {
		if selected[i/64]&(uint64(1)<<(63-i%64)) == 0 {
			continue
		}
		x, y := int64(a[i])-sign, int64(b[i])-sign
		var z int64
		switch p.op {
		case opMul:
			z = x * y
		case opAdd:
			z = x + y
		case opSub:
			z = x - y
		}
		if z < math.MinInt32 || z > math.MaxInt32 {
			return false
		}
		binary.BigEndian.PutUint32(out.body[4*i:], uint32(z)^sign)
	}
	return true
}
