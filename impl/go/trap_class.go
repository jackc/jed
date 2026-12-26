package jed

// The planner's safe-conjunct gate (spec/design/planner.md §3.5) and the widened set-operation arm
// rewrite (§3.6). Which casts and functions cannot trap is catalog data (functions.md §15):
// casts.toml and catalog.toml classify them, and the codegen emits nonTrappingCasts and the
// operators' Traps / PreservesEq fields. A host function, operator or registered cast declares the
// same two facts on its function (HostFunction.WithTraps / WithPreservesEquality;
// builtin-registration.md §3.3 item 1, D2), recorded on its call node at resolve. This file only reads
// that data.

// trapClass is the trap classification of a cast or function (functions.md §15).
type trapClass uint8

const (
	// trapMay: the node may raise an error (the default, for anything unclassified).
	trapMay trapClass = iota
	// trapNone: the node raises nothing, and equal arguments give equal results.
	trapNone
	// trapNoneLossy: the node raises nothing, but may separate equal arguments (a decimal or float
	// render: 1.5 = 1.50, -0 = 0).
	trapNoneLossy
)

func trapClassOf(preservesEq bool) trapClass {
	if preservesEq {
		return trapNone
	}
	return trapNoneLossy
}

// resolvedScalarName is the casts.toml name of a scalar resolved type ("" for anything else).
func resolvedScalarName(t resolvedType) string {
	switch t.kind {
	case rtInt:
		return t.intTy.CanonicalName()
	case rtDecimal:
		return "decimal"
	case rtFloat32:
		return "f32"
	case rtFloat64:
		return "f64"
	case rtBool:
		return "boolean"
	case rtText:
		return "text"
	case rtBpchar:
		return "bpchar"
	case rtHost:
		// A non-role built-in's name (uuid); "" for a host-registered type (host-types.md §2.2).
		if t.host.preloaded() {
			return t.host.name
		}
		return ""
	default:
		return ""
	}
}

// castTrapClass classifies a cast from a value of type from to target (casts.toml). A numeric(p,s)
// typmod can overflow, so such a cast may trap whatever its row says.
func castTrapClass(from resolvedType, target scalarType, typmod *decimalTypmod) trapClass {
	if typmod != nil {
		return trapMay
	}
	if from.kind == rtHost && !from.host.preloaded() && (target.IsText() || target.IsBpchar()) {
		// A host type's output cannot fail and renders equal values equally (host-types.md §2), so
		// its text casts classify as a preloaded type's do (layout-classes.md §13.1).
		return trapNone
	}
	name := resolvedScalarName(from)
	if name == "" {
		return trapMay
	}
	to := target.CanonicalName()
	for _, c := range nonTrappingCasts {
		if c.From == name && c.To == to {
			return trapClassOf(c.PreservesEq)
		}
	}
	return trapMay
}

// hostTrapClass is a host function's declared trap classification (builtin-registration.md §3.3
// item 1): trapMay unless it declares traps = false (the default may trap), then by its declared
// preserves_equality. A volatile function is trapMay whatever it declares: moving a call changes how
// many times it runs, and a built-in classified traps = false is immutable by definition
// (functions.md §15). Its use as a host operator or registered cast is the same call node.
func hostTrapClass(f *hostFuncEntry) trapClass {
	if f.traps || f.volatility == VolatilityVolatile {
		return trapMay
	}
	return trapClassOf(f.preservesEquality)
}

// functionTraps maps each catalog function name to its (name-level) trap classification, read once
// from the process-wide built-in registry (builtin-registration.md §2).
var functionTraps = func() map[string]trapClass {
	m := map[string]trapClass{}
	for _, op := range builtinTier().operators {
		if op.Kind != "function" {
			continue
		}
		c := trapMay
		if !op.Traps {
			c = trapClassOf(op.PreservesEq)
		}
		if prev, ok := m[op.Name]; ok && prev != c {
			c = trapMay // verify.rb forbids disagreeing overloads; stay conservative regardless
		}
		m[op.Name] = c
	}
	return m
}()

// functionTrapClass is the trap classification of a built-in function call node, looked up by its
// catalog name (the classification is name-level). Any other node kind is trapMay.
func functionTrapClass(e *rExpr) trapClass {
	var name string
	switch e.kind {
	case reScalarFunc:
		if e.sfunc == sfByteaConcat || e.sfunc == sfTextConcat {
			return trapMay // the || operators: growth kernels, unclassified
		}
		if e.sfunc == sfBitNot || bitwiseSymbol(e.sfunc) != "" {
			return trapMay // operator kernels, unclassified
		}
		name = explainScalarFunc(e.sfunc)
	case reCasing:
		name = "lower"
		if e.casingUpper {
			name = "upper"
		}
	default:
		return trapMay
	}
	return functionTraps[name]
}

