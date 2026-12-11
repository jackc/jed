package jed

import (
	"math"
	"slices"
	"strings"
)

// The reserved component's scalar functions resolved through the host signature matcher
// (builtin-registration.md §7 step 6c item 3). Every catalog.toml function row an engine kernel
// implements is registered once per process through the public RegisterFunction, naming its kernel
// (registerReservedFunctions, reservedTier.registerFunctions); a call of one of those names is
// matched by the same passes as a host function's — the exact signature, the argument-coercion pass
// and the bare-string-literal retry — with the reserved registrations as the earliest tier (D1). A
// chosen reserved registration binds its kernel's built-in node, adopting its arguments as jed's
// functions always have (bindReservedCall).

// reservedTierRank is the reserved tier's rank among a call's candidates: before every host
// component (rank 0 and up) and a database's definitions (D1 item 1).
const reservedTierRank = math.MinInt

// functionForms is the call forms of the reserved scalar functions of name that take nargs
// arguments positionally, in registration order, each of the reserved tier: shared, built once
// with the registrations (the caller must not modify the slice).
func (t *reservedTier) functionForms(name string, nargs int) []hostCallForm {
	t.scalarRegistrations()
	byArity := t.fnForms[name]
	if nargs >= len(byArity) {
		return nil
	}
	return byArity[nargs]
}

// functionParamNames is the parameter names of the reserved scalar function name's registration
// that declares them (make_date's year, month, day), nil when none does.
func (t *reservedTier) functionParamNames(name string) []string {
	t.scalarRegistrations()
	for _, id := range t.fnEntriesNamed[name] {
		if names := t.fnEntries[id].paramNames; names != nil {
			return names
		}
	}
	return nil
}

// reservedExactForm is the first reserved form whose every slot is its argument's type as written,
// a family slot any member's: the exact step of the matcher over the reserved tier, which precedes
// every host form's (a tie goes to the earliest tier, D1 item 2). -1 when none.
func reservedExactForm(forms []hostCallForm, tys []resolvedType) int {
	for k := range forms {
		if e := forms[k].entry; e != nil && entryAdmitsExactly(e, tys) {
			return k
		}
	}
	return -1
}

// entryAdmitsExactly reports whether function e's slots each admit the type of tys at no conversion:
// a family slot any of its members, an exact slot its own type, a polymorphic slot a typed argument
// of its kind, the slots binding one type variable (matchPoly; lower(anyrange), §7 step 6c item 4).
func entryAdmitsExactly(e *hostFuncEntry, tys []resolvedType) bool {
	if len(e.argTypes) != len(tys) {
		return false
	}
	if e.slots == nil {
		for i, sig := range e.argTypes {
			if !sigMatchesExactly(sig, tys[i]) {
				return false
			}
		}
		return true
	}
	poly := 0
	for i, sl := range e.slots {
		switch {
		case sl.kind == slotFamily:
			if !familyMatches(sl.family, tys[i]) {
				return false
			}
		case sl.polymorphic():
			if !polySlotAdmits(sl.kind, tys[i]) {
				return false
			}
			poly++
		case !sigMatchesExactly(sl.sig, tys[i]):
			return false
		}
	}
	if poly > 1 {
		_, ok := matchPoly(entryFamilies(e), tys)
		return ok
	}
	return true
}

// hasPolySlot reports a reserved function with a polymorphic slot.
func hasPolySlot(e *hostFuncEntry) bool {
	for _, sl := range e.slots {
		if sl.polymorphic() {
			return true
		}
	}
	return false
}

