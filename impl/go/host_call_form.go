package jed

import (
	"fmt"
	"strings"
)

// A host function's call notation (spec/design/builtin-registration.md §3.1 item 4; extensibility.md
// §4.2.7): named parameters, defaults for trailing parameters, and a VARIADIC last parameter, with
// PostgreSQL's rules. A call is matched against each function of its name as PostgreSQL's
// FuncnameGetCandidates expands a pg_proc row: the function becomes a CALL FORM — its parameter slots
// in the call's argument order, a spread variadic parameter repeated once per trailing argument as its
// element slot, the parameters the call omits left to their defaults — and the forms are scored with
// the built-in rows by the argument-coercion pass exactly as plain host functions are
// (arg-coercion.md §4). The chosen form is then laid back out in declared parameter order
// (finishHostCall): the defaults as constants, the spread arguments collected into an array.

// resolveCallNotation validates a host function's parameter names, defaults and VARIADIC marking at
// registration (resolveHostFunction), as PostgreSQL's CREATE FUNCTION does: 42P13 for a name count
// that is not the parameter count, a name used twice, more defaults than parameters, or a VARIADIC
// parameter that is no array (or no parameter at all); 0A000 for a default of a family or polymorphic
// parameter; 42804 for a default that is no value of its parameter's type.
func resolveCallNotation(f *HostFunction, entry *hostFuncEntry) error {
	invalid := func(msg string) error {
		return newError(InvalidFunctionDefinition, "host function "+f.name+": "+msg)
	}
	slots := entry.signatureSlots()
	arity := len(slots)
	if f.paramNames != nil {
		if len(f.paramNames) != arity {
			return invalid(fmt.Sprintf("%d parameter names for %d parameters", len(f.paramNames), arity))
		}
		for i, n := range f.paramNames {
			if n == "" {
				continue
			}
			for _, m := range f.paramNames[:i] {
				if m == n {
					return invalid(fmt.Sprintf("parameter name \"%s\" used more than once", n))
				}
			}
		}
		entry.paramNames = f.paramNames
	}
	if f.variadic {
		if arity == 0 {
			return invalid("a VARIADIC function needs a parameter")
		}
		last := slots[arity-1]
		switch {
		case last.kind == slotAnyArray:
			entry.varElem = hostSlot{kind: slotAnyElement}
		case last.kind == slotAnyCompatibleArray:
			entry.varElem = hostSlot{kind: slotAnyCompatible}
		case last.kind == slotAny:
			// VARIADIC "any": each spread argument is its own argument, of its own type.
			if entry.rule.kind == resultSameAs && entry.rule.arg == arity-1 {
				return invalid(`same_as_input cannot name a VARIADIC "any" parameter`)
			}
			entry.varElem = hostSlot{kind: slotAny}
			entry.variadicAny = true
		case last.kind == slotExact && last.ctype != nil && last.ctype.kind == rtArray:
			elem := *last.ctype.elem
			if sig, ok := sigOfResolved(elem); ok {
				entry.varElem = hostSlot{kind: slotExact, sig: sig}
			} else {
				entry.varElem = hostSlot{kind: slotExact, ctype: &elem}
			}
		default:
			return invalid("VARIADIC parameter must be an array")
		}
		entry.variadic = true
	}
	if len(f.defaults) > arity {
		return invalid(fmt.Sprintf("%d defaults for %d parameters", len(f.defaults), arity))
	}
	if len(f.defaults) > 0 {
		entry.defaults = make([]Value, len(f.defaults))
		first := arity - len(f.defaults)
		for i, v := range f.defaults {
			p := first + i
			sl := slots[p]
			if sl.polymorphic() || sl.kind == slotFamily {
				return newError(FeatureNotSupported, fmt.Sprintf("host function %s: a default for parameter %d of type %s is not supported (a call decides its type)", f.name, p+1, sl.name()))
			}
			c, _, ok, err := checkValueOf(v, slotType(sl))
			if err != nil {
				return err
			}
			if !ok {
				return newError(DatatypeMismatch, fmt.Sprintf("host function %s: the default for parameter %d is not a value of type %s", f.name, p+1, sl.name()))
			}
			entry.defaults[i] = c
		}
	}
	return nil
}

// slotType is the type a concrete (exact or container) slot names.
func slotType(sl hostSlot) resolvedType {
	if sl.ctype != nil {
		return *sl.ctype
	}
	return sl.sig.resolved()
}

