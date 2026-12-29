package jed

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Expression evaluation runtime — the resolved-expression (rExpr) interpreter and its value kernels.
// This file holds: array/range value evaluation (buildNestedArray, evalArrayFunc/evalRangeFunc/
// evalRangeOp and the array_* value helpers); subscript and CASE evaluation; the rExpr.eval() master
// evaluator; and the scalar arithmetic/cast kernels (evalArith/evalCast/evalDateArith/evalDecimalArith,
// likeMatch) plus the per-operator cost lookup. Type resolution lives in resolve*.go; this is the
// value-in → value-out half.

// unifyArrayElementTypes unifies the element types of an ARRAY[...] constructor into one element
// type (spec/design/array.md §1) by the rule every common-type site folds (commonType, types.md §4),
// COALESCE's included: all-NULL → text (the PG unknown rule); integers promote to the widest; an
// integer beside a decimal is decimal and an f32 beside an f64 is f64 (the caller converts those
// elements — arrayCtorNode); bpchar and text unify as the first (the caller converts the others —
// adaptBpcharArms); all arrays (the nested form) → the two-array rule (commonArrayType, the caller
// converting the sub-arrays). Any other pair — a float beside an integer or a decimal (float's strict
// island, float.md §6), two different enum, range or composite types, an array beside a non-array —
// is 42804.
func unifyArrayElementTypes(types []resolvedType) (resolvedType, error) {
	var acc resolvedType
	have := false
	for _, t := range types {
		if t.kind == rtNull {
			continue
		}
		if !have {
			acc, have = t, true
			continue
		}
		var u resolvedType
		var ok bool
		if acc.kind == rtArray && t.kind == rtArray {
			u, ok = commonArrayType(acc, t)
		} else if acc.kind != rtArray && t.kind != rtArray {
			u, ok = commonType(acc, t)
		}
		if !ok {
			return resolvedType{}, typeError("array elements must all be of the same type")
		}
		acc = u
	}
	if !have {
		return resolvedType{kind: rtText}, nil
	}
	return acc, nil
}

// arraySubscriptErr is a 2202E array-subscript error (spec/design/array.md §11).
func arraySubscriptErr(detail string) error { return newError(ArraySubscriptError, detail) }

// buildNestedArray stacks the evaluated elements of a nested ARRAY[...] constructor into a value of
// one higher dimension (spec/design/array.md §4). The resolver guarantees every item is an array; a
// NULL sub-array or a sub-array of differing shape is a 2202E. Stacking empty sub-arrays yields the
// empty array (PG: ARRAY['{}'::int[]] → {}).
func buildNestedArray(subs []Value) (Value, error) {
	const mismatch = "multidimensional arrays must have array expressions with matching dimensions"
	var first *ArrayVal
	for _, sv := range subs {
		if sv.kind == ValNull {
			return Value{}, arraySubscriptErr(mismatch)
		}
		a := sv.arrayVal()
		if first == nil {
			first = a
		} else if !intSliceEqual(a.Dims, first.Dims) || !int32SliceEqual(a.Lbounds, first.Lbounds) {
			return Value{}, arraySubscriptErr(mismatch)
		}
	}
	if first == nil || first.Ndim() == 0 {
		return arrayValueOf(emptyArray()), nil // all sub-arrays empty → empty array
	}
	if err := checkArrayRank(first.Ndim() + 1); err != nil {
		return Value{}, err
	}
	if len(first.Elements) > arrayMaxSize/len(subs) {
		return Value{}, arraySizeError()
	}
	n := len(subs) * len(first.Elements)
	dims := append([]int{len(subs)}, first.Dims...)
	lbounds := append([]int32{1}, first.Lbounds...)
	if err := checkArrayShape(dims, lbounds, n, arrayNewUpper); err != nil {
		return Value{}, err
	}
	elements := make([]Value, 0, n)
	for _, sub := range subs {
		elements = append(elements, sub.arrayVal().Elements...)
	}
	return arrayValueOf(&ArrayVal{Dims: dims, Lbounds: lbounds, Elements: elements}), nil
}

// countNulls counts the NULL (when wantNulls) or non-NULL values in vals — the shared kernel of
// num_nulls / num_nonnulls (spec/design/array-functions.md §12), over either the spread arguments
// or a VARIADIC array's flattened elements.
func countNulls(vals []Value, wantNulls bool) int {
	n := 0
	for _, v := range vals {
		if v.IsNull() == wantNulls {
			n++
		}
	}
	return n
}

// evalArrayFunc evaluates an array function over its already-evaluated argument values
// (spec/design/array-functions.md §3). The introspectors propagate NULL and return NULL for an
// out-of-shape request; the builders are non-strict (a NULL array argument is the identity/empty,
// NOT a propagated NULL). The resolver guarantees the array operand is an array or NULL.
func evalArrayFunc(fn arrayFunc, vals []Value, m *costMeter) (Value, error) {
	if (fn == afContains || fn == afContainedBy || fn == afOverlaps) && vals[0].kind == ValArray && vals[1].kind == ValArray {
		a, b := int64(len(vals[0].arrayVal().Elements)), int64(len(vals[1].arrayVal().Elements))
		m.Charge(arrayTraversal(a, b))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
	}
	switch fn {
	case afNdims:
		if vals[0].kind == ValNull {
			return NullValue(), nil
		}
		if vals[0].arrayVal().Ndim() == 0 {
			return NullValue(), nil // empty array → NULL (PG)
		}
		return IntValue(int64(vals[0].arrayVal().Ndim())), nil
	case afCardinality:
		if vals[0].kind == ValNull {
			return NullValue(), nil
		}
		return IntValue(int64(len(vals[0].arrayVal().Elements))), nil // 0 for empty (NOT NULL)
	case afDims:
		if vals[0].kind == ValNull || vals[0].arrayVal().Ndim() == 0 {
			return NullValue(), nil
		}
		return TextValue(arrayDimsText(vals[0].arrayVal())), nil
	case afLength, afLower, afUpper:
		// (anyarray, dim): propagate either NULL arg; NULL for an empty array or an out-of-range dim.
		if vals[0].kind == ValNull || vals[1].kind == ValNull {
			return NullValue(), nil
		}
		a := vals[0].arrayVal()
		dim := vals[1].num
		if a.Ndim() == 0 || dim < 1 || dim > int64(a.Ndim()) {
			return NullValue(), nil
		}
		d := int(dim - 1)
		switch fn {
		case afLength:
			return IntValue(int64(a.Dims[d])), nil
		case afLower:
			return IntValue(int64(a.Lbounds[d])), nil
		default: // afUpper
			return IntValue(a.Ubound(d)), nil
		}
	case afAppend:
		return arrayExtend(vals[0], vals[1], true)
	case afPrepend:
		return arrayExtend(vals[1], vals[0], false)
	case afCat:
		return arrayCatValues(vals[0], vals[1])
	case afRemove:
		return arrayRemoveValue(vals[0], vals[1])
	case afReplace:
		return arrayReplaceValue(vals[0], vals[1], vals[2], m)
	case afPosition:
		var start *Value
		if len(vals) > 2 {
			start = &vals[2]
		}
		return arrayPositionValue(vals[0], vals[1], start)
	case afPositions:
		return arrayPositionsValue(vals[0], vals[1])
	case afToString:
		panic("array_to_string renders in the session zone (eval)")
	case afStringToArray:
		return stringToArrayValue(vals), nil
	case afContains:
		return arrayContainsValue(vals[0], vals[1])
	case afContainedBy:
		return arrayContainsValue(vals[1], vals[0])
	default: // afOverlaps
		return arrayOverlapsValue(vals[0], vals[1])
	}
}

// evalRangeFunc evaluates a range accessor (spec/design/range-functions.md §1). STRICT: a NULL range
// → NULL. lower/upper yield the bound value (NULL when empty or unbounded on that side); the _inc/_inf
// readers + isempty yield boolean. For the empty range every reader but isempty is false/NULL; for an
// infinite bound the _inf reader is true and the _inc reader false. The resolver guarantees the
// operand is a range or NULL.
func evalRangeFunc(fn rangeFunc, vals []Value) (Value, error) {
	if vals[0].kind == ValNull {
		return NullValue(), nil
	}
	rv := vals[0].rangeVal()
	switch fn {
	case rfLower:
		if rv.Empty || rv.Lower == nil {
			return NullValue(), nil
		}
		return *rv.Lower, nil
	case rfUpper:
		if rv.Empty || rv.Upper == nil {
			return NullValue(), nil
		}
		return *rv.Upper, nil
	case rfIsEmpty:
		return BoolValue(rv.Empty), nil
	// For the empty range both inclusivity flags are false by the canonical invariant, so reading them
	// directly already yields PG's false; an infinite bound likewise stores LowerInc/UpperInc = false.
	case rfLowerInc:
		return BoolValue(rv.LowerInc), nil
	case rfUpperInc:
		return BoolValue(rv.UpperInc), nil
	// The empty range is NOT infinite on either side (PG): guard before reading the bound.
	case rfLowerInf:
		return BoolValue(!rv.Empty && rv.Lower == nil), nil
	default: // rfUpperInf
		return BoolValue(!rv.Empty && rv.Upper == nil), nil
	}
}

// evalRangeCtor builds a range value from a constructor call's evaluated arguments
// (range-functions.md §2). vals is [lo, hi] or [lo, hi, bounds]. Each bound is coerced to the element
// elem assignment-style (a NULL bound → an infinite bound; an integer range-checks 22003; an
// int→decimal / text→temporal adapts), the bounds flags are read (default `[)`; a NULL 3-arg flags →
// 22000; an invalid flags string → 42601), and finalizeRange produces the canonical value (order-check
// 22000, canonicalize, empty-normalize).
func evalRangeCtor(elem rangeElem, vals []Value, iz *inputZone) (Value, error) {
	desc := elem.desc()
	lower, err := coerceRangeBound(vals[0], elem, iz)
	if err != nil {
		return Value{}, err
	}
	upper, err := coerceRangeBound(vals[1], elem, iz)
	if err != nil {
		return Value{}, err
	}
	lowerInc, upperInc := true, false // the 2-arg form defaults to `[)`
	if len(vals) > 2 {
		switch vals[2].kind {
		case ValNull:
			return Value{}, newError(DataException, "range constructor flags argument must not be null")
		case ValText:
			lowerInc, upperInc, err = parseBoundFlags(vals[2].str())
			if err != nil {
				return Value{}, err
			}
		default:
			panic("evalRangeCtor: resolver restricts the range bounds flags to text")
		}
	}
	rv, err := finalizeRange(desc, lower, upper, lowerInc, upperInc)
	if err != nil {
		return Value{}, err
	}
	return RangeValue(rv), nil
}

// coerceRangeBound coerces one constructor bound value to the range element elem, returning nil for a
// NULL bound (an infinite bound). Reuses storeValue (the INSERT/UPDATE assignment coercion): an
// integer range-checks into the element (22003), an int→decimal widens, a text→temporal parses, and a
// non-assignable value is 42804 (the resolver already screened the common 42883 cases).
func coerceRangeBound(v Value, elem rangeElem, iz *inputZone) (*Value, error) {
	out, err := elem.coerce(v, "range bound", iz)
	if err != nil {
		return nil, err
	}
	if out.kind == ValNull {
		return nil, nil
	}
	return &out, nil
}

// evalRangeOp evaluates a range boolean operator (range-functions.md §3, RF3) over two already-
// evaluated operand values. STRICT: a NULL operand → NULL. For the range-against-range operators both
// operands are ranges; for the element overloads (roContainsElem/roElemContainedBy) the non-range
// operand is coerced to the range's element type elem (assignment-style, matching the resolver's hint).
// The boolean kernels live in range.go.
func evalRangeOp(op rangeOp, l, r Value, elem rangeElem, iz *inputZone) (Value, error) {
	if l.kind == ValNull || r.kind == ValNull {
		return NullValue(), nil
	}
	var result bool
	switch op {
	// `range @> element`: l is the range, r the element (coerced to the range's element type).
	case roContainsElem:
		e, err := elem.coerce(r, "range element", iz)
		if err != nil {
			return Value{}, err
		}
		result = rangeContainsElem(expectRange(l), e)
	// `element <@ range`: l is the element, r the range.
	case roElemContainedBy:
		e, err := elem.coerce(l, "range element", iz)
		if err != nil {
			return Value{}, err
		}
		result = rangeContainsElem(expectRange(r), e)
	default:
		a, b := expectRange(l), expectRange(r)
		switch op {
		case roContains:
			result = rangeContains(a, b)
		case roContainedBy:
			result = rangeContains(b, a)
		case roOverlaps:
			result = rangeOverlaps(a, b)
		case roBefore:
			result = rangeBefore(a, b)
		case roAfter:
			result = rangeAfter(a, b)
		case roOverleft:
			result = rangeOverleft(a, b)
		case roOverright:
			result = rangeOverright(a, b)
		default: // roAdjacent
			result = rangeAdjacent(a, b)
		}
	}
	return BoolValue(result), nil
}

// evalRangeSetOp evaluates a range SET operator (range-functions.md §4, RF4) over two already-evaluated
// operands. STRICT: a NULL operand → NULL. Dispatches to the range.go kernels; `+` (rsoUnion) and `-`
// (rsoDifference) raise 22000 on a non-contiguous result, `*` (rsoIntersect) and range_merge (rsoMerge)
// never error.
func evalRangeSetOp(op rangeSetOp, l, r Value) (Value, error) {
	if l.kind == ValNull || r.kind == ValNull {
		return NullValue(), nil
	}
	a, b := expectRange(l), expectRange(r)
	var rv *RangeVal
	var err error
	switch op {
	case rsoUnion:
		rv, err = rangeUnion(a, b, true)
	case rsoMerge:
		rv, err = rangeUnion(a, b, false)
	case rsoIntersect:
		rv = rangeIntersect(a, b)
	default: // rsoDifference
		rv, err = rangeMinus(a, b)
	}
	if err != nil {
		return Value{}, err
	}
	return RangeValue(rv), nil
}

// expectRange extracts the *RangeVal from a value the resolver guaranteed is a (non-NULL) range operand.
func expectRange(v Value) *RangeVal { return v.rangeVal() }

// notDistinct is IS NOT DISTINCT FROM at the value level (array-functions.md §5 #10): jed's total
// element comparator, so NULL equals NULL and a non-NULL never equals NULL.
func notDistinct(a, b Value) bool { return valueCmp(a, b) == 0 }

// strictElemEq is STRICT element equality for the containment/overlap operators (array-functions.md
// §10): a NULL element equals NOTHING — including another NULL — the deliberate inverse of
// notDistinct (§5 #10). For two non-NULL values it is jed's total element comparator (valueCmp == 0).
func strictElemEq(a, b Value) bool {
	return a.kind != ValNull && b.kind != ValNull && valueCmp(a, b) == 0
}

// arrayContainsValue is a @> b (array-functions.md §10): does a CONTAIN b — is every element of b
// present in a under STRICT equality, over the flattened element multiset (any dimensionality)? A
// NULL whole-array operand → NULL. The empty array is contained by anything (a @> {} is true).
func arrayContainsValue(a, b Value) (Value, error) {
	if a.kind == ValNull || b.kind == ValNull {
		return NullValue(), nil
	}
	for _, eb := range b.arrayVal().Elements {
		found := false
		for _, ea := range a.arrayVal().Elements {
			if strictElemEq(ea, eb) {
				found = true
				break
			}
		}
		if !found {
			return BoolValue(false), nil
		}
	}
	return BoolValue(true), nil
}

// arrayOverlapsValue is a && b (array-functions.md §10): do a and b OVERLAP — share at least one
// element under STRICT equality, over the flattened element multiset (any dimensionality)? A NULL
// whole-array operand → NULL. The empty array overlaps nothing.
func arrayOverlapsValue(a, b Value) (Value, error) {
	if a.kind == ValNull || b.kind == ValNull {
		return NullValue(), nil
	}
	for _, ea := range a.arrayVal().Elements {
		for _, eb := range b.arrayVal().Elements {
			if strictElemEq(ea, eb) {
				return BoolValue(true), nil
			}
		}
	}
	return BoolValue(false), nil
}