// settleReservedPoly binds reserved function e's polymorphic slots over the call's arguments (types
// tys, nodes rargs, both rewritten) as the polymorphic built-ins always have (functions.md §9.1): the
// typed arguments bind the type variable (matchPoly); an unknown one — a bare NULL, an untyped $N or
// a bare string literal a slot does not take as text (range_merge(r, '[1,2)')) — then adopts the
// bound type, and with none bound the call is 42804 (polyUnknownElem). It returns the element type.
func settleReservedPoly(s *scope, fc *funcCallExpr, e *hostFuncEntry, rargs []*rExpr, tys []resolvedType, ag *aggCtx, params *paramTypes) (*resolvedType, error) {
	if err := adaptPolyConstants(s, fc, e, rargs, tys, ag, params); err != nil {
		return nil, err
	}
	fams := entryFamilies(e)
	var literal []bool
	for i, sl := range e.slots {
		if !sl.polymorphic() || tys[i].kind == rtNull || polySlotAdmits(sl.kind, tys[i]) {
			continue
		}
		if a := fc.Args[i]; a.Kind == exprLiteral && a.Literal != nil && a.Literal.Kind == literalText {
			if literal == nil {
				literal = make([]bool, len(tys))
			}
			literal[i], tys[i] = true, resolvedType{kind: rtNull}
		}
	}
	// The polymorphic slots alone bind the type variable; a family slot's unknown argument adopts
	// its family afterwards (bindReservedCall).
	var pfams []string
	var ptys []resolvedType
	for i, sl := range e.slots {
		if sl.polymorphic() {
			pfams, ptys = append(pfams, fams[i]), append(ptys, tys[i])
		}
	}
	elem, ok := matchPoly(pfams, ptys)
	if !ok {
		return nil, noFuncOverload(fc.Name)
	}
	if elem == nil {
		for _, sl := range e.slots {
			if sl.kind == slotAnyEnum {
				// No argument names an enum: as PostgreSQL's enum_first(unknown), no function matches.
				return nil, noFuncOverload(fc.Name)
			}
		}
	}
	elem, err := polyUnknownElem(s, fc, fams, elem, rargs, tys, params)
	if err != nil {
		return nil, err
	}
	for i := range literal {
		if !literal[i] {
			continue
		}
		if e.slots[i].kind == slotAnyEnum {
			// A label beside an enum argument reads as that enum (enum.md §6).
			a := fc.Args[i]
			l, err := elem.enum.parse(a.Literal.Str)
			if err != nil {
				return nil, positionError(err, a.Pos)
			}
			rargs[i], tys[i] = &rExpr{kind: reConstEnum, cEnum: l}, *elem
			continue
		}
		var bound resolvedType
		switch e.slots[i].kind {
		case slotAnyRange:
			bound = resolvedType{kind: rtRange, elem: elem}
		case slotAnyArray, slotAnyCompatibleArray:
			bound = resolvedType{kind: rtArray, elem: elem}
		default:
			return nil, noFuncOverload(fc.Name)
		}
		r, t, ok, err := adoptContainerParam(s, *fc.Args[i], bound, params)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, noFuncOverload(fc.Name)
		}
		rargs[i], tys[i] = r, t
	}
	// An anycompatible argument converts to the common type (array_append(i64[], 2.5) is a
	// decimal[]), as the polymorphic built-ins always have (array-functions.md §2.1).
	if elem != nil {
		for i := range rargs {
			rargs[i] = coerceCompatibleArg(rargs[i], tys[i], fams[i], *elem)
		}
	}
	return elem, nil
}

// adaptPolyConstants re-resolves the constants in reserved function e's element and array slots
// (a numeric literal, an ARRAY[…] of them) at the element type of its first array argument, as the
// polymorphic built-ins always have (array-functions.md §2.1): array_append(f64[], 2) appends a
// float, array_cat(f64[], ARRAY[1, 2]) concatenates floats. A bare $N or string literal keeps its
// own adoption (settleReservedPoly).
func adaptPolyConstants(s *scope, fc *funcCallExpr, e *hostFuncEntry, rargs []*rExpr, tys []resolvedType, ag *aggCtx, params *paramTypes) error {
	var hint *scalarType
	for i, sl := range e.slots {
		if (sl.kind == slotAnyArray || sl.kind == slotAnyCompatibleArray) && tys[i].kind == rtArray {
			if h, ok := elemScalarHint(*tys[i].elem); ok {
				hint = &h
			}
			break
		}
	}
	if hint == nil {
		return nil
	}
	for i, sl := range e.slots {
		a := fc.Args[i]
		element := sl.kind == slotAnyElement || sl.kind == slotAnyCompatible
		array := sl.kind == slotAnyArray || sl.kind == slotAnyCompatibleArray
		if !(element || array) || a.Kind == exprParam || !hintSensitive(*a) ||
			(a.Kind == exprLiteral && a.Literal != nil && a.Literal.Kind == literalText) {
			continue
		}
		r, t, err := resolve(s, *a, hint, ag, params)
		if err != nil {
			return err
		}
		rargs[i], tys[i] = r, t
	}
	return nil
}