// rebindDefaults binds each default to the frozen registry's copy of its parameter's type
// (freezeHosts): a host value names its type's entry, which the frozen registry copies.
func (f *hostFuncEntry) rebindDefaults() {
	if len(f.defaults) == 0 {
		return
	}
	slots := f.signatureSlots()
	first := len(slots) - len(f.defaults)
	out := make([]Value, len(f.defaults))
	for i, v := range f.defaults {
		c, _, _, _ := checkValueOf(v, slotType(slots[first+i]))
		out[i] = c
	}
	f.defaults = out
}

// takesArgCount reports whether a call of n positional arguments may reach the function: its
// parameter count, fewer down to the defaults, or, for a variadic function, more.
func (f *hostFuncEntry) takesArgCount(n int) bool {
	arity := len(f.argTypes)
	return n == arity || (n < arity && n+len(f.defaults) >= arity) || (f.variadic && n >= arity)
}

// hostCallForm is one host function matched to a call's notation (PostgreSQL's expanded candidate):
// its slots in the call's argument order, how the call's arguments reach its parameters, and how many
// parameters take their defaults.
type hostCallForm struct {
	id int
	// argTypes is the concrete slot of each call argument (noSig where the slot is generic, and
	// everywhere for a spread variadic form, which is never matched exactly).
	argTypes []hostSigType
	// gen is a generic function's entry with its slots and result rule in call order, nil for a
	// concrete one.
	gen *hostFuncEntry
	// params is the parameter of each call argument, nil when the k-th argument is the k-th
	// parameter; nvargs counts the trailing arguments a spread variadic parameter collects (0: not
	// spread); ndargs counts the parameters left to their defaults.
	params []int
	nvargs int
	ndargs int
	// ambiguous marks a form standing for two functions whose forms the call cannot tell apart
	// (PostgreSQL's oid-0 candidate): selecting it is 42725.
	ambiguous bool
	// tier is the form's function's tier (D1, component_order.go): its component's rank, or
	// fileTierRank for a database's function definition (funcdef.go).
	tier int
	// entry is a reserved function's registration (reservedTier.functionForms), whose id indexes the
	// reserved tier's registrations rather than the host registry's; nil for a host function.
	entry *hostFuncEntry
}

// identity reports a form that passes the call's arguments to the parameters as written.
func (c *hostCallForm) identity() bool { return c.params == nil && c.nvargs == 0 && c.ndargs == 0 }

// operatorForms are the forms of host operators ops, their functions matched by position alone,
// each of its operator's tier (D1: the operator's own component, not its function's).
func operatorForms(reg *hostRegistry, ops []*hostOperatorEntry) []hostCallForm {
	out := make([]hostCallForm, len(ops))
	for k, o := range ops {
		fn := reg.function(o.fn)
		out[k] = hostCallForm{id: o.fn, argTypes: fn.argTypes, tier: reg.operatorTier(o)}
		if fn.generic() {
			out[k].gen = fn
		}
	}
	return out
}

// formSigs reads a form's call-order argument types (hostSigsOf over forms).
func formSigs(forms []hostCallForm) hostSigsOf {
	return func(k int) []hostSigType { return forms[k].argTypes }
}

// formGens reads a form's generic entry (hostGenericOf over forms).
func formGens(forms []hostCallForm) hostGenericOf {
	return func(k int) *hostFuncEntry { return forms[k].gen }
}

// formIndexes is 0 … len(forms)-1, the candidate ids the matchers take over forms.
func formIndexes(forms []hostCallForm) []int {
	out := make([]int, len(forms))
	for k := range out {
		out[k] = k
	}
	return out
}

// namedCall reports a call with a named argument.
func namedCall(names []*string) bool {
	for _, n := range names {
		if n != nil {
			return true
		}
	}
	return false
}

// callForms lists the forms in which the host functions of name can take a call of nargs arguments
// (names[k] the k-th argument's name, nil when positional; variadicKw the VARIADIC keyword on the
// last), in registration order — PostgreSQL's FuncnameGetCandidates. Positionally, a function takes
// its parameter count, fewer down to its defaults, or (variadic, without the keyword) its count or
// more, the trailing arguments spreading into its variadic parameter; with the keyword, only a
// variadic function of exactly that count, passed the array. In named notation a non-variadic
// function with parameter names takes the call when every name is one of its parameters not filled
// by a positional argument and every parameter left unfilled has a default. Two forms whose call-order
// slots are the same are one ambiguous form, except that a function taking the arguments as declared
// masks a variadic one's spread (PostgreSQL prefers the non-variadic). nil-safe.
func (r *hostRegistry) callForms(name string, nargs int, names []*string, variadicKw bool) []hostCallForm {
	return r.callFormsOf(name, nargs, names, variadicKw, funcKindScalar)
}