// arrayRemoveValue is array_remove(a, e) (array-functions.md §8): drop every element NOT DISTINCT
// FROM e. NULL array → NULL; 1-D/empty only (a multidimensional array is 0A000); the lower bound is
// preserved and an all-removed result is the empty array {}.
func arrayRemoveValue(arr, elem Value) (Value, error) {
	if arr.kind == ValNull {
		return NullValue(), nil
	}
	a := arr.arrayVal()
	if a.Ndim() > 1 {
		return Value{}, newError(FeatureNotSupported, "removing elements from multidimensional arrays is not supported")
	}
	kept := make([]Value, 0, len(a.Elements))
	for _, e := range a.Elements {
		if !notDistinct(e, elem) {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		return arrayValueOf(emptyArray()), nil
	}
	lb := int32(1)
	if len(a.Lbounds) > 0 {
		lb = a.Lbounds[0]
	}
	return arrayValueOf(&ArrayVal{Dims: []int{len(kept)}, Lbounds: []int32{lb}, Elements: kept}), nil
}

// arrayReplaceValue is array_replace(a, from, to) (array-functions.md §8): substitute every element
// NOT DISTINCT FROM `from` with `to`. Works on any dimensionality (the shape is preserved). NULL
// array → NULL.
func arrayReplaceValue(arr, from, to Value, m *costMeter) (Value, error) {
	if arr.kind == ValNull {
		return NullValue(), nil
	}
	a := arr.arrayVal()
	// An amplifier (cost.md §8.1): every match can become a large `to`, so charge the input scan,
	// then size, charge, and reserve the result before building it.
	input := memPayloadBytes(arr)
	m.Charge(costs.ScalarByte * input)
	if err := m.Guard(); err != nil {
		return Value{}, err
	}
	toBytes := memValueBytes(to)
	size := input
	for _, e := range a.Elements {
		if notDistinct(e, from) {
			size += toBytes - memValueBytes(e)
		}
	}
	m.Charge(costs.ScalarByte * size)
	if err := m.Guard(); err != nil {
		return Value{}, err
	}
	if err := m.ReserveScalar(size); err != nil {
		return Value{}, err
	}
	elements := make([]Value, len(a.Elements))
	for i, e := range a.Elements {
		if notDistinct(e, from) {
			elements[i] = to
		} else {
			elements[i] = e
		}
	}
	return arrayValueOf(&ArrayVal{Dims: append([]int(nil), a.Dims...), Lbounds: append([]int32(nil), a.Lbounds...), Elements: elements}), nil
}

// arrayPositionValue is array_position(a, e[, start]) (array-functions.md §8): the SUBSCRIPT (in the
// array's lower-bound space) of the first element NOT DISTINCT FROM e, NULL if absent. 1-D/empty
// only (a multidimensional array is 0A000); the optional start is a subscript to begin at, and a
// NULL start is 22004.
func arrayPositionValue(arr, elem Value, start *Value) (Value, error) {
	if arr.kind == ValNull {
		return NullValue(), nil
	}
	a := arr.arrayVal()
	if a.Ndim() > 1 {
		return Value{}, newError(FeatureNotSupported, "searching for elements in multidimensional arrays is not supported")
	}
	lb := int32(1)
	if len(a.Lbounds) > 0 {
		lb = a.Lbounds[0]
	}
	begin := 0
	if start != nil {
		if start.kind == ValNull {
			return Value{}, newError(NullValueNotAllowed, "initial position must not be null")
		}
		if off := start.num - int64(lb); off > 0 {
			begin = int(off)
		}
	}
	for i := begin; i < len(a.Elements); i++ {
		if notDistinct(a.Elements[i], elem) {
			return IntValue(int64(lb) + int64(i)), nil
		}
	}
	return NullValue(), nil
}

// arrayPositionsValue is array_positions(a, e) (array-functions.md §8): the i32[] of every match's
// subscript (in the array's lower-bound space), the empty array {} if none. NULL array → NULL;
// 1-D/empty only (a multidimensional array is 0A000).
func arrayPositionsValue(arr, elem Value) (Value, error) {
	if arr.kind == ValNull {
		return NullValue(), nil
	}
	a := arr.arrayVal()
	if a.Ndim() > 1 {
		return Value{}, newError(FeatureNotSupported, "searching for elements in multidimensional arrays is not supported")
	}
	lb := int32(1)
	if len(a.Lbounds) > 0 {
		lb = a.Lbounds[0]
	}
	positions := []Value{}
	for i, e := range a.Elements {
		if notDistinct(e, elem) {
			positions = append(positions, IntValue(int64(lb)+int64(i)))
		}
	}
	return arrayValueOf(oneDimArray(positions)), nil
}

// arrayDimsText is the array_dims text form `[l1:u1][l2:u2]…` (no trailing `=`, unlike array_out's
// prefix — array-functions.md §3.1).
func arrayDimsText(a *ArrayVal) string {
	var b strings.Builder
	for d := 0; d < a.Ndim(); d++ {
		fmt.Fprintf(&b, "[%d:%d]", a.Lbounds[d], a.Ubound(d))
	}
	return b.String()
}

// arrayExtend is array_append (atEnd=true) / array_prepend (array-functions.md §3.2). The array
// side is non-strict: a NULL or empty array yields the 1-D singleton {elem} (lower bound 1). A 1-D
// array grows by one element, preserving its lower bound; a multidimensional array is 22000.
func arrayExtend(arr, elem Value, atEnd bool) (Value, error) {
	if arr.kind == ValNull || arr.arrayVal().Ndim() == 0 {
		return arrayValueOf(oneDimArray([]Value{elem})), nil
	}
	a := arr.arrayVal()
	if a.Ndim() != 1 {
		return Value{}, newError(DataException, "argument must be empty or one-dimensional array")
	}
	// The new element's subscript must fit in an i32 (PG array_append/array_prepend: 22003 — for a
	// prepend that is `lb - 1`, even though PG then readjusts the lower bound back to the input's).
	// An append must also keep the grown dimension's `lb + len` within an i32 (checkArrayShape:
	// 54000); a prepend keeps its lower bound, and PG runs no bounds check after readjusting it, so
	// `array_prepend(0, '[2147483645:2147483646]={1,2}')` is `[2147483645:2147483647]={0,1,2}` there
	// and here (array-functions.md §3.2).
	lb, n := int64(a.Lbounds[0]), int64(a.Dims[0])
	if atEnd && lb+n > math.MaxInt32 || !atEnd && lb-1 < math.MinInt32 {
		return Value{}, newError(NumericValueOutOfRange, "value out of range for type i32").withDataType("i32")
	}
	lbounds := cloneI32(a.Lbounds)
	dims := []int{a.Dims[0] + 1}
	maxUpper := arrayNewUpper
	if !atEnd {
		if lb+n > math.MaxInt32 {
			return Value{}, arraySizeError()
		}
		maxUpper = arrayExistingUpper
	}
	if err := checkArrayShape(dims, lbounds, len(a.Elements)+1, maxUpper); err != nil {
		return Value{}, err
	}
	elements := make([]Value, 0, len(a.Elements)+1)
	if atEnd {
		elements = append(elements, a.Elements...)
		elements = append(elements, elem)
	} else {
		elements = append(elements, elem)
		elements = append(elements, a.Elements...)
	}
	return arrayValueOf(&ArrayVal{Dims: dims, Lbounds: lbounds, Elements: elements}), nil
}

// arrayCatValues is array_cat (array-functions.md §3.2): identity-aware concatenation along the
// outer dimension. NULL/empty is the identity (both NULL → NULL). Same dimensionality concatenates
// if the inner dims AND inner lower bounds match (PG array_cat compares both); an off-by-one
// dimensionality appends/prepends the lower one as an outer slice when its dims and lower bounds
// equal the other's inner ones; any other pairing — or an inner mismatch — is 2202E. The flattened
// element list is always a ++ b (row-major, outer-first); the result lower bounds come from the
// higher-dim operand (the outer lower bound of the lower-dim operand is irrelevant). The grown
// outer dimension must keep `lb + len` within an i32 (checkArrayShape: 54000).
func arrayCatValues(a, b Value) (Value, error) {
	if a.kind == ValNull && b.kind == ValNull {
		return NullValue(), nil
	}
	if a.kind == ValNull {
		return b, nil
	}
	if b.kind == ValNull {
		return a, nil
	}
	av, bv := a.arrayVal(), b.arrayVal()
	if av.Ndim() == 0 {
		return b, nil
	}
	if bv.Ndim() == 0 {
		return a, nil
	}
	mismatch := func() error { return newError(ArraySubscriptError, "cannot concatenate incompatible arrays") }
	na, nb := av.Ndim(), bv.Ndim()
	var dims []int
	var lbounds []int32
	switch {
	case na == nb:
		if !equalInts(av.Dims[1:], bv.Dims[1:]) || !int32SliceEqual(av.Lbounds[1:], bv.Lbounds[1:]) {
			return Value{}, mismatch()
		}
		dims, lbounds = cloneInts(av.Dims), cloneI32(av.Lbounds)
		dims[0] = av.Dims[0] + bv.Dims[0]
	case na == nb+1:
		if !equalInts(av.Dims[1:], bv.Dims) || !int32SliceEqual(av.Lbounds[1:], bv.Lbounds) {
			return Value{}, mismatch()
		}
		dims, lbounds = cloneInts(av.Dims), cloneI32(av.Lbounds)
		dims[0] = av.Dims[0] + 1
	case nb == na+1:
		if !equalInts(bv.Dims[1:], av.Dims) || !int32SliceEqual(bv.Lbounds[1:], av.Lbounds) {
			return Value{}, mismatch()
		}
		dims, lbounds = cloneInts(bv.Dims), cloneI32(bv.Lbounds)
		dims[0] = bv.Dims[0] + 1
	default:
		return Value{}, mismatch()
	}
	n := len(av.Elements) + len(bv.Elements)
	if err := checkArrayShape(dims, lbounds, n, arrayNewUpper); err != nil {
		return Value{}, err
	}
	elements := make([]Value, 0, n)
	elements = append(elements, av.Elements...)
	elements = append(elements, bv.Elements...)
	return arrayValueOf(&ArrayVal{Dims: dims, Lbounds: lbounds, Elements: elements}), nil
}

// cloneInts / cloneI32 / equalInts are small slice helpers for the array builders.
func cloneInts(s []int) []int {
	out := make([]int, len(s))
	copy(out, s)
	return out
}

func cloneI32(s []int32) []int32 {
	out := make([]int32, len(s))
	copy(out, s)
	return out
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// evalSubscript evaluates an array subscript `base[..][..]` (spec/design/array.md §6). A NULL array
// or any NULL subscript bound yields NULL; element access returns the element (or NULL), slice
// access a (renumbered) sub-array.
func evalSubscript(e *rExpr, row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	base, err := e.operand.eval(row, env, m)
	if err != nil {
		return Value{}, err
	}
	if base.kind == ValNull {
		return NullValue(), nil
	}
	if base.kind != ValArray {
		panic(fmt.Sprintf("subscript on a non-array value: %v", base.kind))
	}
	a := base.arrayVal()
	if e.isSlice {
		// Per-dimension (lower, upper); a scalar index i becomes 1:i (PG), an omitted bound defers
		// to the array's own bound. Every bound is evaluated, then a NULL one → NULL (as PG; a NULL
		// array alone skips them). A nil lo/hi means "defer to the array bound".
		los := make([]*int64, len(e.subs))
		his := make([]*int64, len(e.subs))
		anyNull := false
		for i, sp := range e.subs {
			if !sp.isSlice {
				v, err := sp.index.eval(row, env, m)
				if err != nil {
					return Value{}, err
				}
				anyNull = anyNull || v.kind == ValNull
				one := int64(1)
				iv := v.num
				los[i] = &one // scalar i → 1:i
				his[i] = &iv
			} else {
				lo, loNull, err := evalOptBound(sp.lower, row, env, m)
				if err != nil {
					return Value{}, err
				}
				hi, hiNull, err := evalOptBound(sp.upper, row, env, m)
				if err != nil {
					return Value{}, err
				}
				anyNull = anyNull || loNull || hiNull
				los[i] = lo
				his[i] = hi
			}
		}
		if anyNull {
			return NullValue(), nil
		}
		return arrayGetSlice(a, los, his), nil
	}
	// Element access: every spec is an index, each evaluated before a NULL one yields NULL.
	idxs := make([]int64, len(e.subs))
	anyNull := false
	for i, sp := range e.subs {
		v, err := sp.index.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		anyNull = anyNull || v.kind == ValNull
		idxs[i] = v.num
	}
	if anyNull {
		return NullValue(), nil
	}
	return arrayGetElement(a, idxs), nil
}

// evalOptBound evaluates an optional slice-bound expression: nil expr → (nil, false); a NULL value →
// (nil, true); an integer → (&i, false).
func evalOptBound(e *rExpr, row storedRow, env *evalEnv, m *costMeter) (*int64, bool, error) {
	if e == nil {
		return nil, false, nil
	}
	v, err := e.eval(row, env, m)
	if err != nil {
		return nil, false, err
	}
	if v.kind == ValNull {
		return nil, true, nil
	}
	iv := v.num
	return &iv, false, nil
}

// arrayGetElement reads a single array element by idxs (1-based per dimension, using the value's
// lower bounds) — spec/design/array.md §6. NULL when the subscript count ≠ ndim or any index is out
// of range.
func arrayGetElement(a *ArrayVal, idxs []int64) Value {
	if len(idxs) != a.Ndim() || len(a.Elements) == 0 {
		return NullValue()
	}
	flat := 0
	stride := 1
	for d := a.Ndim() - 1; d >= 0; d-- {
		lb := int64(a.Lbounds[d])
		ub := a.Ubound(d)
		if idxs[d] < lb || idxs[d] > ub {
			return NullValue()
		}
		flat += int(idxs[d]-lb) * stride
		stride *= a.Dims[d]
	}
	return a.Elements[flat]
}

// arrayGetSlice reads an array slice (spec/design/array.md §6): per-dimension requested (lower,
// upper) bounds (nil defers to the value's own bound), clamped to each dimension's [lb,ub]. Too many
// subscripts, an empty source, or any empty clamped dimension yields the empty array; fewer
// subscripts than ndim leave the trailing dimensions at their full range. The result is renumbered
// to lower bound 1 on every dimension (PG array_get_slice).
func arrayGetSlice(a *ArrayVal, los, his []*int64) Value {
	ndim := a.Ndim()
	if len(los) > ndim || ndim == 0 {
		return arrayValueOf(emptyArray())
	}
	newDims := make([]int, ndim)
	starts := make([]int, ndim) // source 0-based start per dimension
	for d := 0; d < ndim; d++ {
		lb := int64(a.Lbounds[d])
		ub := a.Ubound(d)
		reqLo, reqHi := lb, ub
		if d < len(los) {
			if los[d] != nil {
				reqLo = *los[d]
			}
			if his[d] != nil {
				reqHi = *his[d]
			}
		}
		lo := reqLo
		if lo < lb {
			lo = lb
		}
		hi := reqHi
		if hi > ub {
			hi = ub
		}
		if lo > hi {
			return arrayValueOf(emptyArray()) // any empty dimension → empty slice
		}
		newDims[d] = int(hi - lo + 1)
		starts[d] = int(lo - lb)
	}
	// Row-major strides over the SOURCE array.
	strides := make([]int, ndim)
	strides[ndim-1] = 1
	for d := ndim - 2; d >= 0; d-- {
		strides[d] = strides[d+1] * a.Dims[d+1]
	}
	total := 1
	for _, d := range newDims {
		total *= d
	}
	elements := make([]Value, 0, total)
	counter := make([]int, ndim)
	for range total {
		flat := 0
		for d := 0; d < ndim; d++ {
			flat += (starts[d] + counter[d]) * strides[d]
		}
		elements = append(elements, a.Elements[flat])
		for d := ndim - 1; d >= 0; d-- {
			counter[d]++
			if counter[d] < newDims[d] {
				break
			}
			counter[d] = 0
		}
	}
	lbounds := make([]int32, ndim)
	for d := range lbounds {
		lbounds[d] = 1
	}
	return arrayValueOf(&ArrayVal{Dims: newDims, Lbounds: lbounds, Elements: elements})
}

// commonType is the common type of two operand types at one unification position — a set-operation
// or VALUES output column, a CASE result arm, a COALESCE / GREATEST / LEAST argument
// (spec/design/grammar.md §25 "Column types"). The ONE pairwise rule every unifying construct folds,
// so they cannot drift:
//
//   - a NULL-typed side takes the other side's type;
//   - two different built-in scalars unify by PostgreSQL's select_common_type over the registered
//     categories, preferred flags and implicit casts (commonBuiltinScalar, builtin-registration.md
//     D9): integer widths promote to the widest, integer with decimal → decimal, f32 with f64 → f64,
//     bpchar with text → the first; float never meets int/decimal (no implicit cast);
//   - two arrays unify element-wise when the elements differ only in integer width (a value no-op —
//     every integer is one i64); any other element difference fails;
//   - two anonymous records (ROW(…) results) of the same arity unify field-wise by the same
//     integer-width rule (spec/design/composite.md §13);
//   - otherwise the two types must be IDENTICAL (structural equality: same element for an array or
//     range, same named composite or same anonymous shape) — identical types ALWAYS unify, whatever
//     the family (json, jsonb, jsonpath, date, interval, ranges, composites, …).
//
// ok=false is the caller's 42804. Only the int→decimal and f32→f64 widenings change a value; the
// callers apply them.
func commonType(a, b resolvedType) (resolvedType, bool) {
	switch {
	case a.kind == rtNull:
		return b, true
	case b.kind == rtNull:
		return a, true
	case a.kind == rtArray && b.kind == rtArray:
		elem, ok := commonArrayElement(*a.elem, *b.elem)
		if !ok {
			return resolvedType{}, false
		}
		return resolvedType{kind: rtArray, elem: &elem}, true
	case isAnonymousRecord(a) && isAnonymousRecord(b):
		return commonRecord(a, b)
	case resolvedTypeEqual(a, b):
		return a, true
	}
	sa, okA := resolvedToScalar(a)
	sb, okB := resolvedToScalar(b)
	if !okA || !okB {
		return resolvedType{}, false
	}
	st, ok := commonBuiltinScalar(sa, sb)
	if !ok {
		return resolvedType{}, false
	}
	return resolvedTypeOf(st), true
}

// commonBuiltinScalar is PostgreSQL's select_common_type over two built-in scalar types
// (builtin-registration.md D9), read from the registered data — scalars.toml's categories and
// preferred flags and casts.toml's implicit casts — not from a per-pair rule: types of different
// categories do not unify; the second becomes the candidate when the first is not preferred and an
// implicit cast reaches it one way only; the other must then reach the candidate. So integer widths
// promote to the widest, an integer with a decimal is decimal, f32 with f64 is f64, bpchar with text
// is the first (implicit both ways, bpchar.md §5), and int with float (no cast) does not unify.
func commonBuiltinScalar(a, b scalarType) (scalarType, bool) {
	if a == b {
		return a, true
	}
	catA, prefA := scalarCategory(a)
	if catB, _ := scalarCategory(b); catA != catB {
		return 0, false
	}
	cand, other := a, b
	if !prefA && builtinImplicitCast(a, b) && !builtinImplicitCast(b, a) {
		cand, other = b, a
	}
	if !builtinImplicitCast(other, cand) {
		return 0, false
	}
	return cand, true
}

// builtinImplicit holds casts.toml's implicit casts by (source, target) scalar code.
var builtinImplicit = func() map[[2]scalarType]bool {
	m := map[[2]scalarType]bool{}
	for _, row := range castRows {
		if row.Context != CastImplicit {
			continue
		}
		from, ok1 := scalarTypeFromName(row.From)
		to, ok2 := scalarTypeFromName(row.To)
		if !ok1 || !ok2 {
			panic("casts.toml names an unknown type: " + row.From + " -> " + row.To)
		}
		m[[2]scalarType{from, to}] = true
	}
	return m
}()

// builtinImplicitCast reports a casts.toml implicit cast from a to b.
func builtinImplicitCast(a, b scalarType) bool {
	return builtinImplicit[[2]scalarType{a, b}]
}

// commonArrayElement is the common element type of two arrays (commonType's array arm): integer
// widths promote (a value no-op), anything else must be identical. An element-wise int→decimal or
// f32→f64 widening would have to rewrite every element, so it is not unified (a deferred narrowing —
// grammar.md §25).
func commonArrayElement(x, y resolvedType) (resolvedType, bool) {
	switch {
	case x.kind == rtInt && y.kind == rtInt:
		return resolvedType{kind: rtInt, intTy: promote(x, y)}, true
	case x.kind == rtArray && y.kind == rtArray:
		elem, ok := commonArrayElement(*x.elem, *y.elem)
		if !ok {
			return resolvedType{}, false
		}
		return resolvedType{kind: rtArray, elem: &elem}, true
	case isAnonymousRecord(x) && isAnonymousRecord(y):
		return commonRecord(x, y)
	case resolvedTypeEqual(x, y):
		return x, true
	default:
		return resolvedType{}, false
	}
}

// isAnonymousRecord reports whether t is an anonymous record (a ROW(…) result's type).
func isAnonymousRecord(t resolvedType) bool {
	return t.kind == rtComposite && t.comp != nil && !t.comp.named
}

// commonRecord is the common type of two anonymous records (spec/design/composite.md §13): the same
// arity and field names, each field pair unified by the array-element rule — integer widths promote
// (a value no-op), anything else must be identical.
func commonRecord(x, y resolvedType) (resolvedType, bool) {
	if len(x.comp.fields) != len(y.comp.fields) {
		return resolvedType{}, false
	}
	fields := make([]compositeRField, len(x.comp.fields))
	for i, xf := range x.comp.fields {
		yf := y.comp.fields[i]
		if xf.name != yf.name {
			return resolvedType{}, false
		}
		ft, ok := commonArrayElement(xf.ty, yf.ty)
		if !ok {
			return resolvedType{}, false
		}
		fields[i] = compositeRField{name: xf.name, ty: ft}
	}
	return resolvedType{kind: rtComposite, comp: &compositeRType{fields: fields}}, true
}

// mismatchLocation is the location of the expression a failed type unification names
// (spec/design/error-fields.md §10.2): PostgreSQL's select_common_type scans the expressions in order
// and reports the first whose type does not unify with those before it. unifies is the unifier that
// failed, run over each prefix; exprs is in PostgreSQL's scan order.
func mismatchLocation(types []resolvedType, exprs []exprNode, unifies func([]resolvedType) bool) srcPos {
	for i := 1; i < len(types); i++ {
		if !unifies(types[:i+1]) {
			return exprLocation(exprs[i])
		}
	}
	return 0
}

// caseTypesUnify reports whether unifyCaseTypes accepts types.
func caseTypesUnify(types []resolvedType) bool {
	_, err := unifyCaseTypes(types, "")
	return err == nil
}

// arrayElementTypesUnify reports whether unifyArrayElementTypes accepts types.
func arrayElementTypesUnify(types []resolvedType) bool {
	_, err := unifyArrayElementTypes(types)
	return err == nil
}

// unifyCaseTypes unifies a CASE's result-arm types — or a COALESCE's (grammar.md §51) or
// GREATEST/LEAST's (§52) argument types — into one common type by folding commonType; NULL-typed
// arms are skipped, an all-NULL list is text (PostgreSQL's unknown rule), and a pair with no common
// type is 42804 with the caller's form-specific mismatch message.
func unifyCaseTypes(arms []resolvedType, mismatch string) (resolvedType, error) {
	var acc resolvedType
	have := false
	for _, t := range arms {
		if t.kind == rtNull {
			continue
		}
		if !have {
			acc, have = t, true
			continue
		}
		u, ok := commonType(acc, t)
		if !ok {
			return resolvedType{}, typeError(mismatch)
		}
		acc = u
	}
	if !have {
		return resolvedType{kind: rtText}, nil
	}
	return acc, nil
}

// coerceCase coerces a CASE arm's value to the unified result type. The only runtime coercion
// needed is widening an integer result to decimal when the unified type is decimal — integer-width
// unification needs none (all integers are i64), and an all-NULL CASE is text but every arm
// evaluates to NULL anyway.
func coerceCase(v Value, toDecimal bool) Value {
	if toDecimal && v.kind == ValInt {
		return DecimalValue(decimalFromInt64(v.num))
	}
	return v
}

// narrowAssignedConst narrows an integer constant assigned to a narrower integer column when the
// statement is resolved (types.md §6): PostgreSQL's assignment cast of a constant, folded when the
// statement is planned, so a value that does not fit is 22003 even when no row is stored. Any other
// value is unchanged; the store coerces it per row.
func narrowAssignedConst(node *rExpr, ty resolvedType, target scalarType, e exprNode) (*rExpr, resolvedType, error) {
	if node.kind != reConstInt || ty.kind != rtInt || !target.IsInteger() || target.Rank() >= ty.intTy.Rank() {
		return node, ty, nil
	}
	if !target.InRange(node.cInt) {
		return nil, resolvedType{}, positionError(overflowErr(target), exprLocation(e))
	}
	return node, resolvedType{kind: rtInt, intTy: target}, nil
}

// requireAssignable applies the authoritative scalar storage-assignment predicate. UPDATE and
// ON CONFLICT DO UPDATE therefore use the same family gate as INSERT ... SELECT and expression
// defaults; storeValue performs the value coercion after evaluation.
func requireAssignable(t resolvedType, colTy scalarType, col string) error {
	if !assignableTo(t, colTy) {
		return assignmentError("cannot assign a value to column " + col + " of type " + colTy.CanonicalName())
	}
	return nil
}

// resolveScalarAssign resolves a scalar column's UPDATE / ON CONFLICT DO UPDATE value against the
// column's type and applies the assignability gate. A bare string literal assigned to a float
// column adapts through float's input parse at resolve (float.md §4) — the same adaptation INSERT
// VALUES applies at store. Only a *literal* adapts: a text-typed expression stays text and fails
// the gate (42804).
func resolveScalarAssign(s *scope, e exprNode, colTy scalarType, col string, params *paramTypes) (*rExpr, error) {
	if colTy.IsFloat() && e.Kind == exprLiteral && e.Literal.Kind == literalText {
		node, _, err := coerceStringLiteral(e.Literal.Str, colTy, typmod{}, s.catalog.inputZone())
		if err != nil {
			return nil, positionError(err, exprLocation(e))
		}
		return node, nil
	}
	src, ty, err := resolve(s, e, &colTy, &aggCtx{collecting: false}, params)
	if err != nil {
		return nil, err
	}
	if src, ty, err = narrowAssignedConst(src, ty, colTy, e); err != nil {
		return nil, err
	}
	// A host value stores through a registered assignment or implicit cast (host-types.md §5.2).
	src, ty, _ = hostAssignToScalar(s, src, ty, colTy, params)
	if err := requireAssignable(ty, colTy, col); err != nil {
		return nil, positionError(err, exprLocation(e))
	}
	// An assigned value folds like any other expression (planner.md §3.7).
	return foldConstants(s, src), nil
}

// resolveTypeAndTypmod resolves a column-definition or CAST target type name + optional type
// modifier. All canonical names and aliases (including boolean/bool and numeric/decimal/dec)
// resolve here; a genuinely unknown name is a 42704. A type modifier is meaningful only for
// decimal (validated to numeric(p,s) — 22023); on any other type it is 0A000 (varchar(n) and
// other parameterized types are deferred — spec/design/grammar.md §14). Type-specific narrowings
// (a text/boolean/decimal PRIMARY KEY, a CAST to text/boolean) are enforced at the call site.
// maxVarcharLen is PostgreSQL's varchar(n) ceiling (spec/design/types.md §15); stored on disk
// as a u32.
const maxVarcharLen uint64 = 10485760

// resolveTypeAndTypmod resolves a scalar type name + optional type modifier, returning the type and
// its typmod: the decimal numeric(p,s) (decimal) or the varchar(n) max length (text —
// spec/design/types.md §15). At most one part is ever set (each belongs to its own types); a typmod
// on any other type is 0A000 (a datetime's precision and an interval's qualifier are its codec's —
// builtin-registration.md §3.6 item 5).
func resolveTypeAndTypmod(name string, tm *typeMod) (scalarType, typmod, error) {
	ty, ok := scalarTypeFromName(name)
	if !ok {
		return 0, typmod{}, newError(UndefinedObject, "type does not exist: "+name)
	}
	if tm == nil {
		return ty, typmod{}, nil
	}
	args, err := tm.integerArgs()
	if err != nil {
		return 0, typmod{}, err
	}
	if ty.IsDecimal() {
		d, err := validateDecimalTypmod(args)
		if err != nil {
			return 0, typmod{}, err
		}
		return ty, typmod{Decimal: d}, nil
	}
	if ty.IsTextLike() {
		// varchar(n) and char(n) share the length typmod (types.md §15, bpchar.md §1).
		kind := "varchar"
		if ty.IsBpchar() {
			kind = "char"
		}
		vl, err := validateLengthTypmod(args, kind)
		if err != nil {
			return 0, typmod{}, err
		}
		return ty, typmod{VarcharLen: vl}, nil
	}
	return 0, typmod{}, newError(FeatureNotSupported,
		"a type modifier is not supported for type "+ty.CanonicalName())
}

// arrayElementTypmod is the element typmod of an array declaration elem[] written with tm
// (spec/design/array.md §13): a scalar element's typmod, validated exactly as the scalar's (22023;
// 0A000 on a scalar that takes none); a typmod on a composite or enum element is 0A000.
func arrayElementTypmod(elem dataType, tm *typeMod) (typmod, error) {
	if tm == nil {
		return typmod{}, nil
	}
	if s, ok := elem.AsScalar(); ok {
		_, etm, err := resolveTypeAndTypmod(s.CanonicalName(), tm)
		return etm, err
	}
	if elem.hostPath() && elem.Host.preloaded() {
		// A built-in with no scalar member (time(p)[]): its codec's rule.
		return elem.Host.entry.declTypmod(tm)
	}
	return typmod{}, newError(FeatureNotSupported, "a type modifier is not supported for type "+elem.CanonicalName())
}

// validateTemporalTypmod validates a timestamp(p) / timestamptz(p) / interval type modifier
// (spec/design/timestamp.md §8, interval.md §6.1). A precision above 6 is reduced to 6, as
// PostgreSQL does (it also warns; jed has no warning channel). A second modifier
// (`timestamp(3, 1)`) is 42601, as is a negative precision (PostgreSQL's dedicated TIMESTAMP '('
// Iconst ')' / interval productions take no sign). The parser attaches a field qualifier only to
// interval.
func validateTemporalTypmod(args []int64, fields uint8) (*temporalTypmod, error) {
	if err := rejectNegativeTypmod(args); err != nil {
		return nil, err
	}
	if len(args) > 1 {
		return nil, newError(SyntaxError, "a timestamp or interval takes at most one precision")
	}
	out := temporalTypmod{Fields: fields, Precision: noTemporalPrecision}
	if len(args) != 0 {
		p := args[0]
		if p > maxTimestampPrecision {
			p = maxTimestampPrecision
		}
		out.Precision = uint8(p)
	}
	return &out, nil
}

// validateLengthTypmod validates a length type modifier for varchar or char (kind names it in the
// message, as PostgreSQL does): 1 <= n <= 10485760, else 22023; a second modifier is 42601.
func validateLengthTypmod(args []int64, kind string) (*uint32, error) {
	if err := rejectNegativeTypmod(args); err != nil {
		return nil, err
	}
	if len(args) != 1 {
		return nil, newError(SyntaxError, kind+" takes exactly one type modifier (a length)")
	}
	n := args[0]
	if n < 1 {
		return nil, newError(InvalidParameterValue, "length for type "+kind+" must be at least 1")
	}
	if n > int64(maxVarcharLen) {
		return nil, newError(InvalidParameterValue,
			fmt.Sprintf("length for type %s cannot exceed %d", kind, maxVarcharLen))
	}
	v := uint32(n)
	return &v, nil
}

// rejectNegativeTypmod: a negative modifier is the numeric typmod's alone (grammar.md §14); on any
// other type it is the syntax error PostgreSQL's unsigned Iconst productions raise.
func rejectNegativeTypmod(args []int64) error {
	for _, arg := range args {
		if arg < 0 {
			return newError(SyntaxError, `syntax error at or near "-"`)
		}
	}
	return nil
}

// validateDecimalTypmod validates a decimal numeric(p[,s]) type modifier: 1 <= p <= 1000 and
// -1000 <= s <= 1000, independently (PostgreSQL 15+); else trap 22023 with PostgreSQL's message
// (spec/design/decimal.md §2). numeric(p) means scale 0.
func validateDecimalTypmod(args []int64) (*decimalTypmod, error) {
	if len(args) == 0 || len(args) > 2 {
		return nil, newError(SyntaxError, "a numeric type takes at most a precision and a scale")
	}
	p := args[0]
	if p < 1 || p > maxPrecision {
		return nil, newError(InvalidParameterValue,
			fmt.Sprintf("NUMERIC precision %d must be between 1 and %d", p, maxPrecision))
	}
	var s int64
	if len(args) == 2 {
		s = args[1]
	}
	if s < -maxPrecision || s > maxPrecision {
		return nil, newError(InvalidParameterValue,
			fmt.Sprintf("NUMERIC scale %d must be between %d and %d", s, -maxPrecision, maxPrecision))
	}
	return &decimalTypmod{Precision: uint16(p), Scale: int16(s)}, nil
}

func overflowErr(ty scalarType) error {
	return newError(NumericValueOutOfRange, "value out of range for type "+ty.CanonicalName()).withDataType(ty.CanonicalName())
}

func typeError(msg string) error { return newError(DatatypeMismatch, msg) }

// assignmentError is a 42804 for a value of the wrong type for its column or default, with
// PostgreSQL's assignment hint (spec/design/error-fields.md §11.7).
func assignmentError(msg string) error {
	return newError(DatatypeMismatch, msg).hinted(hintAssignmentMismatch)
}

// eval evaluates against a row, accruing cost into m, and returns a Value (a boolean for
// comparisons / connectives). Arithmetic traps 22003 on overflow and 22012 on a zero
// divisor; NULL propagates through arithmetic; the connectives are Kleene; IS NULL is
// always definite.
//
// Cost: each INTERIOR node charges operator_eval once, pre-order (the node, then its
// operands LHS-before-RHS); leaf nodes (column/constants) charge nothing. Operands are
// evaluated eagerly except where cost.md §3 sanctions a short-circuit (AND / OR, CASE,
// COALESCE), whose fixed left-to-right rule makes the skipped work deterministic.
// evalDateConvert evaluates a cross-family datetime cast (timezones.md §9.3) — or a runtime
// text → datetime cast (date.md §6, types.md §5) — of the non-NULL value v to `to`
// (Timestamp/Timestamptz/Date). The casts crossing the timestamptz boundary consult the session
// zone (charging timezone); the others are zone-free. ±infinity maps to the target's own sentinel.
// The (source, to) pair is guaranteed by the resolver: cross-family datetime, or text → datetime.
func evalDateConvert(v Value, to ValueKind, env *evalEnv, m *costMeter) (Value, error) {
	const microsPerDay int64 = 86_400 * 1_000_000
	microsToDate := func(mc int64) Value {
		switch mc {
		case posInfinity:
			return DateValue(datePosInfinity)
		case negInfinity:
			return DateValue(dateNegInfinity)
		default:
			return DateValue(int32(floorDiv(mc, microsPerDay)))
		}
	}
	isInf := func(mc int64) bool { return mc == posInfinity || mc == negInfinity }
	// A bpchar source reads its padded string, as a text one (bpchar.md §6).
	if v.kind == ValBpchar {
		v = TextValue(v.str())
	}
	zoneCharge := func() (zoneRef, error) {
		zr := env.exec.session.timeZone
		m.Charge(costs.Timezone)
		if err := m.Guard(); err != nil {
			return zoneRef{}, err
		}
		return zr, nil
	}
	switch {
	case v.kind == ValText && to == ValDate:
		// The runtime text → date cast (date.md §6): the per-row string runs the SAME parseDate
		// the literal form folds at resolve — 22007 malformed / 22008 out of range, per row.
		// Zone-free (no timezone charge; the node's operator_eval meters it) — EXCEPT a
		// clock-relative special ('today'/'now'/…), which names the statement-clock day in the
		// session zone (a zone consult, charging timezone) — the reason this cast is STABLE.
		if off, epoch, ok := dateClockSpecial(v.str()); ok {
			if epoch {
				return DateValue(0), nil
			}
			return dateClockValue(env.exec, env.rng, m, int64(off))
		}
		d, err := parseDate(v.str())
		if err != nil {
			return Value{}, err
		}
		return DateValue(d), nil
	case v.kind == ValText && to == ValTimestamp:
		// text → timestamp (types.md §5): the literal's parseTimestamp per row — an offset is
		// validated and ignored; 22007 malformed / 22008 out of range. Zone-free.
		mc, err := parseTimestamp(v.str())
		if err != nil {
			return Value{}, err
		}
		return TimestampValue(mc), nil
	case v.kind == ValText && to == ValTimestamptz:
		// text → timestamptz (types.md §5): an explicit offset (or ±infinity) fixes the instant;
		// an offset-less wall clock is read in the SESSION zone, as PostgreSQL's timestamptz_in
		// does (charging timezone; DST gap/overlap as the timestamp → timestamptz cast).
		mc, local, err := parseTimestamptzInput(v.str())
		if err != nil {
			return Value{}, err
		}
		if !local {
			return TimestamptzValue(mc), nil
		}
		zr, err := zoneCharge()
		if err != nil {
			return Value{}, err
		}
		inst, ok := localToInstantMicros(zr, mc)
		if !ok {
			return Value{}, errZoneShiftOutOfRange()
		}
		return TimestamptzValue(inst), nil
	case v.kind == ValTimestamp && to == ValDate:
		return microsToDate(v.num), nil
	case v.kind == ValDate && to == ValTimestamp:
		// Midnight; a date past the timestamp range traps 22008.
		mid, err := dateMidnightMicros(int32(v.num))
		if err != nil {
			return Value{}, err
		}
		return TimestampValue(mid), nil
	case v.kind == ValTimestamptz && to == ValTimestamp:
		if isInf(v.num) {
			return TimestampValue(v.num), nil
		}
		zr, err := zoneCharge()
		if err != nil {
			return Value{}, err
		}
		local, ok := instantToLocalMicros(zr, v.num)
		if !ok {
			return Value{}, errZoneShiftOutOfRange()
		}
		return TimestampValue(local), nil
	case v.kind == ValTimestamp && to == ValTimestamptz:
		if isInf(v.num) {
			return TimestamptzValue(v.num), nil
		}
		zr, err := zoneCharge()
		if err != nil {
			return Value{}, err
		}
		inst, ok := localToInstantMicros(zr, v.num)
		if !ok {
			return Value{}, errZoneShiftOutOfRange()
		}
		return TimestamptzValue(inst), nil
	case v.kind == ValTimestamptz && to == ValDate:
		if isInf(v.num) {
			return microsToDate(v.num), nil
		}
		zr, err := zoneCharge()
		if err != nil {
			return Value{}, err
		}
		local, ok := instantToLocalMicros(zr, v.num)
		if !ok {
			return Value{}, errZoneShiftOutOfRange()
		}
		return microsToDate(local), nil
	case v.kind == ValDate && to == ValTimestamptz:
		mid, err := dateMidnightMicros(int32(v.num))
		if err != nil {
			return Value{}, err
		}
		if isInf(mid) {
			return TimestamptzValue(mid), nil
		}
		zr, err := zoneCharge()
		if err != nil {
			return Value{}, err
		}
		inst, ok := localToInstantMicros(zr, mid)
		if !ok {
			return Value{}, errZoneShiftOutOfRange()
		}
		return TimestamptzValue(inst), nil
	case v.kind == ValText && to == ValTime:
		// text → time (time.md §7): the literal's parseTime per row (22007/22008). Zone-free.
		t, err := parseTime(v.str())
		if err != nil {
			return Value{}, err
		}
		return TimeValue(t), nil
	case v.kind == ValTimestamp && to == ValTime:
		// timestamp → time: the wall clock's time of day; ±infinity is NULL (PG timestamp_time).
		if isInf(v.num) {
			return NullValue(), nil
		}
		return TimeValue(timeOfDay(v.num)), nil
	case v.kind == ValTimestamptz && to == ValTime:
		// timestamptz → time: the session-zone wall clock's time of day; ±infinity is NULL.
		if isInf(v.num) {
			return NullValue(), nil
		}
		zr, err := zoneCharge()
		if err != nil {
			return Value{}, err
		}
		local, ok := instantToLocalMicros(zr, v.num)
		if !ok {
			return Value{}, errZoneShiftOutOfRange()
		}
		return TimeValue(timeOfDay(local)), nil
	case v.kind == ValInterval && to == ValTime:
		// interval → time: the micros field modulo a day (floor); months and days ignored.
		return TimeValue(floorMod(v.interval().Micros, microsPerDay)), nil
	case v.kind == ValTime && to == ValInterval:
		// time → interval: the span since midnight.
		return IntervalValue(Interval{Micros: v.num}), nil
	default:
		panic("resolver restricts DateConvert to cross-family datetime casts and text → datetime")
	}
}

// dateClockValue computes a clock-relative date (date.md §6): the TRANSACTION clock's day in the
// SESSION zone, shifted by offsetDays ('today'/'now' 0, 'tomorrow' +1, 'yesterday' −1). STABLE —
// the transaction clock is read once per transaction and reused (entropy.md §1), so every row,
// statement and clock-relative literal in a transaction see the same day. The zone consultation charges one
// timezone unit, like every session-zone consumer (timezones.md §10); the caller's node charges
// its own operator_eval. Shared by the reDateClock eval, the runtime text→date cast's special
// path, and the INSERT VALUES literal-adaptation site (dml.go — env-less, hence the split args).
func dateClockValue(exec *engine, rng *stmtRng, m *costMeter, offsetDays int64) (Value, error) {
	const microsPerDay int64 = 86_400 * 1_000_000
	zr := exec.session.timeZone
	m.Charge(costs.Timezone)
	if err := m.Guard(); err != nil {
		return Value{}, err
	}
	clock := rng.transactionClockMicros(exec.session.env)
	// An injected extreme clock can shift past the timestamp range: 22008, like the day bound.
	local, ok := instantToLocalMicros(zr, clock)
	if !ok {
		return Value{}, errZoneShiftOutOfRange()
	}
	days := floorDiv(local, microsPerDay) + offsetDays
	if days < dateMinFinite || days > dateMaxFinite {
		// Unreachable from a real clock; an injected extreme clock still traps deterministically.
		return Value{}, newError(DatetimeFieldOverflow, "date out of range")
	}
	return DateValue(int32(days)), nil
}

// evalFilter evaluates a predicate in a filter context — WHERE, ON, HAVING, a partial index's
// WHERE, ON CONFLICT … WHERE — and reports whether it keeps the row (it is TRUE). The top-level AND
// chain stops at the first conjunct that is not TRUE (FALSE or NULL: the predicate can no longer be
// TRUE), PostgreSQL's qual-list rule; each AND node charges on entry as in eval, and every other
// node evaluates as a value (spec/design/cost.md §3).
func (e *rExpr) evalFilter(row storedRow, env *evalEnv, m *costMeter) (bool, error) {
	if e.kind != reAnd {
		v, err := e.eval(row, env, m)
		return v.isTrue(), err
	}
	if err := m.Guard(); err != nil {
		return false, err
	}
	m.Charge(operatorCost("and"))
	keep, err := e.lhs.evalFilter(row, env, m)
	if err != nil || !keep {
		return false, err
	}
	return e.rhs.evalFilter(row, env, m)
}

// evalUnmetered evaluates e as unmetered work on a scratch meter: an ordered-set or hypothetical-set
// direct argument at finalize, or a GIN / GiST query operand when its terms are extracted. An
// uncorrelated subquery in e that runs there on first use still charges its cost to the statement
// meter m (cost.md "Subqueries").
func (e *rExpr) evalUnmetered(row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	scratch := env.exec.session.scratchMeter()
	v, err := e.eval(row, env, scratch)
	m.chargeNested(scratch.nested)
	return v, err
}

func (e *rExpr) eval(row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	// Enforce the cost ceiling before evaluating this node (CLAUDE.md §13). eval recurses once
	// per expression node, so guarding here bounds a pathological expression to ~O(1) overshoot;
	// it is a no-op when no ceiling is set (spec/design/cost.md §6).
	if err := m.Guard(); err != nil {
		return Value{}, err
	}
	switch e.kind {
	case reColumn:
		// A deferred large value the static touched set missed resolves ON TOUCH — the B4
		// demand-fault backstop (bplus-reshape.md §5): deterministic rows, never a NULL-fold;
		// deliberately unmetered (§6).
		if v := row[e.index]; v.kind == valUnfetched {
			return resolveUnfetchedSelf(v.unfetched())
		}
		return row[e.index], nil
	case reOuterColumn:
		// A correlated reference: column `index` of the enclosing row `level` hops out (§26),
		// with the same demand-fault backstop as reColumn.
		if v := env.outer[len(env.outer)-e.level][e.index]; v.kind == valUnfetched {
			return resolveUnfetchedSelf(v.unfetched())
		}
		return env.outer[len(env.outer)-e.level][e.index], nil
	case reParam:
		// The supplied value, already coerced to its inferred type by bindParams before
		// execution (spec/design/api.md §5).
		return env.params[e.index], nil
	case reRow:
		// A ROW(...) constructor — one operator_eval, then build the composite from the evaluated
		// fields (spec/design/composite.md §1, cost.md §9).
		m.Charge(costs.OperatorEval)
		vals := make([]Value, len(e.sargs))
		for i, f := range e.sargs {
			v, err := f.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			vals[i] = v
		}
		return CompositeValue(vals), nil
	case reArray:
		// An ARRAY[...] constructor — one operator_eval. A `nested` constructor stacks its
		// sub-arrays into one higher dimension (spec/design/array.md §4); otherwise a flat 1-D array.
		m.Charge(costs.OperatorEval)
		if err := checkArraySize(len(e.sargs)); err != nil {
			return Value{}, err
		}
		elems := make([]Value, len(e.sargs))
		for i, el := range e.sargs {
			v, err := el.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			elems[i] = v
		}
		var out Value
		if e.nested {
			var err error
			if out, err = buildNestedArray(elems); err != nil {
				return Value{}, err
			}
		} else {
			if e.caseDecimal {
				// A decimal[] constructor widens its integer elements (scale 0), as COALESCE does.
				for i, v := range elems {
					elems[i] = coerceCase(v, true)
				}
			}
			if e.arrayElemSig != nil {
				// A host call's spread variadic arguments convert to their element type as
				// arguments do (extensibility.md §4.2.7), charging nothing.
				for i, v := range elems {
					elems[i], _ = coerceSigArg(*e.arrayElemSig, v)
				}
			}
			out = ArrayValue(elems)
		}
		// A growth kernel (cost.md §8.1), free when every element is constant.
		if !allConstant(e.sargs) {
			if err := chargeOutput(m, out); err != nil {
				return Value{}, err
			}
		}
		return out, nil
	case reConstArray:
		// A folded array constant (shape preserved) — return it directly.
		return arrayValueOf(e.cArray), nil
	case reConstRange:
		// A folded range constant (already canonical) — return it directly.
		return RangeValue(e.cRange), nil
	case reField:
		// Field selection `(composite).field` — one operator_eval, then return the `index`-th field
		// of the evaluated composite base (spec/design/composite.md §S4, cost.md §9). A whole-value
		// NULL composite yields NULL for any field.
		m.Charge(costs.OperatorEval)
		base, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		switch base.kind {
		case ValComposite:
			return (*base.composite())[e.index], nil
		case ValNull:
			return NullValue(), nil
		default:
			panic(fmt.Sprintf("field access on a non-composite value: %v", base.kind))
		}
	case reSubscript:
		// Array subscript `base[..][..]` — one operator_eval (spec/design/array.md §6). A NULL array
		// or any NULL subscript bound yields NULL; element access returns the element (or NULL),
		// slice access a (renumbered) sub-array. The per-element walk is internal (unmetered).
		m.Charge(costs.OperatorEval)
		return evalSubscript(e, row, env, m)
	case reConstInt:
		return IntValue(e.cInt), nil
	case reConstBool:
		return BoolValue(e.cBool), nil
	case reConstText:
		return TextValue(e.cText), nil
	case reConstBpchar:
		return bpcharValue(e.cText), nil
	case reConstDecimal:
		return DecimalValue(e.cDec), nil
	case reConstEnum:
		return enumValue(e.cEnum), nil
	case reConstHost:
		return e.cHost, nil
	case reEnumFunc:
		// The enum support functions (spec/design/enum.md §6): one operator_eval, over the label table
		// captured at resolve. Arguments are evaluated (left to right) for their bounds only; the
		// first argument's value is otherwise ignored.
		m.Charge(costs.OperatorEval)
		vals := make([]Value, len(e.sargs))
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			vals[i] = v
		}
		return evalEnumFunc(e.efunc, e.enumTy, vals)
	case reConstTimestamp:
		return TimestampValue(e.cInt), nil
	case reConstTimestamptz:
		return TimestamptzValue(e.cInt), nil
	case reConstDate:
		return DateValue(int32(e.cInt)), nil
	case reConstTime:
		return TimeValue(e.cInt), nil
	case reConstInterval:
		return IntervalValue(e.cIv), nil
	case reConstFloat32:
		return Float32Value(float32(e.cFloat)), nil
	case reConstFloat64:
		return Float64Value(e.cFloat), nil
	case reConstJson:
		// A json constant — its verbatim text (validated at resolve).
		return JSONValue(e.cText), nil
	case reConstJsonPath:
		// A jsonpath constant — its canonical normalized text (compiled + rendered at resolve).
		return JSONPathValue(e.cText), nil
	case reConstJsonb:
		// A jsonb constant — its canonical node tree (parsed + canonicalized at resolve).
		return JSONBValue(*e.cJsonb), nil
	case reConstNull:
		return NullValue(), nil
	case reCast:
		m.Charge(costs.OperatorEval)
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind == ValNull {
			return NullValue(), nil
		}
		if e.kreg != nil {
			return e.evalKernelIntConvert(v)
		}
		// A bpchar source (spec/design/bpchar.md §6): to text / varchar it strips its trailing
		// spaces; to bpchar it keeps its value (the length coercion below); to any other type it is
		// read as its PADDED string, PostgreSQL's I/O cast.
		if v.kind == ValBpchar {
			switch {
			case e.result.IsText():
				v = TextValue(bpcharTrim(v.str()))
			case !e.result.IsBpchar():
				v = TextValue(v.str())
			}
		}
		var out Value
		if e.result.IsBpchar() {
			// Any scalar → bpchar (bpchar.md §6): text and bpchar keep their string, any other scalar
			// renders its text form; padded or cut below.
			s, err := scalarToText(v, env, m)
			if err != nil {
				return Value{}, err
			}
			out = bpcharValue(s)
		} else if e.result.IsText() {
			// Any scalar → text (casts.toml, types.md §5): the type's own output form, timestamptz in
			// the session zone.
			s, err := scalarToText(v, env, m)
			if err != nil {
				return Value{}, err
			}
			out = TextValue(s)
		} else if e.castElem != nil && e.castElem.Host != nil {
			// A cast into a preloaded type with no scalar: its target is the entry. An inline one's
			// (json's) is an I/O cast; uuid ⇄ bytea moves the raw bytes.
			if e.castElem.Host.inline {
				out, err = castIntoEntry(v, e.castElem.Host, env, m)
				if err == nil && e.temporal != nil {
					// A target written with its typmod (time(p)): the entry's typmod rule.
					out, err = e.castElem.Host.applyInlineTypmod(out, typmod{Temporal: e.temporal})
				}
			} else {
				out, err = castBetweenByteClasses(v, e.castElem.Host)
			}
			if err != nil {
				return Value{}, err
			}
		} else {
			out, err = evalCast(v, e.result, e.typmod, e.temporal)
			if err != nil {
				return Value{}, err
			}
		}
		// Rendering bytea (hex) or jsonb (escapes) to text, and jsonb to json, is a growth kernel
		// (cost.md §8.1). The full render is charged, before any varchar(n) truncation below.
		if (v.kind == ValJSONB || v.isBytea()) && (out.kind == ValText || out.kind == ValBpchar || out.kind == ValJSON) && !rexprIsConstant(e.operand) {
			if err := chargeOutput(m, out); err != nil {
				return Value{}, err
			}
		}
		// A varchar(n) cast target silently truncates the resulting text to n code points (the
		// explicit-cast rule, spec/design/types.md §15) — applied after any *→text conversion.
		if e.varchar != nil && out.kind == ValText {
			return TextValue(truncateToChars(out.str(), int(*e.varchar))), nil
		}
		// A char(n) target pads or cuts to exactly n (bpchar.md §3, explicit rule).
		if e.varchar != nil && out.kind == ValBpchar {
			return bpcharValue(bpcharCastToLen(out.str(), int(*e.varchar))), nil
		}
		return out, nil
	case reAssignCoerce:
		// A virtual generated column's assignment coercion (generated-columns.md §5.2): one
		// operator_eval, then the stored-value conversion.
		m.Charge(costs.OperatorEval)
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind == ValNull {
			return v, nil
		}
		return coerceForStore(v, *e.assignTy, e.assignTm, false, e.assignCol, env.exec.meteredInputZone(m))
	case reHostTypmod:
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind == ValText || v.kind == ValBpchar {
			// A cast of runtime text to a type with a typmod input (host-types.md §2.5): the text
			// read under the typmod, charged as the I/O cast and the typmod call it replaces.
			return e.evalHostTypmodInput(v, env, m)
		}
		return e.evalHostTypmod(v, m)
	case reRowFloat:
		// A composite compared with floats: its integer and decimal fields beside a float take the
		// implicit cast to f64 (float.md §6) — 22003 as the cast node, charged nothing.
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		return e.floatConv.apply(v)
	case reDomainCoerce:
		// A cast to a domain (spec/design/domain.md §4): the base conversion, then the domain's check
		// plan. A domain cast is one operator_eval; the plan charges only its checks.
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if e.domLabeled {
			m.Charge(costs.OperatorEval)
		}
		if e.assignTy != nil && v.kind != ValNull {
			// A function argument coerced to a domain parameter (coerceDomainArgs): first to the
			// domain's base, with its typmod.
			if v, err = coerceForStore(v, *e.assignTy, e.assignTm, false, "", env.exec.meteredInputZone(m)); err != nil {
				return Value{}, err
			}
		}
		if err := env.exec.applyDomainPlan(e.domPlan, v, env.rng, m); err != nil {
			return Value{}, err
		}
		return v, nil
	case reCompositeCast:
		// The two runtime composite casts (spec/design/composite.md §8): composite → text renders
		// record_out, and runtime text → composite parses record_in against the target composite's
		// field types (22P02 malformed / a field's own input error — the same errors the '(…)'::addr
		// literal path raises). One operator_eval, like reArrayCast.
		m.Charge(costs.OperatorEval)
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind == ValNull {
			return NullValue(), nil
		}
		// The enum casts (spec/design/enum.md §2): enum → text renders the label; runtime text → enum
		// parses it (enum_in, 22P02 for no such label).
		if v.kind == ValEnum && e.castElem == nil {
			return TextValue(v.enumLabel().Label), nil
		}
		// The host I/O casts (host-types.md §5.1): host → text runs the output; text → host the
		// input.
		if v.kind == ValHost && e.castElem == nil {
			return TextValue(hostOutput(v)), nil
		}
		if e.castElem != nil && e.castElem.Host != nil {
			// A bpchar source is read as its PADDED string, PostgreSQL's I/O cast (bpchar.md §6),
			// as by every built-in input cast. A STABLE input reads the session (host-types.md §5.1).
			if h := e.castElem.Host; h.readsSession() {
				return parseHostIn(h, v.str(), env.exec.meteredInputZone(m))
			}
			return parseHost(e.castElem.Host, v.str())
		}
		if e.castElem != nil && e.castElem.Enum != nil {
			l, err := e.castElem.Enum.parse(v.str())
			if err != nil {
				return Value{}, err
			}
			return enumValue(l), nil
		}
		if e.castElem == nil {
			// A timestamptz at any depth renders in the SESSION zone, one timezone unit per finite
			// instant, charged before rendering (timezones.md §9.5). A growth kernel: field quoting
			// can expand strings (cost.md §8.1).
			fields := *v.composite()
			var zoned int64
			for _, f := range fields {
				zoned += f.zoneRenderCount()
			}
			if zoned > 0 {
				m.Charge(costs.Timezone * zoned)
				if err := m.Guard(); err != nil {
					return Value{}, err
				}
			}
			zone := env.exec.session.timeZone
			text, err := recordOutZoned(fields, &zone)
			if err != nil {
				return Value{}, err
			}
			return growthResult(m, []*rExpr{e.operand}, TextValue(text))
		}
		return coerceRecordTextToValue(v.str(), *e.castElem, env.exec.inputZone())
	case reArrayCast:
		// The three array-involving casts (spec/design/array.md §7): array → text (array_out),
		// runtime text → T[] (array_in per row), and element-wise array → array (each element through
		// the scalar cast). The node carries the cast's operator_eval charge (no new cost unit),
		// except an array converted to a common type, which charges only its elements' calls.
		if !e.unifyCast {
			m.Charge(costs.OperatorEval)
		}
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind == ValNull {
			return NullValue(), nil
		}
		out, err := e.evalArrayCastValue(v, env, m)
		if err != nil {
			return Value{}, err
		}
		// A typmod'd target (`…::numeric(5,2)[]`) coerces each converted element under the
		// explicit-cast rule (spec/design/array.md §13).
		return castArrayTypmod(out, e.arrayCastTypmod())
	case reNeg:
		m.Charge(operatorCost("neg"))
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind == ValNull {
			return NullValue(), nil
		}
		if e.result.IsInterval() {
			r, err := v.interval().neg()
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(r), nil
		}
		if e.result.IsFloat() {
			// Unary minus is a pure IEEE sign flip — never traps (-NaN = NaN, -(-0) = +0). §5.
			return evalFloatNeg(v), nil
		}
		if e.result.IsDecimal() {
			if v.kind == ValInt {
				return DecimalValue(decimalFromInt64(v.num).negate()), nil
			}
			return DecimalValue(v.decimal().negate()), nil
		}
		if v.num == math.MinInt64 || !e.result.InRange(-v.num) { // negating i64's minimum overflows i64
			if e.kreg != nil && e.kreg.hostResult != nil {
				return e.kreg.intResult(Value{}, overflowErr(e.result))
			}
			return Value{}, overflowErr(e.result)
		}
		if e.kreg != nil && e.kreg.hostResult != nil {
			return e.kreg.intResult(IntValue(-v.num), nil)
		}
		return IntValue(-v.num), nil
	case reNot:
		m.Charge(operatorCost("not"))
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		return boolNot(v), nil
	case reArith:
		m.Charge(operatorCost(e.op.catalogName()))
		a, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		b, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if a.kind == ValNull || b.kind == ValNull {
			return NullValue(), nil
		}
		// Date arithmetic (spec/design/date.md §6): date ± int → date, date − date → i32, date ±
		// interval → timestamp. A Date operand is present iff this is date arithmetic (the resolver
		// settled e.result accordingly), so intercept it before the interval/timestamp/integer
		// dispatch below (which assume non-date operands). Time arithmetic (spec/design/time.md §6)
		// is checked first: `date + time` has a Date operand but is time arithmetic.
		if a.kind == ValTime || b.kind == ValTime {
			return evalTimeArith(e.op, a, b)
		}
		if a.kind == ValDate || b.kind == ValDate {
			return evalDateArith(e.op, a, b, e.result)
		}
		if e.result.IsInterval() && (e.op == opMul || e.op == opDiv) {
			// interval * f64, f64 * interval, interval / f64 → interval (PostgreSQL's interval_mul /
			// interval_div; spec/design/interval.md §5). The resolver cast the factor to f64. A zero
			// divisor traps 22012.
			iv, num := a, b
			if a.kind != ValInterval {
				iv, num = b, a
			}
			r, rerr := intervalScale(iv.interval(), num.asF64(), e.op == opDiv)
			if rerr != nil {
				return Value{}, rerr
			}
			return IntervalValue(r), nil
		}
		if e.result.IsInterval() {
			// interval ± interval → interval; timestamp[tz] − timestamp[tz] → interval
			// (spec/design/interval.md §5). Dispatch on the operand kinds.
			if a.kind == ValInterval && b.kind == ValInterval {
				var r Interval
				if e.op == opAdd {
					r, err = a.interval().add(b.interval())
				} else {
					r, err = a.interval().sub(b.interval())
				}
				if err != nil {
					return Value{}, err
				}
				return IntervalValue(r), nil
			}
			// timestamp[tz] − timestamp[tz] (both Int-carried instants).
			r, err := tsDiff(a.num, b.num)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(r), nil
		}
		if a.kind == ValTimestamp || b.kind == ValTimestamp || a.kind == ValTimestamptz || b.kind == ValTimestamptz {
			// timestamp[tz] ± interval → timestamp[tz] (calendar month-add with clamping;
			// interval + timestamp commutes; timestamp − timestamp is the interval result above).
			// Find the timestamp instant and the interval, by the operands' kinds: timestamp has
			// no scalar member (builtin-registration.md §3.6 item 5).
			var instant int64
			var iv Interval
			if a.kind == ValInterval {
				instant, iv = b.num, a.interval()
			} else {
				instant, iv = a.num, b.interval()
			}
			if a.kind == ValTimestamptz || b.kind == ValTimestamptz {
				// A timestamptz shifts in the SESSION zone (PG timestamptz_pl_interval; interval.md
				// §5): its months/days steps each consult the zone, charged one timezone unit apiece
				// before the shift runs (cost.md, the AT TIME ZONE unit).
				if n := tsShiftZoneConsults(instant, iv); n != 0 {
					m.Charge(n * costs.Timezone)
					if err := m.Guard(); err != nil {
						return Value{}, err
					}
				}
				r, terr := tsShiftZoned(instant, iv, e.op == opSub, env.exec.session.timeZone)
				if terr != nil {
					return Value{}, terr
				}
				return TimestamptzValue(r), nil
			}
			r, terr := tsShift(instant, iv, e.op == opSub)
			if terr != nil {
				return Value{}, terr
			}
			return TimestampValue(r), nil
		}
		if e.result.IsFloat() {
			// Float arithmetic (spec/design/float.md §5): correctly-rounded IEEE, one op per node
			// (no FMA — the tree-walk). f32⊕f32→f32; any f64 operand → f64.
			// /0 → 22012; finite overflow to ±Inf → 22003; Inf/NaN propagate.
			return evalFloatArith(e.op, a, b, e.result.IsFloat32())
		}
		if e.result.IsDecimal() {
			// Decimal arithmetic: widen any integer operand to decimal, then apply the op with
			// PG's scale rules (spec/design/decimal.md §4). The size-scaled decimal_work is
			// charged BEFORE the operation runs, so a cost ceiling aborts ahead of the limb
			// work (spec/design/cost.md §3 "decimal_work").
			da, db := toDecimal(a), toDecimal(b)
			m.Charge(costs.DecimalWork * (decimalArithWork(e.op, da, db) - 1))
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
			return evalDecimalArith(e.op, da, db)
		}
		if e.kreg != nil && e.kreg.hostResult != nil {
			// An integer engine kernel over a host type of its class (engine_kernel.go): the
			// operands' lane values, the result bound to the type.
			return e.kreg.intResult(evalArith(e.op, a.num, b.num, e.result))
		}
		return evalArith(e.op, a.num, b.num, e.result)
	case reCompare:
		m.Charge(operatorCost(e.op.catalogName()))
		a, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		b, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		// A decimal(-promotable) pair charges size-scaled decimal_work — once per node, even
		// where <=/>= decompose internally (spec/design/cost.md §3 "decimal_work").
		m.Charge(costs.DecimalWork * (decimalCmpWork(a, b) - 1))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		// A collated ORDERING comparison (< <= > >=) over two non-NULL text values orders by the
		// collation's UCA sort key (spec/design/collation.md §7), charging the collate unit per code
		// point of each operand (cost.md "collate"). =/<> are byte-equality even under a deterministic
		// collation (§7), so they take the plain path and charge no collate. A NULL operand makes the
		// result Unknown (no sort key).
		if e.collation != nil && (e.op == opLt || e.op == opGt || e.op == opLe || e.op == opGe) {
			// A bpchar operand compares its stripped value (bpchar.md §4).
			if x, y, ok := stringPair(a, b); ok {
				m.Charge(costs.Collate * int64(utf8.RuneCountInString(x)+utf8.RuneCountInString(y)))
				if err := m.Guard(); err != nil {
					return Value{}, err
				}
				c, err := collatedCmp(e.collation, x, y)
				if err != nil {
					return Value{}, err
				}
				switch e.op {
				case opLt:
					return BoolValue(c < 0), nil
				case opGt:
					return BoolValue(c > 0), nil
				case opLe:
					return BoolValue(c <= 0), nil
				default: // OpGe
					return BoolValue(c >= 0), nil
				}
			}
			// Two text[] values walk their element pairs under the collation, charging collate per
			// compared pair (collation.md §11).
			if a.kind == ValArray && b.kind == ValArray {
				c, err := collatedArrayCmp(e.collation, a.arrayVal(), b.arrayVal(), m)
				if err != nil {
					return Value{}, err
				}
				switch e.op {
				case opLt:
					return BoolValue(c < 0), nil
				case opGt:
					return BoolValue(c > 0), nil
				case opLe:
					return BoolValue(c <= 0), nil
				default: // OpGe
					return BoolValue(c >= 0), nil
				}
			}
			// Either operand NULL ⇒ Unknown (text comparison is three-valued).
			return Value{kind: ValNull}, nil
		}
		// Variable-length text/bytea comparison scans up to the shorter operand's length (code
		// points / bytes); charge varlen_compare × (W − 1) so the per-comparison length work an
		// untrusted join / correlated re-scan can amplify by fan-out is metered, not flat
		// (spec/design/cost.md §3 "varlen_compare"). Collated ORDERING already charged collate above
		// and returned; this covers =/<>, C/default-collation ordering, and all bytea.
		m.Charge(costs.VarlenCompare * (varlenCompareWork(a, b) - 1))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		switch e.op {
		case opEq:
			return from3(a.eq3(b)), nil
		case opNe:
			return from3(not3(a.eq3(b))), nil
		case opLt:
			return from3(a.lt3(b)), nil
		case opGt:
			return from3(a.gt3(b)), nil
		case opLe:
			return from3(or3(a.lt3(b), a.eq3(b))), nil
		default: // OpGe
			return from3(or3(a.gt3(b), a.eq3(b))), nil
		}
	case reJsonGet:
		// A jsonb accessor operator (`-> ->> #> #>>`, spec/design/json-sql-functions.md §1). One
		// operator_eval; the operands charge their own. The operators are STRICT — a NULL base or
		// argument propagates to SQL NULL.
		m.Charge(costs.OperatorEval)
		bv, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		av, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		if bv.kind == ValNull || av.kind == ValNull {
			return NullValue(), nil
		}
		if bv.kind == ValJSON {
			return jsonGetVerbatim(e.jgop, bv.str(), av)
		}
		node := bv.jsonb() // resolver guarantees a json/jsonb base for an accessor operator
		// Locate the accessed node: a key (text) / index (int) for `-> ->>`, or a text[] path for
		// `#> #>>`. A NULL element inside the path array misses (PG).
		var accessed *JSONNode
		switch e.jgop {
		case jgArrow, jgArrowText:
			if av.kind == ValText {
				accessed = jsonGetField(node, av.str())
			} else { // ValInt — resolver guarantees a text/int arg for -> / ->>
				accessed = jsonGetRootIndex(node, av.num) // a top-level scalar is its own element 0 (PG)
			}
		default: // jgHashArrow, jgHashArrowText — a text[] path
			arr := av.arrayVal()
			steps := make([]string, 0, len(arr.Elements))
			nullStep := false
			for _, el := range arr.Elements {
				if el.kind == ValNull {
					nullStep = true
					break
				}
				steps = append(steps, el.str()) // a text[] path has text/NULL elements
			}
			if nullStep {
				accessed = nil
			} else {
				accessed = jsonGetPath(node, steps)
			}
		}
		// `-> #>` return the node as jsonb; `->> #>>` render it as text (a JSON null or a missing
		// access → SQL NULL).
		if accessed == nil {
			return NullValue(), nil
		}
		switch e.jgop {
		case jgArrow, jgHashArrow:
			return JSONBValue(*accessed), nil
		default: // jgArrowText, jgHashArrowText
			out := NullValue()
			if s, ok := jsonNodeToText(accessed); ok {
				out = TextValue(s)
			}
			// Rendering a container escapes it, so it can grow: a growth kernel (cost.md §8.1, S5),
			// free when both operands are constant.
			if jsonIsContainer(accessed) && !(rexprIsConstant(e.lhs) && rexprIsConstant(e.rhs)) {
				if err := chargeOutput(m, out); err != nil {
					return Value{}, err
				}
			}
			return out, nil
		}
	case reJsonContains:
		// `a @> b` jsonb deep containment (spec/design/json-sql-functions.md §1, J5). One
		// operator_eval; STRICT — a NULL operand yields SQL NULL.
		m.Charge(costs.OperatorEval)
		av, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		bv, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		if av.kind == ValNull || bv.kind == ValNull {
			return NullValue(), nil
		}
		// resolver guarantees jsonb operands for @> / <@.
		return BoolValue(jsonContains(av.jsonb(), bv.jsonb())), nil
	case reJsonHasKey:
		// `jsonb ? text` / `?| text[]` / `?& text[]` key-existence (json-sql-functions.md §1, J5).
		// One operator_eval; STRICT — a NULL base or argument yields SQL NULL.
		m.Charge(costs.OperatorEval)
		bv, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		av, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		if bv.kind == ValNull || av.kind == ValNull {
			return NullValue(), nil
		}
		node := bv.jsonb() // resolver guarantees a jsonb base for ? / ?| / ?&
		var result bool
		switch e.hasKey {
		case hkOne:
			result = jsonHasKey(node, av.str()) // resolver guarantees a text arg for ?
		default: // hkAny / hkAll — a text[] arg
			// A NULL element is skipped (PG, json-sql-functions.md §1.2): `?|` ignores it, and `?&`
			// requires only every NON-NULL key (an all-NULL / empty list is vacuously true).
			keys := make([]string, 0, len(av.arrayVal().Elements))
			for _, el := range av.arrayVal().Elements {
				if el.kind == ValNull {
					continue
				}
				keys = append(keys, el.str()) // a text[] arg has text/NULL elements
			}
			if e.hasKey == hkAny {
				for _, k := range keys {
					if jsonHasKey(node, k) {
						result = true
						break
					}
				}
			} else { // hkAll
				result = true
				for _, k := range keys {
					if !jsonHasKey(node, k) {
						result = false
						break
					}
				}
			}
		}
		return BoolValue(result), nil
	case reJsonConcat:
		// `a || b` jsonb concatenate / shallow-merge (json-sql-functions.md §1, J6). One
		// operator_eval; STRICT — a NULL operand yields SQL NULL.
		m.Charge(costs.OperatorEval)
		av, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		bv, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		if av.kind == ValNull || bv.kind == ValNull {
			return NullValue(), nil
		}
		// resolver guarantees jsonb operands for ||. Wrapping a non-array operand can deepen the
		// result (json.md §6.4).
		out := jsonConcat(av.jsonb(), bv.jsonb())
		if err := checkJSONDepth(&out); err != nil {
			return Value{}, err
		}
		return growthResult(m, []*rExpr{e.lhs, e.rhs}, JSONBValue(out))
	case reJsonDelete:
		// `jsonb - text|int|text[]` / `jsonb #- text[]` mutation deletes (json-sql-functions.md §1,
		// J6). One operator_eval; STRICT — a NULL base or argument yields SQL NULL.
		m.Charge(costs.OperatorEval)
		bv, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		av, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		if bv.kind == ValNull || av.kind == ValNull {
			return NullValue(), nil
		}
		node := bv.jsonb() // resolver guarantees a jsonb base for - / #-
		var result JSONNode
		switch e.delKind {
		case dkKey:
			result, err = jsonDeleteKey(node, av.str()) // resolver guarantees a text arg for - key
		case dkIndex:
			result, err = jsonDeleteIndex(node, av.num) // resolver guarantees an int arg for - index
		case dkKeys:
			// A NULL key is skipped (PG).
			var keys []*string
			if keys, err = jsonTextPathArg(av); err == nil {
				result, err = jsonDeleteKeys(node, keys)
			}
		default: // dkPath
			// A NULL path element reached raises 22004 (PG).
			var path []*string
			if path, err = jsonTextPathArg(av); err == nil {
				result, err = jsonDeletePath(node, path)
			}
		}
		if err != nil {
			return Value{}, err
		}
		return JSONBValue(result), nil
	// AND / OR short-circuit left to right (cost.md §3): a FALSE left operand decides AND, a TRUE one
	// decides OR, and the right operand is then never evaluated or charged.
	case reAnd:
		m.Charge(operatorCost("and"))
		a, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if to3(a) == tvFalse {
			return a, nil
		}
		b, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		return boolAnd(a, b), nil
	case reOr:
		if e.lhs.kind == reOr {
			return evalOrChain(e, row, env, m)
		}
		m.Charge(operatorCost("or"))
		a, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if to3(a) == tvTrue {
			return a, nil
		}
		b, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		return boolOr(a, b), nil
	case reInList:
		return evalInList(e.sargs, row, env, m)
	case reIsNull:
		m.Charge(costs.OperatorEval)
		if e.operand.kind == reColumn && row[e.operand.index].kind == valUnfetched {
			if v, ok, err := e.deferredMetadata(row[e.operand.index], m); ok {
				return v, err
			}
		}
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		// Composite IS NULL / IS NOT NULL is PG's all-fields rule, NON-recursive (composite.md §5);
		// a scalar follows the ordinary rule. IsNullTest folds both.
		return BoolValue(v.isNullTest(e.negated)), nil
	case reIsBool:
		m.Charge(costs.OperatorEval)
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		var holds bool
		switch e.boolTest {
		case boolTestUnknown:
			holds = v.kind == ValNull
		default:
			holds = v.kind == ValBool && v.boolVal() == (e.boolTest == boolTestTrue)
		}
		return BoolValue(holds != e.negated), nil
	case reIsJson:
		m.Charge(costs.OperatorEval)
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		var ok bool
		switch v.kind {
		case ValNull:
			return NullValue(), nil // a NULL operand → NULL (never raises)
		case ValJSONB:
			// jsonb is always well-formed with unique keys; only the kind can fail.
			ok = jsonPredKindMatches(v.jsonb(), e.jpKind)
		case ValJSON, ValText:
			// A string / json operand: parse (preserving duplicate keys); malformed → false. Only the
			// UNIQUE KEYS check reads string contents, so only it de-escapes (PG's need_escapes =
			// check_unique_keys): a `\u0000` or unpaired surrogate is then a parse failure → false
			// (json.md §4.2).
			parse := parseShapeJSON
			if e.jpUnique {
				parse = parsePreservingJSON
			}
			node, perr := parse(v.str())
			if perr != nil {
				ok = false
			} else {
				ok = jsonPredKindMatches(&node, e.jpKind) &&
					!(e.jpUnique && hasDuplicateKeys(&node))
			}
		}
		return BoolValue(ok != e.negated), nil
	case reJsonCtor:
		// JSON(text) → the verbatim input text as a `json` value (json-sql-functions.md §5). STRICT.
		m.Charge(costs.OperatorEval)
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		switch v.kind {
		case ValNull:
			return NullValue(), nil // a NULL operand → SQL NULL
		case ValText:
			// Validate the string is well-formed JSON (22P02 on malformed), preserving duplicate keys
			// so the optional UNIQUE KEYS check (22030) can see them. Only that check de-escapes (PG's
			// need_escapes = unique_keys, json.md §4.2).
			if !e.jpUnique {
				if _, perr := parseShapeJSON(v.str()); perr != nil {
					return Value{}, perr
				}
				return JSONValue(v.str()), nil
			}
			node, perr := parsePreservingJSON(v.str())
			if perr != nil {
				return Value{}, perr
			}
			if hasDuplicateKeys(&node) {
				return Value{}, newError(DuplicateJSONObjectKeyValue, "duplicate JSON object key value")
			}
			// The result is the verbatim input text as a `json` value (PG).
			return JSONValue(v.str()), nil
		default:
			panic("BUG: resolver restricts JSON() to a text operand")
		}
	case reLike:
		m.Charge(costs.OperatorEval)
		subject, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		pattern, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		// NULL propagates BEFORE the matcher runs, so a malformed pattern against a NULL operand
		// is still NULL, never 22025 (matches PG — grammar.md §22).
		if subject.kind == ValNull || pattern.kind == ValNull {
			return NullValue(), nil
		}
		sub, pat := subject.str(), pattern.str()
		// ILIKE: simple-lowercase both sides under the engine casing regime (collation.md §16)
		// before matching — 1:1 folding so _/length semantics survive.
		if e.insensitive {
			prop := env.exec.session.env.propertyTable()
			sub = foldLowerSimple(sub, prop)
			pat = foldLowerSimple(pat, prop)
		}
		matched, err := likeMatch(sub, pat)
		if err != nil {
			return Value{}, err
		}
		// negated carries NOT LIKE/ILIKE: matched != negated flips for the NOT form.
		return BoolValue(matched != e.negated), nil
	case reRegex:
		m.Charge(costs.OperatorEval)
		subject, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		pattern, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		// NULL propagates BEFORE the matcher runs (regex.md §1) — a malformed pattern against a NULL
		// operand is still NULL, never 2201B.
		if subject.kind == ValNull || pattern.kind == ValNull {
			return NullValue(), nil
		}
		sub := subject.str()
		var prop *propertyTable
		if e.insensitive {
			// ~* (insensitive): simple-lowercase the subject under the engine casing regime
			// (collation.md §16). The constant pattern was folded at resolve; a non-constant pattern
			// is folded below before compiling.
			prop = env.exec.session.env.propertyTable()
			sub = foldLowerSimple(sub, prop)
		}
		subjRunes := []rune(sub)
		var matched bool
		if e.rxProgram != nil {
			// Constant precompiled pattern: charge its regex_compile cost ONCE per statement
			// execution (on first eval), not per row (regex.md §5).
			if !e.rxCompileCharged {
				e.rxCompileCharged = true
				m.Charge(costs.RegexCompile * int64(e.rxProgram.ninst()))
				if err := m.Guard(); err != nil {
					return Value{}, err
				}
			}
			matched, err = e.rxProgram.isMatch(subjRunes, m)
			if err != nil {
				return Value{}, err
			}
		} else {
			// Non-constant pattern: compile now (charging regex_compile) and run.
			pat := pattern.str()
			if e.insensitive {
				pat = foldRegexPattern(pat, prop)
			}
			var prog *regexProgram
			var err error
			if e.rxSimilar {
				prog, err = compileSimilar(pat)
			} else {
				prog, err = compileRegex(pat)
			}
			if err != nil {
				return Value{}, err
			}
			m.Charge(costs.RegexCompile * int64(prog.ninst()))
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
			matched, err = prog.isMatch(subjRunes, m)
			if err != nil {
				return Value{}, err
			}
		}
		// negated carries !~ / !~*: matched != negated flips for the negated form.
		return BoolValue(matched != e.negated), nil
	case reRegexFunc:
		m.Charge(costs.OperatorEval)
		// STRICT: evaluate every arg, then any NULL yields NULL (regex.md §8). The SIMILAR substring
		// yields NULL early only for a NULL constant and otherwise runs its checks first, so a NULL
		// subject does not hide a bad escape (regex.md §8f.3).
		vals := make([]Value, len(e.sargs))
		nullOut := false
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			if e.rxFunc == rxSimilarSubstring {
				nullOut = nullOut || a.kind == reConstNull
			} else {
				nullOut = nullOut || v.kind == ValNull
			}
			vals[i] = v
		}
		if nullOut {
			return NullValue(), nil
		}
		if e.rxFunc == rxSimilarSubstring {
			return similarSubstring(e, vals, m)
		}
		source, pattern := vals[0].str(), vals[1].str()
		// Per-function argument layout (regex.md §8 / §8b); the numeric defaults match PG.
		var replacement, flags string
		start, nth, endoption, subexpr := int64(1), int64(1), int64(0), int64(0)
		switch e.rxFunc {
		case rxReplace:
			replacement = vals[2].str()
			if len(vals) > 3 {
				flags = vals[3].str()
			}
		case rxMatch, rxLike, rxSplitToArray, rxMatches, rxSplitToTable:
			if len(vals) > 2 {
				flags = vals[2].str()
			}
		case rxCount:
			if len(vals) > 2 {
				start = vals[2].num
			}
			if len(vals) > 3 {
				flags = vals[3].str()
			}
		case rxSubstr:
			if len(vals) > 2 {
				start = vals[2].num
			}
			if len(vals) > 3 {
				nth = vals[3].num
			}
			if len(vals) > 4 {
				flags = vals[4].str()
			}
			if len(vals) > 5 {
				subexpr = vals[5].num
			}
		case rxInstr:
			if len(vals) > 2 {
				start = vals[2].num
			}
			if len(vals) > 3 {
				nth = vals[3].num
			}
			if len(vals) > 4 {
				endoption = vals[4].num
			}
			if len(vals) > 5 {
				flags = vals[5].str()
			}
			if len(vals) > 6 {
				subexpr = vals[6].num
			}
		}
		// Numeric argument validation (regex.md §8b), BEFORE the pattern compiles (PG order: a bad
		// `start` beats a bad pattern). 22023 names the offending parameter.
		badParam := func(p string, v int64) error {
			return newError(InvalidParameterValue,
				fmt.Sprintf("invalid value for parameter \"%s\": %d", p, v))
		}
		switch e.rxFunc {
		case rxCount:
			if start < 1 {
				return Value{}, badParam("start", start)
			}
		case rxSubstr:
			if start < 1 {
				return Value{}, badParam("start", start)
			}
			if nth < 1 {
				return Value{}, badParam("n", nth)
			}
			if subexpr < 0 {
				return Value{}, badParam("subexpr", subexpr)
			}
		case rxInstr:
			if start < 1 {
				return Value{}, badParam("start", start)
			}
			if nth < 1 {
				return Value{}, badParam("n", nth)
			}
			if endoption != 0 && endoption != 1 {
				return Value{}, badParam("endoption", endoption)
			}
			if subexpr < 0 {
				return Value{}, badParam("subexpr", subexpr)
			}
		}
		// Validate flags: `i` and `g` are known, anything else is 2201B. Then (PG order) `g` on a
		// function that does not take it — all but regexp_replace / regexp_matches — is PostgreSQL's
		// 22023 (regex.md §8c).
		for _, c := range flags {
			if c != 'i' && c != 'g' {
				return Value{}, newError(InvalidRegularExpression,
					fmt.Sprintf("invalid regular expression: invalid option \"%s\"", string(c)))
			}
		}
		insensitive := strings.ContainsRune(flags, 'i')
		global := strings.ContainsRune(flags, 'g')
		if global && e.rxFunc != rxReplace && e.rxFunc != rxMatches {
			return Value{}, newError(InvalidParameterValue,
				fmt.Sprintf("%s() does not support the \"global\" option", explainRegexFunc(e.rxFunc)))
		}
		// The original-case subject (for output/captures) and the matched subject (folded when
		// case-insensitive — same length, so offsets carry over, regex.md §8).
		origRunes := []rune(source)
		matchRunes := origRunes
		var prop *propertyTable
		if insensitive {
			prop = env.exec.session.env.propertyTable()
			matchRunes = []rune(foldLowerSimple(source, prop))
		}
		var prog *regexProgram
		if e.rxProgram != nil {
			if !e.rxCompileCharged {
				e.rxCompileCharged = true
				m.Charge(costs.RegexCompile * int64(e.rxProgram.ninst()))
				if err := m.Guard(); err != nil {
					return Value{}, err
				}
			}
			prog = e.rxProgram
		} else {
			pat := pattern
			if insensitive {
				pat = foldRegexPattern(pattern, prop)
			}
			var err error
			prog, err = compileRegex(pat)
			if err != nil {
				return Value{}, err
			}
			m.Charge(costs.RegexCompile * int64(prog.ninst()))
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
		}
		// 0-based search start; clamp to len+1 (a start past len+1 never enters the iteration loop →
		// 0 / NULL, the PG rule, regex.md §8b).
		length := int64(len(matchRunes))
		start0 := start - 1
		if start0 > length+1 {
			start0 = length + 1
		}
		switch e.rxFunc {
		case rxReplace:
			out, err := regexpReplaceText(prog, matchRunes, origRunes, []rune(replacement), global, m)
			if err != nil {
				return Value{}, err
			}
			return TextValue(out), nil
		case rxMatch:
			arrays, err := regexpCaptureArrays(prog, matchRunes, origRunes, false, m)
			if err != nil {
				return Value{}, err
			}
			if len(arrays) == 0 {
				return NullValue(), nil
			}
			return arrays[0], nil
		case rxLike:
			matched, err := prog.isMatch(matchRunes, m)
			if err != nil {
				return Value{}, err
			}
			return BoolValue(matched), nil
		case rxSplitToArray, rxSplitToTable:
			pieces, err := prog.splitPieces(matchRunes, origRunes, m)
			if err != nil {
				return Value{}, err
			}
			elems := make([]Value, len(pieces))
			for i, p := range pieces {
				elems[i] = TextValue(p)
			}
			return ArrayValue(elems), nil
		case rxMatches:
			// The SRF transport: one text[] capture array per match.
			arrays, err := regexpCaptureArrays(prog, matchRunes, origRunes, global, m)
			if err != nil {
				return Value{}, err
			}
			return ArrayValue(arrays), nil
		case rxCount:
			cnt, err := prog.regexpCount(matchRunes, int(start0), m)
			if err != nil {
				return Value{}, err
			}
			return IntValue(cnt), nil
		default: // rxSubstr, rxSubstring, rxInstr — each finds the N-th match's subexpr span.
			caps, ok, err := prog.nthMatch(matchRunes, int(start0), nth, m)
			if err != nil {
				return Value{}, err
			}
			noMatch := func() Value {
				if e.rxFunc != rxInstr {
					return NullValue()
				}
				return IntValue(0)
			}
			if !ok {
				return noMatch(), nil
			}
			// substring(text, text) reports the first capture group when the pattern has one, else
			// the whole match (regex.md §8e).
			if e.rxFunc == rxSubstring && prog.ngroups > 0 {
				subexpr = 1
			}
			// `subexpr` selects the whole match (0) or a capture group; out of range (> group count)
			// or a non-participating group (-1) → NULL / 0. A pattern with NO capture group has one
			// "subexpression" — the whole match — so subexpr 1 selects it there (PG
			// setup_regexp_matches falls back to npatterns = 1; regex.md §8b).
			if prog.ngroups == 0 && subexpr == 1 {
				subexpr = 0
			}
			if subexpr > int64(prog.ngroups) {
				return noMatch(), nil
			}
			si := 2 * int(subexpr)
			s2, e2 := prog.slot(caps, si), prog.slot(caps, si+1)
			if s2 < 0 || e2 < 0 {
				return noMatch(), nil
			}
			if e.rxFunc != rxInstr {
				return TextValue(string(origRunes[s2:e2])), nil
			}
			// endoption 0 → first-char position, 1 → after-last-char (1-based).
			if endoption == 0 {
				return IntValue(s2 + 1), nil
			}
			return IntValue(e2 + 1), nil
		}
	case reCasing:
		m.Charge(costs.OperatorEval)
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind == ValNull {
			return NullValue(), nil
		}
		return TextValue(foldCase(v.str(), e.casingUpper, env.exec.session.env.propertyTable())), nil
	case reAtTimeZone:
		m.Charge(costs.OperatorEval)
		zv, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		vv, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if zv.kind == ValNull || vv.kind == ValNull {
			return NullValue(), nil
		}
		m.Charge(costs.Timezone)
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		micros := vv.num
		// ±infinity passes through unchanged (PG): no zone offset applies, zone not validated.
		if micros == posInfinity || micros == negInfinity {
			if e.atTzToTimestamptz {
				return TimestamptzValue(micros), nil
			}
			return TimestampValue(micros), nil
		}
		zr, ok := env.exec.session.env.resolveZone(zv.str())
		if !ok {
			return Value{}, newError(InvalidParameterValue,
				fmt.Sprintf("time zone \"%s\" not recognized", zv.str()))
		}
		// A finite reading shifted past the timestamp range traps 22008.
		if e.atTzToTimestamptz {
			inst, ok := localToInstantMicros(zr, micros)
			if !ok {
				return Value{}, errZoneShiftOutOfRange()
			}
			return TimestamptzValue(inst), nil
		}
		local, ok := instantToLocalMicros(zr, micros)
		if !ok {
			return Value{}, errZoneShiftOutOfRange()
		}
		return TimestampValue(local), nil
	case reDateTrunc:
		m.Charge(costs.OperatorEval)
		uv, err := e.sargs[0].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		vv, err := e.sargs[1].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		var zv *Value
		if len(e.sargs) == 3 {
			z, err := e.sargs[2].eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			zv = &z
		}
		if uv.kind == ValNull || vv.kind == ValNull || (zv != nil && zv.kind == ValNull) {
			return NullValue(), nil
		}
		unitS := uv.str()
		switch vv.kind {
		case ValTimestamp:
			r, err := dateTruncMicros(unitS, vv.num, false)
			if err != nil {
				return Value{}, err
			}
			return TimestampValue(r), nil
		case ValInterval:
			r, err := dateTruncInterval(unitS, vv.interval())
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(r), nil
		case ValTimestamptz:
			mc := vv.num
			if mc == posInfinity || mc == negInfinity {
				if _, err := dateTruncMicros(unitS, mc, true); err != nil { // still validate the unit
					return Value{}, err
				}
				return TimestamptzValue(mc), nil
			}
			var zr zoneRef
			if zv != nil {
				z, ok := env.exec.session.env.resolveZone(zv.str())
				if !ok {
					return Value{}, newError(InvalidParameterValue,
						fmt.Sprintf("time zone \"%s\" not recognized", zv.str()))
				}
				zr = z
			} else {
				zr = env.exec.session.timeZone
			}
			m.Charge(costs.Timezone)
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
			local, ok := instantToLocalMicros(zr, mc)
			if !ok {
				return Value{}, errZoneShiftOutOfRange()
			}
			trunc, err := dateTruncMicros(unitS, local, true)
			if err != nil {
				return Value{}, err
			}
			inst, ok := localToInstantMicros(zr, trunc)
			if !ok {
				return Value{}, errZoneShiftOutOfRange()
			}
			return TimestamptzValue(inst), nil
		default:
			panic("resolver restricts date_trunc to ts/tstz/interval")
		}
	case reExtract:
		m.Charge(costs.OperatorEval)
		vv, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		field := e.cText
		var src extractSrc
		switch vv.kind {
		case ValNull:
			return NullValue(), nil
		case ValTimestamp:
			src = extractSrc{kind: srcTs, local: vv.num}
		case ValDate:
			src = extractSrc{kind: srcDate, days: int32(vv.num)}
		case ValTime:
			src = extractSrc{kind: srcTime, time: vv.num}
		case ValInterval:
			src = extractSrc{kind: srcIv, iv: vv.interval()}
		case ValTimestamptz:
			mc := vv.num
			// `epoch` is zone-independent (the instant); every other field decomposes in the session
			// zone — so only the zone-consulting fields charge `timezone`.
			if field == "epoch" || mc == posInfinity || mc == negInfinity {
				src = extractSrc{kind: srcTstz, instant: mc, local: mc, offsetSecs: 0}
			} else {
				zr := env.exec.session.timeZone
				m.Charge(costs.Timezone)
				if err := m.Guard(); err != nil {
					return Value{}, err
				}
				local, ok := instantToLocalMicros(zr, mc)
				if !ok {
					return Value{}, errZoneShiftOutOfRange()
				}
				off := int64(offsetAtRef(zr, floorDiv(mc, 1_000_000)).Utoff)
				src = extractSrc{kind: srcTstz, instant: mc, local: local, offsetSecs: off}
			}
		default:
			panic("resolver restricts EXTRACT to ts/tstz/date/interval")
		}
		d, ok, err := extractField(field, src)
		if err != nil {
			return Value{}, err
		}
		if !ok {
			// An oscillating field of a ±infinity source is NULL (timezones.md §9.2).
			return NullValue(), nil
		}
		return DecimalValue(d), nil
	case reDateConvert:
		m.Charge(costs.OperatorEval)
		v, err := e.operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if v.kind == ValNull {
			return NullValue(), nil
		}
		return evalDateConvert(v, e.dateConvertTo(), env, m)
	case reDateClock:
		// A clock-relative date literal ('today'/'now'/'tomorrow'/'yesterday' — date.md §6): the
		// transaction clock's day in the session zone + cInt days. STABLE — the clock is read once
		// per transaction, so every evaluation in the transaction yields the same day.
		m.Charge(costs.OperatorEval)
		return dateClockValue(env.exec, env.rng, m, e.cInt)
	case reCase:
		// CASE is a sanctioned short-circuit (cost.md §3), like AND / OR and COALESCE: conditions are
		// evaluated in order and evaluation STOPS at the first TRUE — a FALSE or NULL/UNKNOWN
		// condition falls through, and later arms (and their results) are NOT evaluated. Required
		// for PG semantics (e.g. `CASE WHEN a=0 THEN 0 ELSE 1/a END` must not divide by zero).
		// Charge the node, then only the conditions up to the match plus the selected result.
		m.Charge(costs.OperatorEval)
		for _, arm := range e.caseArms {
			cv, err := arm.cond.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			if cv.kind == ValBool && cv.boolVal() {
				rv, err := arm.result.eval(row, env, m)
				if err != nil {
					return Value{}, err
				}
				return coerceCase(rv, e.caseDecimal), nil
			}
		}
		ev, err := e.caseEls.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		return coerceCase(ev, e.caseDecimal), nil
	case reCoalesce:
		// COALESCE shares CASE's sanctioned short-circuit (cost.md §3): charge the node, then
		// evaluate arguments left to right — each at most ONCE — stopping at the first non-NULL,
		// which is the result. All-NULL → NULL. Later arguments are never evaluated, so an error
		// (or cost) in an unreached argument does not surface (grammar.md §51).
		m.Charge(costs.OperatorEval)
		for _, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			if v.kind != ValNull {
				return coerceCase(v, e.caseDecimal), nil
			}
		}
		return NullValue(), nil
	case reGreatestLeast:
		// GREATEST/LEAST is EAGER (grammar.md §52): charge the node, then evaluate EVERY argument
		// (all must be, to be compared — GREATEST(1, 1/0) traps). NULL arguments are ignored; the
		// running winner is the max (greatest) or min (least) under the unified type's total order
		// (valueCmp, or collation for text). All-NULL → NULL. Non-NULL values are coerced to the
		// unified type (integer → decimal) before comparison so the comparator sees a single type.
		// Each comparison after the first charges its size-scaled work (decimal_work /
		// varlen_compare / collate), the same metering an explicit `<` chain would — the
		// untrusted-query cost bound (§13).
		m.Charge(costs.OperatorEval)
		var best Value
		haveBest := false
		for _, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			v = coerceCase(v, e.caseDecimal)
			if v.kind == ValNull {
				continue
			}
			if !haveBest {
				best, haveBest = v, true
				continue
			}
			var c int
			if x, y, ok := stringPair(v, best); e.collation != nil && ok {
				m.Charge(costs.Collate * int64(utf8.RuneCountInString(x)+utf8.RuneCountInString(y)))
				if err := m.Guard(); err != nil {
					return Value{}, err
				}
				if c, err = collatedCmp(e.collation, x, y); err != nil {
					return Value{}, err
				}
			} else if e.collation != nil && v.kind == ValArray {
				if c, err = collatedArrayCmp(e.collation, v.arrayVal(), best.arrayVal(), m); err != nil {
					return Value{}, err
				}
			} else {
				m.Charge(costs.DecimalWork * (decimalCmpWork(v, best) - 1))
				m.Charge(costs.VarlenCompare * (varlenCompareWork(v, best) - 1))
				if err := m.Guard(); err != nil {
					return Value{}, err
				}
				c = valueCmp(v, best)
			}
			if (e.greatest && c > 0) || (!e.greatest && c < 0) {
				best = v
			}
		}
		if !haveBest {
			return NullValue(), nil
		}
		return best, nil
	case reNullIf:
		// NULLIF is EAGER (grammar.md §58): charge the node, evaluate a then b (both, always —
		// NULLIF(1, 1/0) traps), then compare them as `=` does, charging the same size-scaled work
		// (decimal_work / varlen_compare). Equal → NULL; otherwise — including when either side is
		// NULL — the result is a.
		m.Charge(costs.OperatorEval)
		a, err := e.sargs[0].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		b, err := e.sargs[1].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		m.Charge(costs.DecimalWork * (decimalCmpWork(a, b) - 1))
		m.Charge(costs.VarlenCompare * (varlenCompareWork(a, b) - 1))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		ca, cb := a, b
		if e.nullifWidenFloat {
			// A mixed-width float pair compares at f64 (the implicit f32 → f64 cast).
			if ca.kind == ValFloat32 {
				ca = Float64Value(ca.asF64())
			}
			if cb.kind == ValFloat32 {
				cb = Float64Value(cb.asF64())
			}
		}
		if ca.eq3(cb) == tvTrue {
			return NullValue(), nil
		}
		return coerceCase(a, e.caseDecimal), nil
	case reHostFunc:
		return e.evalHostFunc(row, env, m)
	case reScalarFunc:
		// One operator_eval per call (the uniform weight); arguments charge their own.
		m.Charge(costs.OperatorEval)
		if e.sfunc == sfOctetLength || e.sfunc == sfBitLength || e.sfunc == sfLength {
			if arg := e.metadataArg(); arg != nil && row[arg.index].kind == valUnfetched {
				if v, ok, err := e.deferredMetadata(row[arg.index], m); ok {
					return v, err
				}
			}
		}
		// quote_nullable is the one NON-STRICT scalar function: a NULL argument yields the text
		// 'NULL', not a propagated NULL, so it runs before the strict NULL check below
		// (string-functions.md §3).
		if e.sfunc == sfQuoteNullable {
			v, err := e.sargs[0].eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			out := TextValue("NULL")
			if v.kind != ValNull {
				out = TextValue(quoteLiteralText(v.str()))
			}
			// A growth kernel: quoting doubles every quote (cost.md §8.1).
			return growthResult(m, e.sargs, out)
		}
		// STRICT, but every argument is evaluated first, left to right: a NULL argument never skips
		// a later one's charges or errors (functions.md §3, cost.md §3).
		vals := make([]Value, 0, len(e.sargs))
		anyNull := false
		for _, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			anyNull = anyNull || v.kind == ValNull
			vals = append(vals, v)
		}
		if anyNull {
			return NullValue(), nil // NULL propagates
		}
		switch e.sfunc {
		case sfAbs:
			if vals[0].kind == ValInt || vals[0].kind == ValHost {
				// abs over an integer: |x| then range-check at the result type's boundary
				// (abs(i16 -32768) → 22003), exactly like reNeg. A host operand is an integer engine
				// kernel's over a host type of its class (engine_kernel.go).
				n := vals[0].num
				var err error
				if n == math.MinInt64 {
					err = overflowErr(e.result)
				} else if n < 0 {
					n = -n
				}
				if err == nil && !e.result.InRange(n) {
					err = overflowErr(e.result)
				}
				if e.kreg != nil && e.kreg.hostResult != nil {
					return e.kreg.intResult(IntValue(n), err)
				}
				if err != nil {
					return Value{}, err
				}
				return IntValue(n), nil
			}
			return DecimalValue(vals[0].decimal().abs()), nil
		case sfBitAnd, sfBitOr, sfBitXor, sfBitNot, sfShl, sfShr:
			var b int64
			if len(vals) > 1 {
				b = vals[1].num
			}
			v := IntValue(evalBitwise(e.sfunc, vals[0].num, b, e.result))
			if e.kreg != nil && e.kreg.hostResult != nil {
				return e.kreg.intResult(v, nil)
			}
			return v, nil
		case sfRound:
			var d Decimal
			if vals[0].kind == ValInt {
				d = decimalFromInt64(vals[0].num)
			} else {
				d = *vals[0].decimal()
			}
			places := int64(0)
			if len(vals) > 1 {
				places = vals[1].num
			}
			r, err := d.roundPlaces(places)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(r), nil
		case sfMakeInterval:
			// make_interval — six integer components plus the f64 secs. years/months →
			// months field (×12), weeks/days → days field (×7), hours/mins/secs → micros; an
			// i32/i64 field overflow traps 22008 (functions.md §11). The one float step (secs →
			// micros) is correctly-rounded + deterministic, so the interval is in-contract.
			secMicros, err := f64ToMicros(vals[6].asF64())
			if err != nil {
				return Value{}, err
			}
			iv, err := makeInterval(vals[0].num, vals[1].num, vals[2].num, vals[3].num, vals[4].num, vals[5].num, secMicros)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		case sfMakeTimestamp, sfMakeTimestamptz:
			// make_timestamp / make_timestamptz — the make_interval siblings (functions.md §11).
			// Assemble the wall clock from the five integer fields + the f64 sec (an out-of-range
			// field traps 22008). make_timestamptz then interprets that wall clock in a zone (the
			// session zone for the 6-arg form, the trailing timezone text for the 7-arg form),
			// charging one timezone unit like AT TIME ZONE; an unrecognized explicit zone is 22023.
			wall, err := makeTimestamp(vals[0].num, vals[1].num, vals[2].num, vals[3].num, vals[4].num, vals[5].asF64())
			if err != nil {
				return Value{}, err
			}
			if e.sfunc == sfMakeTimestamp {
				return TimestampValue(wall), nil
			}
			// make_timestamptz: interpret the wall clock in a zone → a UTC instant.
			m.Charge(costs.Timezone)
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
			var zr zoneRef
			if len(vals) == 7 {
				z, err := resolveMakeTimestamptzZone(env.exec.session.env, vals[6].str())
				if err != nil {
					return Value{}, err
				}
				zr = z
			} else {
				zr = env.exec.session.timeZone
			}
			inst, ok := localToInstantMicros(zr, wall)
			if !ok {
				return Value{}, errZoneShiftOutOfRange()
			}
			return TimestamptzValue(inst), nil
		case sfMakeDate:
			// make_date(year, month, day) — the make_timestamp sibling (functions.md §11): a
			// negative year is BC; year zero / a bad field / an out-of-range day count traps 22008.
			d, err := makeDate(vals[0].num, vals[1].num, vals[2].num)
			if err != nil {
				return Value{}, err
			}
			return DateValue(d), nil
		case sfMakeTime:
			// make_time(hour, min, sec) (spec/design/time.md §8): PG's float_time_overflows bounds;
			// sec folds to µs like make_timestamp's.
			t, err := makeTime(vals[0].num, vals[1].num, vals[2].asF64())
			if err != nil {
				return Value{}, err
			}
			return TimeValue(t), nil
		case sfLocalTime, sfLocalTimestamp:
			// LOCALTIME / LOCALTIMESTAMP (functions.md §12, time.md §8): the transaction clock read as a
			// session-zone wall clock — one timezone unit.
			zr := env.exec.session.timeZone
			m.Charge(costs.Timezone)
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
			clock := env.rng.transactionClockMicros(env.exec.session.env)
			local, ok := instantToLocalMicros(zr, clock)
			if !ok {
				return Value{}, errZoneShiftOutOfRange()
			}
			if e.sfunc == sfLocalTime {
				return TimeValue(timeOfDay(local)), nil
			}
			return TimestampValue(local), nil
		case sfCurrentDate:
			// CURRENT_DATE (functions.md §12, date.md §6): the transaction clock's day in the
			// session zone — the 'today' literal as a function. STABLE; dateClockValue charges the
			// timezone unit.
			return dateClockValue(env.exec, env.rng, m, 0)
		case sfDatePart:
			// date_part(field, source) — the float8-returning EXTRACT twin (timezones.md §9.2):
			// the shared extract kernel, then decimal → f64. The field is a RUNTIME text value
			// (case-insensitive, validated here — 22023 unrecognized / 0A000 unsupported-for-type,
			// like date_trunc's unit). A date source WIDENS TO MIDNIGHT and the timestamp matrix
			// applies (PG defines date_part(text, date) over ::timestamp — so 'hour' is 0 where
			// EXTRACT over a date is 0A000); the widen traps 22008 past the timestamp range. A
			// timestamptz source decomposes in the session zone with EXTRACT's exact selective
			// timezone charge. NULL propagation is the blanket case above.
			field := toLowerASCII(vals[0].str())
			var src extractSrc
			switch vals[1].kind {
			case ValDate:
				mid, err := dateMidnightMicros(int32(vals[1].num))
				if err != nil {
					return Value{}, err
				}
				src = extractSrc{kind: srcTs, local: mid}
			case ValTimestamp:
				src = extractSrc{kind: srcTs, local: vals[1].num}
			case ValInterval:
				src = extractSrc{kind: srcIv, iv: vals[1].interval()}
			case ValTime:
				src = extractSrc{kind: srcTime, time: vals[1].num}
			case ValTimestamptz:
				mc := vals[1].num
				if field == "epoch" || mc == posInfinity || mc == negInfinity {
					src = extractSrc{kind: srcTstz, instant: mc, local: mc, offsetSecs: 0}
				} else {
					zr := env.exec.session.timeZone
					m.Charge(costs.Timezone)
					if err := m.Guard(); err != nil {
						return Value{}, err
					}
					local, ok := instantToLocalMicros(zr, mc)
					if !ok {
						return Value{}, errZoneShiftOutOfRange()
					}
					off := int64(offsetAtRef(zr, floorDiv(mc, 1_000_000)).Utoff)
					src = extractSrc{kind: srcTstz, instant: mc, local: local, offsetSecs: off}
				}
			default:
				panic("resolver restricts date_part to date/ts/tstz/interval")
			}
			if canonicalField(field) == "julian" && src.kind != srcIv &&
				src.local != posInfinity && src.local != negInfinity {
				// PG's float8 julian formula, not the numeric value converted (timezones.md §9.2).
				return Float64Value(datePartJulian(src.local)), nil
			}
			// Over a ±infinity source PG's float8 result carries what EXTRACT's numeric cannot:
			// ±Infinity for a monotonic field, NULL for an oscillating one (timezones.md §9.2).
			out, err := extractPart(field, src)
			if err != nil {
				return Value{}, err
			}
			switch out.kind {
			case extractNull:
				return NullValue(), nil
			case extractPosInf:
				return Float64Value(math.Inf(1)), nil
			case extractNegInf:
				return Float64Value(math.Inf(-1)), nil
			}
			f, err := decimalToFloat64(out.dec)
			if err != nil {
				return Value{}, err
			}
			return Float64Value(f), nil
		case sfJustifyHours, sfJustifyDays, sfJustifyInterval:
			// interval normalizers (spec/design/interval.md §5.1). The NULL-input case is already
			// handled above.
			var iv Interval
			var err error
			switch e.sfunc {
			case sfJustifyHours:
				iv, err = justifyHours(vals[0].interval())
			case sfJustifyDays:
				iv, err = justifyDays(vals[0].interval())
			default:
				iv, err = justifyInterval(vals[0].interval())
			}
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		case sfAge:
			// age (spec/design/interval.md §5.2). The one-argument form is PG's SQL wrapper
			// age(CURRENT_DATE::timestamp[tz], x): the transaction clock's day in the session zone
			// (dateClockValue charges one timezone unit), widened to midnight — for timestamptz,
			// midnight read in the session zone (one more timezone unit). A timestamptz pair then
			// decomposes each finite operand in the session zone (one timezone unit each); any
			// ±infinity operand traps 22008 before any decomposition. The NULL-input case is
			// already handled above.
			var dt1 int64
			x := vals[0]
			if len(vals) == 1 {
				today, err := dateClockValue(env.exec, env.rng, m, 0)
				if err != nil {
					return Value{}, err
				}
				mid, err := dateMidnightMicros(int32(today.num))
				if err != nil {
					return Value{}, err
				}
				dt1 = mid
				if x.kind == ValTimestamptz {
					m.Charge(costs.Timezone)
					if err := m.Guard(); err != nil {
						return Value{}, err
					}
					instant, ok := localToInstantMicros(env.exec.session.timeZone, mid)
					if !ok {
						return Value{}, errZoneShiftOutOfRange()
					}
					dt1 = instant
				}
			} else {
				dt1 = vals[0].num
				x = vals[1]
			}
			dt2 := x.num
			if err := ageRejectInfinite(dt1, dt2); err != nil {
				return Value{}, err
			}
			local1, local2 := dt1, dt2
			if x.kind == ValTimestamptz {
				zr := env.exec.session.timeZone
				for _, p := range []*int64{&local1, &local2} {
					m.Charge(costs.Timezone)
					if err := m.Guard(); err != nil {
						return Value{}, err
					}
					local, ok := instantToLocalMicros(zr, *p)
					if !ok {
						return Value{}, errZoneShiftOutOfRange()
					}
					*p = local
				}
			}
			iv, err := age(dt1, dt2, local1, local2)
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		case sfUuidExtractVersion:
			// uuid extractors (spec/design/functions.md §12): pure bit inspection; NULL for a
			// non-RFC variant (and, for the timestamp, any version other than 1/7). The
			// NULL-input case is already handled above.
			if v, ok := uuidExtractVersion([]byte(vals[0].str())); ok {
				return IntValue(v), nil
			}
			return NullValue(), nil
		case sfUuidExtractTimestamp:
			if mc, ok := uuidExtractTimestampMicros([]byte(vals[0].str())); ok {
				return TimestamptzValue(mc), nil
			}
			return NullValue(), nil
		case sfUuidv4:
			// uuid generators (spec/design/entropy.md §3): draw from the per-statement seam
			// (env.rng), advancing the PRNG/counter. The NULL-arg case is handled above.
			b, err := env.rng.uuidV4(env.exec.session.env)
			if err != nil {
				return Value{}, err
			}
			return UUIDValue(b), nil
		case sfUuidv7:
			clock := env.rng.statementClockMicros(env.exec.session.env)
			shifted := clock
			if len(vals) == 1 {
				// The optional interval arg shifts the embedded instant via the existing
				// calendar-aware timestamptz arithmetic — in the session zone, as PG's
				// timestamptz_pl_interval does, each calendar step charging one timezone unit
				// (entropy.md §4, interval.md §5).
				if n := tsShiftZoneConsults(clock, vals[0].interval()); n != 0 {
					m.Charge(n * costs.Timezone)
					if err := m.Guard(); err != nil {
						return Value{}, err
					}
				}
				s, err := tsShiftZoned(clock, vals[0].interval(), false, env.exec.session.timeZone)
				if err != nil {
					return Value{}, err
				}
				shifted = s
			}
			b, err := env.rng.uuidV7(env.exec.session.env, shifted)
			if err != nil {
				return Value{}, err
			}
			return UUIDValue(b), nil
		case sfNow:
			// current-time functions (spec/design/entropy.md §1): now() reads the transaction clock,
			// resolved ONCE per transaction and reused (STABLE); clock_timestamp() reads the seam on
			// every call (VOLATILE). Both return the seam's micros directly as timestamptz.
			return TimestamptzValue(env.rng.transactionClockMicros(env.exec.session.env)), nil
		case sfClockTimestamp:
			return TimestamptzValue(env.rng.clockNowMicros(env.exec.session.env)), nil
		case sfNextval:
			// Sequence value functions (spec/design/sequences.md §4/§6). nextval charges an
			// additional sequence_advance unit (the catalog-tuple read+rewrite) and mutates the
			// per-statement pending state; currval is a pure session-state read. The NULL-arg case
			// is handled by the blanket propagation above.
			m.Charge(costs.SequenceAdvance)
			// The text names the sequence as one identifier (grammar.md §3).
			name, err := parseNameText(vals[0].str())
			if err != nil {
				return Value{}, err
			}
			n, err := env.exec.seqNextval(name)
			if err != nil {
				return Value{}, err
			}
			return IntValue(n), nil
		case sfCurrval:
			name, err := parseNameText(vals[0].str())
			if err != nil {
				return Value{}, err
			}
			n, err := env.exec.seqCurrval(name)
			if err != nil {
				return Value{}, err
			}
			return IntValue(n), nil
		case sfSetval:
			// setval charges sequence_advance (it rewrites the catalog tuple, like nextval). Arity 2
			// → isCalled defaults true; arity 3 → the boolean third argument.
			m.Charge(costs.SequenceAdvance)
			name, err := parseNameText(vals[0].str())
			if err != nil {
				return Value{}, err
			}
			isCalled := true
			if len(vals) > 2 {
				isCalled = vals[2].boolVal()
			}
			n, err := env.exec.seqSetval(name, vals[1].num, isCalled)
			if err != nil {
				return Value{}, err
			}
			return IntValue(n), nil
		case sfLastval:
			n, err := env.exec.seqLastval()
			if err != nil {
				return Value{}, err
			}
			return IntValue(n), nil
		case sfJsonbTypeof, sfJsonTypeof:
			// json/jsonb processing functions (B1, json-sql-functions.md §2). A jsonb arg is the node
			// directly; a json arg is parsed from its verbatim text on demand (json.md §4), then
			// dispatched to the same kernel. The NULL-input case is handled by the blanket
			// propagation above. Neither reads string contents, so a json arg is only lexed
			// (jsonArgShape, json.md §4.2).
			node, err := jsonArgShape(vals[0])
			if err != nil {
				return Value{}, err
			}
			return TextValue(jsonTypeofName(&node)), nil
		case sfJsonbArrayLength, sfJsonArrayLength:
			node, err := jsonArgShape(vals[0])
			if err != nil {
				return Value{}, err
			}
			n, err := jsonArrayLength(&node)
			if err != nil {
				return Value{}, err
			}
			return IntValue(n), nil
		case sfJsonbStripNulls:
			node, err := jsonArgNode(vals[0])
			if err != nil {
				return Value{}, err
			}
			return JSONBValue(jsonStripNulls(&node)), nil
		case sfJsonStripNulls:
			// json_strip_nulls returns json — render the stripped tree COMPACTLY (PG's json output
			// style), preserving the on-demand parse's key order.
			node, err := jsonArgNode(vals[0])
			if err != nil {
				return Value{}, err
			}
			stripped := jsonStripNulls(&node)
			return JSONValue(jsonCompactOut(&stripped)), nil
		case sfJsonbPretty:
			r, err := jsonbPrettyText(vals[0], m)
			if err != nil {
				return Value{}, err
			}
			return TextValue(r), nil
		case sfJsonSerialize:
			// JSON_SERIALIZE(v) → the value's text serialization (json-sql-functions.md §5): a json input
			// is its verbatim text, a jsonb input its canonical render (jsonbOut). STRICT: the NULL-input
			// case is handled by the blanket propagation above.
			switch vals[0].kind {
			case ValJSON:
				return growthResult(m, e.sargs, TextValue(vals[0].str()))
			case ValJSONB:
				return growthResult(m, e.sargs, TextValue(jsonbOut(vals[0].jsonb())))
			default:
				panic("BUG: resolver restricts JSON_SERIALIZE to json/jsonb")
			}
		case sfLength:
			// length(text) counts Unicode code points. Over bytea,
			// length is the byte count (string-functions.md §3–4).
			if vals[0].isBytea() {
				return IntValue(int64(len(vals[0].str()))), nil
			}
			body := vals[0].str()
			size := len(body)
			// Padding counts toward byte work but never adds a
			// continuation byte or a result character (bpchar.md §7).
			if vals[0].kind == ValBpchar {
				body = bpcharTrim(body)
			}
			n := int64(textLength(body))
			m.Charge(characterWork(size, n+int64(size-len(body))))
			return IntValue(n), nil
		case sfOctetLength:
			// octet_length(text) → i32 — the UTF-8 byte count (len of the Go string's bytes),
			// distinct from length's code-point count (string-functions.md §3). A bytea holds its
			// raw bytes in the same string, so the byte count is the same expression (§4).
			return IntValue(int64(len(vals[0].str()))), nil
		case sfBitLength:
			// bit_length(text) → i32 — the UTF-8 bit count = byte count × 8 (bytea: bytes × 8).
			return IntValue(int64(len(vals[0].str())) * 8), nil
		case sfSubstr:
			// substr / substring(text, start[, count]) → text — the function form of SUBSTRING;
			// over bytea the same window over bytes (string-functions.md §4).
			var count *int64
			if len(vals) > 2 {
				c := vals[2].num
				count = &c
			}
			if vals[0].isBytea() {
				r, err := substrBytes([]byte(vals[0].str()), vals[1].num, count)
				if err != nil {
					return Value{}, err
				}
				return ByteaValue(r), nil
			}
			r, err := substrChars(vals[0].str(), vals[1].num, count)
			if err != nil {
				return Value{}, err
			}
			return TextValue(r), nil
		case sfLeft:
			// left(text, n) → text — the first n characters (negative n drops the last |n|).
			return TextValue(leftChars(vals[0].str(), vals[1].num)), nil
		case sfRight:
			// right(text, n) → text — the last n characters (negative n drops the first |n|).
			return TextValue(rightChars(vals[0].str(), vals[1].num)), nil
		case sfLpad:
			// lpad(text, length[, fill]) → text — pad/truncate on the LEFT (default fill a space).
			fill := " "
			if len(vals) > 2 {
				fill = vals[2].str()
			}
			r, err := padChars(vals[0].str(), vals[1].num, fill, true, m)
			if err != nil {
				return Value{}, err
			}
			return TextValue(r), nil
		case sfRpad:
			// rpad(text, length[, fill]) → text — pad/truncate on the RIGHT (default fill a space).
			fill := " "
			if len(vals) > 2 {
				fill = vals[2].str()
			}
			r, err := padChars(vals[0].str(), vals[1].num, fill, false, m)
			if err != nil {
				return Value{}, err
			}
			return TextValue(r), nil
		case sfBtrim:
			// btrim(text[, chars]) → text — trim `chars`-set characters from both ends.
			if vals[0].isBytea() {
				// btrim(bytea, bytes) → bytea — the same trim over a byte set (§4).
				return ByteaValue(trimBytes([]byte(vals[0].str()), []byte(vals[1].str()), true, true)), nil
			}
			set := " "
			if len(vals) > 1 {
				set = vals[1].str()
			}
			return TextValue(trimChars(vals[0].str(), set, true, true)), nil
		case sfLtrim:
			// ltrim(text[, chars]) → text — trim `chars`-set characters from the LEFT end.
			if vals[0].isBytea() {
				// ltrim(bytea, bytes) → bytea — the same trim over a byte set (§4).
				return ByteaValue(trimBytes([]byte(vals[0].str()), []byte(vals[1].str()), true, false)), nil
			}
			set := " "
			if len(vals) > 1 {
				set = vals[1].str()
			}
			return TextValue(trimChars(vals[0].str(), set, true, false)), nil
		case sfRtrim:
			// rtrim(text[, chars]) → text — trim `chars`-set characters from the RIGHT end.
			if vals[0].isBytea() {
				// rtrim(bytea, bytes) → bytea — the same trim over a byte set (§4).
				return ByteaValue(trimBytes([]byte(vals[0].str()), []byte(vals[1].str()), false, true)), nil
			}
			set := " "
			if len(vals) > 1 {
				set = vals[1].str()
			}
			return TextValue(trimChars(vals[0].str(), set, false, true)), nil
		case sfReplace:
			// replace(text, from, to) → text — substring replace-all; empty `from` is a no-op.
			r, err := replaceText(vals[0].str(), vals[1].str(), vals[2].str(), m)
			if err != nil {
				return Value{}, err
			}
			return TextValue(r), nil
		case sfTranslate:
			// translate(text, from, to) → text — per-character map/delete.
			return TextValue(translateChars(vals[0].str(), vals[1].str(), vals[2].str())), nil
		case sfRepeat:
			// repeat(text, n) → text — concatenate the string n times.
			r, err := repeatText(vals[0].str(), vals[1].num, m)
			if err != nil {
				return Value{}, err
			}
			return TextValue(r), nil
		case sfReverse:
			// reverse(text) → text — the code points in reverse order.
			runes := []rune(vals[0].str())
			for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
				runes[i], runes[j] = runes[j], runes[i]
			}
			return TextValue(string(runes)), nil
		case sfStrpos:
			// strpos(text, substring) → i32 — 1-based code-point position, else 0. strings.Index
			// gives a BYTE offset; convert by counting code points in the prefix (empty sub → 1).
			if vals[0].isBytea() {
				// position(bytea, sub) → i32 — the 1-based byte position (§4); empty sub → 1, absent
				// (Index -1) → 0.
				return IntValue(int64(strings.Index(vals[0].str(), vals[1].str())) + 1), nil
			}
			idx := strings.Index(vals[0].str(), vals[1].str())
			if idx < 0 {
				return IntValue(0), nil
			}
			return IntValue(int64(utf8.RuneCountInString(vals[0].str()[:idx])) + 1), nil
		case sfSplitPart:
			// split_part(text, delimiter, n) → text — the n-th split field.
			r, err := splitPart(vals[0].str(), vals[1].str(), vals[2].num)
			if err != nil {
				return Value{}, err
			}
			return TextValue(r), nil
		case sfStartsWith:
			// starts_with(text, prefix) → boolean — string begins with prefix.
			return BoolValue(strings.HasPrefix(vals[0].str(), vals[1].str())), nil
		case sfAscii:
			// ascii(text) → i32 — the code point of the first character (empty → 0).
			for _, r := range vals[0].str() {
				return IntValue(int64(r)), nil // first rune
			}
			return IntValue(0), nil
		case sfChr:
			// chr(int) → text — the one-character string for a code point.
			r, err := chrText(vals[0].num)
			if err != nil {
				return Value{}, err
			}
			return TextValue(r), nil
		case sfInitcap:
			// initcap(text) → text — titlecase each word.
			return TextValue(initcapASCII(vals[0].str())), nil
		case sfToHex:
			// to_hex(int) → text — lowercase hex of the 64-bit two's-complement pattern.
			return TextValue(strconv.FormatUint(uint64(vals[0].num), 16)), nil
		case sfEncode:
			// encode(bytea, format) → text — hex / base64 / escape. bytea is held as raw bytes in Str.
			r, err := encodeBytea([]byte(vals[0].str()), vals[1].str())
			if err != nil {
				return Value{}, err
			}
			// A growth kernel: hex doubles its input (cost.md §8.1).
			return growthResult(m, e.sargs, TextValue(r))
		case sfDecode:
			// decode(text, format) → bytea — parse hex / base64 / escape back to bytes.
			r, err := decodeText(vals[0].str(), vals[1].str())
			if err != nil {
				return Value{}, err
			}
			return ByteaValue(r), nil
		case sfGetByte:
			// get_byte(bytea, n) → i32 — the n-th byte (0-based), unsigned.
			r, err := getByte([]byte(vals[0].str()), vals[1].num)
			if err != nil {
				return Value{}, err
			}
			return IntValue(r), nil
		case sfSetByte:
			// set_byte(bytea, n, v) → bytea — the n-th byte replaced by v's low 8 bits.
			r, err := setByte([]byte(vals[0].str()), vals[1].num, vals[2].num)
			if err != nil {
				return Value{}, err
			}
			return ByteaValue(r), nil
		case sfGetBit:
			// get_bit(bytea, n) → i32 — the n-th bit (0-based), 0 or 1.
			r, err := getBit([]byte(vals[0].str()), vals[1].num)
			if err != nil {
				return Value{}, err
			}
			return IntValue(r), nil
		case sfSetBit:
			// set_bit(bytea, n, v) → bytea — the n-th bit set to v (0 or 1).
			r, err := setBit([]byte(vals[0].str()), vals[1].num, vals[2].num)
			if err != nil {
				return Value{}, err
			}
			return ByteaValue(r), nil
		case sfToCharTimestamp, sfToCharTimestamptz, sfToCharInterval, sfToCharInt4, sfToCharInt8,
			sfToCharDecimal, sfToCharFloat4, sfToCharFloat8:
			// to_char(x, template) → text (formatting.md §3, §6). A growth kernel: the output is a
			// bounded multiple of the template (cost.md §8.1). A timestamptz is decomposed in the
			// session zone (one timezone unit).
			var out Value
			var err error
			tmpl := vals[1].str()
			switch e.sfunc {
			case sfToCharTimestamp:
				out, err = toCharTimestamp(vals[0].num, tmpl)
			case sfToCharTimestamptz:
				out, err = toCharTimestamptz(vals[0].num, env.exec.session.timeZone, tmpl, m)
			case sfToCharInterval:
				out, err = toCharInterval(vals[0].interval(), tmpl)
			case sfToCharInt4, sfToCharInt8:
				out, err = toCharInt(vals[0].num, e.sfunc == sfToCharInt8, tmpl)
			case sfToCharDecimal:
				out, err = toCharDecimal(*vals[0].decimal(), tmpl)
			default:
				out, err = toCharFloat(vals[0].asF64(), e.sfunc == sfToCharFloat4, tmpl)
			}
			if err != nil {
				return Value{}, err
			}
			return growthResult(m, e.sargs, out)
		case sfToTimestamp:
			// to_timestamp(text, template) → timestamptz (formatting.md §5): an offset-less reading is
			// interpreted in the session zone (one timezone unit).
			inst, err := toTimestampText(vals[0].str(), vals[1].str(), env.exec.session.timeZone, m)
			if err != nil {
				return Value{}, err
			}
			return TimestamptzValue(inst), nil
		case sfToDate:
			d, err := toDateText(vals[0].str(), vals[1].str())
			if err != nil {
				return Value{}, err
			}
			return DateValue(d), nil
		case sfToNumber:
			return toNumberText(vals[0].str(), vals[1].str(), m)
		case sfToTimestampEpoch:
			inst, err := toTimestampFloat(vals[0].asF64())
			if err != nil {
				return Value{}, err
			}
			return TimestamptzValue(inst), nil
		case sfMd5:
			// md5(text | bytea) → text — 32 lowercase hex digits. Text is held as UTF-8 and bytea as
			// raw bytes, both in Str, so one kernel serves both overloads.
			return TextValue(md5Hex([]byte(vals[0].str()))), nil
		case sfSha224, sfSha256, sfSha384, sfSha512:
			// sha224/sha256/sha384/sha512(bytea) → bytea — the raw SHA-2 digest.
			return ByteaValue(sha2Digest(e.sfunc, []byte(vals[0].str()))), nil
		case sfOverlay:
			// overlay(string, new, start[, count]) → text / bytea — the SQL OVERLAY splice; count
			// defaults to length(new) (characters for text, bytes for bytea). A growth kernel
			// (cost.md §8.1), free over constant operands.
			start := vals[2].num
			if vals[0].isBytea() {
				count := int64(len(vals[1].str()))
				if len(vals) > 3 {
					count = vals[3].num
				}
				r, err := overlayBytes([]byte(vals[0].str()), []byte(vals[1].str()), start, count)
				if err != nil {
					return Value{}, err
				}
				return growthResult(m, e.sargs, ByteaValue(r))
			}
			count := int64(utf8.RuneCountInString(vals[1].str()))
			if len(vals) > 3 {
				count = vals[3].num
			}
			r, err := overlayChars(vals[0].str(), vals[1].str(), start, count)
			if err != nil {
				return Value{}, err
			}
			return growthResult(m, e.sargs, TextValue(r))
		case sfByteaConcat:
			// bytea || bytea → bytea. A growth kernel (cost.md §8.1), free over constant operands.
			a, b := vals[0].str(), vals[1].str()
			out := make([]byte, 0, len(a)+len(b))
			out = append(out, a...)
			out = append(out, b...)
			return growthResult(m, e.sargs, ByteaValue(out))
		case sfTextConcat:
			// text || text → text. A growth kernel (cost.md §8.1), free over constant operands.
			return growthResult(m, e.sargs, TextValue(vals[0].str()+vals[1].str()))
		case sfQuoteLiteral:
			// quote_literal(text) → text — wrap as a SQL string literal. A growth kernel: quoting
			// doubles every quote (cost.md §8.1).
			return growthResult(m, e.sargs, TextValue(quoteLiteralText(vals[0].str())))
		case sfQuoteIdent:
			// quote_ident(text) → text — wrap as a SQL identifier; a growth kernel like quote_literal.
			return growthResult(m, e.sargs, TextValue(quoteIdentText(vals[0].str())))
		case sfLikeEscape:
			// like_escape(pattern, escape) → text — the LIKE … ESCAPE rewrite (grammar.md §22). A growth
			// kernel like quote_literal: it can double backslashes, and nests.
			out, err := likeEscapeText(vals[0].str(), vals[1].str())
			if err != nil {
				return Value{}, err
			}
			return growthResult(m, e.sargs, TextValue(out))
		case sfSimilarToEscape:
			// similar_to_escape(pattern [, escape]) → text — the SIMILAR TO translation (regex.md
			// §8f.1), a growth kernel like like_escape.
			var escape *string
			if len(vals) > 1 {
				esc := vals[1].str()
				escape = &esc
			}
			out, err := similarToEscape(vals[0].str(), escape)
			if err != nil {
				return Value{}, err
			}
			return growthResult(m, e.sargs, TextValue(out))
		case sfPi:
			// pi() — the constant π, no operand (float.md §8). In-contract: math.Pi is the same
			// f64 literal in every core.
			return Float64Value(math.Pi), nil
		case sfSign:
			// sign: -1 / 0 / +1. Decimal → numeric (scale 0); float → f64 (EXACT, in-contract).
			// sign(NaN) = sign(±0) = 0, sign(±Inf) = ±1 (PG dsign tests x > 0 / x < 0, so NaN → 0).
			if vals[0].kind == ValInt {
				// An integer coerced to the decimal overload (arg-coercion.md §4).
				s := int64(0)
				if vals[0].num > 0 {
					s = 1
				} else if vals[0].num < 0 {
					s = -1
				}
				return DecimalValue(decimalFromInt64(s)), nil
			}
			if vals[0].kind == ValDecimal {
				s := int64(1)
				if vals[0].decimal().IsZero() {
					s = 0
				} else if vals[0].decimal().neg {
					s = -1
				}
				return DecimalValue(decimalFromInt64(s)), nil
			}
			f := vals[0].asF64()
			r := 0.0
			if f > 0 {
				r = 1
			} else if f < 0 {
				r = -1
			}
			return Float64Value(r), nil
		case sfDiv:
			// div(a, b): the truncated integer quotient at scale 0, computed EXACTLY as
			// (a − a%b)/b — a − a%b is exactly q·b, so the division is exact and RoundToScale(0)
			// only drops the (already-zero) fraction. 22012 on a zero divisor (the a%b step traps).
			toDec := func(v Value) Decimal {
				if v.kind == ValInt {
					return decimalFromInt64(v.num)
				}
				return *v.decimal()
			}
			a, b := toDec(vals[0]), toDec(vals[1])
			rr, err := a.rem(b)
			if err != nil {
				return Value{}, err
			}
			diff, err := a.subtract(rr)
			if err != nil {
				return Value{}, err
			}
			q, err := diff.div(b)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(q.roundToScale(0)), nil
		case sfGcd:
			// gcd: integer operands → Euclid (a result whose magnitude overflows the promoted type →
			// 22003 — gcd(MinInt64, 0) and the rare i16-cap edge); a decimal operand → exact decimal
			// Euclid at scale max(sₐ, s_b). gcd(0, 0) = 0.
			if vals[0].kind == ValInt && vals[1].kind == ValInt {
				g, ok := gcdI64(vals[0].num, vals[1].num)
				if !ok || !e.result.InRange(g) {
					return Value{}, overflowErr(e.result)
				}
				return IntValue(g), nil
			}
			g, err := gcdDecimal(valueToDecimal(vals[0]), valueToDecimal(vals[1]))
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(g), nil
		case sfLcm:
			// lcm: |a/gcd·b|. Integer → the promoted type (an int64-overflow or out-of-result-type
			// magnitude → 22003); a decimal operand → exact at scale max(sₐ, s_b). lcm(_, 0) = 0.
			if vals[0].kind == ValInt && vals[1].kind == ValInt {
				l, ok := lcmI64(vals[0].num, vals[1].num)
				if !ok || !e.result.InRange(l) {
					return Value{}, overflowErr(e.result)
				}
				return IntValue(l), nil
			}
			l, err := lcmDecimal(valueToDecimal(vals[0]), valueToDecimal(vals[1]))
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(l), nil
		case sfFactorial:
			// factorial(n) = n! at scale 0. A negative operand → 22003. Each multiply is metered
			// (size-scaled decimal_work, guarded) so the cost ceiling bounds a large factorial
			// before its limb work runs (cost.md §3, §13); a product over the value cap traps 22003.
			n := vals[0].num
			if n < 0 {
				return Value{}, newError(NumericValueOutOfRange, "factorial of a negative number is undefined")
			}
			acc := decimalFromInt64(1)
			for k := int64(2); k <= n; k++ {
				kd := decimalFromInt64(k)
				m.Charge(costs.DecimalWork * (workMul(acc, kd) - 1))
				if err := m.Guard(); err != nil {
					return Value{}, err
				}
				prod, err := acc.mul(kd)
				if err != nil {
					return Value{}, err
				}
				acc = prod
			}
			return DecimalValue(acc), nil
		case sfWidthBucket:
			// width_bucket(op, low, high, count): the histogram bucket index. count > 0 (else 2201G);
			// dispatch numeric vs float on the operand; the raw index is range-checked to int4 (a
			// count+1 past int4 max → 22003).
			count := vals[3].num
			if count <= 0 {
				return Value{}, widthBucketErr("count must be greater than zero")
			}
			// The resolver guarantees the value trio is homogeneous: all float → the float kernel;
			// otherwise the numeric kernel (integers promote to decimal).
			var idx int64
			var err error
			if vals[0].kind == ValFloat32 || vals[0].kind == ValFloat64 {
				idx, err = widthBucketFloat(vals[0].asF64(), vals[1].asF64(), vals[2].asF64(), count)
			} else {
				idx, err = widthBucketNumeric(valueToDecimal(vals[0]), valueToDecimal(vals[1]), valueToDecimal(vals[2]), count)
			}
			if err != nil {
				return Value{}, err
			}
			if !scalarInt32.InRange(idx) {
				return Value{}, overflowErr(scalarInt32)
			}
			return IntValue(idx), nil
		case sfCeil, sfFloor, sfTrunc:
			// ceil/ceiling/floor/trunc: the float overloads go to the libm path (default below);
			// the decimal/integer overloads (decimal.md §6, functions.md §9) compute exactly here.
			// ceil/floor round to scale 0 toward ±∞ (a round-up carry can trap 22003); trunc
			// truncates toward zero to scale 0 or its n-place argument (never overflows).
			if vals[0].kind == ValFloat32 || vals[0].kind == ValFloat64 {
				return evalFloatFunc(e.sfunc, vals, e.result)
			}
			var d Decimal
			if vals[0].kind == ValInt {
				d = decimalFromInt64(vals[0].num)
			} else {
				d = *vals[0].decimal()
			}
			switch e.sfunc {
			case sfCeil:
				r, err := d.ceil()
				if err != nil {
					return Value{}, err
				}
				return DecimalValue(r), nil
			case sfFloor:
				r, err := d.floor()
				if err != nil {
					return Value{}, err
				}
				return DecimalValue(r), nil
			default: // sfTrunc
				places := int64(0)
				if len(vals) > 1 {
					places = vals[1].num
				}
				return DecimalValue(d.truncPlaces(places)), nil
			}
		case sfSqrt, sfExp, sfLn, sfLog10, sfPow:
			// EXACT-numeric transcendentals over decimal (decimal.md §8): a float operand falls to
			// the libm path; a decimal operand computes exactly via the PG-faithful kernel —
			// byte-identical across cores (unlike the float arms). Domain errors: sqrt of a negative
			// and the power domain errors → 2201F; ln of a non-positive → 2201E; overflow → 22003.
			// The overload decides the kernel: an integer argument coerced to a decimal overload
			// converts to decimal at scale 0 (arg-coercion.md §4).
			if e.result != scalarDecimal {
				return evalFloatFunc(e.sfunc, vals, e.result)
			}
			a := valueToDecimal(vals[0])
			var r Decimal
			var err error
			switch e.sfunc {
			case sfSqrt:
				r, err = a.decSqrtMetered(m)
			case sfExp:
				r, err = a.decExpMetered(m)
			case sfLn:
				r, err = a.decLnMetered(m)
			case sfLog10:
				r, err = a.decLog10Metered(m)
			default: // sfPow
				r, err = decPowerMetered(a, valueToDecimal(vals[1]), m)
			}
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(r), nil
		case sfLog:
			// `log` is decimal-only: 1-arg = base-10 log, 2-arg = log(base, num) in any base. An integer
			// argument coerced to the decimal overload converts to decimal (arg-coercion.md §4).
			a := valueToDecimal(vals[0])
			var r Decimal
			var err error
			if len(vals) > 1 {
				r, err = decLogMetered(a, valueToDecimal(vals[1]), m)
			} else {
				r, err = a.decLog10Metered(m)
			}
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(r), nil
		case sfScale:
			// scale(numeric) → the display (fractional-digit) scale, as i32 (always ≤ 16383). An
			// integer coerced to the decimal overload has scale 0 (arg-coercion.md §4).
			if vals[0].kind == ValInt {
				return IntValue(0), nil
			}
			return IntValue(int64(vals[0].decimal().scale)), nil
		case sfMinScale:
			// min_scale(numeric) → the smallest exact scale (trailing fractional zeros dropped).
			if vals[0].kind == ValInt {
				return IntValue(0), nil
			}
			return IntValue(int64(minScaleOf(*vals[0].decimal()))), nil
		case sfTrimScale:
			// trim_scale(numeric) → the value re-scaled down to its min_scale (exact; the dropped
			// digits are zeros, so RoundToScale does not round).
			if vals[0].kind == ValInt {
				return DecimalValue(decimalFromInt64(vals[0].num)), nil
			}
			d := *vals[0].decimal()
			return DecimalValue(d.roundToScale(minScaleOf(d))), nil
		default:
			// Float scalar functions (spec/design/float.md §8). `result` is the call's width
			// (Float32 only for abs; f64 for the rest, per the catalog).
			return evalFloatFunc(e.sfunc, vals, e.result)
		}
	case reArrayFunc:
		// A polymorphic array function (spec/design/array-functions.md §3). One operator_eval per
		// call; arguments charge their own. NULL handling is per-kernel (the introspectors
		// propagate, the builders are non-strict), so — unlike reScalarFunc — there is no blanket
		// NULL short-circuit here.
		m.Charge(costs.OperatorEval)
		vals := make([]Value, len(e.sargs))
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			vals[i] = v
		}
		// array_to_string renders its elements in the session zone (an amplifier that charges
		// itself, cost.md §8.1).
		if e.afunc == afToString {
			return arrayToStringValue(vals, env.exec.session.timeZone, m)
		}
		out, err := evalArrayFunc(e.afunc, vals, m)
		if err != nil {
			return Value{}, err
		}
		// The builders are growth kernels (cost.md §8.1), free over constant operands.
		if (e.afunc == afAppend || e.afunc == afPrepend || e.afunc == afCat) && !allConstant(e.sargs) {
			if err := chargeOutput(m, out); err != nil {
				return Value{}, err
			}
		}
		return out, nil
	case reRangeFunc:
		// A polymorphic range accessor (spec/design/range-functions.md §1). One operator_eval per
		// call; arguments charge their own. STRICT — the NULL short-circuit lives in the kernel.
		m.Charge(costs.OperatorEval)
		vals := make([]Value, len(e.sargs))
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			vals[i] = v
		}
		return evalRangeFunc(e.rfunc, vals)
	case reRangeCtor:
		// A range CONSTRUCTOR call (spec/design/range-functions.md §2). One operator_eval (like the
		// range accessors); arguments charge their own evaluation. Non-strict — the kernel turns a NULL
		// bound into an infinite bound, so there is no blanket NULL short-circuit.
		m.Charge(costs.OperatorEval)
		vals := make([]Value, len(e.sargs))
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			vals[i] = v
		}
		return evalRangeCtor(e.relem, vals, env.exec.inputZone())
	case reRangeOp:
		// A range BOOLEAN operator (spec/design/range-functions.md §3). One operator_eval; the operands
		// charge their own evaluation. STRICT — a NULL operand short-circuits to NULL in evalRangeOp.
		m.Charge(costs.OperatorEval)
		l, err := e.sargs[0].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		r, err := e.sargs[1].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		return evalRangeOp(e.rop, l, r, e.relem, env.exec.inputZone())
	case reRangeSetOp:
		// A range SET operator (spec/design/range-functions.md §4). One operator_eval; the operands
		// charge their own evaluation. STRICT — a NULL operand short-circuits to NULL in evalRangeSetOp.
		m.Charge(costs.OperatorEval)
		l, err := e.sargs[0].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		r, err := e.sargs[1].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		return evalRangeSetOp(e.rsop, l, r)
	case reVariadic:
		// A VARIADIC argument-counting call (spec/design/array-functions.md §12). One operator_eval
		// (the per-element/arg count walk is unmetered, like the array introspectors §3.3);
		// arguments charge their own. Non-strict — no blanket NULL short-circuit. The two forms
		// differ: the spread form counts the args' null-ness (never NULL); the VARIADIC-array form
		// returns NULL on a NULL whole-array, else counts the array's flattened elements' null-ness.
		m.Charge(costs.OperatorEval)
		if e.vfunc == vfConcat || e.vfunc == vfConcatWs || e.vfunc == vfFormat {
			return evalTextVariadic(e, row, env, m)
		}
		wantNulls := e.vfunc == vfNumNulls
		if e.variadicArray {
			v, err := e.sargs[0].eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			if v.IsNull() {
				return NullValue(), nil
			}
			return IntValue(int64(countNulls(v.arrayVal().Elements, wantNulls))), nil
		}
		vals := make([]Value, len(e.sargs))
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			vals[i] = v
		}
		return IntValue(int64(countNulls(vals, wantNulls))), nil
	case reJsonBuild:
		// A VARIADIC json/jsonb builder (json-sql-functions.md §2). Gather the argument values (the
		// spread form directly; the VARIADIC-array form spreads the lone array — a NULL array → NULL),
		// then build an array / object. Non-strict — a NULL argument is a JSON null (array) or a value
		// (object), so there is no blanket NULL short-circuit.
		m.Charge(costs.OperatorEval)
		var vals []Value
		if e.variadicArray {
			v, err := e.sargs[0].eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			if v.IsNull() {
				return NullValue(), nil
			}
			vals = make([]Value, len(v.arrayVal().Elements))
			copy(vals, v.arrayVal().Elements)
		} else {
			vals = make([]Value, len(e.sargs))
			for i, a := range e.sargs {
				v, err := a.eval(row, env, m)
				if err != nil {
					return Value{}, err
				}
				vals[i] = v
			}
		}
		m.Charge(costs.OperatorEval * int64(len(vals)))
		// A finite timestamptz at any depth renders in the session zone: one timezone unit each,
		// charged before rendering (json-sql-functions.md §2.2).
		var zoned int64
		for _, v := range vals {
			zoned += v.zoneRenderCount()
		}
		m.Charge(costs.Timezone * zoned)
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		// Each argument's static type: the spread form's own, the VARIADIC-array form's element.
		elemTy := func(i int) resolvedType {
			if e.variadicArray {
				return *e.jbTypes[0].elem
			}
			return e.jbTypes[i]
		}
		zone := env.exec.session.timeZone
		switch e.jbKind {
		case jbArray:
			if e.jbJson {
				// PG's json_build_array: each element's json image, joined with ", ".
				var b strings.Builder
				b.WriteByte('[')
				for i := range vals {
					if i > 0 {
						b.WriteString(", ")
					}
					if err := datumToJSON(vals[i], elemTy(i), zone, &b); err != nil {
						return Value{}, err
					}
				}
				b.WriteByte(']')
				// The builders nest their arguments one level (json.md §6.4).
				out := b.String()
				if err := checkJSONTextDepth(out); err != nil {
					return Value{}, err
				}
				return growthResult(m, e.sargs, JSONValue(out))
			}
			nodes := make([]JSONNode, len(vals))
			for i := range vals {
				node, err := datumToJSONB(vals[i], elemTy(i), zone)
				if err != nil {
					return Value{}, err
				}
				nodes[i] = node
			}
			out := JSONNode{Kind: JArray, Arr: nodes}
			if err := checkJSONDepth(&out); err != nil {
				return Value{}, err
			}
			return growthResult(m, e.sargs, JSONBValue(out))
		default: // jbObject
			if len(vals)%2 != 0 {
				return Value{}, newError(InvalidParameterValue,
					"argument list must have even number of elements")
			}
			if e.jbJson {
				// PG's json_build_object: `key : value` pairs joined with ", "; a key is always a JSON
				// string. A NULL key is 22004 (the jsonb form's is 22023).
				var b strings.Builder
				b.WriteByte('{')
				for i := 0; i < len(vals); i += 2 {
					if vals[i].IsNull() {
						return Value{}, objectKeyNull()
					}
					if i > 0 {
						b.WriteString(", ")
					}
					key, err := jsonKeyText(vals[i], zone)
					if err != nil {
						return Value{}, err
					}
					writeJSONString(key, &b)
					b.WriteString(" : ")
					if err := datumToJSON(vals[i+1], elemTy(i+1), zone, &b); err != nil {
						return Value{}, err
					}
				}
				b.WriteByte('}')
				out := b.String()
				if err := checkJSONTextDepth(out); err != nil {
					return Value{}, err
				}
				return growthResult(m, e.sargs, JSONValue(out))
			}
			members := make([]JSONMember, 0, len(vals)/2)
			for i := 0; i < len(vals); i += 2 {
				if vals[i].IsNull() {
					return Value{}, newError(InvalidParameterValue,
						"argument "+strconv.Itoa(i+1)+": key must not be null")
				}
				key, err := jsonKeyText(vals[i], zone)
				if err != nil {
					return Value{}, err
				}
				node, err := datumToJSONB(vals[i+1], elemTy(i+1), zone)
				if err != nil {
					return Value{}, err
				}
				members = append(members, JSONMember{Key: key, Val: node})
			}
			out := makeObject(members)
			if err := checkJSONDepth(&out); err != nil {
				return Value{}, err
			}
			return growthResult(m, e.sargs, JSONBValue(out))
		}
	case reJsonObject:
		// json_object / jsonb_object (json-sql-functions.md §2): build an object from text array(s).
		m.Charge(costs.OperatorEval)
		// STRICT: a NULL whole-array argument → SQL NULL, once every argument is evaluated
		// (functions.md §3: a strict call evaluates all its arguments).
		arrays := make([][]*string, 0, len(e.sargs))
		vals := make([]Value, 0, len(e.sargs))
		dims := make([]int, 0, len(e.sargs)) // each argument's dimensionality (ndim)
		args := make([]Value, 0, len(e.sargs))
		anyNull := false
		for _, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			anyNull = anyNull || v.IsNull()
			args = append(args, v)
		}
		if anyNull {
			return NullValue(), nil
		}
		for _, v := range args {
			arrays = append(arrays, valueToOptTextArray(v))
			vals = append(vals, v)
			dims = append(dims, len(v.arrayVal().Dims))
		}
		// Pair up keys/values: one array of alternating k/v (even length), or two arrays. The
		// shape rules are PostgreSQL's (json-sql-functions.md §2): the one-array form takes a 1-D
		// array (even length) or a 2-D array of pairs (`{{k,v},…}`, else "array must have two
		// columns"); the two-array form takes two 1-D arrays of one length; anything deeper is
		// 2202E "wrong number of array subscripts". An empty (0-D) array builds `{}`.
		type kvPair struct{ key, val *string }
		var pairs []kvPair
		if len(arrays) == 1 {
			flat := arrays[0]
			switch dims[0] {
			case 0, 1:
				if len(flat)%2 != 0 {
					return Value{}, newError(ArraySubscriptError, "array must have even number of elements")
				}
			case 2:
				if vals[0].arrayVal().Dims[1] != 2 {
					return Value{}, newError(ArraySubscriptError, "array must have two columns")
				}
			default:
				return Value{}, newError(ArraySubscriptError, "wrong number of array subscripts")
			}
			pairs = make([]kvPair, 0, len(flat)/2)
			for i := 0; i < len(flat); i += 2 {
				pairs = append(pairs, kvPair{flat[i], flat[i+1]})
			}
		} else {
			if dims[0] > 1 || dims[0] != dims[1] {
				return Value{}, newError(ArraySubscriptError, "wrong number of array subscripts")
			}
			if len(arrays[0]) != len(arrays[1]) {
				return Value{}, newError(ArraySubscriptError, "mismatched array dimensions")
			}
			pairs = make([]kvPair, 0, len(arrays[0]))
			for i := range arrays[0] {
				pairs = append(pairs, kvPair{arrays[0][i], arrays[1][i]})
			}
		}
		m.Charge(costs.OperatorEval * int64(len(pairs)))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		// A NULL key → 22004; a NULL value → JSON null, else a JSON string of its text.
		if e.jbJson {
			parts := make([]string, 0, len(pairs))
			for _, p := range pairs {
				if p.key == nil {
					return Value{}, objectKeyNull()
				}
				val := "null"
				if p.val != nil {
					val = jsonCompactOut(&JSONNode{Kind: JString, S: *p.val})
				}
				parts = append(parts, jsonCompactOut(&JSONNode{Kind: JString, S: *p.key})+" : "+val)
			}
			return growthResult(m, e.sargs, JSONValue("{"+strings.Join(parts, ", ")+"}"))
		}
		members := make([]JSONMember, 0, len(pairs))
		for _, p := range pairs {
			if p.key == nil {
				return Value{}, objectKeyNull()
			}
			node := JSONNode{Kind: JNull}
			if p.val != nil {
				node = JSONNode{Kind: JString, S: *p.val}
			}
			members = append(members, JSONMember{Key: *p.key, Val: node})
		}
		return growthResult(m, e.sargs, JSONBValue(makeObject(members)))
	case reJsonImage:
		// A JSON-image function (json-sql-functions.md §2.2): to_json / to_jsonb / array_to_json /
		// row_to_json / JSON_SCALAR. STRICT. A finite timestamptz at any depth charges one timezone unit, charged and
		// guarded before rendering (the array → text cast's rule, timezones.md §9.5).
		m.Charge(costs.OperatorEval)
		vals := make([]Value, len(e.sargs))
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			vals[i] = v
		}
		for _, v := range vals {
			if v.IsNull() {
				return NullValue(), nil
			}
		}
		pretty := len(vals) == 2 && vals[1].kind == ValBool && vals[1].boolVal()
		if zoned := vals[0].zoneRenderCount(); zoned > 0 {
			m.Charge(costs.Timezone * zoned)
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
		}
		zone := env.exec.session.timeZone
		if e.jiFunc == jiToJsonb {
			node, err := datumToJSONB(vals[0], *e.jiType, zone)
			if err != nil {
				return Value{}, err
			}
			// An array or composite of json/jsonb nests them deeper (json.md §6.4).
			if err := checkJSONDepth(&node); err != nil {
				return Value{}, err
			}
			return growthResult(m, e.sargs, JSONBValue(node))
		}
		var b strings.Builder
		var err error
		switch e.jiFunc {
		case jiRowToJson:
			err = compositeToJSON(*vals[0].composite(), e.jiType.comp, pretty, zone, &b)
		case jiArrayToJson:
			err = arrayToJSON(vals[0].arrayVal(), *e.jiType.elem, pretty, zone, &b)
		default: // jiToJson, jiJsonScalar
			err = datumToJSON(vals[0], *e.jiType, zone, &b)
		}
		if err != nil {
			return Value{}, err
		}
		// A jsonb element or field can nest a deep document (json.md §6.4).
		text := b.String()
		if err := checkJSONTextDepth(text); err != nil {
			return Value{}, err
		}
		return growthResult(m, e.sargs, JSONValue(text))
	case reJsonSetInsert:
		// jsonb_set / jsonb_insert (json-sql-functions.md §2): STRICT path mutation. Any NULL argument
		// → SQL NULL (a NULL path element is the kernel's 22004). One operator_eval; the args charge their own.
		// jsonb_set_lax is jsonb_set that is not strict in the value: a SQL NULL value is handled by
		// its null_value_treatment.
		m.Charge(costs.OperatorEval)
		args := make([]Value, len(e.sargs))
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			args[i] = v
		}
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		target, pathV, valueV, flagV := args[0], args[1], args[2], args[3]
		var valueNode JSONNode
		if e.psLax {
			if target.kind == ValNull || pathV.kind == ValNull || flagV.kind == ValNull {
				return NullValue(), nil
			}
			// An explicit NULL treatment is rejected even for a non-NULL value (PG).
			if args[4].kind != ValText {
				return Value{}, badNullValueTreatment()
			}
			if valueV.kind == ValNull {
				switch args[4].str() {
				case "raise_exception":
					return Value{}, nullValueRaised()
				case "use_json_null":
					valueNode = JSONNode{Kind: JNull}
				case "delete_key":
					// `#-` (jsonb_delete_path): removing a member never grows the document, so no
					// output charge and no depth check.
					path, err := jsonTextPathArg(pathV)
					if err != nil {
						return Value{}, err
					}
					out, err := jsonDeletePath(target.jsonb(), path)
					if err != nil {
						return Value{}, err
					}
					return JSONBValue(out), nil
				case "return_target":
					return target, nil
				default:
					return Value{}, badNullValueTreatment()
				}
			} else {
				// A non-NULL value (whatever the treatment says): jsonb_set.
				valueNode = *valueV.jsonb()
			}
		} else {
			if target.kind == ValNull || pathV.kind == ValNull || valueV.kind == ValNull || flagV.kind == ValNull {
				return NullValue(), nil
			}
			valueNode = *valueV.jsonb()
		}
		path, err := jsonTextPathArg(pathV)
		if err != nil {
			return Value{}, err
		}
		node := *target.jsonb() // resolver guarantees a jsonb target
		flag := flagV.kind == ValBool && flagV.boolVal()
		var out JSONNode
		if e.psMode == psSet {
			out, err = setPath(&node, path, &valueNode, flag)
		} else {
			out, err = insertPath(&node, path, &valueNode, flag)
		}
		if err != nil {
			return Value{}, err
		}
		// Inserting a document inside another can deepen the result (json.md §6.4).
		if err := checkJSONDepth(&out); err != nil {
			return Value{}, err
		}
		return growthResult(m, e.sargs, JSONBValue(out))
	case reJsonPathFn:
		// A scalar jsonpath query function (P2, jsonpath.md §5). STRICT: a NULL argument → NULL.
		m.Charge(costs.OperatorEval)
		vals := make([]Value, len(e.sargs))
		for i, a := range e.sargs {
			v, err := a.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			vals[i] = v
		}
		for _, v := range vals {
			if v.kind == ValNull {
				return NullValue(), nil
			}
		}
		// The jsonb_path_* functions take a vars object (one base object for .keyvalue() ids, checked
		// before evaluation even in silent mode) and a silent flag; the operators are PostgreSQL's
		// silent forms with no variables (jsonpath.md §3.1, §5).
		vars := jpVars{}
		silent := true
		if len(vals) == 4 {
			varsNode := vals[2].jsonb()
			if err := checkVarsObject(varsNode); err != nil {
				return Value{}, err
			}
			vars = jpObjectVars(varsNode)
			silent = vals[3].boolVal()
		}
		opts := jpEvalOpts{exists: e.jpFnKind == jpfExists || e.jpFnKind == jpfExistsSilent, vars: vars, prop: env.exec.session.env.propertyTable()}
		seq, ok, errored, err := evalJsonpath(vals[0], vals[1], opts, silent, m)
		if err != nil {
			return Value{}, err
		}
		if !ok {
			return NullValue(), nil
		}
		// Charge per produced item so a runaway `[*]` fan-out stays cost-proportional.
		m.Charge(costs.OperatorEval * int64(len(seq)))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		switch e.jpFnKind {
		case jpfExists, jpfExistsSilent:
			// Silent: a SQL/JSON error → SQL NULL.
			if errored {
				return NullValue(), nil
			}
			return BoolValue(len(seq) > 0), nil
		case jpfQueryFirst:
			if len(seq) == 0 {
				return NullValue(), nil
			}
			return JSONBValue(seq[0]), nil
		case jpfMatch, jpfMatchSilent:
			// jsonb_path_match: the path must produce EXACTLY one boolean item (or a JSON null — an
			// unknown predicate — which is SQL NULL). Silent (@@, or silent => true) suppresses
			// anything else to SQL NULL; an error ends the evaluation, and the items found before it
			// still decide.
			if len(seq) == 1 && seq[0].Kind == JBool {
				return BoolValue(seq[0].B), nil
			}
			if len(seq) == 1 && seq[0].Kind == JNull {
				return NullValue(), nil
			}
			if silent {
				return NullValue(), nil
			}
			return Value{}, newError(SingletonSQLJSONItemRequired, "single boolean result is expected")
		default: // jpfQueryArray
			// Wrapping the items in an array can deepen the result (json.md §6.4).
			out := JSONNode{Kind: JArray, Arr: seq}
			if err := checkJSONDepth(&out); err != nil {
				return Value{}, err
			}
			return growthResult(m, e.sargs, JSONBValue(out))
		}
	case reJsonSqlFn:
		// A SQL/JSON query function JSON_EXISTS / JSON_VALUE / JSON_QUERY (json-sql-functions.md §5,
		// S2). A NULL context / path → NULL; a SQL/JSON (class-22) error honors ON ERROR.
		m.Charge(costs.OperatorEval)
		cv, err := e.sargs[0].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		pv, err := e.sargs[1].eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if cv.kind == ValNull || pv.kind == ValNull {
			return NullValue(), nil
		}
		// Reading a json context as jsonb (a `\u0000` / unpaired surrogate raises) is the context's
		// conversion, not path evaluation, so ON ERROR does not catch it — as in PostgreSQL
		// (json.md §4.2). The conversion canonicalizes it, as PostgreSQL casts it (jsonpath.md §5).
		node, err := jsonpathContextNode(cv)
		if err != nil {
			return Value{}, err
		}
		compiled, err := compileMetered(pv.str(), m, env.exec.session.env.propertyTable())
		if err != nil {
			return Value{}, err
		}
		// The PASSING values, evaluated after the context and path (as in PostgreSQL) and outside ON
		// ERROR: each is a base object for .keyvalue() ids (jsonpath.md §3.1).
		passing := e.sargs[2 : 2+len(e.jsPassingNames)]
		defaults := jsonDefaults{row: row}
		if e.jsOnEmptyDefault >= 0 {
			defaults.onEmpty = e.sargs[e.jsOnEmptyDefault]
		}
		if e.jsOnErrorDefault >= 0 {
			defaults.onError = e.sargs[e.jsOnErrorDefault]
		}
		bindings, err := passingBindings(passing, e.jsPassingNames, row, env, m)
		if err != nil {
			return Value{}, err
		}
		opts := jpEvalOpts{exists: e.jsKind == jsExists, vars: jpPassingVarsOf(bindings, int64(len(passing)))}
		seq, err := compiled.Eval(node, opts, m)
		if err != nil {
			// A SQL/JSON (data-exception) error from path navigation is caught by ON ERROR; anything
			// else (a cost abort, a missing variable, etc.) propagates.
			if isSQLJSONError(err) {
				return applyJSONBehavior(e.jsOnError, jsonClauseError, defaults, err, jsonSqlReturning(e), env, m)
			}
			return Value{}, err
		}
		// Charge per produced item so a runaway `[*]` fan-out stays cost-proportional.
		m.Charge(costs.OperatorEval * int64(len(seq)))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		constant := true
		for _, a := range e.sargs[:2+len(e.jsPassingNames)] {
			constant = constant && rexprIsConstant(a)
		}
		return evalJSONSqlResult(e.jsKind, seq, jsonSqlReturning(e), e.jsWrapper, e.jsOnEmpty, e.jsOnError, defaults, constant, env, m)
	case reSubquery:
		m.Charge(costs.OperatorEval)
		if join := e.existence; join != nil {
			return join.probe(e.subPlan.sel, row, env, m)
		}
		// A correlated subquery (spec/design/grammar.md §26): re-executed once per outer row.
		// Push the current row onto the outer-row stack, run the inner plan, fold its accrued
		// cost into this meter, plus one operator_eval for the node.
		child := make([]storedRow, len(env.outer)+1)
		copy(child, env.outer)
		child[len(env.outer)] = row
		r, cost, err := env.exec.execHiddenQueryPlan(e.subPlan, child, env.params, env.ctes)
		if err != nil {
			return Value{}, err
		}
		m.chargeNested(cost)
		// The charged result is consumed by this expression and released once it has been used
		// (memory.md §5.3).
		held := r.bytes(m.query)
		switch e.subKind {
		case sqScalar:
			if r.count() > 1 {
				return Value{}, newError(CardinalityViolation, "more than one row returned by a subquery used as an expression")
			}
			v := NullValue() // 0 rows -> NULL (the static type was settled at resolve)
			if r.count() == 1 {
				v = subqueryRowValue(r.row(0), e.rowValued)
			}
			m.releaseQuery(held)
			return v, nil
		case sqArray:
			v, err := arraySubquery(e.subPlan, r)
			m.releaseQuery(held)
			return v, err
		case sqExists:
			// EXISTS ignores the select list entirely and is never NULL.
			m.releaseQuery(held)
			return BoolValue((r.count() > 0) != e.negated), nil
		default: // sqIn or sqQuantified
			lv, err := e.lhs.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			// A failed conversion leaves its summed cost uncharged.
			members, c, err := r.membership(env.exec, e)
			if err != nil {
				m.releaseQuery(held)
				return Value{}, err
			}
			m.Charge(c)
			v, err := members.probe(e, lv, m)
			m.releaseQuery(held)
			return v, err
		}
	case reInitPlan:
		// An uncorrelated subquery (grammar.md §26): run it on first use, then evaluate as the folded
		// form, either a constant or a cached membership list. It runs before
		// an IN / quantified left operand is evaluated.
		if err := env.exec.forceInitPlan(e, env.params, env.ctes, m); err != nil {
			return Value{}, err
		}
		switch e.subKind {
		case sqScalar, sqArray:
			return e.init.scalar.eval(row, env, m)
		case sqExists:
			return BoolValue(e.init.exists), nil
		default: // sqIn or sqQuantified
			m.Charge(costs.OperatorEval)
			lv, err := e.lhs.eval(row, env, m)
			if err != nil {
				return Value{}, err
			}
			return e.init.members.probe(e, lv, m)
		}
	case reInValues:
		// A folded uncorrelated `IN (subquery)` — the list is constant; test membership per row.
		m.Charge(costs.OperatorEval)
		lv, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		return inMembership(lv, e.list, e.negated, m)
	case reQuantified:
		// A quantified array comparison `lhs op ANY/ALL(array)` (array-functions.md §11) — the
		// array spelling of IN, the 3VL fold over the array's flattened elements.
		m.Charge(costs.OperatorEval)
		lv, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		av, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if av.IsNull() {
			return NullValue(), nil
		}
		return quantifiedMembership(e.op, e.quantAll, e.rowWise, lv, av.arrayVal().Elements, e.collation, m)
	case reWidthBucketArray:
		// width_bucket(operand, thresholds) (array-functions.md §14): strict like a scalar function —
		// both operands are evaluated, then either one NULL yields NULL.
		m.Charge(costs.OperatorEval)
		ov, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		tv, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		if ov.kind == ValNull || tv.kind == ValNull {
			return NullValue(), nil
		}
		return widthBucketArray(ov, tv, e.collation, m)
	default: // reDistinct
		m.Charge(costs.OperatorEval)
		a, err := e.lhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		b, err := e.rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		// IS [NOT] DISTINCT FROM is a comparison: a decimal pair charges its size-scaled
		// decimal_work like reCompare (spec/design/cost.md §3 "decimal_work").
		m.Charge(costs.DecimalWork * (decimalCmpWork(a, b) - 1))
		if err := m.Guard(); err != nil {
			return Value{}, err
		}
		// negated carries the NOT keyword: IS NOT DISTINCT FROM (negated) asks "are they
		// the same?"; IS DISTINCT FROM asks the opposite. Always a definite boolean — never
		// unknown (the null_safe discipline, functions.md §3).
		return BoolValue(a.notDistinctFrom(b) == e.negated), nil
	}
}

