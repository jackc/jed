package jed

import (
	"encoding/binary"
	"math/bits"
)

// Branches charge their children only on reached positions. The parent
// still includes the operator itself in its fixed expression cost.
type typedBranch struct {
	kind      rExprKind
	target    scalarType
	take      [4]uint64        // branch-local scratch, reused across windows
	predicate *leafPredicate   // a predicate used as a value
	tests     []*leafPredicate // CASE conditions
	integer   *wordTest        // one signed comparison with direct integer results
	args      []*typedExpr
}

// Value contexts retain UNKNOWN. Bind every input to a native slot so
// the same predicate can run with no page present.
func (p *typedExpressions) nativePredicate(e *rExpr, types []colType, env *evalEnv) *leafPredicate {
	saved := p.nativeInputs
	p.nativeInputs = true
	test := p.predicate(e, types, nil, env, false, &p.branchBound)
	p.nativeInputs = saved
	return test
}

func (p *typedExpressions) bindBranch(e *rExpr, types []colType, env *evalEnv) *typedExpr {
	boolResult := e.kind != reCast && e.result.isClass(layoutBool)
	if e.caseDecimal || e.castElem != nil || !boolResult && !e.result.IsInteger() && !e.result.IsFloat() {
		return nil
	}
	layout, _ := e.result.layout()
	x := p.add(layout.class)
	if x == nil {
		return nil
	}
	x.cost = costs.OperatorEval
	d := &typedBranch{kind: e.kind, target: e.result}
	x.branch = d
	add := func(arg *rExpr) bool {
		var v *typedExpr
		if arg.kind == reConstNull {
			v = p.add(layout.class)
			if v != nil {
				for i := range p.batch.columns[v.slot].nulls {
					p.batch.columns[v.slot].nulls[i] = 255
				}
			}
		} else if e.kind == reCast && e.kreg != nil {
			v = p.bindValue(arg, types, env)
		} else {
			v = p.bind(arg, types, env)
		}
		if v == nil {
			return false
		}
		// NULLIF compares the second float at the wider width. Only
		// its first argument must fit the declared result slot.
		mixedFloat := e.kind == reNullIf && len(d.args) == 1 && e.nullifWidenFloat
		if e.kind == reCast && p.batch.columns[v.slot].class == layoutBool {
			return false
		}
		if e.kind != reCast && !mixedFloat && !p.compatible(v, layout.class) {
			return false
		}
		p.branchBound += v.cost
		d.args = append(d.args, v)
		return true
	}
	switch e.kind {
	case reCast:
		if !add(e.operand) {
			return nil
		}
	case reCase:
		for _, arm := range e.caseArms {
			test := p.nativePredicate(arm.cond, types, env)
			if test == nil || !add(arm.result) {
				return nil
			}
			d.tests = append(d.tests, test)
		}
		if !add(e.caseEls) {
			return nil
		}
		if len(d.tests) == 1 && e.result.IsInteger() && d.tests[0].computed != nil {
			arm := e.caseArms[0]
			c := arm.cond
			if c.kind == reCompare && c.lhs.kind == reColumn && c.rhs.kind == reConstInt &&
				layoutClasses[p.batch.columns[d.tests[0].computed.left.slot].class].integer &&
				directIntegerArm(arm.result) && directIntegerArm(e.caseEls) {
				if test, ok := integerPredicate(c.op, c.rhs.cInt, 8); ok {
					d.integer = &test
				}
			}
		}
	case reNullIf, reCoalesce:
		for _, arg := range e.sargs {
			if !add(arg) {
				return nil
			}
		}
	default:
		return nil
	}
	return x
}

func (b *typedBatch) reached(x *typedExpr, active *[4]uint64) *batchColumn {
	if x.cost != 0 {
		b.extra += x.cost * int64(selectedCount(active))
		if b.perRow != nil {
			for j, w := range active {
				for ; w != 0; w &= w - 1 {
					b.perRow[j*64+63-bits.TrailingZeros64(w)] += x.cost
				}
			}
		}
	}
	return x.eval(b, active)
}

func (d *typedBranch) eval(b *typedBatch, active *[4]uint64, out *batchColumn) *batchColumn {
	if d.integer != nil && b.perRow == nil {
		return d.integerCase(b, active, out)
	}
	if d.predicate != nil {
		pb := predicateBatch{native: b, rows: b.rows, perRow: b.perRow}
		result := d.predicate.eval(&pb, active, selectedCount(active))
		if pb.failed {
			return nil
		}
		b.extra += pb.charge
		out.storeTruth(result)
		return out
	}
	clear(out.nulls[:])
	if d.kind == reCast || d.kind == reNullIf {
		a := b.reached(d.args[0], active)
		if a == nil {
			return nil
		}
		// Widening a stored or computed real cannot trap. Keep its
		// original lane intact for any other consumers in this window.
		if d.kind == reCast && a.class == layoutFloat32 && out.class == layoutFloat64 {
			out.nulls = a.nulls
			a.floats(out.f64[:b.rows])
			return out
		}
		var rhs *batchColumn
		if d.kind == reNullIf {
			rhs = b.reached(d.args[1], active)
			if rhs == nil {
				return nil
			}
		}
		for j, w := range active {
			for ; w != 0; w &= w - 1 {
				i := 64*j + 63 - bits.TrailingZeros64(w)
				if a.missing(i) || rhs != nil && !rhs.missing(i) && a.compare(i, rhs, i) == 0 {
					out.nulls[i/8] |= 0x80 >> (i % 8)
				} else if rhs != nil {
					out.copySlot(i, a, i)
				} else if !out.castNumber(i, a, d.target) {
					return nil
				}
			}
		}
		return out
	}
	left := *active
	for k, x := range d.args {
		n := selectedCount(&left)
		if n == 0 {
			break
		}
		d.take = left
		if k < len(d.tests) {
			pb := predicateBatch{native: b, rows: b.rows, perRow: b.perRow}
			d.take = d.tests[k].eval(&pb, &left, n).yes
			if pb.failed {
				return nil
			}
			b.extra += pb.charge
			if selectedCount(&d.take) == 0 {
				continue
			}
		}
		src := b.reached(x, &d.take)
		if src == nil {
			return nil
		}
		for j, w := range d.take {
			for ; w != 0; w &= w - 1 {
				i := 64*j + 63 - bits.TrailingZeros64(w)
				if d.kind == reCoalesce && k+1 < len(d.args) && src.missing(i) {
					continue
				}
				out.copySlot(i, src, i)
				left[j] &^= w & -w
			}
		}
	}
	return out
}

