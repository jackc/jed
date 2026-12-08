package jed

// The cast registry (spec/design/layout-classes.md §13.9, §14 item 12): every environment holds one
// entry per (source, target) pair of scalar types that has a cast. Its preloaded entries are the rows
// of spec/types/casts.toml (castRows, generated), entered before any host registration as preloaded
// types are; a preloaded entry's function is jed's intrinsic for the pair, built by the cast
// resolution's per-target code. A registered entry is a host cast (host-types.md §5.2), its function
// a registered host function. Lookups happen when a statement is resolved, never per value.

// castKey names an ordered pair of scalar types by their names (a type's identity is its name,
// layout-classes.md §14 item 13).
type castKey struct{ source, target string }

func castKeyOf(source, target hostSigType) castKey {
	return castKey{source: source.CanonicalName(), target: target.CanonicalName()}
}

// castEntry is one entry of the cast registry: the context it applies in and, for a registered cast,
// the host cast (nil for a preloaded entry).
type castEntry struct {
	context CastContext
	host    *hostCastEntry
}

// preloaded reports an entry of casts.toml, whose function is jed's intrinsic for the pair.
func (e castEntry) preloaded() bool { return e.host == nil }

// appliesIn reports whether the cast applies in ctx: an implicit cast applies in every context, an
// assignment cast in the assignment and explicit ones, an explicit cast in the explicit one.
func (e castEntry) appliesIn(ctx CastContext) bool { return e.context >= ctx }

// preloadedCasts is casts.toml as registry entries, shared by every environment's registry.
var preloadedCasts = buildPreloadedCasts()

func buildPreloadedCasts() map[castKey]castEntry {
	m := make(map[castKey]castEntry, len(castRows))
	for _, row := range castRows {
		from, ok1 := scalarTypeFromName(row.From)
		to, ok2 := scalarTypeFromName(row.To)
		if !ok1 || !ok2 {
			panic("casts.toml names an unknown type: " + row.From + " -> " + row.To)
		}
		m[castKeyOf(scalarSig(from), scalarSig(to))] = castEntry{context: row.Context}
	}
	return m
}

// isBuiltinCastSig reports a built-in scalar type, preloaded ones (uuid, bytea) included.
func isBuiltinCastSig(t hostSigType) bool { return t.host == nil || t.host.preloaded() }

// indexCasts builds the registry's index: the preloaded entries, then each registered cast. Called
// once the registry's casts are final (the entries point into r.casts).
func (r *hostRegistry) indexCasts() {
	r.castIndex = make(map[castKey]castEntry, len(preloadedCasts)+len(r.casts))
	for k, e := range preloadedCasts {
		r.castIndex[k] = e
	}
	for i := range r.casts {
		c := &r.casts[i]
		r.castIndex[castKeyOf(c.source, c.target)] = castEntry{context: c.context, host: c}
		if isBuiltinCastSig(c.source) && isBuiltinCastSig(c.target) {
			if r.builtinCastTargets == nil {
				r.builtinCastTargets = map[string]bool{}
			}
			r.builtinCastTargets[c.target.CanonicalName()] = true
		}
	}
}

// lookupCast is the registry's entry for the pair (source, target), ok=false when the pair has
// none. nil-safe: without an environment the registry is the preloaded entries alone.
func (r *hostRegistry) lookupCast(source, target hostSigType) (castEntry, bool) {
	k := castKeyOf(source, target)
	if r == nil || r.castIndex == nil {
		e, ok := preloadedCasts[k]
		return e, ok
	}
	e, ok := r.castIndex[k]
	return e, ok
}

// castsBuiltinInto reports a registered cast between two built-in types whose target is target: the
// only case the explicit cast's probe (resolveBuiltinRegisteredCast) runs.
func (r *hostRegistry) castsBuiltinInto(target scalarType) bool {
	return r != nil && r.builtinCastTargets[scalarSig(target).CanonicalName()]
}

// castsBetweenBuiltins reports any registered cast between two built-in types.
func (r *hostRegistry) castsBetweenBuiltins() bool {
	return r != nil && len(r.builtinCastTargets) > 0
}

// castSigOf is a resolved type's registry type: sigOfResolved, and the json types, which are built-in
// scalars of the registry too. ok=false for a type no registry entry names (an array, a composite,
// an enum, a range, NULL).
func castSigOf(t resolvedType) (hostSigType, bool) {
	switch t.kind {
	case rtJson:
		return scalarSig(scalarJson), true
	case rtJsonb:
		return scalarSig(scalarJsonb), true
	case rtJsonPath:
		return scalarSig(scalarJsonPath), true
	}
	return sigOfResolved(t)
}