// likeMatch is the SQL LIKE matcher (spec/design/grammar.md §22): `%` matches any (possibly
// empty) run of characters, `_` exactly one character, and `\` (the default escape) makes the
// next pattern character literal. It iterates by Unicode code point (via []rune) so astral
// characters match `_` (a CLAUDE.md §8 determinism surface), via a two-pointer greedy
// backtracking walk identical across cores. It returns a 22025 error when the escape character
// is the LAST pattern character reached during matching (PostgreSQL's "LIKE pattern must not end
// with escape character") — data-dependent, since an earlier mismatch returns false first.
func likeMatch(subject, pattern string) (bool, error) {
	// Test an anchored literal without expanding the subject into runes.
	rest := strings.TrimPrefix(pattern, "%")
	literal := strings.TrimSuffix(rest, "%")
	if !strings.ContainsAny(literal, "%_\\") {
		leading, trailing := len(rest) < len(pattern), len(literal) < len(rest)
		switch {
		case leading && trailing:
			return strings.Contains(subject, literal), nil
		case leading:
			return strings.HasSuffix(subject, literal), nil
		case trailing:
			return strings.HasPrefix(subject, literal), nil
		default:
			return subject == literal, nil
		}
	}
	s := []rune(subject)
	p := []rune(pattern)
	si, pi := 0, 0
	// The last '%' position in the pattern (a backtrack point) and the subject index when it
	// was taken; -1 until a '%' has been seen.
	starPi, starSi := -1, 0
	for si < len(s) {
		switch {
		case pi < len(p) && p[pi] == '\\':
			// Escape: the next pattern character must match the subject literally.
			if pi+1 >= len(p) {
				return false, newError(InvalidEscapeSequence, "LIKE pattern must not end with escape character")
			}
			if s[si] == p[pi+1] {
				si++
				pi += 2
				continue
			}
			// literal mismatch → fall through to backtrack
		case pi < len(p) && p[pi] == '_':
			si++
			pi++
			continue
		case pi < len(p) && p[pi] == '%':
			starPi = pi
			starSi = si
			pi++
			continue
		case pi < len(p) && p[pi] == s[si]:
			si++
			pi++
			continue
		}
		// Mismatch: backtrack to the last '%' (it absorbs one more subject character), else no.
		if starPi >= 0 {
			pi = starPi + 1
			starSi++
			si = starSi
			continue
		}
		return false, nil
	}
	// Subject consumed: any pattern remainder must be all '%' to match.
	for pi < len(p) && p[pi] == '%' {
		pi++
	}
	return pi == len(p), nil
}

