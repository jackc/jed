package jed

import "fmt"

// Unifying a host type with other types (spec/design/host-types.md §5.3): where a host-registered
// type is among the inputs of CASE, COALESCE, GREATEST/LEAST, ARRAY[…], a VALUES column or a
// set-operation column, PostgreSQL's select_common_type over categories (§2.4) and implicit casts
// replaces jed's built-in rule. Two array types of different element types among the inputs take
// the same scan, with the built-in rule over their element types (types.md §4). With neither among
// the inputs the built-in rule runs unchanged.

// builtinUnify is a form's built-in pairwise rule (commonType, or the array-element rule), which
// answers "an implicit cast reaches Y from X" for two built-in types.
type builtinUnify func(a, b resolvedType) (resolvedType, bool)

// arrayElementPair is the ARRAY[…] constructor's built-in rule over one pair.
func arrayElementPair(a, b resolvedType) (resolvedType, bool) {
	t, err := unifyArrayElementTypes([]resolvedType{a, b})
	return t, err == nil
}

// isHostRegistered reports a host-registered type (not a preloaded one, which is a built-in type).
func isHostRegistered(t resolvedType) bool {
	return t.kind == rtHost && t.host != nil && !t.host.preloaded()
}

// isHostArray reports an array whose element type is host-registered, which counts as a host type
// among a common-type site's inputs (§5.3 "Arrays of host types").
func isHostArray(t resolvedType) bool {
	return t.kind == rtArray && t.elem != nil && isHostRegistered(*t.elem)
}

// commonArrayType is the built-in rule over two array types (types.md §4): their element types unify
// by commonType, the result being the unified element type's array.
func commonArrayType(a, b resolvedType) (resolvedType, bool) {
	elem, ok := commonType(*a.elem, *b.elem)
	if !ok {
		return resolvedType{}, false
	}
	return resolvedType{kind: rtArray, elem: &elem}, true
}

// withArrayRule is a form's built-in pairwise rule with two array types unified by commonArrayType.
func withArrayRule(builtin builtinUnify) builtinUnify {
	return func(a, b resolvedType) (resolvedType, bool) {
		if a.kind == rtArray && b.kind == rtArray && a.elem != nil && b.elem != nil {
			return commonArrayType(a, b)
		}
		return builtin(a, b)
	}
}

// arraysDiffer reports two array types of different element types among the inputs types that are
// not bare string literals (literal, nil for none): they unify by PostgreSQL's scan, where both are
// of category A and an input whose elements do not convert is 42846 (types.md §4). An array of
// anonymous records takes no part: it keeps the record rule and its 42804 (grammar.md §25).
func arraysDiffer(types []resolvedType, literal []bool) bool {
	var first *resolvedType
	for i := range types {
		if (literal != nil && literal[i]) || types[i].kind != rtArray || isAnonymousRecord(*types[i].elem) {
			continue
		}
		if first == nil {
			first = &types[i]
		} else if !resolvedTypeEqual(*first, types[i]) {
			return true
		}
	}
	return false
}

// selectCommonApplies reports whether PostgreSQL's select_common_type scan (selectHostCommonType)
// decides the common type of the inputs types: §5.3 applies, or two array types differ.
func selectCommonApplies(types []resolvedType, literal []bool) bool {
	return hostUnifyApplies(types, literal) || arraysDiffer(types, literal)
}

// hostUnifyApplies reports whether §5.3 decides the common type of the inputs types: a
// host-registered type or an array of one is among the inputs that are neither a bare NULL nor a
// bare string literal (literal marks those, nil for none), and they are not all one type or a
// literal is to adapt.
func hostUnifyApplies(types []resolvedType, literal []bool) bool {
	host, mixed, lit := false, false, false
	var first *resolvedType
	for i := range types {
		if literal != nil && literal[i] {
			lit = true
			continue
		}
		if types[i].kind == rtNull {
			continue
		}
		host = host || isHostRegistered(types[i]) || isHostArray(types[i])
		if first == nil {
			first = &types[i]
		} else if !resolvedTypeEqual(*first, types[i]) {
			mixed = true
		}
	}
	return host && (mixed || lit)
}