// registeredBuiltinCast is the registered cast from from to to when both are built-in types and the
// registry's entry for the pair is registered and applies in ctx; nil otherwise. A registered entry
// between built-in types exists only for a pair with no preloaded one (host-types.md §5.2), so the
// built-in resolution, which admits exactly the preloaded entries, never reaches it.
func registeredBuiltinCast(reg *hostRegistry, from, to resolvedType, ctx CastContext) *hostCastEntry {
	if !reg.castsBetweenBuiltins() {
		return nil
	}
	src, ok1 := castSigOf(from)
	dst, ok2 := castSigOf(to)
	if !ok1 || !ok2 || !isBuiltinCastSig(src) || !isBuiltinCastSig(dst) || src.equal(dst) {
		return nil
	}
	e, ok := reg.lookupCast(src, dst)
	if !ok || e.preloaded() || !e.appliesIn(ctx) {
		return nil
	}
	return e.host
}

// resolveBuiltinRegisteredCast resolves CAST(x AS T) between two built-in types by a registered
// cast of the pair (layout-classes.md §13.9 item 5): the cast function's call, then the typmod step
// for a modified target. done=false leaves the cast to the built-in resolution, which admits the
// preloaded entries; it runs only when the environment registers a cast between built-in types into
// T, and then resolves the operand as the built-in resolution would (an untyped literal or parameter
// keeps the built-in path), rewinding what the probe collected when no registered entry applies.
func resolveBuiltinRegisteredCast(s *scope, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	reg := hostRegistryOf(s)
	c := e.Cast
	in := c.Inner
	if !reg.castsBetweenBuiltins() || isAdaptableOperand(in) {
		return nil, resolvedType{}, false, nil
	}
	if in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalNull {
		return nil, resolvedType{}, false, nil
	}
	if _, isArr := cutArraySuffix(c.TypeName); isArr {
		return nil, resolvedType{}, false, nil
	}
	target, ok := scalarTypeFromName(c.TypeName)
	if !ok || !reg.castsBuiltinInto(target) {
		return nil, resolvedType{}, false, nil
	}
	target, tm, err := resolveTypeAndTypmod(c.TypeName, c.TypeMod)
	if err != nil {
		return nil, resolvedType{}, false, nil
	}
	// The operand's context is the built-in resolution's: a boolean target types its operand as i32.
	var ctx *scalarType
	if target.IsBool() {
		t := scalarInt32
		ctx = &t
	}
	m := ag.mark()
	rinner, ity, err := resolve(s, in, ctx, ag, params)
	if err != nil {
		return nil, resolvedType{}, true, err
	}
	hc := registeredBuiltinCast(reg, ity, resolvedTypeOf(target), CastExplicit)
	if hc == nil {
		ag.rewind(m)
		return nil, resolvedType{}, false, nil
	}
	params.attemptUnsafe = true
	node, err := registeredCastTypmod(hostCastNode(reg, hc, rinner), target, tm, params)
	return node, resolvedTypeOf(target), true, err
}

// registeredCastTypmod coerces a registered cast's result to a built-in target's type modifier, as
// the built-in cast to that modifier does (host-types.md §5.2): PostgreSQL's length-coercion step.
func registeredCastTypmod(node *rExpr, target scalarType, tm typmod, params *paramTypes) (*rExpr, error) {
	var err error
	switch {
	case target.IsTextLike() && tm.VarcharLen != nil:
		if target.IsBpchar() {
			node, err = castToBpchar(node, resolvedType{kind: rtText}, tm.VarcharLen, params)
		} else {
			node, err = castToText(node, resolvedType{kind: rtText}, target, tm.VarcharLen, params)
		}
	case target.IsDecimal() && tm.Decimal != nil:
		// numeric(p,s) rounds and checks the precision (22003), the decimal identity cast.
		node = &rExpr{kind: reCast, operand: node, result: target, typmod: tm.Decimal, trap: castTrapClass(resolvedTypeOf(target), target, tm.Decimal)}
	case tm.Temporal != nil:
		// timestamp(p) / timestamptz(p) / time(p) / a qualified interval rounds or cuts the value,
		// as the built-in cast's scaling reCast does.
		node = &rExpr{kind: reCast, operand: node, result: target, temporal: tm.Temporal}
	}
	return node, err
}