// dateMidnightMicros returns midnight (00:00:00) of a date as timestamp microseconds, preserving
// the ±infinity sentinels. A finite date whose midnight instant overflows the i64-µs timestamp
// range traps 22008 (jed's date range is wider than the timestamp range — date.md §1). A finite
// day count cannot land on a timestamp sentinel (i64 min/max are not multiples of a day's micros),
// so no sentinel-collision check is needed here; TsShift re-checks the shifted result anyway.
func dateMidnightMicros(d int32) (int64, error) {
	if d == datePosInfinity {
		return posInfinity, nil
	}
	if d == dateNegInfinity {
		return negInfinity, nil
	}
	mc, ok := mul64(int64(d), microsPerDay)
	if !ok {
		return 0, newError(DatetimeFieldOverflow, "date out of range")
	}
	return mc, nil
}

// evalDateArith evaluates a date arithmetic node (spec/design/date.md §6): date ± int → date
// (shift the i32 day count; ±infinity unchanged; a finite result beyond the i32 day range or onto
// a reserved sentinel traps 22008), date − date → i32 (days between; an ±infinity operand traps
// 22008; a difference beyond i32 traps 22008), and date ± interval → timestamp (the date widens to
// midnight, then the timestamp ± interval calendar shift). The resolver guarantees a Date operand
// is present and settled result.
func evalDateArith(op binaryOp, a, b Value, result scalarType) (Value, error) {
	dtOflow := func(msg string) error { return newError(DatetimeFieldOverflow, msg) }

	// date ± interval → timestamp: widen the date to midnight micros, then the calendar shift.
	if a.kind == ValInterval || b.kind == ValInterval {
		var d int32
		var iv Interval
		if a.kind == ValDate {
			d, iv = int32(a.num), b.interval()
		} else {
			d, iv = int32(b.num), a.interval()
		}
		mid, merr := dateMidnightMicros(d)
		if merr != nil {
			return Value{}, merr
		}
		r, terr := tsShift(mid, iv, op == opSub)
		if terr != nil {
			return Value{}, terr
		}
		return TimestampValue(r), nil
	}

	// date − date → i32 (days between); an ±infinity operand traps 22008.
	if a.kind == ValDate && b.kind == ValDate {
		x, y := int32(a.num), int32(b.num)
		if x == dateNegInfinity || x == datePosInfinity || y == dateNegInfinity || y == datePosInfinity {
			return Value{}, dtOflow("cannot subtract infinite dates")
		}
		diff := int64(x) - int64(y)
		if diff < int64(dateNegInfinity) || diff > int64(datePosInfinity) {
			return Value{}, dtOflow("date out of range")
		}
		return IntValue(diff), nil
	}

	// date ± int → date: shift the day count; a ±infinity date stays the same sentinel.
	var d int32
	var n int64
	if a.kind == ValDate {
		d, n = int32(a.num), b.num
	} else {
		d, n = int32(b.num), a.num
	}
	if d == dateNegInfinity || d == datePosInfinity {
		return DateValue(d), nil
	}
	var shifted int64
	var ok bool
	if op == opSub {
		shifted, ok = sub64(int64(d), n)
	} else {
		shifted, ok = add64(int64(d), n)
	}
	// A finite result must land strictly inside the i32 day range (the two extremes are the
	// reserved ±infinity sentinels — date.md §1); an i64 wrap or an out-of-range value traps 22008.
	if !ok || shifted <= int64(dateNegInfinity) || shifted >= int64(datePosInfinity) {
		return Value{}, dtOflow("date out of range")
	}
	return DateValue(int32(shifted)), nil
}

