package jed

import "math"

// Bind the calls to one aggregate once. A bare lane feeds the accumulator
// directly. Arithmetic consumes each prefetched result at its position in
// the tree, so a later failing lane cannot mask an earlier arithmetic trap.
type hostFoldOutput struct {
	direct *hostBatchSlot
	root   *hostFoldExpr
	calls  []hostBatchSlot
	units  int64
	fixed  bool
}

type hostFoldExpr struct {
	node        *rExpr
	left, right *hostFoldExpr
	call        *hostBatchSlot
	fn          *hostFuncEntry
	host        *hostTypeEntry // registered arithmetic result
	charge      int64
	constant    int64
	present     bool
}

func bindHostFoldOutput(spec *aggSpec, calls []hostBatchSlot, ext *hostRegistry, types []colType, env *evalEnv) (hostFoldOutput, bool) {
	op := spec.operand
	if op == calls[0].node {
		f := op.hostEntry(ext)
		if f.canFoldLane(op, spec.plan) {
			calls[0].typed = f
			fixed := f.perByte == 0 && (op.hostInfo == nil || op.hostInfo.prep == nil)
			return hostFoldOutput{direct: &calls[0], fixed: fixed, units: f.cost}, true
		}
		return hostFoldOutput{}, false
	}
	if types == nil || op.kind != reArith && op.kind != reNeg {
		return hostFoldOutput{}, false
	}
	switch spec.plan {
	case planCount, planSumInt, planSumDecimal, planAvg, planMin, planMax:
	default:
		return hostFoldOutput{}, false
	}

	// The ordinary typed projection evaluates a child over a full window.
	// Calls here have independent compact positions and error prefixes.
	// Keep scalar intermediates in registers, using the same slot bound,
	// packed integer reader and checked arithmetic as other typed folds.
	used, next := 0, 0
	out := hostFoldOutput{calls: calls, fixed: true}
	var bind func(*rExpr) *hostFoldExpr
	bind = func(e *rExpr) *hostFoldExpr {
		if used == maxTypedSlots {
			return nil
		}
		used++
		x := &hostFoldExpr{node: e}
		switch e.kind {
		case reHostFunc:
			if next >= len(calls) || calls[next].node != e || e.hostRes != nil {
				return nil
			}
			x.call, x.fn = &calls[next], e.hostEntry(ext)
			next++
			x.charge = x.fn.cost
			if x.fn.perByte > 0 || e.hostInfo != nil && e.hostInfo.prep != nil {
				out.fixed = false
			}
			t := x.fn.result.colType()
			if !foldIntegerType(&t) || x.fn.laneKernel != nil && !x.fn.typedResult(e) {
				return nil
			}
		case reColumn:
			if uint(e.index) >= uint(len(types)) || !foldIntegerType(&types[e.index]) {
				return nil
			}
		case reConstInt, reConstHost, reConstNull, reParam:
			v, cost, ok := constantOperand(e, env)
			if !ok || cost != 0 || !(v.IsNull() || v.kind == ValInt || v.kind == ValHost && v.hostIsInt()) {
				return nil
			}
			x.constant, x.present = v.num, !v.IsNull()
		case reNeg, reArith:
			if !e.result.IsInteger() {
				return nil
			}
			if e.kreg != nil && e.kreg.hostResult != nil {
				x.host = e.kreg.hostResult
				if !foldIntegerType(&colType{Scalar: e.result, Host: x.host}) {
					return nil
				}
			}
			if e.kind == reNeg {
				x.left, x.charge = bind(e.operand), operatorCost("neg")
			} else {
				x.left, x.right = bind(e.lhs), bind(e.rhs)
				x.charge = operatorCost(e.op.catalogName())
				if x.right == nil {
					return nil
				}
			}
			if x.left == nil {
				return nil
			}
		default:
			return nil
		}
		// A host can declare an arbitrarily large fixed cost. Use the
		// ordinary saturating meter when the sum will not fit.
		if x.charge > math.MaxInt64-out.units {
			out.fixed = false
		} else {
			out.units += x.charge
		}
		return x
	}
	root := bind(op)
	if root == nil || next != len(calls) {
		return hostFoldOutput{}, false
	}
	for i := range calls {
		f := calls[i].node.hostEntry(ext)
		if f.laneKernel != nil {
			calls[i].typed = f
		}
	}
	out.root = root
	return out, true
}

// A date can also be stored in an integer slot. Its arithmetic and
// validation belong to its own operators.
func foldIntegerType(t *colType) bool {
	return t.Scalar.IsInteger() && leafIntegerLayout(t) &&
		(t.Host == nil || t.Host.valueKind == 0 && t.Host.stringInput == nil)
}

// A non-nil debit means the complete operand fits both ceilings. Accrue
// in evaluation order so an error before the right subtree pays only for
// the reached prefix. Each call slot was checked before entering read.
func (x *hostFoldExpr) read(n *pnode, row int, m *costMeter, debit *int64) (int64, bool, error) {
	if debit != nil {
		*debit += x.charge
	}
	if s := x.call; s != nil {
		var k int
		if debit != nil {
			i := row - s.base
			k, s.member[i] = int(s.member[i]), -1
			if k == s.answered {
				return 0, false, s.err
			}
		} else {
			var err error
			k, err = s.takeForFold(x.fn, row, m)
			if err != nil {
				return 0, false, err
			}
		}
		if s.typed != nil {
			return s.integer(k), true, nil
		}
		v, err := s.node.checkHostOut(x.fn, s.results[k])
		return v.num, !v.IsNull(), err
	}
	if debit == nil {
		if err := m.Guard(); err != nil {
			return 0, false, err
		}
		m.Charge(x.charge)
	}
	e := x.node
	if e.kind == reColumn {
		v, present := n.indexInteger(row, e.index)
		return v, present, nil
	}
	if x.left == nil {
		return x.constant, x.present, nil
	}
	l, present, err := x.left.read(n, row, m, debit)
	if err != nil {
		return 0, false, err
	}
	op, r := e.op, l
	if x.right == nil {
		op, l = opSub, 0
	} else {
		var have bool
		r, have, err = x.right.read(n, row, m, debit)
		if err != nil {
			return 0, false, err
		}
		present = present && have
	}
	if !present {
		return 0, false, nil
	}
	v, err := checkedInteger(op, l, r, e.result)
	if err != nil && x.host != nil {
		_, err = e.kreg.intResult(Value{}, err)
	}
	return v, true, err
}
