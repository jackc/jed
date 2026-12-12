package jed

import "slices"

// The cast token cannot be an operator symbol.
const castRole = "::"

// A stored expression sees the built-ins and only the function and operator
// overloads it selected at admission (extensibility.md §8.0). Limit the name
// indexes, never the entry arrays: the evaluator and planner use the same
// function ids and operator entries as an ordinary query.
func (r *hostRegistry) storedBindings(deps []hostFuncDep, refresh bool) (*hostRegistry, error) {
	if r == nil && len(deps) != 0 {
		return nil, newError(UndefinedFunction, "function does not exist: "+deps[0].Name)
	}
	if r == nil || len(deps) == 0 && len(r.names.functions) == 0 && len(r.names.operators) == 0 &&
		len(r.casts) == 0 && len(r.catalogCasts) == 0 {
		return r, nil
	}
	b := *r
	b.names.functions = nil
	b.names.operators = nil
	var casts map[int]bool
	var castIDs []int
	if len(deps) > 0 {
		b.names.functions = make(map[string][]int)
		b.names.operators = make(map[string][]int)
	}
	for _, d := range deps {
		id, ok := r.resolveDep(d)
		if !ok {
			if len(r.functionsNamed(d.Name)) == 0 {
				return nil, newError(UndefinedFunction, "function does not exist: "+d.Name)
			}
			return nil, newError(CollationVersionMismatch, "stored function signature no longer matches the file: "+d.Name)
		}
		// Verify every recorded type before resolution can convert a literal or
		// choose a different recorded overload. A rebuild rechecks every row.
		if !refresh && d.hasChangedType(r.function(id)) {
			return nil, newError(CollationVersionMismatch, "stored function type no longer matches the file: "+d.Name)
		}
		for _, role := range d.Roles {
			if role == castRole {
				if casts == nil {
					casts = make(map[int]bool)
				}
				casts[id] = false
				castIDs = append(castIDs, id)
				continue
			}
			if role == "" {
				b.names.functions[d.Name] = append(b.names.functions[d.Name], id)
				continue
			}
			ops := r.operatorsSpelled(role)
			i := slices.IndexFunc(ops, func(i int) bool { return r.operators[i].fn == id })
			if i < 0 {
				if len(ops) == 0 {
					return nil, newError(UndefinedFunction, "operator does not exist: "+role)
				}
				return nil, newError(CollationVersionMismatch, "stored operator binding no longer matches the file: "+role)
			}
			b.names.operators[role] = append(b.names.operators[role], ops[i])
		}
	}
	// Registration order, not the dependency list's lexical order, breaks
	// ties between overloads from different components.
	for _, ids := range b.names.functions {
		slices.Sort(ids)
	}
	for _, ids := range b.names.operators {
		slices.Sort(ids)
	}
	b.casts = b.boundCasts(r.casts, casts)
	b.catalogCasts = b.boundCasts(r.catalogCasts, casts)
	if len(b.casts) != len(r.casts) {
		b.castIndex = nil
		if len(b.casts) != 0 {
			b.indexCasts()
		}
	}
	for _, id := range castIDs {
		if !casts[id] {
			return nil, newError(CollationVersionMismatch, "stored cast binding no longer matches the file: "+r.function(id).name)
		}
	}
	return &b, nil
}

// A cast and an ordinary call of the same function have separate roles.
// Keep the order of the registered pairs for implicit cast selection.
func (r *hostRegistry) boundCasts(entries []hostCastEntry, selected map[int]bool) []hostCastEntry {
	var out []hostCastEntry
	for _, c := range entries {
		if _, ok := selected[c.fn]; ok {
			selected[c.fn] = true
		} else if !r.function(c.fn).castKernel {
			continue
		}
		out = append(out, c)
	}
	return out
}

func (s *scope) bindStored(deps []hostFuncDep) error {
	var err error
	s.bindings, err = s.catalog.hostRegistry().storedBindings(deps, false)
	return err
}

func callRole(n *rExpr) string {
	if n.hostCast || n.kind == reArrayCast && n.hostElemMode == hostElemCall {
		return castRole
	}
	if n.kreg != nil && n.kreg.op {
		return n.kreg.label
	}
	if n.hostOp {
		return n.cText
	}
	return ""
}

// The signature identifies the overload. Its implementation is the host
// component or the kernel named by CREATE FUNCTION. Never persist registry ids.
func recordBinding(out *[]hostFuncDep, f *hostFuncEntry, role string) {
	for i := range *out {
		d := &(*out)[i]
		if depSigMatches(*d, f) {
			if pos, found := slices.BinarySearch(d.Roles, role); !found {
				d.Roles = slices.Insert(d.Roles, pos, role)
			}
			return
		}
	}
	d := hostFuncDep{Name: f.name, Roles: []string{role}}
	if def := f.def; def != nil {
		d.File = true
		d.Result, d.ResultSpelling = noSig, def.Result
		d.ComponentID, d.SemanticVersion = def.Kernel, def.Version
		for _, p := range def.Params {
			d.ArgTypes = append(d.ArgTypes, noSig)
			d.ArgSpellings = append(d.ArgSpellings, p.Type)
		}
	} else {
		d.ArgTypes = slices.Clone(f.argTypes)
		d.Result = f.result
		d.ArgSpellings, d.ResultSpelling = f.depSpellings()
		d.ComponentID, d.SemanticVersion = *f.componentID, f.semanticVersion
	}
	*out = append(*out, d)
}

// depSigMatches selected the overload by SQL name. Its concrete host types
// must still have the same directory identities (extensibility.md §8.0).
// A change of result name is a function mismatch, checked separately below.
func (d hostFuncDep) hasChangedType(f *hostFuncEntry) bool {
	changed := func(stored, current hostSigType) bool {
		return stored.host != nil && stored.equal(current) && entryDirIdent(stored.host) != entryDirIdent(current.host)
	}
	for i, arg := range d.ArgTypes {
		if changed(arg, f.argTypes[i]) {
			return true
		}
	}
	return changed(d.Result, f.result)
}

func (d hostFuncDep) matchesImplementation(f *hostFuncEntry) bool {
	if !depSigMatches(d, f) {
		return false
	}
	if def := f.def; def != nil {
		return f.unavailable == "" && d.ResultSpelling == def.Result && d.ComponentID == def.Kernel && d.SemanticVersion == def.Version
	}
	if f.componentID == nil || *f.componentID != d.ComponentID || f.semanticVersion != d.SemanticVersion {
		return false
	}
	if f.slots != nil && (f.rule.kind != resultFixed || !f.rule.fixed.concreteScalar()) {
		return d.ResultSpelling == f.rule.spelling()
	}
	return d.ResultSpelling == "" && d.Result.equal(f.result)
}

// usesDefinition matches a SQL overload by its identity arguments. A changed
// implementation is still a use, as are operator calls through the definition.
func usesDefinition(deps []hostFuncDep, d *funcDef) bool {
	for _, dep := range deps {
		if !dep.File || dep.Name != d.Name || len(dep.ArgSpellings) != len(d.Params) {
			continue
		}
		match := true
		for i, p := range d.Params {
			if dep.ArgSpellings[i] != p.Type {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