// evalTimeArith evaluates a time arithmetic node (spec/design/time.md §6): time − time → interval
// (the µs difference, months and days zero), time ± interval / interval + time → time (the
// interval's µs part only, wrapped into one day by a floor modulo — its months and days are ignored,
// as PostgreSQL's time_pl_interval), and date + time / time + date → timestamp (the date's midnight
// plus the time of day; a ±infinity date stays ±infinity; a result past the timestamp range traps
// 22008). The resolver guarantees a time operand is present and settled the result type.
func evalTimeArith(op binaryOp, a, b Value) (Value, error) {
	switch {
	case a.kind == ValTime && b.kind == ValTime:
		return IntervalValue(Interval{Micros: a.num - b.num}), nil
	case a.kind == ValInterval || b.kind == ValInterval:
		t, iv := a.num, b
		if a.kind == ValInterval {
			t, iv = b.num, a
		}
		if op == opSub {
			return TimeValue(timeSubMicros(t, iv.interval().Micros)), nil
		}
		return TimeValue(timeAddMicros(t, iv.interval().Micros)), nil
	case a.kind == ValDate || b.kind == ValDate:
		d, t := int32(a.num), b.num
		if b.kind == ValDate {
			d, t = int32(b.num), a.num
		}
		mid, err := dateMidnightMicros(d)
		if err != nil {
			return Value{}, err
		}
		r, err := tsShift(mid, Interval{Micros: t}, false)
		if err != nil {
			return Value{}, err
		}
		return TimestampValue(r), nil
	default:
		panic("resolver guarantees a time arithmetic pair")
	}
}