// callFormsOf is callForms over the functions of the name of one kind (D10): the scalar ones, the
// set-returning ones (host_srf.go) or the window functions (host_window.go). nil-safe.
func (r *hostRegistry) callFormsOf(name string, nargs int, names []*string, variadicKw bool, kind funcKind) []hostCallForm {
	if r == nil {
		return nil
	}
	named := namedCall(names)
	var out []hostCallForm
	for _, id := range r.functionsNamed(name) {
		fn := &r.functions[id]
		if fn.funcKind() != kind {
			continue
		}
		form, ok := fn.callForm(id, nargs, names, named, variadicKw)
		if !ok {
			continue
		}
		form.tier = r.functionTier(id)
		out = addCallForm(out, form)
	}
	return out
}

// callForm is callForms for one function: its form for the call, ok=false when it cannot take it.
func (f *hostFuncEntry) callForm(id, nargs int, names []*string, named, variadicKw bool) (hostCallForm, bool) {
	slots := f.signatureSlots()
	arity := len(slots)
	form := hostCallForm{id: id}
	var eff []hostSlot
	switch {
	case named:
		if f.variadic || f.paramNames == nil || nargs > arity || nargs+len(f.defaults) < arity {
			return hostCallForm{}, false
		}
		given := make([]bool, arity)
		form.params = make([]int, nargs)
		for k := 0; k < nargs; k++ {
			if names[k] == nil {
				form.params[k], given[k] = k, true
				continue
			}
			p := -1
			for j, pn := range f.paramNames {
				if pn != "" && pn == *names[k] {
					p = j
					break
				}
			}
			if p < 0 || given[p] {
				return hostCallForm{}, false
			}
			form.params[k], given[p] = p, true
		}
		firstDefault := arity - len(f.defaults)
		for p := range given {
			if given[p] {
				continue
			}
			if p < firstDefault {
				return hostCallForm{}, false
			}
			form.ndargs++
		}
		eff = make([]hostSlot, nargs)
		for k, p := range form.params {
			eff[k] = slots[p]
		}
	case variadicKw:
		if !f.variadic || nargs != arity {
			return hostCallForm{}, false
		}
		eff = slots
	case f.variadic && nargs >= arity:
		form.nvargs = nargs - arity + 1
		eff = make([]hostSlot, 0, nargs)
		eff = append(eff, slots[:arity-1]...)
		for k := arity - 1; k < nargs; k++ {
			eff = append(eff, f.varElem)
		}
	case nargs < arity && nargs+len(f.defaults) >= arity:
		form.ndargs = arity - nargs
		eff = slots[:nargs]
	case nargs == arity:
		eff = slots
	default:
		return hostCallForm{}, false
	}
	if form.identity() {
		form.argTypes = f.argTypes
	} else {
		form.argTypes = make([]hostSigType, len(eff))
		for k, sl := range eff {
			if sl.concreteScalar() && form.nvargs == 0 {
				form.argTypes[k] = sl.sig
			} else {
				form.argTypes[k] = noSig
			}
		}
	}
	if !f.generic() {
		return form, true
	}
	if form.identity() {
		form.gen = f
		return form, true
	}
	g := *f
	g.slots = eff
	g.rule = form.callRule(f, len(eff))
	form.gen = &g
	return form, true
}

// callRule is a generic function's result rule over a form's call-order slots: same_as_input names
// the argument the parameter became, or, for a parameter the call omits, the parameter's declared
// type (a default's parameter is concrete), and for the spread variadic parameter its array slot.
func (c *hostCallForm) callRule(f *hostFuncEntry, nargs int) hostResultRule {
	rule := f.rule
	if rule.kind != resultSameAs {
		return rule
	}
	p := rule.arg
	arity := len(f.slots)
	if c.nvargs > 0 && p == arity-1 {
		sl := f.slots[p]
		if sl.polymorphic() {
			return hostResultRule{kind: resultPoly, poly: sl.kind}
		}
		return hostResultRule{kind: resultFixed, fixed: sl}
	}
	for k := 0; k < nargs; k++ {
		if c.paramOf(k) == p {
			return hostResultRule{kind: resultSameAs, arg: k}
		}
	}
	return hostResultRule{kind: resultFixed, fixed: f.slots[p]}
}

// paramOf is the parameter call argument k reaches.
func (c *hostCallForm) paramOf(k int) int {
	if c.params != nil {
		return c.params[k]
	}
	return k
}

