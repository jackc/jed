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

// callForms is the call forms of the reserved scalar functions of name for a call (reservedFuncs's
// callForms over scalarFns).
func (t *reservedTier) callForms(name string, nargs int, names []*string, variadicKw bool) []hostCallForm {
	return t.scalarFns().callForms(name, nargs, names, variadicKw)
}

// functionForms is the call forms of the reserved functions of name that take nargs arguments
// positionally, in registration order, each of the reserved tier: shared, built once with the
// registrations (the caller must not modify the slice).
func (r *reservedFuncs) functionForms(name string, nargs int) []hostCallForm {
	byArity := r.forms[name]
	if nargs >= len(byArity) {
		return nil
	}
	return byArity[nargs]
}

// reservedFormKey keys the memoized positional call forms of a reserved name with a call notation.
type reservedFormKey struct {
	name       string
	nargs      int
	variadicKw bool
}

// callForms is the call forms in which the reserved functions of name take a call of nargs
// arguments (names[k] the k-th argument's name, nil when positional; variadicKw the VARIADIC keyword
// on the last), as callForms expands a host function's (extensibility.md §4.2.7): a VARIADIC
// registration's spread or keyword form, a registration's defaults, its named notation. A form that
// is not its registration's parameters as written carries a call-order copy of the registration
// (entry), whose id is the registration's; bindReservedCall lays its arguments back out. Each form
// is of the reserved tier. Shared when positional (the caller must not modify the slice).
func (r *reservedFuncs) callForms(name string, nargs int, names []*string, variadicKw bool) []hostCallForm {
	named := namedCall(names)
	if !named && !variadicKw && !r.notation[name] {
		return r.functionForms(name, nargs)
	}
	if named {
		return r.buildCallForms(name, nargs, names, true, variadicKw)
	}
	key := reservedFormKey{name, nargs, variadicKw}
	if v, ok := r.memo.Load(key); ok {
		return v.([]hostCallForm)
	}
	v, _ := r.memo.LoadOrStore(key, r.buildCallForms(name, nargs, nil, false, variadicKw))
	return v.([]hostCallForm)
}

// buildCallForms is callForms over the registrations of name.
func (r *reservedFuncs) buildCallForms(name string, nargs int, names []*string, named, variadicKw bool) []hostCallForm {
	var out []hostCallForm
	for _, id := range r.named[name] {
		e := &r.entries[id]
		form, ok := e.callForm(id, nargs, names, named, variadicKw)
		if !ok {
			continue
		}
		form.tier = reservedTierRank
		if form.identity() {
			form.entry = e
		} else {
			// The registration in call order: its slots (a generic form's) and argument types as the
			// call's arguments reach them.
			g := *e
			if form.gen != nil {
				g = *form.gen
			}
			g.argTypes = form.argTypes
			form.entry = &g
			if form.gen != nil {
				form.gen = &g
			}
		}
		out = addCallForm(out, form)
	}
	return slices.Clip(out)
}

// reservedDefault is a reserved registration's default (catalog.toml arg_defaults, generated): the
// literal lit read as a value of its parameter's type typ — true / false for a boolean, a quoted
// string by the type's input (text, json, jsonb). Registering the default checks it against the
// type (resolveCallNotation); a literal no rule here reads is a bug.
func reservedDefault(typ, lit string) Value {
	switch {
	case typ == "boolean" && (lit == "true" || lit == "false"):
		return BoolValue(lit == "true")
	case len(lit) >= 2 && lit[0] == '\'' && lit[len(lit)-1] == '\'':
		str := strings.ReplaceAll(lit[1:len(lit)-1], "''", "'")
		switch typ {
		case "text":
			return TextValue(str)
		case "jsonb":
			n, err := jsonbIn(str)
			if err != nil {
				panic("BUG: reserved default " + lit + " is no jsonb: " + err.Error())
			}
			// An empty container holds no member list, as the engine's own constants do.
			if len(n.Obj) == 0 {
				n.Obj = nil
			}
			if len(n.Arr) == 0 {
				n.Arr = nil
			}
			return JSONBValue(n)
		}
	}
	panic("BUG: reserved default " + lit + " of type " + typ + " is not read")
}

// layoutReservedArgs lays a non-identity form's call-order arguments (rargs, of types tys) back out
// in its registration decl's declared parameter order: a named argument at its parameter, an omitted
// parameter's default as a constant of its type. A VARIADIC "any" spread is already its parameters'
// order, each spread argument its own (extensibility.md §4.2.8).
func layoutReservedArgs(decl *hostFuncEntry, form *hostCallForm, rargs []*rExpr, tys []resolvedType) ([]*rExpr, []resolvedType) {
	if form.nvargs > 0 {
		if !decl.variadicAny {
			panic("BUG: reserved function " + decl.name + " spreads into a VARIADIC array")
		}
		return rargs, tys
	}
	arity := len(decl.argTypes)
	out := make([]*rExpr, arity)
	otys := make([]resolvedType, arity)
	for k := range rargs {
		p := form.paramOf(k)
		out[p], otys[p] = rargs[k], tys[k]
	}
	slots := decl.signatureSlots()
	first := arity - len(decl.defaults)
	for p := range out {
		if out[p] == nil {
			out[p], otys[p] = valueToRExpr(decl.defaults[p-first]), slotType(slots[p])
		}
	}
	return out, otys
}