// polySlotAdmits reports a typed argument of type t of a polymorphic slot's kind: a range for
// anyrange, an array for anyarray, an enum for anyenum, any type for anyelement.
func polySlotAdmits(k hostSlotKind, t resolvedType) bool {
	switch k {
	case slotAnyRange:
		return t.kind == rtRange
	case slotAnyArray, slotAnyCompatibleArray:
		return t.kind == rtArray
	case slotAnyEnum:
		return t.kind == rtEnum
	}
	return t.kind != rtNull
}

// entryFamilies is reserved function e's slots as catalog families (matchPoly's spelling): a
// polymorphic slot's pseudo-type, another slot's family.
func entryFamilies(e *hostFuncEntry) []string {
	fams := make([]string, len(e.slots))
	for i, sl := range e.slots {
		if sl.polymorphic() {
			fams[i] = polymorphicSlotName(sl.kind)
		} else {
			fams[i] = slotFamilyName(e, i)
		}
	}
	return fams
}

// sigMatchesExactly reports an argument of type t filling a slot of type sig as written.
func sigMatchesExactly(sig hostSigType, t resolvedType) bool {
	own, ok := sigOfResolved(t)
	return ok && t.kind != rtNull && own.equal(sig)
}

// reservedCoercions is a reserved registration's generic binding c (its family slots) as the
// per-position conversions the coercion pass adopts for it: the registered implicit cast converting a
// host argument, or the type a typed argument converts to where it is not its own.
func reservedCoercions(c coercedCandidate, tys []resolvedType) coercedCandidate {
	b := c.gen
	n := len(b.target)
	out := coercedCandidate{host: c.host, score: c.score, targets: make([]scalarType, n), hasTarget: make([]bool, n), casts: b.casts}
	for i := 0; i < n; i++ {
		if b.casts[i] != nil || b.unknown[i] || !b.set[i] || resolvedTypeEqual(b.target[i], tys[i]) {
			continue
		}
		if st, ok := resolvedToScalar(b.target[i]); ok {
			out.targets[i], out.hasTarget[i] = st, true
		}
	}
	return out
}

// slotFamilyName is the catalog family reserved function e's slot i stands for: a family slot's
// family, an exact slot's type's; "" for a polymorphic slot, which an unknown argument does not
// adopt a family of.
func slotFamilyName(e *hostFuncEntry, i int) string {
	if e.slots != nil && e.slots[i].kind == slotFamily {
		return e.slots[i].family
	}
	if e.slots != nil && e.slots[i].polymorphic() {
		return ""
	}
	if e.slots != nil {
		return argFamily(e.slots[i].sig.resolved())
	}
	return argFamily(e.argTypes[i].resolved())
}