// nodeTrapClass is a value node's own trap classification, ignoring its children: trapNone for a
// column, parameter, or literal; the cast's recorded class; a function's catalog class; a host
// call's declared class, recorded at resolve.
func nodeTrapClass(e *rExpr) trapClass {
	switch e.kind {
	case reColumn, reParam:
		return trapNone
	case reHostFunc:
		return e.trap
	case reCast, reCompositeCast:
		// A composite cast records trapNone only for host → text (resolve.go castToText); every
		// other one keeps the zero trapMay.
		return e.trap
	case reRegexFunc:
		if e.rxFunc == rxLike && regexLikeProven(e) {
			return trapNone
		}
		return trapMay
	case reScalarFunc, reCasing:
		if e.kind == reScalarFunc && e.sfunc == sfSubstr && substringLengthProven(e.sargs) {
			return trapNone
		}
		return functionTrapClass(e)
	case reArith:
		// Integer / and % trap only on a zero divisor (22012) and on MIN / -1 (22003): a plan-time
		// divisor outside {0, -1} (or NULL, which yields NULL) proves neither can happen.
		if (e.op == opDiv || e.op == opMod) && e.result.IsInteger() && integerDivisorProven(e.rhs) {
			return trapNone
		}
		return trapMay
	default:
		if estimatorLiteral(e) {
			return trapNone
		}
		return trapMay
	}
}

// nonTrapping reports whether a value expression can raise no error (planner.md §3.5): a column,
// literal, or parameter, or a classified cast or function call over non-trapping arguments.
func nonTrapping(e *rExpr) bool {
	if nodeTrapClass(e) == trapMay {
		return false
	}
	for _, c := range rexprChildren(e) {
		if !nonTrapping(c) {
			return false
		}
	}
	return true
}

// conjunctLossy reports whether a pushdown-safe conjunct contains a cast or function — built-in or
// host — that may give different results for equal values (trapNoneLossy), which keeps it out of
// bodies that match rows (planner.md §3.2).
func conjunctLossy(e *rExpr) bool {
	if (e.kind == reCast || e.kind == reScalarFunc || e.kind == reCasing || e.kind == reHostFunc) && nodeTrapClass(e) == trapNoneLossy {
		return true
	}
	for _, c := range rexprChildren(e) {
		if conjunctLossy(c) {
			return true
		}
	}
	return false
}

// likePatternProven is the plan-time LIKE pattern proof (planner.md §3.5): the pattern is a plan-time
// literal (a literal, or a parameter read through the custom-plan frame) that is NULL or text whose
// escape characters all pair, so the matcher can never raise 22025.
func likePatternProven(p *rExpr) bool {
	if !estimatorLiteral(p) {
		return false
	}
	if estimatorIsNull(p) {
		return true
	}
	v := estimatorValue(p)
	return v != nil && v.kind == reConstText && likePatternWellFormed(v.cText)
}

// likePatternWellFormed reports whether every `\` in a LIKE pattern, read left to right in pairs, is
// followed by another character — the only condition under which likeMatch raises 22025.
func likePatternWellFormed(pattern string) bool {
	p := []rune(pattern)
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' {
			if i+1 >= len(p) {
				return false
			}
			i++
		}
	}
	return true
}

// integerDivisorProven is the plan-time integer divisor proof (planner.md §3.5): the divisor is a
// plan-time literal (read through the custom-plan frame for a parameter) that is NULL or an integer
// outside {0, -1}.
func integerDivisorProven(d *rExpr) bool {
	if !estimatorLiteral(d) {
		return false
	}
	if estimatorIsNull(d) {
		return true
	}
	v := estimatorValue(d)
	return v != nil && v.kind == reConstInt && v.cInt != 0 && v.cInt != -1
}

// Both the text and bytea windows trap only on a negative length.
func substringLengthProven(args []*rExpr) bool {
	if len(args) == 2 {
		return true
	}
	n := estimatorValue(args[2])
	return n != nil && (n.kind == reConstNull || n.kind == reConstInt && n.cInt >= 0)
}

