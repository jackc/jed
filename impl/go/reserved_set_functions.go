package jed

import "slices"

// The reserved component's set-returning functions resolved through the host signature matcher
// (builtin-registration.md §7 step 6c item 4). Every catalog.toml [[set_returning]] row a set kernel
// implements is registered once per process through the public RegisterFunction as a SETOF or TABLE
// function naming its kernel (registerReservedSetFunctions, reservedTier.setFns); a FROM-clause call
// of one of those names is matched with the host set-returning functions of its name by the passes a
// scalar call's are (matchScalarCall), the reserved registrations as the earliest tier (D1), and a
// chosen reserved registration binds its kernel's row source — the plan the engine's own producer
// runs, so its rows, cost, estimate and EXPLAIN are the built-in's.

// setKernelBinder builds a set kernel's row source over a call's settled arguments: the producer and
// the arguments it evaluates.
type setKernelBinder func(c kernelCall) (srfKind, []*rExpr, error)

// setKernelBinders binds every set kernel of kernels.toml by name. A test checks the two agree.
var setKernelBinders = func() map[string]setKernelBinder {
	// rows binds a kernel whose producer reads the call's arguments as they are.
	rows := func(kind srfKind) setKernelBinder {
		return func(c kernelCall) (srfKind, []*rExpr, error) { return kind, c.args, nil }
	}
	// regex binds a regular-expression set kernel: one reRegexFunc node over the arguments (a
	// constant pattern compiled once, regex.md §8c), whose matches or pieces the producer emits.
	regex := func(fn regexFunc, flagsIdx int, kind srfKind) setKernelBinder {
		return func(c kernelCall) (srfKind, []*rExpr, error) {
			node, _, err := regexFuncNode(c.s, fn, flagsIdx, c.args, c.params)
			if err != nil {
				return 0, nil, err
			}
			return kind, []*rExpr{node}, nil
		}
	}
	return map[string]setKernelBinder{
		"regexp_matches":              regex(rxMatches, -1, srfRegexpMatches),
		"regexp_matches_flags":        regex(rxMatches, 2, srfRegexpMatches),
		"regexp_split_to_table":       regex(rxSplitToTable, -1, srfRegexpSplitToTable),
		"regexp_split_to_table_flags": regex(rxSplitToTable, 2, srfRegexpSplitToTable),
		"jsonb_array_elements":        rows(srfJsonbArrayElements),
		"jsonb_array_elements_text":   rows(srfJsonbArrayElementsText),
		"json_array_elements":         rows(srfJsonArrayElements),
		"json_array_elements_text":    rows(srfJsonArrayElementsText),
		"jsonb_object_keys":           rows(srfJsonbObjectKeys),
		"json_object_keys":            rows(srfJsonObjectKeys),
		"jsonb_each":                  rows(srfJsonbEach),
		"jsonb_each_text":             rows(srfJsonbEachText),
		"json_each":                   rows(srfJsonEach),
		"json_each_text":              rows(srfJsonEachText),
		"jsonb_path_query":            rows(srfJsonbPathQuery),
		"jsonb_path_query_tz":         rows(srfJsonbPathQuery),
	}
}()

// hasSetRegistrations reports a name with reserved set-returning registrations.
func (t *reservedTier) hasSetRegistrations(name string) bool {
	return len(t.setFns().named[name]) > 0
}

// setCall is a FROM-clause call's match among the set-returning functions of its name: the chosen
// registration (its output, fn.set), the call's result type, and its row source — a reserved
// registration's built-in plan, or a host function's node, which srfHost runs.
type setCall struct {
	fn   *hostFuncEntry
	t    resolvedType
	host *rExpr
	// kind and args are a reserved registration's row source (host is nil).
	kind srfKind
	args []*rExpr
}