// bindReservedCall binds a call of reserved function e to its kernel's built-in node, over the
// resolved arguments rargs of types tys (after the matcher's conversions). An unknown-typed argument
// first adopts its slot's family (functions.md §9.1): a bare $N, or a bare string literal marked in
// literals, is resolved again with that family's type (recording a $N's type, input-converting a
// literal); a bare NULL stays a NULL node of that type. The kernel's binder then builds the node at
// the argument types and the result type e's rule decides, as the registration's kernel computes it
// (builtin-registration.md §7 step 6c item 3).
func bindReservedCall(s *scope, fc *funcCallExpr, e *hostFuncEntry, rargs []*rExpr, tys []resolvedType, literals []bool, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	var elem *resolvedType
	poly := hasPolySlot(e)
	if poly {
		var err error
		if elem, err = settleReservedPoly(s, fc, e, rargs, tys, ag, params); err != nil {
			return nil, resolvedType{}, err
		}
	}
	for i := range tys {
		literal := literals != nil && literals[i]
		if tys[i].kind != rtNull && !literal {
			continue
		}
		st, ok := familyParamType(slotFamilyName(e, i))
		if !ok {
			continue
		}
		if fc.Args[i].Kind == exprParam || literal {
			r, t, err := resolve(s, *fc.Args[i], &st, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			rargs[i], tys[i] = r, t
		} else {
			tys[i] = resolvedTypeOf(st)
		}
	}
	// date_part('epoch', …) is immutable even over a timestamptz (index-dependencies.md).
	epoch := fc.Name == "date_part" && len(rargs) > 0 && rargs[0].kind == reConstText && strings.EqualFold(rargs[0].cText, "epoch")
	params.nonimmutable = params.nonimmutable || (e.volatility != VolatilityImmutable && !epoch)
	params.attemptUnsafe = params.attemptUnsafe || e.volatility == VolatilityVolatile
	if e.generic() && e.rule.kind == resultPoly {
		// A polymorphic result is the type its slots bind (lower(anyrange) → the element type).
		rt, err := polyResultType(polymorphicSlotName(e.rule.poly), elem)
		if err != nil {
			return nil, resolvedType{}, err
		}
		st, _ := resolvedToScalar(rt)
		node, err := engineKernelBinders[e.ekernel.name](kernelCall{k: e.ekernel, args: rargs, tys: tys, result: st, s: s, params: params})
		if err != nil {
			return nil, resolvedType{}, err
		}
		return node, rt, nil
	}
	if e.generic() && e.rule.kind == resultFixed && e.rule.fixed.ctype != nil {
		// A fixed container result (string_to_array → text[]) is the registration's own type.
		node, err := engineKernelBinders[e.ekernel.name](kernelCall{k: e.ekernel, args: rargs, tys: tys, result: scalarNone, s: s, params: params})
		if err != nil {
			return nil, resolvedType{}, err
		}
		return node, *e.rule.fixed.ctype, nil
	}
	result := reservedResult(e, tys)
	node, err := engineKernelBinders[e.ekernel.name](kernelCall{k: e.ekernel, args: rargs, tys: tys, result: result, s: s, params: params})
	if err != nil {
		return nil, resolvedType{}, err
	}
	return node, resolvedTypeOf(result), nil
}

// matchScalarCall resolves a scalar function call of resolved arguments rargs, of types tys, through
// the host signature matcher over the reserved registrations of its name and the host functions'
// forms (builtin-registration.md §7 step 6c item 3; extensibility.md §4.2): a reserved registration
// matching exactly — every argument its slot's type, a family slot's member — then a host signature
// matching exactly; then the argument-coercion pass over every candidate, a tie going to the
// earliest tier (D1 item 2), the reserved registrations first; then, with no candidate, the retry
// with the bare string literals unknown-typed, the earliest tier with a candidate deciding (D1 item
// 3). No candidate is 42883.
func matchScalarCall(s *scope, fc *funcCallExpr, rargs []*rExpr, tys []resolvedType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	name := fc.Name
	reg := hostRegistryOf(s)
	reserved := reg.reservedTier().functionForms(name, len(tys))
	if k := reservedExactForm(reserved, tys); k >= 0 {
		return bindReservedCall(s, fc, reserved[k].entry, rargs, tys, nil, ag, params)
	}
	forms := reg.callForms(name, len(tys), nil, false)
	if k, ok := hostExactSigMatch(formSigs(forms), formIndexes(forms), tys); ok {
		return finishHostCall(s, fc, &forms[k], rargs, nil, false, params)
	}
	if len(reserved) > 0 {
		forms = append(slices.Clip(reserved), forms...)
	}
	if r, t, ok, err := resolveCoercedCallWith(s, fc, forms, false, rargs, tys, ag, params); err != nil || ok {
		return r, t, err
	}
	if literals := bareStringLiterals(fc.Args); literals != nil {
		if r, t, ok, err := resolveHostLiteralCall(s, fc, forms, rargs, tys, literals, false, ag, params); err != nil || ok {
			return r, t, err
		}
	}
	return nil, resolvedType{}, noFuncOverload(name)
}

// reservedResult is the result type reserved function e decides over argument types tys: its fixed
// type, or its rule's (promoted, same_as_input) over the arguments.
func reservedResult(e *hostFuncEntry, tys []resolvedType) scalarType {
	if !e.generic() {
		return e.result.scalar
	}
	switch e.rule.kind {
	case resultPromoted:
		for i, sl := range e.slots {
			if sl.kind == slotFamily {
				return resolvedScalarType(tys[i])
			}
		}
	case resultSameAs:
		return resolvedScalarType(tys[e.rule.arg])
	}
	return e.rule.fixed.sig.scalar
}