// evalArith evaluates an integer arithmetic op in 64-bit, trapping 22012 on a zero
// divisor and 22003 if the op overflows i64 OR the in-range result falls outside the
// declared result type (the i16+i16 → i16 boundary — spec/design/functions.md §7).
func evalArith(op binaryOp, x, y int64, result scalarType) (Value, error) {
	v, err := checkedInteger(op, x, y, result)
	if err != nil {
		return Value{}, err
	}
	return IntValue(v), nil
}

// Shared by the row evaluator and native batch arithmetic.
func checkedInteger(op binaryOp, x, y int64, result scalarType) (int64, error) {
	var v int64
	switch op {
	case opAdd:
		v = x + y
		if (y > 0 && v < x) || (y < 0 && v > x) {
			return 0, overflowErr(result)
		}
	case opSub:
		v = x - y
		if (y < 0 && v < x) || (y > 0 && v > x) {
			return 0, overflowErr(result)
		}
	case opMul:
		v = x * y
		if x != 0 && (v/x != y || (x == -1 && y == math.MinInt64)) {
			return 0, overflowErr(result)
		}
	case opDiv:
		if y == 0 {
			return 0, newError(DivisionByZero, "division by zero")
		}
		if x == math.MinInt64 && y == -1 {
			return 0, overflowErr(result)
		}
		v = x / y
	default: // OpMod
		if y == 0 {
			return 0, newError(DivisionByZero, "division by zero")
		}
		// `x % -1` is mathematically 0 for every x; Go computes it as 0 natively (no
		// overflow). Unlike division, modulo by -1 has no out-of-range result, so it does
		// NOT trap — matching PostgreSQL and the i16/i32 widths (spec/design/types.md §3).
		v = x % y
	}
	if !result.InRange(v) {
		return 0, overflowErr(result)
	}
	return v, nil
}

