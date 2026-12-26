package jed

// Grouping keys and aggregate operands use the same speculative evaluator.
// Only referenced inputs and result slots after the stored columns are filled.
type leafExpressions struct {
	cols   []int
	inputs []tuplePart
	exprs  []*rExpr
	row    storedRow
	env    *evalEnv
	probe  costMeter
	dict   []expressionResult
	copies []int64 // optional multiplicity for shared aggregate operands
}

type expressionResult struct {
	value Value
	cost  int64
	ready bool
}

// A rejected batch can repeat these operations on the record path. Keep
// calls, subqueries, casts and other stateful work on that path from the
// outset. The ordinary evaluator retains CASE short circuiting, arithmetic
// traps and NULL propagation, including charges for the reached nodes.
func packedExpression(e *rExpr) bool {
	switch e.kind {
	case reColumn, reParam, reConstInt, reConstFloat32, reConstFloat64, reConstText, reConstBool, reConstNull:
		return true
	case reArith, reNeg, reCasing, reIsNull, reCompare, reDistinct, reAnd, reOr, reNot, reCase, reCoalesce, reNullIf, reGreatestLeast:
		for _, child := range rexprChildren(e) {
			if !packedExpression(child) {
				return false
			}
		}
		return true
	}
	return false
}

func bindLeafExpressions(exprs []*rExpr, cols []int, types []colType, env *evalEnv) *leafExpressions {
	for _, e := range exprs {
		if !packedExpression(e) {
			return nil
		}
	}
	x := &leafExpressions{cols: cols, exprs: exprs, row: make(storedRow, len(types)+len(exprs)), env: env, inputs: make([]tuplePart, len(cols))}
	for j, c := range cols {
		ty := &types[c]
		if !leafGroupKey(ty) {
			return nil
		}
		x.inputs[j].text = leafTextKey(ty)
		x.inputs[j].floating = leafFloatType(ty)
	}
	return x
}

// With one dictionary input, the code determines the entire expression
// result and the work charged for it, including short-circuit decisions.
// Only evaluate on first use. Codes have no meaning across leaves.
func (x *leafExpressions) bind(l *paxLeaf) bool {
	for j, c := range x.cols {
		if !x.inputs[j].bind(l, c) {
			return false
		}
	}
	if len(x.cols) == 1 && x.inputs[0].text && len(x.exprs) == 1 {
		r := &l.regions[x.cols[0]]
		x.dict = x.dict[:0]
		if r.codes != nil {
			n := len(r.packed) / l.dw
			if cap(x.dict) < n {
				x.dict = make([]expressionResult, n)
			} else {
				x.dict = x.dict[:n]
				clear(x.dict)
			}
		}
	}
	return true
}

// Nothing reaches the statement meter until the group and cost preflights
// both succeed. Stop probing at the smaller remaining cost ceiling.
func (x *leafExpressions) begin(l *paxLeaf, first, end int, m *costMeter) bool {
	x.probe = costMeter{scalarLimit: m.scalarLimit}
	if h, ok := m.headroom(); ok {
		if h <= 0 {
			return false
		}
		x.probe.Limit = h
	}
	for j, c := range x.cols {
		// Read floats from the original IEEE slots, preserving signed zero.
		if !x.inputs[j].floating {
			x.inputs[j].unpack(&l.regions[c], first, end)
		}
	}
	return true
}

func (x *leafExpressions) evaluate(l *paxLeaf, first, i int, types []colType) bool {
	var cached *expressionResult
	if len(x.dict) > 0 {
		cached = &x.dict[l.regions[x.cols[0]].codes[first+i]]
		if cached.ready {
			x.probe.Charge(cached.cost)
			x.row[len(types)] = cached.value
			return x.probe.Guard() == nil
		}
	}
	before := x.probe.Accrued
	for j, c := range x.cols {
		v, ok := x.inputs[j].value(l, c, first, i, types)
		if !ok {
			return false
		}
		x.row[c] = v
	}
	for j, e := range x.exprs {
		start := x.probe.Accrued
		v, err := e.eval(x.row, x.env, &x.probe)
		if err != nil || x.probe.scalarBytes != nil {
			return false
		}
		if x.copies != nil && x.copies[j] > 1 {
			x.probe.Charge((x.copies[j] - 1) * (x.probe.Accrued - start))
			if x.probe.Guard() != nil {
				return false
			}
		}
		x.row[len(types)+j] = v
	}
	if cached != nil {
		*cached = expressionResult{value: x.row[len(types)], cost: x.probe.Accrued - before, ready: true}
	}
	return true
}