// hostReaches reports whether an implicit cast reaches y from x (§5.3): x is y, a registered
// implicit cast x → y, or, for two built-in types, the form's built-in rule unifying them as y. Two
// arrays, one of a host-registered element type, are reached as their element types are
// (PostgreSQL's array coercion, §5.3 "Arrays of host types").
func hostReaches(reg *hostRegistry, x, y resolvedType, builtin builtinUnify) bool {
	if resolvedTypeEqual(x, y) {
		return true
	}
	if c, ok := hostArrayElemCast(reg, x, y); ok {
		return c != nil || resolvedTypeEqual(*x.elem, *y.elem)
	}
	if !isHostRegistered(x) && !isHostRegistered(y) {
		if u, ok := builtin(x, y); ok && resolvedTypeEqual(u, y) {
			return true
		}
		u, ok := builtin(y, x)
		return ok && resolvedTypeEqual(u, y)
	}
	return hostImplicitCast(reg, x, y) != nil
}

// hostImplicitCast is the registered implicit cast from x to y, or nil.
func hostImplicitCast(reg *hostRegistry, x, y resolvedType) *hostCastEntry {
	xs, ok1 := sigOfResolved(x)
	ys, ok2 := sigOfResolved(y)
	if !ok1 || !ok2 {
		return nil
	}
	return reg.implicitCast(xs, ys)
}

// hostArrayElemCast is the registered implicit cast converting the elements of an array of type x to
// those of type y, when both are arrays and either's element type is host-registered (ok; the cast
// nil when none is registered, or the elements are already of one type).
func hostArrayElemCast(reg *hostRegistry, x, y resolvedType) (cast *hostCastEntry, ok bool) {
	if x.kind != rtArray || y.kind != rtArray || x.elem == nil || y.elem == nil || !(isHostArray(x) || isHostArray(y)) {
		return nil, false
	}
	if resolvedTypeEqual(*x.elem, *y.elem) {
		return nil, true
	}
	return hostImplicitCast(reg, *x.elem, *y.elem), true
}

// hostUnifyFailure is where §5.3 failed: the input at index at, either of another category than
// the candidate's (category, 42804) or with no implicit cast to the common type (42846). from and
// to name the two types for the message.
type hostUnifyFailure struct {
	at       int
	category bool
	from, to resolvedType
}

// selectHostCommonType is §5.3's select_common_type over types in PostgreSQL's scan order, a bare
// NULL and (literal) a bare string literal taking no part. fail is nil on success.
func selectHostCommonType(reg *hostRegistry, types []resolvedType, literal []bool, builtin builtinUnify) (resolvedType, *hostUnifyFailure) {
	skip := func(i int) bool { return types[i].kind == rtNull || (literal != nil && literal[i]) }
	cand := -1
	var cat byte
	var pref bool
	for i, t := range types {
		if skip(i) {
			continue
		}
		if cand < 0 {
			cand = i
			cat, pref = typeCategory(t)
			continue
		}
		if resolvedTypeEqual(t, types[cand]) {
			continue
		}
		ncat, npref := typeCategory(t)
		if ncat != cat {
			return resolvedType{}, &hostUnifyFailure{at: i, category: true, from: types[cand], to: t}
		}
		if !pref && hostReaches(reg, types[cand], t, builtin) && !hostReaches(reg, t, types[cand], builtin) {
			cand, cat, pref = i, ncat, npref
		}
	}
	common := types[cand]
	for i, t := range types {
		if !skip(i) && !hostReaches(reg, t, common, builtin) {
			return resolvedType{}, &hostUnifyFailure{at: i, from: t, to: common}
		}
	}
	return common, nil
}

// err is the failure's error: a category mismatch is the form's own 42804 (mismatch, given the
// candidate type and the input's), an input with no implicit cast to the common type PostgreSQL's
// 42846 "<form> could not convert type X to Y" (coerce_to_common_type).
func (f *hostUnifyFailure) err(form string, mismatch func(a, b resolvedType) error) error {
	if f.category {
		return mismatch(f.from, f.to)
	}
	return newError(CannotCoerce, fmt.Sprintf("%s could not convert type %s to %s", form, rtName(f.from), rtName(f.to)))
}

// fixedMismatch is a form's category-mismatch 42804 whose message names no type.
func fixedMismatch(msg string) func(a, b resolvedType) error {
	return func(resolvedType, resolvedType) error { return typeError(msg) }
}

