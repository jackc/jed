package jed

import (
	"encoding/binary"
	"math/bits"
)

func decimalExpression(e *rExpr) bool {
	return (e.kind == reArith || e.kind == reNeg) && e.result.isClass(layoutDecimal)
}

func decimalInput(e *rExpr, types []colType) bool {
	return decimalExpression(e) || e.kind == reColumn && e.index >= 0 && e.index < len(types) && fixedDecimalColumn(&types[e.index])
}

// The root of a packed aggregate writes straight into its operand block.
// Other roots and all intermediate results own expression scratch.
func (p *typedExpressions) decimalArithmetic(e *rExpr, types []colType, env *evalEnv, dest *batchColumn) *typedExpr {
	if e.kreg != nil || e.kind == reArith && e.op != opAdd && e.op != opSub && e.op != opMul {
		return nil
	}
	x := &typedExpr{}
	if dest == nil {
		x = p.add(layoutDecimal)
		if x == nil {
			return nil
		}
	}
	x.result, x.op = e.result, e.op
	var scale int16
	if e.kind == reNeg {
		x.left = p.decimalOperand(e.operand, types, env)
		if x.left == nil {
			return nil
		}
		x.cost = operatorCost("neg") + x.left.cost
		scale = p.batch.columns[x.left.slot].decScale
	} else {
		x.left = p.decimalOperand(e.lhs, types, env)
		if x.left == nil {
			return nil
		}
		x.right = p.decimalOperand(e.rhs, types, env)
		if x.right == nil {
			return nil
		}
		x.cost = operatorCost(e.op.catalogName()) + x.left.cost + x.right.cost
		a, b := p.batch.columns[x.left.slot].decScale, p.batch.columns[x.right.slot].decScale
		var ok bool
		scale, ok = decimalSlotScale(e.op, a, b)
		if !ok {
			return nil
		}
		// Each signed slot has at most 39 physical digits. Reserve a
		// conservative per-row bound for a streaming cost checkpoint.
		p.branchBound += decimalOperatorExtra(e.op, 39+uint32(max(-a, 0)), a, 39+uint32(max(-b, 0)), b)
	}
	if dest == nil {
		p.batch.columns[x.slot].initDecimal(&colType{DecSlot: 16, DecScale: scale})
	} else {
		dest.decScale = scale
	}
	return x
}

func decimalSlotScale(op binaryOp, a, b int16) (int16, bool) {
	if op == opMul {
		// The ordinary evaluator rounds a product above the scale cap.
		product := int(max(a, 0)) + int(max(b, 0))
		if product > maxScale {
			return 0, false
		}
		return int16(product), true
	}
	return max(a, b, 0), op == opAdd || op == opSub
}

func decimalOperatorExtra(op binaryOp, ad uint32, as int16, bd uint32, bs int16) int64 {
	var work int64
	if op == opMul {
		work = decGroups(ad) * decGroups(bd)
	} else {
		work = workLinearDigits(ad, uint32(max(as, 0)), bd, uint32(max(bs, 0)))
	}
	return costs.DecimalWork * (work - 1)
}

// An unrepresentable intermediate declines the entire speculative window.
// Neither expression costs nor pending reductions have been committed yet.
func (x *typedExpr) evalDecimal(b *typedBatch, active *[4]uint64, out, a, rhs *batchColumn) *batchColumn {
	for j, word := range active {
		if word == 0 {
			continue
		}
		missing := binary.BigEndian.Uint64(a.nulls[8*j:])
		if rhs != nil {
			missing |= binary.BigEndian.Uint64(rhs.nulls[8*j:])
		}
		binary.BigEndian.PutUint64(out.nulls[8*j:], missing)
		for live := word &^ missing; live != 0; live &= live - 1 {
			i := 64*j + 63 - bits.TrailingZeros64(live)
			v := a.words(i)
			if rhs == nil {
				if v == (u128{1 << 63, 0}) {
					return nil
				}
				out.putWords(i, v.twosComplement())
				continue
			}
			value, extra, ok := decimalSlotOp(x.op, v, a.decScale, rhs.words(i), rhs.decScale, out.decScale)
			if !ok {
				return nil
			}
			out.putWords(i, value)
			b.extra += extra
			if b.perRow != nil {
				b.perRow[i] += extra
			}
		}
	}
	return out
}

func decimalSlotOp(op binaryOp, x u128, xs int16, y u128, ys, scale int16) (u128, int64, bool) {
	xneg, a := x.signedMagnitude()
	yneg, b := y.signedMagnitude()
	extra := decimalOperatorExtra(op, slotDigits(a, xs), xs, slotDigits(b, ys), ys)
	var v u128
	var neg, ok bool
	if op == opMul {
		v, ok = mulU128(a, b)
		neg = xneg != yneg
		if ok && (xs < 0 || ys < 0) {
			// Negative column scales supply integer zeros, independent of
			// the fractional places contributed by the other operand.
			v, ok = shiftSlot(v, int(scale)-int(xs)-int(ys))
		}
	} else {
		if xs != scale {
			a, ok = shiftSlot(a, int(scale)-int(xs))
			if !ok {
				return u128{}, 0, false
			}
		}
		if ys != scale {
			b, ok = shiftSlot(b, int(scale)-int(ys))
			if !ok {
				return u128{}, 0, false
			}
		}
		v, neg, ok = addSigned128(a, xneg, b, yneg != (op == opSub))
	}
	if !ok {
		return u128{}, 0, false
	}
	v, ok = signedSlot(neg, v)
	return v, extra, ok
}

func shiftSlot(v u128, shift int) (u128, bool) {
	if v.isZero() {
		return v, true
	}
	if uint(shift) >= uint(len(pow10U128)) {
		return u128{}, false
	}
	return mulU128(v, pow10U128[shift])
}

// Bound the coefficient digits of an ordinary replay, even when some
// products cannot fit in scratch. Every addition can add a carry digit.
func (r *typedReader) decimalBound(x *typedExpr) uint32 {
	c := &r.batch.columns[x.slot]
	if c.class != layoutDecimal {
		return 19
	}
	if x.left == nil {
		return 39 + uint32(max(-c.decScale, 0))
	}
	a := r.decimalBound(x.left)
	if x.right == nil {
		return a
	}
	b := r.decimalBound(x.right)
	if x.op == opMul {
		return a + b
	}
	as, bs := r.batch.columns[x.left.slot].decScale, r.batch.columns[x.right.slot].decScale
	ad, bd := alignedDigits(a, uint32(max(as, 0)), b, uint32(max(bs, 0)))
	return max(ad, bd) + 1
}
