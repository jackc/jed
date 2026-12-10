package jed

// The built-in operators' commutators and negators (builtin-registration.md §3.3 item 6), read from
// the catalog (spec/functions/catalog.toml's commutator / negator fields, codegen'd into
// operatorDesc). The comparisons are closed (builtin-registration.md D8), but their facts are data
// like any other operator's: every place the planner turns `const op col` into `col op' const`, or
// `NOT (x op c)` into `x op'' c`, reads these tables rather than a hand-written switch. verify.rb
// holds every overload of a symbol to one commutator and one negator, so a symbol-level table is
// exact.

// operatorFact is an operator a fact names; ok is false when the catalog names none.
type operatorFact struct {
	op binaryOp
	ok bool
}

// builtinCommutators / builtinNegators are indexed by binaryOp. They describe the built-in
// operators' own evaluation arms, the reserved tier's in every environment, so they are read once
// from the process-wide built-in registry (builtin-registration.md §2).
var builtinCommutators, builtinNegators = builtinOperatorFacts()

func builtinOperatorFacts() (commutators, negators [opGeneric]operatorFact) {
	t := builtinTier()
	for i := range t.operators {
		d := t.operators[i]
		if d.Arity != 2 || d.Symbol == "" {
			continue
		}
		op := symbolBinaryOperator(d.Symbol)
		if op == opGeneric {
			continue
		}
		if d.Commutator != "" {
			commutators[op] = operatorFact{op: symbolBinaryOperator(d.Commutator), ok: true}
		}
		if d.Negator != "" {
			negators[op] = operatorFact{op: symbolBinaryOperator(d.Negator), ok: true}
		}
	}
	return commutators, negators
}

// commutatorOf is op's commutator: `a op b` is `b c a`. ok is false when op has none.
func commutatorOf(op binaryOp) (binaryOp, bool) {
	if op < 0 || op >= opGeneric {
		return 0, false
	}
	f := builtinCommutators[op]
	return f.op, f.ok
}

// flipCompare swaps a comparison's sense by its commutator (for `const <op> col` ⇒
// `col <commutator> const`). Every comparison has one (catalog data), so the fallback to op itself
// is never taken for them.
func flipCompare(op binaryOp) binaryOp {
	if c, ok := commutatorOf(op); ok {
		return c
	}
	return op
}

// negateCompare is the comparison whose result is the negation of op's for non-NULL operands: its
// catalog negator.
func negateCompare(op binaryOp) binaryOp {
	if op >= 0 && op < opGeneric {
		if f := builtinNegators[op]; f.ok {
			return f.op
		}
	}
	return op
}

// arrayFuncOperator maps an array containment / overlap call to its operator symbol's binaryOp;
// ok is false for any other array function.
func arrayFuncOperator(f arrayFunc) (binaryOp, bool) {
	switch f {
	case afContains:
		return opContains, true
	case afContainedBy:
		return opContainedBy, true
	case afOverlaps:
		return opOverlaps, true
	}
	return 0, false
}

// rangeOpOperator maps a range-against-range operator to its symbol's binaryOp (the element
// overloads of @> and <@ are not range-against-range, so they map to nothing).
func rangeOpOperator(r rangeOp) (binaryOp, bool) {
	switch r {
	case roContains:
		return opContains, true
	case roContainedBy:
		return opContainedBy, true
	case roOverlaps:
		return opOverlaps, true
	case roBefore:
		return opStrictlyLeft, true
	case roAfter:
		return opStrictlyRight, true
	case roOverleft:
		return opNotExtendRight, true
	case roOverright:
		return opNotExtendLeft, true
	case roAdjacent:
		return opAdjacent, true
	}
	return 0, false
}

// operatorSelectivityClass is a catalog operator's estimator selectivity class (estimator.md §4):
// the selectivity field of its rows under name (verify.rb holds a name to one class); "opaque" when
// the catalog has no such row. Read from the process-wide built-in registry, as the commutators are.
func operatorSelectivityClass(name string) string {
	for _, o := range builtinTier().namedRows(name) {
		return o.Selectivity
	}
	return "opaque"
}

// The pattern operators' classes, read once (estimator.md §7 "LIKE/ILIKE/regex/pattern class").
var (
	likeSelectivity   = operatorSelectivityClass("like")
	ilikeSelectivity  = operatorSelectivityClass("ilike")
	regexSelectivity  = operatorSelectivityClass("regex_match")
	iregexSelectivity = operatorSelectivityClass("regex_imatch")
)