// scalarToText renders one non-null scalar as text — the any-scalar → text cast (spec/types/casts.toml,
// types.md §5). Every type uses its own output form, the same text a result cell renders (Render),
// except timestamptz, which renders in the SESSION zone (timezones.md §9.5) and charges the timezone
// unit for a finite instant (±infinity consult no zone). Shared by the scalar cast and the
// element-wise T[] → text[] cast.
func scalarToText(v Value, env *evalEnv, m *costMeter) (string, error) {
	switch v.kind {
	case ValText, ValBpchar, ValJSON, ValJSONPath:
		return v.str(), nil
	case ValTimestamptz:
		if v.num != negInfinity && v.num != posInfinity {
			m.Charge(costs.Timezone)
			if err := m.Guard(); err != nil {
				return "", err
			}
		}
		return renderTimestamptzIn(v.num, env.exec.session.timeZone)
	case ValHost:
		if v.zoneRendered() {
			// A host type naming timestamptz_io renders as timestamptz does (builtin-registration.md
			// §7 step 6c item 6c).
			if v.num != negInfinity && v.num != posInfinity {
				m.Charge(costs.Timezone)
				if err := m.Guard(); err != nil {
					return "", err
				}
			}
			return renderTimestamptzIn(v.num, env.exec.session.timeZone)
		}
		return v.String(), nil
	default:
		return v.String(), nil
	}
}

// evalCast evaluates a (non-NULL) CAST to target. int→int range-checks (22003); int→decimal
// widens then coerces to the typmod; decimal→int rounds half-away to scale 0 then range-checks
// (22003); decimal→decimal re-scales to the typmod (spec/design/decimal.md §6).
// castBetweenByteClasses is an intrinsic cast between the bytes(n) and varbytes classes' preloaded
// types (uuid ⇄ bytea, jed casts PG lacks; casts.toml, types.md §14) into target h: the source's raw
// bytes, exactly n of them into bytes(n); any other length traps 22P02 (the wrong-width body — no
// PG code to match).
func castBetweenByteClasses(v Value, h *hostTypeEntry) (Value, error) {
	if h.class() == layoutBytes && len(v.str()) != int(h.width) {
		return Value{}, newError(InvalidTextRepresentation,
			fmt.Sprintf("invalid length for type %s: %d bytes (expected %d)", h.name, len(v.str()), h.width))
	}
	return hostValueOf(h, v.str()), nil
}

// castIntoEntry is a cast into a built-in type with no scalar member whose values are inline (json,
// jsonb, jsonpath; builtin-registration.md §3.6 item 5): casts.toml's casts into it (text, bpchar,
// jsonb → json) are PostgreSQL's I/O casts (json.md §6.1), the source's text read by the type's
// input (22P02 on malformed text): text validates and keeps its bytes, jsonb renders its canonical
// form. A codec with a session input reads the text by it under the session, metered (text →
// jsonpath compiles per row under the session's casing table, charged as jsonpath_compile,
// jsonpath.md §7; 42601 malformed). A value of the type itself is the identity.
func castIntoEntry(v Value, h *hostTypeEntry, env *evalEnv, m *costMeter) (Value, error) {
	if v.kind == h.valueKind {
		return v, nil
	}
	s, err := scalarToText(v, env, m)
	if err != nil {
		return Value{}, err
	}
	if h.sessionInput != nil {
		out, err := h.sessionInput(s, env.exec.session.env.propertyTable(), m)
		if err != nil {
			return Value{}, err
		}
		return Value{kind: h.valueKind, ref: out}, nil
	}
	return parseHost(h, s)
}