// resolveSetCall resolves a set-returning call through the host signature matcher over the reserved
// set-returning registrations of its name and the host ones (resolveHostSetCall's passes): a reserved
// registration matching exactly, then a host signature matching exactly, then the argument-coercion
// pass over every candidate (a tie going to the earliest tier, D1 item 2), then the retry with the
// bare string literals unknown-typed. ok=false when no candidate takes the call.
func resolveSetCall(s *scope, fc *funcCallExpr, params *paramTypes) (setCall, bool, error) {
	reg := hostRegistryOf(s)
	fns := reg.reservedTier().setFns()
	reserved := fns.callForms(fc.Name, len(fc.Args), fc.ArgNames, false)
	forms := reg.callFormsOf(fc.Name, len(fc.Args), fc.ArgNames, false, funcKindSetReturning)
	if len(reserved) == 0 && len(forms) == 0 {
		return setCall{}, false, nil
	}
	ag := &aggCtx{}
	rargs := make([]*rExpr, len(fc.Args))
	tys := make([]resolvedType, len(fc.Args))
	for i, a := range fc.Args {
		r, t, err := resolveArg(s, *a, nil, ag, params)
		if err != nil {
			return setCall{}, false, err
		}
		rargs[i], tys[i] = r, t
	}
	if k := reservedExactForm(reserved, tys); k >= 0 {
		c, err := bindReservedSet(s, fc, &reserved[k], fns, rargs, tys, nil, ag, params)
		return c, err == nil, err
	}
	host := func(form *hostCallForm, call *genericCall) (setCall, bool, error) {
		r, t, err := finishHostCall(s, fc, form, rargs, call, false, params)
		if err != nil {
			return setCall{}, false, err
		}
		return setCall{fn: r.hostEntry(reg), t: t, host: r}, true, nil
	}
	if k, ok := hostExactSigMatch(formSigs(forms), formIndexes(forms), tys); ok {
		return host(&forms[k], nil)
	}
	if len(reserved) > 0 {
		forms = append(slices.Clip(reserved), forms...)
	}
	entries := formEntries(forms)
	chosen, ctys, ok, err := matchCoerced(s, fc, formIndexes(forms), formSigs(forms), formGens(forms), entries, false, rargs, tys, ag, params, formTiers(forms))
	if err != nil {
		return setCall{}, false, err
	}
	if ok {
		params.operatorCost = chosen.score
		if forms[chosen.host].entry != nil {
			c, err := bindReservedSet(s, fc, &forms[chosen.host], fns, rargs, ctys, nil, ag, params)
			return c, err == nil, err
		}
		return host(&forms[chosen.host], chosen.call)
	}
	literals := bareStringLiterals(fc.Args)
	if literals == nil {
		return setCall{}, false, nil
	}
	k, gen, ok, err := matchHostLiteral(s, fc, formIndexes(forms), formSigs(forms), formGens(forms), entries, rargs, tys, literals, false, ag, params, formTiers(forms))
	if err != nil || !ok {
		return setCall{}, false, err
	}
	if forms[k].entry != nil {
		c, err := bindReservedSet(s, fc, &forms[k], fns, rargs, tys, literals, ag, params)
		return c, err == nil, err
	}
	return host(&forms[k], gen)
}

// collatableParam reports a function with a parameter of a collatable type, whose call's result takes
// its input collation (collation.md §1): a concrete slot of one, or a family or polymorphic slot, which
// the call decides. A function with none returns its type's default collation, as PostgreSQL's does.
func collatableParam(fn *hostFuncEntry) bool {
	for _, sl := range fn.signatureSlots() {
		if sl.polymorphic() || sl.kind == slotFamily || slotType(sl).collatable() {
			return true
		}
	}
	return false
}

// namedSetCallNoMatch is the 42883 of a named set-returning call no registration takes:
// namedCallNoMatch's, a parameter name of the name's reserved registrations counting as a host
// function's does.
func namedSetCallNoMatch(reg *hostRegistry, fc *funcCallExpr) error {
	fns := reg.reservedTier().setFns()
	for _, n := range fc.ArgNames {
		if n == nil {
			continue
		}
		found := false
		for _, id := range fns.named[fc.Name] {
			found = found || slices.Contains(fns.entries[id].paramNames, *n)
		}
		for _, id := range reg.functionsNamed(fc.Name) {
			found = found || slices.Contains(reg.functions[id].paramNames, *n)
		}
		if !found {
			return newError(UndefinedFunction, "function "+fc.Name+" has no parameter named \""+*n+"\"").
				hinted(hintFunctionNoMatch)
		}
	}
	return noFuncOverload(fc.Name)
}

// bindReservedSet binds a call of a reserved set-returning registration (form, of fns) to its set
// kernel's row source, its arguments adopted and laid out as bindReservedCall's are.
func bindReservedSet(s *scope, fc *funcCallExpr, form *hostCallForm, fns *reservedFuncs, rargs []*rExpr, tys []resolvedType, literals []bool, ag *aggCtx, params *paramTypes) (setCall, error) {
	call, rt, err := settleReservedCall(s, fc, form, fns, rargs, tys, literals, ag, params)
	if err != nil {
		return setCall{}, err
	}
	kind, args, err := setKernelBinders[call.k.name](call)
	if err != nil {
		return setCall{}, err
	}
	return setCall{fn: form.entry, t: rt, kind: kind, args: args}, nil
}