// formKeyOf spells a form's call-order slots, which two forms the call cannot tell apart share.
func formKeyOf(c *hostCallForm) string {
	var b strings.Builder
	if c.gen != nil {
		for _, sl := range c.gen.slots {
			b.WriteString(sl.name())
			b.WriteByte(',')
		}
		return b.String()
	}
	for _, t := range c.argTypes {
		b.WriteString(t.CanonicalName())
		b.WriteByte(',')
	}
	return b.String()
}

// addCallForm appends form to forms, or, when an earlier form has the same call-order slots, keeps
// the one that passes the call as declared over a variadic spread, or else marks the earlier form
// ambiguous and drops form (PostgreSQL's FuncnameGetCandidates).
func addCallForm(forms []hostCallForm, form hostCallForm) []hostCallForm {
	key := formKeyOf(&form)
	for k := range forms {
		if formKeyOf(&forms[k]) != key {
			continue
		}
		switch {
		case form.tier > forms[k].tier:
			// a later component's form (a database's definition included) is masked by an earlier
			// one's it cannot be told apart from (builtin-registration.md D1, D12 item 4)
		case form.tier < forms[k].tier:
			forms[k] = form
		case form.nvargs > 0 && forms[k].nvargs == 0:
			// the earlier non-variadic form masks the spread
		case form.nvargs == 0 && forms[k].nvargs > 0:
			forms[k] = form
		default:
			forms[k].ambiguous = true
		}
		return forms
	}
	return append(forms, form)
}

// checkNamedCall rejects a named call's notation errors before any function is matched, as
// PostgreSQL's parser does: 42601 for a positional argument after a named one (a VARIADIC argument
// included) or a name used twice.
func checkNamedCall(fc *funcCallExpr) error {
	seen := false
	for k, n := range fc.ArgNames {
		if n == nil {
			if seen {
				return newError(SyntaxError, "positional argument cannot follow named argument")
			}
			continue
		}
		seen = true
		for _, m := range fc.ArgNames[:k] {
			if m != nil && *m == *n {
				return newError(SyntaxError, "argument name \""+*n+"\" used more than once")
			}
		}
	}
	if seen && fc.Variadic && len(fc.ArgNames) > 0 && fc.ArgNames[len(fc.ArgNames)-1] == nil {
		return newError(SyntaxError, "positional argument cannot follow named argument")
	}
	return nil
}

// namedCallNoMatch is the 42883 of a named call no host function takes: jed's named-notation message
// for a name no function of the call's name has as a parameter (functions.md §11), else no overload.
func (r *hostRegistry) namedCallNoMatch(fc *funcCallExpr) error {
	for _, n := range fc.ArgNames {
		if n == nil {
			continue
		}
		found := false
		for _, id := range r.functionsNamed(fc.Name) {
			f := &r.functions[id]
			for _, pn := range f.paramNames {
				if pn != "" && pn == *n {
					found = true
				}
			}
		}
		if !found {
			return newError(UndefinedFunction, "function "+fc.Name+" has no parameter named \""+*n+"\"").
				hinted(hintFunctionNoMatch)
		}
	}
	return noFuncOverload(fc.Name)
}

// hasVariadic reports a variadic host function of name, which the VARIADIC keyword may call. nil-safe.
func (r *hostRegistry) hasVariadic(name string) bool {
	if r == nil {
		return false
	}
	for _, id := range r.functionsNamed(name) {
		if r.functions[id].scalar() && r.functions[id].variadic {
			return true
		}
	}
	return false
}