// functionParamNames is the parameter names of the reserved scalar function name's registration
// that declares them (make_date's year, month, day), nil when none does.
func (t *reservedTier) functionParamNames(name string) []string {
	r := t.scalarFns()
	for _, id := range r.named[name] {
		if names := r.entries[id].paramNames; names != nil {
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
			if sl.kind != slotAny {
				poly++
			}
		case sl.ctype != nil:
			// A fixed container slot (jsonb_set's text[] path): its own type.
			if !resolvedTypeEqual(*sl.ctype, tys[i]) {
				return false
			}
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

// hasPolySlot reports a reserved function with a polymorphic slot binding a type variable ("any"
// binds none: each of its arguments is of its own type).
func hasPolySlot(e *hostFuncEntry) bool {
	for _, sl := range e.slots {
		if sl.polymorphic() && sl.kind != slotAny {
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
			rargs[i], tys[i] = &rExpr{kind: reConstEnum, literal: enumValue(l)}, *elem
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
			fams[i] = slotCatalogName(e, i)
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
	out := coercedCandidate{host: c.host, score: c.score}
	if n <= bindingStoreArgs {
		out.positions(n)
	} else {
		out.targets, out.hasTarget = make([]scalarType, n), make([]bool, n)
	}
	out.casts = b.casts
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

// slotCatalogName is the catalog slot reserved function e's slot i stands for: a family slot's
// family, an exact slot's type's (catalogSlotOf: a role type's group, a non-role type's name); "" for
// a polymorphic slot, which an unknown argument does not adopt a type of.
func slotCatalogName(e *hostFuncEntry, i int) string {
	if e.slots != nil && e.slots[i].kind == slotFamily {
		return e.slots[i].family
	}
	if e.slots != nil && e.slots[i].polymorphic() {
		return ""
	}
	if e.slots != nil {
		return catalogSlotOf(e.slots[i].sig.resolved())
	}
	return catalogSlotOf(e.argTypes[i].resolved())
}

// bindReservedCall binds a call of reserved function e to its kernel's built-in node, over the
// resolved arguments rargs of types tys (after the matcher's conversions). An unknown-typed argument
// first adopts its slot's family (functions.md §9.1): a bare $N, or a bare string literal marked in
// literals, is resolved again with that family's type (recording a $N's type, input-converting a
// literal); a bare NULL stays a NULL node of that type. The kernel's binder then builds the node at
// the argument types and the result type e's rule decides, as the registration's kernel computes it
// (builtin-registration.md §7 step 6c item 3). A form that is not its registration's parameters as
// written (a VARIADIC spread, a default, named notation) is bound over its call-order copy and its
// arguments laid back out in declared order for the kernel (layoutReservedArgs); a VARIADIC "any"
// parameter given the VARIADIC keyword must be passed an array (42804).
func bindReservedCall(s *scope, fc *funcCallExpr, form *hostCallForm, rargs []*rExpr, tys []resolvedType, literals []bool, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	call, rt, err := settleReservedCall(s, fc, form, reservedOf(s).scalarFns(), rargs, tys, literals, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	node, err := engineKernelBinders[call.k.name](call)
	if err != nil {
		return nil, resolvedType{}, err
	}
	return node, rt, nil
}

// settleReservedCall is bindReservedCall up to its kernel's binder, for a registration of fns: the
// unknown arguments adopted, the statement's flags noted from the registration's volatility, the
// result type decided and the arguments laid out in declared order — the kernel call to bind and
// the call's result type. A set-returning registration's call binds its set kernel from it
// (bindReservedSet).
func settleReservedCall(s *scope, fc *funcCallExpr, form *hostCallForm, fns *reservedFuncs, rargs []*rExpr, tys []resolvedType, literals []bool, ag *aggCtx, params *paramTypes) (kernelCall, resolvedType, error) {
	e := form.entry
	if fc.Variadic && e.variadicAny && (len(tys) == 0 || tys[len(tys)-1].kind != rtArray) {
		return kernelCall{}, resolvedType{}, variadicNotArray()
	}
	var elem *resolvedType
	poly := hasPolySlot(e)
	if poly {
		// The polymorphic binding reads the arguments' nodes (adaptPolyConstants, polyUnknownElem).
		materializeLiterals(fc, rargs)
		var err error
		if elem, err = settleReservedPoly(s, fc, e, rargs, tys, ag, params); err != nil {
			return kernelCall{}, resolvedType{}, err
		}
	}
	for i := range tys {
		literal := literals != nil && literals[i]
		if tys[i].kind != rtNull && !literal {
			continue
		}
		if e.slots != nil && e.slots[i].ctype != nil {
			// A fixed container slot (jsonb_set's text[] path): a bare $N or string literal adopts
			// its type through the container's input, a bare NULL is a NULL of it.
			ct := *e.slots[i].ctype
			if fc.Args[i].Kind == exprParam || literal {
				r, t, ok, err := adoptContainerParam(s, *fc.Args[i], ct, params)
				if err != nil {
					return kernelCall{}, resolvedType{}, err
				}
				if ok {
					rargs[i], tys[i] = r, t
					continue
				}
			}
			tys[i] = ct
			continue
		}
		ft, ok := slotParamType(slotCatalogName(e, i))
		if !ok {
			continue
		}
		st, ok := scalarOfResolved(ft)
		if !ok {
			// A non-role built-in type's slot (uuid): the argument adopts the entry, as an unknown
			// argument adopts a host type (builtin-registration.md §3.6 item 5, §7 step 6c item 6b).
			t, err := adoptUnknownTo(s, *fc.Args[i], literal, ft, &rargs[i], ag, params)
			if err != nil {
				return kernelCall{}, resolvedType{}, err
			}
			tys[i] = t
			continue
		}
		if fc.Args[i].Kind == exprParam || literal {
			r, t, err := resolve(s, *fc.Args[i], &st, ag, params)
			if err != nil {
				return kernelCall{}, resolvedType{}, err
			}
			rargs[i], tys[i] = r, t
		} else {
			tys[i] = resolvedTypeOf(st)
		}
	}
	// A bare string literal no slot read by its own input above is the text constant it is as
	// written (resolveMatchedArgs held it unresolved).
	materializeLiterals(fc, rargs)
	// date_part('epoch', …) is immutable even over a timestamptz (index-dependencies.md).
	epoch := fc.Name == "date_part" && len(rargs) > 0 && rargs[0].kind == reConstText && strings.EqualFold(rargs[0].cText, "epoch")
	params.nonimmutable = params.nonimmutable || (e.volatility != VolatilityImmutable && !epoch)
	params.attemptUnsafe = params.attemptUnsafe || e.volatility == VolatilityVolatile
	// The result: a polymorphic one is the type its slots bind (lower(anyrange) → the element type),
	// a fixed container one the registration's own type (string_to_array → text[]), another its
	// type or its rule's over the call-order arguments.
	var rt resolvedType
	result := scalarNone
	switch {
	case e.generic() && e.rule.kind == resultPoly:
		var err error
		if rt, err = polyResultType(polymorphicSlotName(e.rule.poly), elem); err != nil {
			return kernelCall{}, resolvedType{}, err
		}
		result, _ = resolvedToScalar(rt)
	case e.generic() && e.rule.kind == resultFixed && e.rule.fixed.ctype != nil:
		rt = *e.rule.fixed.ctype
	default:
		rt = reservedResult(e, tys)
		// A scalarless built-in result (uuid, builtin-registration.md §3.6 item 5) has no scalar:
		// the node's type is its entry, rt.
		if st, ok := scalarOfResolved(rt); ok {
			result = st
		}
	}
	if !form.identity() {
		rargs, tys = layoutReservedArgs(&fns.entries[form.id], form, rargs, tys)
	}
	return kernelCall{k: e.ekernel, args: rargs, tys: tys, result: result, s: s, params: params, variadic: fc.Variadic}, rt, nil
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
	reserved := reg.reservedTier().callForms(name, len(tys), fc.ArgNames, fc.Variadic)
	if k := reservedExactForm(reserved, tys); k >= 0 {
		return bindReservedCall(s, fc, &reserved[k], rargs, tys, nil, ag, params)
	}
	forms := reg.callForms(name, len(tys), fc.ArgNames, fc.Variadic)
	if k, ok := hostExactSigMatch(formSigs(forms), formIndexes(forms), tys); ok {
		materializeLiterals(fc, rargs)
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
// type (a scalar member's, or a scalarless built-in's entry), or its rule's (promoted,
// same_as_input) over the arguments.
func reservedResult(e *hostFuncEntry, tys []resolvedType) resolvedType {
	if !e.generic() {
		return e.result.resolved()
	}
	switch e.rule.kind {
	case resultPromoted:
		for i, sl := range e.slots {
			if sl.kind == slotFamily {
				return resolvedTypeOf(resolvedScalarType(tys[i]))
			}
		}
	case resultSameAs:
		return resolvedTypeOf(resolvedScalarType(tys[e.rule.arg]))
	}
	return e.rule.fixed.sig.resolved()
}