// convertToCommon converts node, an input of type from, to the common type to (§5.3 "Conversion"):
// wrapped in the registered implicit cast when either is host-registered, or in the element-wise
// array cast through it when either is an array of a host-registered type (a call of the cast's
// function per element, §5.2); an array of built-in elements whose values change converts
// element-wise by the built-in element cast (builtinArrayConvert); a bpchar to text is stripped.
// Any other built-in pair is converted by the form itself (an integer to decimal, an f32 to f64),
// so node is returned unchanged. cast reports a host cast was applied.
func convertToCommon(reg *hostRegistry, node *rExpr, from, to resolvedType) (out *rExpr, cast bool) {
	if resolvedTypeEqual(from, to) || from.kind == rtNull {
		return node, false
	}
	if c, ok := hostArrayElemCast(reg, from, to); ok {
		if c == nil {
			return node, false
		}
		elem := c.target.colType()
		return &rExpr{kind: reArrayCast, operand: node, castElem: &elem, hostElemMode: hostElemCall, hostElemFn: c.fn, unifyCast: true}, true
	}
	if from.kind == rtArray && to.kind == rtArray {
		return builtinArrayConvert(node, *from.elem, *to.elem), false
	}
	if isHostRegistered(from) || isHostRegistered(to) {
		if c := hostImplicitCast(reg, from, to); c != nil {
			return hostCastNode(reg, c, node), true
		}
		return node, false
	}
	if from.kind == rtBpchar && to.kind == rtText {
		return bpcharToText(node), false
	}
	return node, false
}

// builtinArrayConvert converts node, an array of element type from, to an array of the common
// element type to (types.md §4): when the elements' values change (unifyWidens — an integer to
// decimal, an f32 to f64, bpchar and text), node is wrapped in the element-wise array cast to the
// unconstrained element type, a unifying cast that charges nothing (no operator_eval, as the scalar
// conversions to a common type charge none); a NULL array stays NULL and a NULL element NULL, and the
// dimensions and bounds are kept. Integer widths and an anonymous record's integer fields change no
// value, so node is returned unchanged.
func builtinArrayConvert(node *rExpr, from, to resolvedType) *rExpr {
	if !unifyWidens(from, to) {
		return node
	}
	st, _ := resolvedToScalar(to)
	return &rExpr{kind: reArrayCast, operand: node, castElem: &colType{Scalar: st}, unifyCast: true}
}

// unifyWidens reports whether a value of type from changes on its conversion to the common type to:
// an integer to decimal, an f32 to f64, an integer or decimal to a float (float.md §6), or bpchar and
// text either way (grammar.md §25, bpchar.md §5).
func unifyWidens(from, to resolvedType) bool {
	return (from.kind == rtInt && to.kind == rtDecimal) ||
		(from.kind == rtFloat32 && to.kind == rtFloat64) ||
		(isIntOrDecimalKind(from.kind) && isFloatKind(to.kind)) ||
		(from.kind == rtText && to.kind == rtBpchar) ||
		(from.kind == rtBpchar && to.kind == rtText)
}