// finishHostCall builds the call node of the chosen form: the call's arguments (rargs, already
// converted for the form's slots, their types ctys) laid out in declared parameter order, an omitted
// parameter's default as a constant, and the spread variadic arguments collected into one array of
// their bound element type (packVariadic) — or, for a VARIADIC "any" parameter, passed each as its
// own argument. call is a generic form's per-call types (call order), nil for a concrete form. A
// form standing for two functions is 42725. The node is then completed (completeHostCall): its
// input collation and its prepare hook.
func finishHostCall(s *scope, fc *funcCallExpr, form *hostCallForm, rargs []*rExpr, call *genericCall, op bool, params *paramTypes) (*rExpr, resolvedType, error) {
	r, t, err := buildHostCall(s, fc, form, rargs, call, op, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if fc.Variadic {
		// The VARIADIC keyword passed the variadic parameter's array (HostContext.Variadic).
		r.hostInfo = r.hostInfo.own(hostRegistryOf(s).function(form.id).static)
		r.hostInfo.variadic = true
	}
	noteSetResult(s, r)
	if err := completeHostCall(s, params, r, fc.Args); err != nil {
		return nil, resolvedType{}, err
	}
	return r, t, nil
}

// buildHostCall is finishHostCall's node.
func buildHostCall(s *scope, fc *funcCallExpr, form *hostCallForm, rargs []*rExpr, call *genericCall, op bool, params *paramTypes) (*rExpr, resolvedType, error) {
	reg := hostRegistryOf(s)
	if form.ambiguous {
		return nil, resolvedType{}, ambiguousFuncOverload(fc.Name)
	}
	id := form.id
	noteHostCall(params, reg, id)
	noteViewCall(s, params, reg, id, fc.Name, op)
	fn := reg.function(id)
	if fn.variadicAny && fc.Variadic {
		// VARIADIC "any" with the keyword: the last argument is passed as it is, and must be an
		// array (PostgreSQL's ParseFuncOrColumn), a bare NULL included.
		if call == nil || len(call.ctys) == 0 || call.ctys[len(call.ctys)-1].kind != rtArray {
			return nil, resolvedType{}, variadicNotArray()
		}
	}
	if form.identity() || (fn.variadicAny && form.nvargs > 0) {
		// The arguments are the parameters as declared, or a VARIADIC "any" spread, each its own
		// argument of its own type.
		if fn.def != nil && !fn.variadicAny {
			rargs = append([]*rExpr(nil), rargs...)
			if err := coerceDomainArgs(s, fn, rargs, params); err != nil {
				return nil, resolvedType{}, err
			}
		}
		if call != nil {
			r, t := genericHostCallNode(reg, id, fc.Name, rargs, call.sigs, call.ctys, call.result, op)
			return r, t, nil
		}
		r, t := hostCallNode(reg, id, fc.Name, rargs, op)
		return r, t, nil
	}
	arity := len(fn.argTypes)
	out := make([]*rExpr, arity)
	var sigs, callSigs []hostSigType
	var types []resolvedType
	if call != nil {
		sigs = make([]hostSigType, arity)
		types = make([]resolvedType, arity)
		callSigs = call.sigs
	}
	fixed := len(rargs)
	if form.nvargs > 0 {
		fixed = arity - 1
	}
	for k := 0; k < fixed; k++ {
		p := form.paramOf(k)
		out[p] = rargs[k]
		if call != nil {
			sigs[p], types[p] = call.sigs[k], call.ctys[k]
		}
	}
	if form.nvargs > 0 {
		var elem *hostSigType
		if call != nil && call.sigs[fixed] != noSig {
			e := call.sigs[fixed]
			elem = &e
		}
		out[arity-1] = &rExpr{kind: reArray, sargs: append([]*rExpr(nil), rargs[fixed:]...), arrayElemSig: elem}
		if call != nil {
			sigs[arity-1] = noSig
			// The collected array: of the bound element type (every spread argument converted to it).
			if sl := fn.slots[arity-1]; sl.ctype != nil {
				types[arity-1] = *sl.ctype
			} else if at, err := arrayOfType(call.ctys[fixed]); err == nil {
				types[arity-1] = at
			}
		}
	}
	if err := coerceDomainArgs(s, fn, out, params); err != nil {
		return nil, resolvedType{}, err
	}
	firstDefault := arity - len(fn.defaults)
	for p := range out {
		if out[p] != nil {
			continue
		}
		if fn.defaultExprs != nil {
			// A definition's DEFAULT expression, evaluated where the call omits the argument
			// (builtin-registration.md D12 item 2): so DEFAULT now() reads the statement's clock.
			d, err := resolveFuncDefault(s, fn, p, fn.defaultExprs[p-firstDefault], params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			out[p] = d
		} else {
			out[p] = valueToRExpr(fn.defaults[p-firstDefault])
		}
		if call != nil {
			sigs[p] = fn.argTypes[p]
			types[p] = slotType(fn.signatureSlots()[p])
		}
	}
	var r *rExpr
	var t resolvedType
	if call != nil {
		r, t = genericHostCallNode(reg, id, fc.Name, out, sigs, types, call.result, op)
	} else {
		r, t = hostCallNode(reg, id, fc.Name, out, op)
		callSigs = form.argTypes
	}
	// The call's input collation is derived over its arguments as written (noteHostInputCollation).
	if callSigs != nil {
		r.signature = &callSignature{args: r.hostArgs(), written: callSigs}
	}
	return r, t, nil
}