// These arms have no nested branches. Their complete cost is known per
// reached row, including when a NULL input suppresses the arithmetic.
func directIntegerArm(x *rExpr) bool {
	switch x.kind {
	case reConstInt, reConstNull, reColumn:
		return true
	case reArith:
		return x.op == opDiv && (x.lhs.kind == reColumn || x.lhs.kind == reConstInt) &&
			(x.rhs.kind == reColumn || x.rhs.kind == reConstInt)
	}
	return false
}

func (d *typedBranch) integerCase(b *typedBatch, active *[4]uint64, out *batchColumn) *batchColumn {
	test := d.tests[0]
	input := &b.columns[test.computed.left.slot]
	var take [4]uint64
	for j, w := range active {
		present := w &^ binary.BigEndian.Uint64(input.nulls[8*j:])
		for ; present != 0; present &= present - 1 {
			i := 64*j + 63 - bits.TrailingZeros64(present)
			if integerWord(input.integer(i), 8)-d.integer.start <= d.integer.span {
				take[j] |= present & -present
			}
		}
	}
	b.extra += int64(selectedCount(active)) * test.charge
	clear(out.nulls[:])
	for k, x := range d.args {
		if k == 1 {
			// UNKNOWN falls through to ELSE along with FALSE.
			for j, w := range active {
				take[j] = w &^ take[j]
			}
		}
		n := selectedCount(&take)
		if n == 0 {
			continue
		}
		b.extra += int64(n) * x.cost
		// Write into the shared result only on the selected positions.
		// No intermediate arithmetic vector or copy of inactive slots.
		var ok bool
		switch out.class {
		case layoutInt16:
			ok = writeIntegerArm(b, x, &take, out.i16, &out.nulls)
		case layoutInt32:
			ok = writeIntegerArm(b, x, &take, out.i32, &out.nulls)
		case layoutInt64:
			ok = writeIntegerArm(b, x, &take, out.i64, &out.nulls)
		}
		if !ok {
			return nil
		}
	}
	return out
}

func writeIntegerArm[T int16 | int32 | int64](b *typedBatch, x *typedExpr, take *[4]uint64, dst []T, nulls *[typedBatchRows / 8]byte) bool {
	a := &b.columns[x.slot]
	var rhs *batchColumn
	var minimum int64
	if x.left != nil {
		a, rhs = &b.columns[x.left.slot], &b.columns[x.right.slot]
		minimum = x.result.Min()
	}
	for j, w := range take {
		missing := binary.BigEndian.Uint64(a.nulls[8*j:])
		if rhs != nil {
			missing |= binary.BigEndian.Uint64(rhs.nulls[8*j:])
		}
		if missing&w != 0 {
			at := nulls[8*j:]
			binary.BigEndian.PutUint64(at, binary.BigEndian.Uint64(at)|(missing&w))
		}
		for live := w &^ missing; live != 0; live &= live - 1 {
			i := 64*j + 63 - bits.TrailingZeros64(live)
			v := a.integer(i)
			if rhs != nil {
				divisor := rhs.integer(i)
				// Both inputs fit the resolved division width. Only
				// MIN / -1 can exceed it, even if CASE widens the result.
				if divisor == 0 || divisor == -1 && v == minimum {
					return false
				}
				v /= divisor
			}
			dst[i] = T(v)
		}
	}
	return true
}

func (out *batchColumn) castNumber(i int, src *batchColumn, target scalarType) bool {
	if layoutClasses[src.class].integer {
		n := src.integer(i)
		switch out.class {
		case layoutFloat32:
			out.f32[i] = intToFloat32(n)
		case layoutFloat64:
			out.f64[i] = intToFloat64(n)
		default:
			if !target.InRange(n) {
				return false
			}
			out.copySlot(i, src, i)
		}
		return true
	}
	f := src.number(i)
	switch out.class {
	case layoutFloat32:
		v, err := float64ToFloat32(f)
		if err != nil {
			return false
		}
		out.f32[i] = v
	case layoutFloat64:
		out.f64[i] = f
	default:
		n, err := floatToInt(f, target)
		if err != nil {
			return false
		}
		out.put(i, IntValue(n))
	}
	return true
}