// adaptLiteralToCommon reads a bare string literal as the common type: a host type's input, an
// enum's, array's or range's input, or the literal resolved in that type's context.
func adaptLiteralToCommon(s *scope, e exprNode, to resolvedType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if to.kind == rtHost {
		node, err := hostLiteralConst(s, to.host, e, params)
		return node, to, err
	}
	if to.kind == rtText {
		return &rExpr{kind: reConstText, cText: e.Literal.Str}, to, nil
	}
	if to.kind == rtEnum || to.kind == rtArray || to.kind == rtRange {
		node, t, ok, err := adaptStringLiteralToContainer(s, e.Literal.Str, exprLocation(e), to, params)
		if err != nil || ok {
			return node, t, err
		}
		return nil, resolvedType{}, newError(CannotCoerce, fmt.Sprintf("could not convert type text to %s", rtName(to)))
	}
	ctx := ctxOf(to)
	node, t, err := resolve(s, e, ctx, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if !resolvedTypeEqual(t, to) {
		return nil, resolvedType{}, newError(CannotCoerce, fmt.Sprintf("could not convert type %s to %s", rtName(t), rtName(to)))
	}
	return node, t, nil
}

// literalMask marks the bare string literals among exprs, or returns nil when there are none.
func literalMask(exprs []exprNode) []bool {
	var out []bool
	for i, e := range exprs {
		if e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalText {
			if out == nil {
				out = make([]bool, len(exprs))
			}
			out[i] = true
		}
	}
	return out
}

// literalAdaptsTo reports a common type a bare string literal at a common-type site is read as
// (types.md §5): a string-native type (category U, D or T), an enum, an array or a range. A numeric
// or boolean common type keeps the literal text (the site's 42804), and text and bpchar unify by
// their own rule.
func literalAdaptsTo(t resolvedType) bool {
	switch cat, _ := typeCategory(t); cat {
	case 'U', 'D', 'T', 'E', 'A', 'R':
		return true
	}
	return false
}

// builtinLiteralCommon is the type the bare string literals among a site's inputs are read as when
// no host-registered type is among them (types.md §5; host-types.md §5.3 step 1): the form's
// built-in rule folded over the other inputs, a bare NULL taking no part, when literalAdaptsTo it.
// ok is false when there is no literal, no other typed input, the others do not unify (the form's
// own rule then reports it) or the common type keeps the literal text.
func builtinLiteralCommon(types []resolvedType, literal []bool, builtin builtinUnify) (resolvedType, bool) {
	if literal == nil {
		return resolvedType{}, false
	}
	var common resolvedType
	have := false
	for i, t := range types {
		if literal[i] || t.kind == rtNull {
			continue
		}
		if !have {
			common, have = t, true
			continue
		}
		u, ok := builtin(common, t)
		if !ok {
			return resolvedType{}, false
		}
		common = u
	}
	if !have || !literalAdaptsTo(common) {
		return resolvedType{}, false
	}
	return common, true
}

// unifyHostInputs is §5.3 for a form whose inputs are resolved nodes (CASE, COALESCE,
// GREATEST/LEAST, ARRAY[…], a VALUES column): exprs, nodes and types are parallel and in
// PostgreSQL's scan order. done=false when neither §5.3 applies nor two array types differ
// (selectCommonApplies), the form's built-in rule then deciding: each bare string literal is first
// read in place as the built-in common type of the other inputs when that type takes one
// (builtinLiteralCommon), types updated. Otherwise each input not of the common type is converted
// in place (a literal read as the common type, a host value wrapped in its implicit cast, an array
// converted element-wise) and types updated; a failure is located at its input.
func unifyHostInputs(s *scope, exprs []exprNode, nodes []**rExpr, types []resolvedType, builtin builtinUnify, form string, mismatch func(a, b resolvedType) error, ag *aggCtx, params *paramTypes) (resolvedType, bool, error) {
	literal := literalMask(exprs)
	if !selectCommonApplies(types, literal) {
		common, ok := builtinLiteralCommon(types, literal, builtin)
		if !ok {
			return resolvedType{}, false, nil
		}
		for i := range types {
			if !literal[i] || resolvedTypeEqual(types[i], common) {
				continue
			}
			node, t, err := adaptLiteralToCommon(s, exprs[i], common, ag, params)
			if err != nil {
				return resolvedType{}, false, positionError(err, exprLocation(exprs[i]))
			}
			*nodes[i], types[i] = node, t
		}
		return resolvedType{}, false, nil
	}
	reg := hostRegistryOf(s)
	common, fail := selectHostCommonType(reg, types, literal, withArrayRule(builtin))
	if fail != nil {
		return resolvedType{}, true, positionError(fail.err(form, mismatch), exprLocation(exprs[fail.at]))
	}
	for i := range types {
		if literal != nil && literal[i] {
			if resolvedTypeEqual(types[i], common) {
				continue
			}
			node, t, err := adaptLiteralToCommon(s, exprs[i], common, ag, params)
			if err != nil {
				return resolvedType{}, true, positionError(err, exprLocation(exprs[i]))
			}
			*nodes[i], types[i] = node, t
			continue
		}
		out, cast := convertToCommon(reg, *nodes[i], types[i], common)
		if out != *nodes[i] {
			*nodes[i], types[i] = out, common
		}
		if cast && params != nil {
			params.attemptUnsafe = true
		}
	}
	return common, true, nil
}

// hostSlotArgs brings each host-registered argument of a built-in function call into its slot
// through a registered implicit cast (host-types.md §5.2) ahead of the function's own resolver,
// many of which take the argument's type as given (upper, the string and array functions): an
// argument no catalog row of the call's name and arity accepts as it is, and whose implicit casts
// reach the slot's family in those rows by exactly one cast, is read through that cast. A call with
// host functions of its name and arity is left to the argument-coercion pass, which scores the
// same conversion against them (arg-coercion.md §4.2), or, for a name a dedicated resolver owns, to
// resolveFuncCallDispatch, which converts after the host functions decline (hostSlotConvert). fc is
// returned unchanged when nothing converts; otherwise a copy with the converted arguments.
func hostSlotArgs(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) *funcCallExpr {
	if reg := hostRegistryOf(s); reg != nil && reg.takesCall(fc.Name, len(fc.Args)) {
		return fc
	}
	return hostSlotConvert(s, fc, ag, params)
}

// hostSlotConvert is hostSlotArgs whether or not the call's name has host functions.
func hostSlotConvert(s *scope, fc *funcCallExpr, ag *aggCtx, params *paramTypes) *funcCallExpr {
	reg := hostRegistryOf(s)
	if reg == nil || !reg.castsHostToBuiltin() || len(fc.Args) == 0 || fc.Star {
		return fc
	}
	var rows []*operatorDesc
	builtins := reg.reservedTier()
	for _, o := range builtins.functionRows(fc.Name) {
		if !o.Variadic && len(o.ArgFamilies) == len(fc.Args) {
			rows = append(rows, o)
		}
	}
	if len(rows) == 0 {
		return fc
	}
	var out *funcCallExpr
	for i, a := range fc.Args {
		if isAdaptableOperand(*a) || (a.Kind == exprLiteral && a.Literal != nil && a.Literal.Kind == literalNull) {
			continue
		}
		// A call of a built-in scalar function returns a built-in type: no probe (which would
		// resolve nested calls once per level).
		if a.Kind == exprFuncCall && a.FuncCall != nil && builtins.isScalarFunc(a.FuncCall.Name) && !builtins.isAggregateName(a.FuncCall.Name) &&
			!reg.takesCall(a.FuncCall.Name, len(a.FuncCall.Args)) {
			continue
		}
		// A probe of the argument's type: the function's resolver resolves it again (and reports any
		// error, perhaps with a type hint the probe lacks), so what the probe collected is dropped.
		pr := probeHostArg(s, a, ag, params)
		t := pr.t
		if !pr.ok || !isHostRegistered(t) {
			continue
		}
		var cast *hostCastEntry
		usable := true
		for _, o := range rows {
			fam := o.ArgFamilies[i]
			if familyMatches(fam, t) {
				usable = false // a row takes the host value as it is
				break
			}
			if c := hostSlotCast(reg, t.host, fam); c != nil {
				if cast != nil && cast != c {
					usable = false
					break
				}
				cast = c
			}
		}
		if !usable || cast == nil {
			continue
		}
		if out == nil {
			cp := *fc
			cp.Args = append([]*exprNode(nil), fc.Args...)
			out = &cp
		}
		out.Args[i] = &exprNode{Kind: exprCast, Pos: a.Pos, Cast: &castExpr{Inner: *a, TypeName: cast.target.CanonicalName(), CastPos: a.Pos}}
	}
	if out == nil {
		return fc
	}
	return out
}

// hostProbe is one memoized probe: the argument's type, and whether it resolved.
type hostProbe struct {
	t  resolvedType
	ok bool
}

// probeHostArg is the type of a built-in call's argument or a built-in operator's operand a,
// resolved once per scope (s.hostProbes) to learn whether it is of a host type. The resolver of the
// call or operator resolves a again, so what the probe collected is dropped.
func probeHostArg(s *scope, a *exprNode, ag *aggCtx, params *paramTypes) hostProbe {
	pr, seen := s.hostProbes[a]
	if !seen {
		m := markProbe(ag, params)
		_, t, err := resolve(s, *a, nil, ag, params)
		rewindProbe(ag, params, m)
		pr = hostProbe{t: t, ok: err == nil}
		if s.hostProbes == nil {
			s.hostProbes = map[*exprNode]hostProbe{}
		}
		s.hostProbes[a] = pr
	}
	return pr
}

// castsHostToBuiltin reports a registered implicit cast from a host-registered type to a built-in
// one, the only conversion hostSlotArgs applies.
func (r *hostRegistry) castsHostToBuiltin() bool {
	if r == nil {
		return false
	}
	for i := range r.casts {
		c := &r.casts[i]
		if c.context == CastImplicit && c.source.isHost() && !c.target.isHost() {
			return true
		}
	}
	return false
}