func evalCast(v Value, target scalarType, typmod *decimalTypmod, temporal *temporalTypmod) (Value, error) {
	// The JSON cast matrix (spec/design/json.md §6.1): a cast into json or jsonb is castIntoEntry's.
	if v.kind == ValText {
		// text → interval (types.md §5): the literal's own input per row — parseInterval
		// (22007/22008). A runtime text is
		// read WITHOUT the qualifier and then cut to it, as PostgreSQL's CoerceViaIO + interval_scale
		// does (interval.md §6.1) — only a literal or an assigned/record string is read under the
		// qualifier.
		if target.IsInterval() {
			iv, err := parseInterval(v.str())
			if err == nil {
				iv, err = adjustIntervalTypmod(iv, temporal)
			}
			if err != nil {
				return Value{}, err
			}
			return IntervalValue(iv), nil
		}
		// text → numeric/boolean (the runtime-text-cast slice, grammar.md §36): the same per-row
		// coercion the `type 'string'` literal folds at resolve, run here over the runtime string.
		// The resolver admits only int/decimal/float/bool targets for a text source
		// (uuid/interval/bytea/json/jsonb are the arms above). Malformed → 22P02, out of range → 22003 (per row).
		if target.IsBool() {
			b, err := parseBoolLiteral(v.str())
			if err != nil {
				return Value{}, err
			}
			return BoolValue(b), nil
		}
		if target.IsDecimal() {
			d, err := parseDecimalLiteral(v.str())
			if err != nil {
				return Value{}, err
			}
			d, err = coerceDecimal(d, typmod)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(d), nil
		}
		if target.IsFloat32() {
			f, err := parseFloatLiteral(v.str(), scalarFloat32)
			if err != nil {
				return Value{}, err
			}
			return Float32Value(float32(f)), nil
		}
		if target.IsFloat64() {
			f, err := parseFloatLiteral(v.str(), scalarFloat64)
			if err != nil {
				return Value{}, err
			}
			return Float64Value(f), nil
		}
		// An int target (i16/i32/i64): parseIntLiteral range-checks against target (22003).
		n, err := parseIntLiteral(v.str(), target)
		if err != nil {
			return Value{}, err
		}
		return IntValue(n), nil
	}
	// A qualified interval over a value already of the type (the typmod scaling cast — interval.md
	// §6.1).
	if v.kind == ValInterval && target.IsInterval() {
		iv, err := adjustIntervalTypmod(v.interval(), temporal)
		if err != nil {
			return Value{}, err
		}
		return IntervalValue(iv), nil
	}
	// uuid ⇄ bytea is castBetweenByteClasses (each target is its entry, which has no scalar).
	if v.isUUID() || v.isBytea() {
		panic("BUG: resolver rejects this uuid or bytea cast target")
	}
	// json ⇄ jsonb and their identities are castIntoEntry's (json → text and jsonb → text are
	// scalarToText's).
	if v.kind == ValJSON || v.kind == ValJSONB {
		panic("BUG: resolver rejects this json cast target")
	}
	if v.kind == ValBool {
		// boolean → boolean is the identity cast (`x::boolean` on a boolean).
		if target.IsBool() {
			return v, nil
		}
		// boolean → i32 (the boolean cast slice, casts.toml): true → 1, false → 0. The resolver
		// guarantees the only non-bool target is i32.
		if v.boolVal() {
			return IntValue(1), nil
		}
		return IntValue(0), nil
	}
	if v.kind == ValInt {
		// i32 → boolean (the boolean cast slice, casts.toml): 0 → false, any nonzero (incl. negative)
		// → true. The resolver guarantees the source is i32, so v.Int is already in i32 range.
		if target.IsBool() {
			return BoolValue(v.num != 0), nil
		}
		// int -> float (explicit, lossy; nearest binary, ties-to-even; never traps — float.md §6).
		if target.IsFloat32() {
			return Float32Value(intToFloat32(v.num)), nil
		}
		if target.IsFloat64() {
			return Float64Value(intToFloat64(v.num)), nil
		}
		if target.IsDecimal() {
			d, err := coerceDecimal(decimalFromInt64(v.num), typmod)
			if err != nil {
				return Value{}, err
			}
			return DecimalValue(d), nil
		}
		if !target.InRange(v.num) {
			return Value{}, overflowErr(target)
		}
		return IntValue(v.num), nil
	}
	if v.isFloat() {
		f := v.asF64()
		switch {
		case target.IsFloat64():
			// f32 -> f64 (lossless widen) or f64 -> f64 (identity).
			return Float64Value(f), nil
		case target.IsFloat32():
			// f64 -> f32 (lossy, ties-to-even; finite overflow -> 22003) or f32 -> f32.
			r, err := float64ToFloat32(f)
			if err != nil {
				return Value{}, err
			}
			return Float32Value(r), nil
		case target.IsDecimal():
			// float -> decimal: exact decimal of the value, then typmod scale (NaN/±Inf -> 22003).
			return floatToDecimal(f, typmod)
		default: // an integer target: round half-away, range-check (NaN/±Inf -> 22003).
			n, err := floatToInt(f, target)
			if err != nil {
				return Value{}, err
			}
			return IntValue(n), nil
		}
	}
	// v.Kind == ValDecimal
	if target.IsFloat32() {
		// decimal -> f32 (explicit, lossy; finite overflow -> 22003).
		r, err := decimalToFloat32(*v.decimal())
		if err != nil {
			return Value{}, err
		}
		return Float32Value(r), nil
	}
	if target.IsFloat64() {
		r, err := decimalToFloat64(*v.decimal())
		if err != nil {
			return Value{}, err
		}
		return Float64Value(r), nil
	}
	if target.IsDecimal() {
		d, err := coerceDecimal(*v.decimal(), typmod)
		if err != nil {
			return Value{}, err
		}
		return DecimalValue(d), nil
	}
	n, ok := v.decimal().toInt64Round()
	if !ok || !target.InRange(n) {
		return Value{}, overflowErr(target)
	}
	return IntValue(n), nil
}

// toDecimal widens a numeric value to Decimal (an integer operand of decimal arithmetic).
func toDecimal(v Value) Decimal {
	if v.kind == ValDecimal {
		return *v.decimal()
	}
	return decimalFromInt64(v.num)
}

// decimalArithWork is the decimal_work W of an arithmetic node — which group-count formula
// applies per op (spec/design/cost.md §3 "decimal_work"). The evaluator charges W − 1 before
// the op runs.
func decimalArithWork(op binaryOp, a, b Decimal) int64 {
	switch op {
	case opAdd, opSub:
		return workLinear(a, b)
	case opMul:
		return workMul(a, b)
	case opDiv:
		return workDiv(a, b)
	default: // OpMod
		return workMod(a, b)
	}
}

// decimalCmpWork is the decimal_work W of a comparison over a decimal(-promotable) pair — the
// aligned linear formula after int→decimal promotion; 1 (no charge) for any other pair,
// including a NULL side, where no decimal compare runs (spec/design/cost.md §3 "decimal_work").
func decimalCmpWork(a, b Value) int64 {
	switch {
	case a.kind == ValDecimal && b.kind == ValDecimal:
		return workLinear(*a.decimal(), *b.decimal())
	case a.kind == ValDecimal && b.kind == ValInt:
		var buf [3]uint32
		return workLinear(*a.decimal(), decimalFromInt64Buf(b.num, &buf))
	case a.kind == ValInt && b.kind == ValDecimal:
		var buf [3]uint32
		return workLinear(decimalFromInt64Buf(a.num, &buf), *b.decimal())
	case a.kind == ValHost && b.kind == ValHost:
		// Two values of a decimal-class host type compare as decimals do (host-types.md §10).
		if ad, ok := a.ref.(*Decimal); ok {
			if bd, ok := b.ref.(*Decimal); ok {
				return workLinear(*ad, *bd)
			}
		}
		return 1
	default:
		return 1
	}
}

// varlenCompareWork is the varlen_compare W of a comparison over a variable-length scalar pair —
// the SHORTER operand's length (code points for text, bytes for bytea), clamped to >= 1. A byte /
// code-point comparison stops at the first differing position or the end of the shorter operand,
// so min is a true upper bound on the work (spec/design/cost.md §3 "varlen_compare"). Any other
// pair — including a NULL side or a non-varlen type — returns 1 (no charge).
func varlenCompareWork(a, b Value) int64 {
	var n int
	switch {
	case a.kind == ValText && b.kind == ValText:
		n = utf8.RuneCountInString(a.str())
		if m := utf8.RuneCountInString(b.str()); m < n {
			n = m
		}
	case a.kind == ValBpchar && b.kind == ValBpchar:
		// A bpchar pair compares its stripped values (bpchar.md §11).
		n = utf8.RuneCountInString(bpcharTrim(a.str()))
		if m := utf8.RuneCountInString(bpcharTrim(b.str())); m < n {
			n = m
		}
	case b.kind == ValHost && a.hostVarbytes():
		// A varbytes body (bytea's, the preloaded type, or a host type's of that class): metered by
		// its bytes (spec/design/host-types.md §10, layout-classes.md §10).
		n = len(a.str())
		if len(b.str()) < n {
			n = len(b.str())
		}
	default:
		return 1
	}
	if n < 1 {
		return 1
	}
	return int64(n)
}

// opCostOverrides maps an operator NAME to its per-operator cost base, for the Operators rows
// whose catalog Cost is non-default (functions.md §8). Empty while every built-in uses the uniform
// OperatorEval; authoring a Cost in catalog.toml populates it (a pure data change, no code). The
// Cost == 0 sentinel means "use OperatorEval". Built once at package init from the process-wide built-in registry (builtin-registration.md §2).
var opCostOverrides = func() map[string]int64 {
	m := map[string]int64{}
	for _, o := range builtinTier().operators {
		if o.Cost != 0 {
			m[o.Name] = o.Cost
		}
	}
	return m
}()

// evalBitwise is an integer bitwise operator over two's-complement values at result's width
// (spec/design/functions.md §2.1). A shift masks its count (& 31, & 63 for i64), runs at 32 bits for
// a narrower type and drops the bits past the result's width. Never fails.
func evalBitwise(op scalarFunc, a, b int64, result scalarType) int64 {
	switch op {
	case sfBitAnd:
		return a & b
	case sfBitOr:
		return a | b
	case sfBitXor:
		return a ^ b
	case sfBitNot:
		return ^a
	}
	if result == scalarInt64 {
		if op == sfShl {
			return a << uint(b&63)
		}
		return a >> uint(b&63)
	}
	v := int32(a) >> uint(b&31)
	if op == sfShl {
		v = int32(a) << uint(b&31)
	}
	if result == scalarInt16 {
		return int64(int16(v))
	}
	return int64(v)
}

// operatorCost is the cost an operator's evaluation charges: its catalog Cost base if authored, else
// the uniform OperatorEval (cost.md §3). The len==0 fast path keeps the common all-default case a
// single check, so no per-node map lookup happens until a weight is actually tuned.
func operatorCost(name string) int64 {
	if len(opCostOverrides) == 0 {
		return costs.OperatorEval
	}
	if c, ok := opCostOverrides[name]; ok {
		return c
	}
	return costs.OperatorEval
}

// catalogName is the catalog operator name (catalog.toml) for an arithmetic or comparison BinaryOp —
// the key for its per-operator Cost base (functions.md §8, operatorCost).
func (op binaryOp) catalogName() string {
	switch op {
	case opAdd:
		return "add"
	case opSub:
		return "sub"
	case opMul:
		return "mul"
	case opDiv:
		return "div"
	case opMod:
		return "mod"
	case opEq:
		return "eq"
	case opNe:
		return "ne"
	case opLt:
		return "lt"
	case opGt:
		return "gt"
	case opLe:
		return "le"
	case opGe:
		return "ge"
	default:
		// Only arithmetic/comparison BinaryOps flow through here (reArith/reCompare); any other
		// is a non-operator name ⇒ operatorCost falls back to the uniform operator_eval.
		return ""
	}
}

// evalDecimalArith evaluates decimal arithmetic with PG's result-scale rules
// (spec/design/decimal.md §4), trapping 22003 at the cap and 22012 on a zero divisor/modulus.
func evalDecimalArith(op binaryOp, a, b Decimal) (Value, error) {
	var (
		r   Decimal
		err error
	)
	switch op {
	case opAdd:
		r, err = a.add(b)
	case opSub:
		r, err = a.subtract(b)
	case opMul:
		r, err = a.mul(b)
	case opDiv:
		r, err = a.div(b)
	default: // OpMod
		r, err = a.rem(b)
	}
	if err != nil {
		return Value{}, err
	}
	return DecimalValue(r), nil
}

// jsonGetVerbatim is a `json` accessor operator over a verbatim-text base (json.md §4,
// json-sql-functions.md §1): `-> ->>` take a key (text) or index (int), `#> #>>` a text[] path (a
// NULL element misses, PG). `-> #>` return the matched sub-text as json exactly as written; `->> #>>`
// render it as text (a string de-escaped, a JSON null → SQL NULL). An EMPTY `#>` path returns the
// whole document.
func jsonGetVerbatim(op jsonGetOp, text string, arg Value) (Value, error) {
	var steps []verbatimStep
	switch op {
	case jgArrow, jgArrowText:
		if arg.kind == ValText {
			steps = []verbatimStep{{key: arg.str(), hasKey: true}}
		} else { // ValInt — resolver guarantees a text/int arg for -> / ->>
			steps = []verbatimStep{{index: arg.num, hasIndex: true}}
		}
	default: // jgHashArrow, jgHashArrowText — a text[] path
		arr := arg.arrayVal()
		steps = make([]verbatimStep, 0, len(arr.Elements))
		for _, el := range arr.Elements {
			if el.kind == ValNull {
				return NullValue(), nil
			}
			idx, ok := jsonPathStepIndex(el.str())
			steps = append(steps, verbatimStep{key: el.str(), hasKey: true, index: idx, hasIndex: ok})
		}
	}
	// PG's get_worker lexes the WHOLE document with need_escapes, so a `\u0000` or an unpaired
	// surrogate anywhere in it raises, matched or not (json.md §4.2).
	if err := checkJSONEscapes(text); err != nil {
		return Value{}, err
	}
	var sub string
	if len(steps) == 0 {
		sub = verbatimWhole(text)
	} else {
		found, ok, err := verbatimGet(text, steps)
		if err != nil {
			return Value{}, err
		}
		if !ok {
			return NullValue(), nil
		}
		sub = found
	}
	switch op {
	case jgArrow, jgHashArrow:
		return JSONValue(sub), nil
	default: // jgArrowText, jgHashArrowText
		s, ok, err := verbatimToText(sub)
		if err != nil {
			return Value{}, err
		}
		if !ok {
			return NullValue(), nil
		}
		return TextValue(s), nil
	}
}

// evalOrChain evaluates a left-deep OR chain — `a OR b OR c`, or an IN list's desugar (grammar.md
// §20) — iteratively down its left spine instead of recursing into each lhs, so the native stack it
// uses does not grow with the chain (cost.md §7). The charges and the short-circuit are exactly the
// recursive form's: every OR node on the spine is charged first (the recursion charges each on entry
// before descending into its lhs), then the operands are evaluated left to right, folding with the
// Kleene OR and stopping at the first TRUE, which is returned as is. Called for a node whose lhs is
// itself an OR; a plain `a OR b` keeps the inline form.
func evalOrChain(e *rExpr, row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	// The spine, root first. A chain of a few elements stays in the stack buffer; only a long IN
	// list spills to the heap.
	var buf [16]*rExpr
	spine := buf[:0]
	node := e
	for node.kind == reOr {
		m.Charge(operatorCost("or"))
		spine = append(spine, node)
		node = node.lhs
	}
	acc, err := node.eval(row, env, m)
	if err != nil {
		return Value{}, err
	}
	for i := len(spine) - 1; i >= 0; i-- {
		if to3(acc) == tvTrue {
			return acc, nil
		}
		b, err := spine[i].rhs.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		acc = boolOr(acc, b)
	}
	return acc, nil
}

// evalInList evaluates a reInList (`x IN (…)`, grammar.md §20) exactly as its left-deep OR chain
// evaluates (cost.md §7f): one `or` charge per chain node — n − 1 — before any operand, then the
// operands left to right, folding with the Kleene OR and stopping at the first TRUE, which is returned
// as is.
func evalInList(operands []*rExpr, row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	for range operands[1:] {
		m.Charge(operatorCost("or"))
	}
	acc, err := operands[0].eval(row, env, m)
	if err != nil {
		return Value{}, err
	}
	for _, operand := range operands[1:] {
		if to3(acc) == tvTrue {
			return acc, nil
		}
		b, err := operand.eval(row, env, m)
		if err != nil {
			return Value{}, err
		}
		acc = boolOr(acc, b)
	}
	return acc, nil
}

// evalArrayCastValue converts a non-NULL operand value of a reArrayCast to the target before its
// element typmod applies (spec/design/array.md §7/§13).
func (e *rExpr) evalArrayCastValue(v Value, env *evalEnv, m *costMeter) (Value, error) {
	if e.castElem == nil {
		// array → text: render via array_out (PG-byte-exact §7). A timestamptz at any depth
		// renders in the SESSION zone, one timezone unit per finite instant, charged before
		// rendering like the scalar text cast (timezones.md §9.5). A growth kernel: element
		// quoting can expand strings (cost.md §8.1).
		a := v.arrayVal()
		var zoned int64
		for _, el := range a.Elements {
			zoned += el.zoneRenderCount()
		}
		if zoned > 0 {
			m.Charge(costs.Timezone * zoned)
			if err := m.Guard(); err != nil {
				return Value{}, err
			}
		}
		zone := env.exec.session.timeZone
		text, err := arrayOutZoned(a, &zone)
		if err != nil {
			return Value{}, err
		}
		return growthResult(m, []*rExpr{e.operand}, TextValue(text))
	}
	if v.kind == ValText {
		// runtime text → T[]: coerce the per-row string via array_in against the target element
		// ColType (22P02 malformed / 2202E inverted bound — the same as the '{…}'::T[] literal).
		return coerceStringToArray(v.str(), *e.castElem, env.exec.inputZone())
	}
	// The identity cast to a typmod'd target: the elements already have the target element type,
	// so only the typmod applies (in the caller).
	if e.arrayCastTypmod() != (typmod{}) && arrayHasScalarElems(v.arrayVal(), e.castElem) {
		return v, nil
	}
	if e.hostElemMode != 0 {
		return e.evalHostArrayCast(v, env, m)
	}
	if e.castElem.Enum != nil {
		// element-wise text[] → enum[]: each present element through enum_in
		// (spec/design/enum.md §2).
		src := v.arrayVal()
		newElems := make([]Value, len(src.Elements))
		for i, el := range src.Elements {
			if el.kind != ValText {
				newElems[i] = el
				continue
			}
			l, err := e.castElem.Enum.parse(el.str())
			if err != nil {
				return Value{}, err
			}
			newElems[i] = enumValue(l)
		}
		return arrayValueOf(&ArrayVal{Dims: src.Dims, Lbounds: src.Lbounds, Elements: newElems}), nil
	}
	// element-wise array → other-element-array: every non-null element through the scalar element
	// cast to the target element (22003 per element on overflow); the shape (dims/lbounds) is
	// preserved and a NULL element stays NULL. The target element is always a scalar (a same-
	// element array is the identity — no reArrayCast node at resolve, or the typmod-only arm above).
	scalar := e.castElem.Scalar
	src := v.arrayVal()
	newElems := make([]Value, len(src.Elements))
	// bytea → text renders hex, so a bytea[] → text[] cast is a growth kernel (cost.md §8.1),
	// charged for the whole result array.
	grows := false
	for i, el := range src.Elements {
		if el.kind == ValNull {
			newElems[i] = NullValue()
			continue
		}
		// The element cast runs the SAME scalar conversion the scalar cast does, to the
		// unconstrained target (the caller applies the element typmod afterwards). The resolver
		// gate (scalarPairCastable) guarantees the (element, target) pair is admitted.
		// A bpchar element (bpchar.md §6): to text strips, to bpchar keeps, to any other type reads
		// its padded string.
		if el.kind == ValBpchar {
			switch {
			case scalar.IsText():
				el = TextValue(bpcharTrim(el.str()))
			case !scalar.IsBpchar():
				el = TextValue(el.str())
			}
		}
		if scalar.IsBpchar() {
			s, err := scalarToText(el, env, m)
			if err != nil {
				return Value{}, err
			}
			newElems[i] = bpcharValue(s)
			continue
		}
		if scalar.IsText() {
			grows = grows || el.isBytea()
			s, err := scalarToText(el, env, m)
			if err != nil {
				return Value{}, err
			}
			newElems[i] = TextValue(s)
			continue
		}
		var ce Value
		var err error
		if h := e.castElem.Host; h != nil && h.scalar == scalarNone {
			// A scalarless built-in element target (bytea[] → uuid[]): its entry is the target.
			ce, err = castBetweenByteClasses(el, h)
		} else {
			ce, err = evalCast(el, scalar, nil, nil)
		}
		if err != nil {
			return Value{}, err
		}
		newElems[i] = ce
	}
	out := arrayValueOf(&ArrayVal{Dims: src.Dims, Lbounds: src.Lbounds, Elements: newElems})
	if grows {
		return growthResult(m, []*rExpr{e.operand}, out)
	}
	return out, nil
}

// arrayCastTypmod is a reArrayCast's target element typmod (none for an unconstrained target and
// for array → text).
func (e *rExpr) arrayCastTypmod() typmod {
	return typmod{Decimal: e.typmod, VarcharLen: e.varchar, Temporal: e.temporal}
}

// arrayHasScalarElems reports whether every present element of a already holds the scalar target
// element type of an array cast — the identity cast to a typmod'd target (decimal[] →
// decimal(5,2)[], array.md §13), whose elements need only the typmod. Only the typmod-bearing
// element types qualify.
func arrayHasScalarElems(a *ArrayVal, to *colType) bool {
	if to == nil || to.Composite || to.Elem != nil || to.RangeElem != nil || to.Enum != nil {
		return false
	}
	sc := to.Scalar
	for _, el := range a.Elements {
		var ok bool
		switch el.kind {
		case ValNull:
			ok = true
		case ValDecimal:
			ok = sc.IsDecimal()
		case ValText:
			ok = sc.IsText()
		case ValBpchar:
			ok = sc.IsBpchar()
		case ValTimestamp:
			ok = to.Host != nil && to.Host.valueKind == ValTimestamp
		case ValTimestamptz:
			ok = to.Host != nil && to.Host.valueKind == ValTimestamptz
		case ValInterval:
			ok = sc.IsInterval()
		case ValTime:
			ok = to.Host != nil && to.Host.valueKind == ValTime
		}
		if !ok {
			return false
		}
	}
	return true
}

// hostInlineArgs is the arity whose arguments a batch-of-one host call evaluates into stack storage;
// a wider call allocates its argument slice.
const hostInlineArgs = 4

// A prefetched outcome, boxed or typed, settles the size and preparation
// charges at the point the one-row call would have entered its kernel.
func (e *rExpr) settleHostCall(hf *hostFuncEntry, size int64, m *costMeter) error {
	if hf.perByte > 0 {
		m.Charge(size)
		if err := m.Guard(); err != nil {
			return err
		}
	}
	if e.hostInfo != nil && e.hostInfo.prep != nil {
		return e.hostInfo.prep.settle(m)
	}
	return nil
}

// evalHostFunc evaluates a host-defined scalar function call (spec/design/extensibility.md §4.2 /
// §5.1): the injection seam. The kernel is reached BY ID through the frozen registry — the path the
// compiled scalarFunc switch cannot offer a host. Kept out of eval's switch so its argument storage
// does not grow every eval frame.
func (e *rExpr) evalHostFunc(row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	hf := e.hostEntry(env.exec.session.env.hosts)
	// The declared static cost (cost.md §6 design (a)), charged once per call; arguments charge
	// their own. Guard immediately after (the size-scaled-charge discipline) so a large declared
	// weight aborts BEFORE the kernel runs.
	if err := m.chargeCheckpoint(hf.cost); err != nil {
		return Value{}, err
	}
	// The kernel's outcome for this row: prefetched by the site's batch (§4.2.1 — speculative
	// batch, scalar replay), or a batch-of-one call when it has none. A prefetched outcome proves
	// every argument is trivially evaluable (free, cannot raise) and non-NULL on this row, so
	// evaluating them again here would charge nothing, raise nothing, and not short-circuit — the
	// replay skips it.
	out, ok, size, err := env.hostBatch.take(e)
	if ok {
		if settle := e.settleHostCall(hf, size, m); settle != nil {
			return Value{}, settle
		}
	} else {
		// STRICT (the default, and every registered cast): every argument is evaluated, then a NULL
		// one yields NULL before the kernel runs (§4.2), exactly like the built-in scalar-function
		// arm. A function declared non-strict receives its NULL arguments
		// (builtin-registration.md §3.1 item 3). Keep computed arguments in local storage.
		// A nested host call can use the evaluation's shared call storage while the outer
		// call is still gathering.
		var args []Value
		anyNull := false
		if len(e.sargs) == 1 && e.sargs[0].kind == reColumn && row[e.sargs[0].index].kind != valUnfetched {
			// A resolved column has no evaluation work after the call's
			// checkpoint. callOneIn copies it before invoking host code.
			i := e.sargs[0].index
			args = row[i : i+1]
			anyNull = args[0].IsNull()
		} else {
			var inline [hostInlineArgs]Value
			if len(e.sargs) > hostInlineArgs {
				args = make([]Value, len(e.sargs))
			} else {
				args = inline[:len(e.sargs)]
			}
			for i, a := range e.sargs {
				v, err := a.eval(row, env, m)
				if err != nil {
					return Value{}, err
				}
				anyNull = anyNull || v.IsNull()
				args[i] = v
			}
		}
		if anyNull && e.hostStrict(hf) {
			return NullValue(), nil // NULL propagates
		}
		if err := hf.chargeSize(m, args); err != nil {
			return Value{}, err
		}
		// A prepare hook's charge reaches the statement at the call's first kernel call, and its
		// error is the call's there (host_prepare.go).
		if e.hostInfo != nil && e.hostInfo.prep != nil {
			if err := e.hostInfo.prep.settle(m); err != nil {
				return Value{}, err
			}
		}
		sc := env.callScratch()
		sc.ctx.bindFunc(hf, env.exec, env.rng, m, e.hostColl, e.hostInfo, false)
		out, err = hf.callOneIn(&sc.ctx, sc, args, e.hostArgs)
	}
	if err != nil {
		return Value{}, err
	}
	if err := m.Poll(); err != nil {
		return Value{}, err
	}
	return e.checkHostOut(hf, out)
}

// checkHostOut checks host call node e's kernel result out, of function hf. It defends jed's own
// strict type system against a misbehaving host kernel (CLAUDE.md §13 — the host owns its
// consequences, but a wrong-typed value must never reach jed's codecs / comparators): the returned
// value must be NULL or match the declared result type, and a host value is bound to the declared
// type's entry.
func (e *rExpr) checkHostOut(hf *hostFuncEntry, out Value) (Value, error) {
	if e.hostRes != nil {
		// A generic function's result is checked against the type its call's binding decided
		// (extensibility.md §4.2.6), its integer widths included.
		return checkGenericResult(hf, out, *e.hostRes)
	}
	out, err := hf.checkResult(out)
	if err != nil {
		return Value{}, err
	}
	// An integer must also fit the declared width: ValInt is one int64 carrier for i16/i32/i64,
	// so a kernel declared `-> i32` returning 2^40 matches the type above yet would leak an
	// out-of-range i32 into comparisons / casts / key encodings. Trap 22003 here, on this row,
	// exactly as a built-in's result-boundary check does.
	if out.kind == ValInt && !e.result.InRange(out.num) {
		return Value{}, overflowErr(e.result)
	}
	return out, nil
}

func arrayTraversal(a, b int64) int64 { return costs.ValueBlock * (4*(a+b) + a*b) }
