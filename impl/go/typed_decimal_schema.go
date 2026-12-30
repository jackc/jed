package jed

func retainedDecimal(e *rExpr, inputs []colType) (uint8, int16) {
	if e.kind == reColumn && e.index >= 0 && e.index < len(inputs) && fixedDecimalColumn(&inputs[e.index]) {
		t := &inputs[e.index]
		return t.DecSlot, t.DecScale
	}
	if decimalExpression(e) {
		if _, scale, ok := coefficientBound(e, inputs); ok {
			return 16, scale
		}
	}
	return 0, 0
}

// Bound absolute coefficients, including rows produced by ordinary replay.
// Use positive signed slots throughout so the same checked arithmetic and
// scale alignment apply. A 128-bit input's absolute minimum already exceeds
// that range. It can be forwarded unchanged, but cannot enter this proof.
func coefficientBound(e *rExpr, inputs []colType) (u128, int16, bool) {
	if e.kreg != nil && e.kreg.hostResult != nil {
		return u128{}, 0, false
	}
	var width int
	var scale int16
	switch e.kind {
	case reColumn:
		if e.index < 0 || e.index >= len(inputs) {
			return u128{}, 0, false
		}
		t := &inputs[e.index]
		if fixedDecimalColumn(t) {
			width, scale = int(t.DecSlot), t.DecScale
		} else if t.Host == nil && leafIntegerLayout(t) {
			width = t.Scalar.classBodyWidth()
		}
	case reConstInt:
		_, mag := signedWords(e.cInt).signedMagnitude()
		return mag, 0, true
	case reConstDecimal:
		d := e.literal.decimal()
		if d.scale <= maxScale {
			_, mag, ok := d.unscaledWide(int32(d.scale))
			return mag, int16(d.scale), ok && mag.hi < 1<<63
		}
	case reNeg, reArith:
		if e.result.IsInteger() {
			// A successful integer expression fits its checked result.
			width = e.result.classBodyWidth()
		} else if decimalExpression(e) {
			if e.kind == reNeg {
				return coefficientBound(e.operand, inputs)
			}
			a, as, ok := coefficientBound(e.lhs, inputs)
			if !ok {
				return u128{}, 0, false
			}
			b, bs, ok := coefficientBound(e.rhs, inputs)
			if !ok {
				return u128{}, 0, false
			}
			scale, ok = decimalSlotScale(e.op, as, bs)
			if !ok {
				return u128{}, 0, false
			}
			op := e.op
			if op == opSub {
				op = opAdd
			}
			v, _, ok := decimalSlotOp(op, a, as, b, bs, scale)
			return v, scale, ok
		}
	}
	if width > 0 && width <= 8 {
		return u128{lo: 1 << (8*width - 1)}, scale, true
	}
	return u128{}, 0, false
}