// regexp_like is strict. Its only accepted flag is i (including repeats), and
// the case-insensitive proof needs a program compiled under the actual Environment.
func regexLikeProven(e *rExpr) bool {
	p := e.sargs[1]
	insensitive := false
	if len(e.sargs) == 3 {
		f := estimatorValue(e.sargs[2])
		if f == nil {
			return false
		}
		if f.kind == reConstNull || estimatorIsNull(p) {
			return true
		}
		if f.kind != reConstText {
			return false
		}
		for _, c := range f.cText {
			if c != 'i' {
				return false
			}
		}
		insensitive = f.cText != ""
	}
	return regexPatternProven(e.rxProgram != nil, p, insensitive, false)
}

// SIMILAR TO with a bound pattern or ESCAPE retains its translation call.
// Only literal operands qualify. Check both the translation and the dot-all
// program without replacing either operation in the execution tree.
func similarTranslationProven(args []*rExpr) bool {
	p := estimatorValue(args[0])
	if p == nil {
		return false
	}
	var escape *string
	if len(args) == 2 {
		e := estimatorValue(args[1])
		if e == nil {
			return false
		}
		if e.kind == reConstNull {
			return true
		}
		if e.kind != reConstText {
			return false
		}
		escape = &e.cText
	}
	if p.kind == reConstNull {
		return true
	}
	if p.kind != reConstText {
		return false
	}
	translated, err := similarToEscape(p.cText, escape)
	if err != nil {
		return false
	}
	_, err = compileSimilar(translated)
	return err == nil
}

// regexPatternProven is the plan-time regex pattern proof (planner.md §3.5): a match traps only
// when its pattern fails to compile (2201B, 54001). A constant pattern was compiled at resolve
// (precompiled); a case-sensitive parameter pattern is compiled from its value read through the
// custom-plan frame; a NULL pattern yields NULL without compiling. A ~* parameter pattern is never
// proven (its case fold reads the Environment's casing table, which can change which patterns
// compile).
func regexPatternProven(precompiled bool, p *rExpr, insensitive, similar bool) bool {
	if precompiled {
		return p.kind == reConstText
	}
	if similar && p.kind == reScalarFunc && p.sfunc == sfSimilarToEscape {
		return similarTranslationProven(p.sargs)
	}
	if !estimatorLiteral(p) {
		return false
	}
	if estimatorIsNull(p) {
		return true
	}
	if insensitive {
		return false
	}
	v := estimatorValue(p)
	if v == nil || v.kind != reConstText {
		return false
	}
	var err error
	if similar {
		_, err = compileSimilar(v.cText)
	} else {
		_, err = compileRegex(v.cText)
	}
	return err == nil
}

// armWidening decides how a set-operation arm column of type leaf reaches the unified output type
// want (planner.md §3.6): with no value change (ok, no cast), through a widening cast to *cast, or
// not at all (!ok).
func armWidening(leaf, want resolvedType) (cast *scalarType, ok bool) {
	if valueNoOpWidening(leaf, want) {
		return nil, true
	}
	switch {
	case leaf.kind == rtInt && want.kind == rtDecimal:
		t := scalarDecimal
		return &t, true
	case leaf.kind == rtFloat32 && want.kind == rtFloat64:
		t := scalarFloat64
		return &t, true
	}
	return nil, false
}

// valueNoOpWidening reports whether the set operation's conversion from leaf to want leaves every
// value unchanged: the same type, integer widths (alone or inside arrays and anonymous records),
// or a NULL-typed column.
func valueNoOpWidening(leaf, want resolvedType) bool {
	switch {
	case resolvedTypeEqual(leaf, want), leaf.kind == rtNull:
		return true
	case leaf.kind == rtInt && want.kind == rtInt:
		return true
	case leaf.kind == rtArray && want.kind == rtArray:
		return valueNoOpWidening(*leaf.elem, *want.elem)
	case isAnonymousRecord(leaf) && isAnonymousRecord(want):
		if len(leaf.comp.fields) != len(want.comp.fields) {
			return false
		}
		for i := range leaf.comp.fields {
			if !valueNoOpWidening(leaf.comp.fields[i].ty, want.comp.fields[i].ty) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// nonMatchingBody reports whether a body never matches rows by value (planner.md §3.2): every SELECT
// is ungrouped with no DISTINCT and no window function, combined only by UNION ALL. A lossy conjunct
// may move only into such a body.
func nonMatchingBody(q *queryPlan) bool {
	switch {
	case q.sel != nil:
		return !q.sel.isAgg && !q.sel.distinct && q.sel.distinctOn == 0 && !q.sel.hasWindow
	case q.setop != nil:
		so := q.setop
		return so.op == setOpUnion && so.all && nonMatchingBody(&so.lhs) && nonMatchingBody(&so.rhs)
	default:
		return false
	}
}
