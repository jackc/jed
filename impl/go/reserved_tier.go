package jed

import (
	"slices"
	"strings"
	"sync"
)

// The reserved component's tier of function and operator registrations (builtin-registration.md §7
// step 6a): every catalog.toml row — operator, scalar function, aggregate, set-returning and window
// function — and every name resolved by hand, registered by the generated registerCatalogRows
// (operators.go), which registerBuiltins runs. Resolution reads a statement's registry
// (hostRegistry.reserved), never a package table; the tier answers the reserved component's part of
// each question, the host components' and the database's definitions answering theirs after it
// (D1). Every operator row, every scalar function row no resolver hook types and every window row
// names its engine kernels (kernels.toml builtin, §7 step 6c item 1 (a)–(c)), attached to the row
// here and bound by name (engine_kernel.go); the other rows' arms (the aggregates', §8 item 12, and
// the hooked rows') are still chosen by their resolvers. Either way a registered row binds the node
// or plan it bound before, and it is still registered by an internal call (§5 item 4).
//
// Like a built-in type's entry (§3.6 item 2), the tier is built once per process and the same tier
// is registered into every builder, so building an environment does not grow with the catalog. It
// is immutable once built.

// reservedTier holds the reserved component's registrations in registration (catalog) order and
// the indexes resolution reads them through. A registration is held by pointer: the generated rows
// are static data, so the tier adds little for the collector to scan.
type reservedTier struct {
	operators    []*operatorDesc
	aggregates   []*aggregateDesc
	setReturning []*setReturningDesc
	windows      []*windowDesc
	// handResolved lists the names resolved by hand (catalog.toml hand_resolved_functions), in
	// registration order; names holds their flags.
	handResolved []string

	// functions indexes the kind = "function" rows by name, bySymbol every row with a symbol by it,
	// byName every row by name, byKind every row by kind; each list in registration order.
	functions map[string][]*operatorDesc
	bySymbol  map[string][]*operatorDesc
	byName    map[string][]*operatorDesc
	byKind    map[string][]*operatorDesc
	// aggregatesNamed and windowsNamed index the aggregate and window rows by their call name, the
	// lower-cased surface (surfaceMatches); setReturningNamed the set-returning rows by name.
	aggregatesNamed   map[string][]*aggregateDesc
	windowsNamed      map[string][]*windowDesc
	setReturningNamed map[string][]*setReturningDesc
	// handAggregates holds the aggregate kernels of each hand-resolved aggregate (one with no
	// [[aggregate]] row: the ordered-set and hypothetical-set aggregates, json[b]_object_agg[_unique])
	// by its name, in kernels.toml order (builtin-registration.md §7 step 6c item 1 (c)).
	handAggregates map[string][]aggregateKernel
	// names holds each registered name's per-name facts.
	names map[string]reservedName
	// scalarHooks and setHooks hold the resolver hook each name is registered with, for a call in an
	// expression and in FROM (builtin-registration.md §7 step 6b, registerResolverHooks).
	// Each maps a name to its hook.
	scalarHooks map[string]resolverHookID
	setHooks    map[string]resolverHookID
	// opKernels indexes the operator rows' kernels at the concrete argument types each row runs at
	// (attachRowKernels; builtin-registration.md §7 step 6c item 1 (b)).
	opKernels map[opKernelKey]*rowKernel
	// binOpKernels is opKernels' entries for the arithmetic and comparison operators (opAdd … opGe)
	// by their binaryOp, so resolving the commonest operators reads an array rather than hashing.
	binOpKernels *[opGe + 1][scalarTime + 1][scalarTime + 1]*rowKernel
	// fnEntries are the reserved component's scalar function registrations — every function row an
	// engine kernel implements, registered through RegisterFunction naming its kernel
	// (registerReservedFunctions, builtin-registration.md §7 step 6c item 3) — in registration
	// order, and fnEntriesNamed indexes them by name. Built once per process, on first use
	// (scalarRegistrations; fnOnce), and shared by every environment, never copied.
	fnOnce         sync.Once
	fnEntries      []hostFuncEntry
	fnEntriesNamed map[string][]int
	// fnForms is the registrations' call forms by name and then argument count
	// (reservedTier.functionForms), built with them.
	fnForms map[string][][]hostCallForm
	// ops are the reserved component's operators — every catalog operator row with a symbol at each
	// type tuple, registered through RegisterOperator (registerReservedOperators,
	// builtin-registration.md §7 step 6c item 3) — and opFns the functions they name, which no call
	// by name reaches (an operator's function is named by its kernel). opsBySymbol indexes ops.
	// Built once per process, on first use (operatorRegistrations; opOnce).
	opOnce      sync.Once
	ops         []hostOperatorEntry
	opFns       []hostFuncEntry
	opsBySymbol map[string][]int
}

// opKernelKey is an operator row's name and the scalar types it runs at (b is scalarNone for a
// unary row).
type opKernelKey struct {
	name string
	a, b scalarType
}

// reservedName is what the reserved tier registers under one name.
type reservedName struct {
	// scalar: a kind = "function" row; variadic: one of them VARIADIC; arrayFunc / rangeFunc: one
	// of them has an anyarray / anyelement or an anyrange slot (the polymorphic array and range
	// functions); handResolved / handSet: resolved by hand, returning a set.
	scalar, variadic, arrayFunc, rangeFunc, handResolved, handSet bool
}

func (t *reservedTier) registerOperator(d *operatorDesc) { t.operators = append(t.operators, d) }

func (t *reservedTier) registerAggregate(d *aggregateDesc) { t.aggregates = append(t.aggregates, d) }

func (t *reservedTier) registerSetReturning(d *setReturningDesc) {
	t.setReturning = append(t.setReturning, d)
}

func (t *reservedTier) registerWindow(d *windowDesc) { t.windows = append(t.windows, d) }

// registerHandResolved registers a name resolved by hand; set when it returns a set.
func (t *reservedTier) registerHandResolved(name string, set bool) {
	t.handResolved = append(t.handResolved, name)
	n := t.names[name]
	n.handResolved, n.handSet = true, set
	t.names[name] = n
}

// index builds the tier's lookups once its rows are registered.
func (t *reservedTier) index() {
	t.functions = groupRows(t.operators, func(o *operatorDesc) (string, bool) { return o.Name, o.Kind == "function" })
	t.bySymbol = groupRows(t.operators, func(o *operatorDesc) (string, bool) { return o.Symbol, o.Symbol != "" })
	t.byName = groupRows(t.operators, func(o *operatorDesc) (string, bool) { return o.Name, true })
	t.byKind = groupRows(t.operators, func(o *operatorDesc) (string, bool) { return o.Kind, true })
	for _, o := range t.operators {
		if o.Kind != "function" {
			continue
		}
		n := t.names[o.Name]
		n.scalar = true
		n.variadic = n.variadic || o.Variadic
		for _, f := range o.ArgFamilies {
			n.arrayFunc = n.arrayFunc || isArraySlot(f) || isElementSlot(f)
			n.rangeFunc = n.rangeFunc || f == "anyrange"
		}
		t.names[o.Name] = n
	}
	t.aggregatesNamed = groupRows(t.aggregates, func(a *aggregateDesc) (string, bool) { return strings.ToLower(a.Surface), true })
	t.windowsNamed = groupRows(t.windows, func(w *windowDesc) (string, bool) { return strings.ToLower(w.Surface), true })
	t.setReturningNamed = groupRows(t.setReturning, func(r *setReturningDesc) (string, bool) { return r.Name, true })
}

// groupRows indexes the rows key admits by their key, each group in row order. The groups share one
// backing array, so an index is a few objects however many keys it has.
func groupRows[T any](rows []*T, key func(*T) (string, bool)) map[string][]*T {
	counts := map[string]int{}
	n := 0
	for _, r := range rows {
		if k, ok := key(r); ok {
			counts[k]++
			n++
		}
	}
	backing := make([]*T, 0, n)
	out := make(map[string][]*T, len(counts))
	for _, r := range rows {
		k, ok := key(r)
		if !ok {
			continue
		}
		g, seen := out[k]
		if !seen {
			start := len(backing)
			backing = backing[:start+counts[k]]
			g = backing[start : start : start+counts[k]]
		}
		out[k] = append(g, r)
	}
	return out
}

// builtinTier is the process-wide reserved tier, built once by the generated registrations.
var builtinTier = sync.OnceValue(func() *reservedTier {
	t := &reservedTier{names: map[string]reservedName{}}
	registerCatalogRows(t)
	registerResolverHooks(t)
	t.index()
	t.attachRowKernels()
	return t
})

// registerFunctions registers the reserved component's scalar functions (registerReservedFunctions,
// generated from catalog.toml and kernels.toml) through the public RegisterFunction of a builder
// that seeds with this tier as its reserved one, and keeps the entries in the tier: the process-wide
// registrations every environment shares (builtin-registration.md §7 step 6c items 2 and 3).
func (t *reservedTier) registerFunctions() {
	b := &EnvironmentBuilder{reserved: t, seeding: true}
	registerReservedFunctions(b)
	t.fnEntries = b.functions
	t.fnEntriesNamed = indexByKey(len(t.fnEntries), func(i int) string { return t.fnEntries[i].name })
	t.fnForms = make(map[string][][]hostCallForm, len(t.fnEntriesNamed))
	for name, ids := range t.fnEntriesNamed {
		var byArity [][]hostCallForm
		for _, id := range ids {
			e := &t.fnEntries[id]
			n := len(e.argTypes)
			for len(byArity) <= n {
				byArity = append(byArity, nil)
			}
			f := hostCallForm{id: id, argTypes: e.argTypes, tier: reservedTierRank, entry: e}
			if e.generic() {
				f.gen = e
			}
			byArity[n] = append(byArity[n], f)
		}
		t.fnForms[name] = byArity
	}
}

// scalarRegistrations is the reserved scalar function registrations, in registration order, and
// their ids by name, registered on first use: they are live for the rest of the process (about
// 115 KB in Go), so a process that never resolves through them does not keep them.
func (t *reservedTier) scalarRegistrations() ([]hostFuncEntry, map[string][]int) {
	t.fnOnce.Do(t.registerFunctions)
	return t.fnEntries, t.fnEntriesNamed
}

// functionEntries is the ids (indexes into scalarRegistrations' entries) of the reserved scalar
// functions of name, in registration order.
func (t *reservedTier) functionEntries(name string) []int {
	_, named := t.scalarRegistrations()
	return named[name]
}

// rowKernel is an engine kernel implementing a catalog row (kernels.toml builtin,
// builtin-registration.md §7 step 6c item 1): at the argument types types, or at every type tuple
// of the row when whole.
type rowKernel struct {
	kernel *engineKernelRow
	bind   kernelBinder
	types  []scalarType
	whole  bool
}

// attachRowKernels attaches each kernel's builtin entries to the rows they name (operatorDesc.kernels),
// once, while the process-wide tier is built: an entry by families to the row with exactly those
// argument families, one by types to the row of its name and arity whose families admit them
// (verify.rb check 22 holds that there is exactly one).
func (t *reservedTier) attachRowKernels() {
	for i := range engineKernelRows {
		k := &engineKernelRows[i]
		if k.window {
			t.attachWindowKernel(k)
			continue
		}
		if k.aggregate {
			t.attachAggregateKernel(k)
			continue
		}
		bind := engineKernelBinders[k.name]
		for _, b := range k.builtin {
			for _, o := range t.byName[b.name] {
				if len(o.ArgFamilies) != len(b.types) {
					continue
				}
				if b.families {
					if slices.Equal(o.ArgFamilies, b.types) {
						o.kernels = append(o.kernels, rowKernel{kernel: k, bind: bind, whole: true})
					}
					continue
				}
				types := make([]scalarType, len(b.types))
				match := true
				for j, name := range b.types {
					st, ok := scalarTypeFromName(name)
					if !ok {
						panic("BUG: kernels.toml " + k.name + " names unknown type " + name)
					}
					types[j] = st
					match = match && familyMatches(o.ArgFamilies[j], resolvedTypeOf(st))
				}
				if match {
					o.kernels = append(o.kernels, rowKernel{kernel: k, bind: bind, types: types})
				}
			}
		}
	}
	t.indexOperatorKernels()
}

// attachWindowKernel attaches window kernel k to the [[window]] row call forms its builtin entries
// name (windowDesc.kernels), by each form's arity; verify.rb check 28 holds that every form has
// exactly one.
func (t *reservedTier) attachWindowKernel(k *engineKernelRow) {
	plan, ok := windowKernelPlans[k.name]
	if !ok {
		panic("BUG: window kernel " + k.name + " has no window plan")
	}
	wk := windowKernel{kernel: k, arity: len(k.args), plan: plan, poly: k.result.polymorphic != ""}
	if !wk.poly {
		st, ok := scalarTypeFromName(k.result.builtins[0])
		if !ok {
			panic("BUG: window kernel " + k.name + " returns unknown type " + k.result.builtins[0])
		}
		wk.result = resolvedTypeOf(st)
	}
	for _, b := range k.builtin {
		for _, w := range t.windows {
			if w.Name == b.name {
				w.kernels = append(w.kernels, wk)
			}
		}
	}
}

// attachAggregateKernel attaches aggregate kernel k to the [[aggregate]] rows its builtin entries
// name (aggregateDesc.kernels): an entry by families to the row of its name with exactly those
// argument families, one by types to the row of its name whose families admit them (verify.rb check
// 28 holds that every argument type tuple of every row has exactly one).
func (t *reservedTier) attachAggregateKernel(k *engineKernelRow) {
	ak := newAggregateKernel(k)
	for _, b := range k.builtin {
		if !b.families && len(b.types) == 0 {
			// A hand-resolved aggregate's kernel ({ name } alone): matched by its slots at the call.
			hk := ak
			hk.slots = make([]kernelArgSlot, len(k.args))
			for i := range k.args {
				hk.slots[i] = newKernelArgSlot(k.name, &k.args[i])
			}
			if t.handAggregates == nil {
				t.handAggregates = map[string][]aggregateKernel{}
			}
			t.handAggregates[b.name] = append(t.handAggregates[b.name], hk)
			continue
		}
		var types []scalarType
		if !b.families {
			types = make([]scalarType, len(b.types))
			for j, name := range b.types {
				st, ok := scalarTypeFromName(name)
				if !ok {
					panic("BUG: kernels.toml " + k.name + " names unknown type " + name)
				}
				types[j] = st
			}
		}
		for _, a := range t.aggregates {
			if a.Name != b.name || len(a.ArgFamilies) != len(b.types) {
				continue
			}
			if b.families && slices.Equal(a.ArgFamilies, b.types) {
				a.kernels = append(a.kernels, ak)
			} else if !b.families && familyMatches(a.ArgFamilies[0], resolvedTypeOf(types[0])) {
				exact := ak
				exact.types = types
				a.kernels = append(a.kernels, exact)
			}
		}
	}
}

// kernelSlotTypeNamed is the type a kernels.toml slot of kernel names by name: a scalar id, or an array
// of one ("f64[]").
func kernelSlotTypeNamed(kernel, name string) resolvedType {
	elemName, array := strings.CutSuffix(name, "[]")
	st, ok := scalarTypeFromName(elemName)
	if !ok {
		panic("BUG: kernels.toml " + kernel + " names unknown type " + name)
	}
	t := resolvedTypeOf(st)
	if array {
		elem := t
		t = resolvedType{kind: rtArray, elem: &elem}
	}
	return t
}

// kernelAt is the aggregate kernel of row a at argument type t (its first argument's; every row
// whose kernels name exact types has one argument): the row's whole-row kernel, or the one naming
// t's type.
func (a *aggregateDesc) kernelAt(t resolvedType) *aggregateKernel {
	if len(a.kernels) == 1 && a.kernels[0].types == nil {
		return &a.kernels[0]
	}
	var st scalarType
	switch t.kind {
	case rtInt:
		st = t.intTy
	case rtFloat32:
		st = scalarFloat32
	case rtFloat64:
		st = scalarFloat64
	}
	for i := range a.kernels {
		if k := &a.kernels[i]; k.types != nil && k.types[0] == st {
			return k
		}
	}
	panic("BUG: catalog aggregate " + a.Name + " has no kernel at " + rtName(t))
}

// kernelAt is the window kernel of row w's call form of arity args.
func (w *windowDesc) kernelAt(args int) *windowKernel {
	for i := range w.kernels {
		if w.kernels[i].arity == args {
			return &w.kernels[i]
		}
	}
	panic("BUG: catalog window function " + w.Name + " has no kernel of its call form")
}

// indexOperatorKernels indexes every operator row with concrete argument families by the scalar
// type tuples it runs at: every tuple of its families' types, PostgreSQL's per-pair operators
// (builtin-registration.md §8 item 14; verify.rb check 28's tuples). A polymorphic row is looked up
// by its families (polyKernel).
func (t *reservedTier) indexOperatorKernels() {
	t.opKernels = map[opKernelKey]*rowKernel{}
	t.binOpKernels = new([opGe + 1][scalarTime + 1][scalarTime + 1]*rowKernel)
	binOps := map[string]binaryOp{}
	for op := opAdd; op <= opGe; op++ {
		binOps[op.catalogName()] = op
	}
	members := func(fam string) []scalarType {
		var out []scalarType
		for st := scalarInt16; st <= scalarTime; st++ {
			if familyMatches(fam, resolvedTypeOf(st)) {
				out = append(out, st)
			}
		}
		return out
	}
	for _, o := range t.operators {
		if o.Kind == "function" || isPolymorphicRow(o) {
			continue
		}
		var tuples [][2]scalarType
		switch {
		case len(o.ArgTypes) == 2:
			// A row narrowed to one type tuple (catalog.toml arg_types: interval * f64).
			a, aok := scalarTypeFromName(o.ArgTypes[0])
			b, bok := scalarTypeFromName(o.ArgTypes[1])
			if !aok || !bok {
				panic("BUG: catalog operator " + o.Name + " names an unknown arg_types type")
			}
			tuples = append(tuples, [2]scalarType{a, b})
		case o.Arity == 1:
			for _, a := range members(o.ArgFamilies[0]) {
				tuples = append(tuples, [2]scalarType{a, scalarNone})
			}
		default:
			for _, a := range members(o.ArgFamilies[0]) {
				for _, b := range members(o.ArgFamilies[1]) {
					tuples = append(tuples, [2]scalarType{a, b})
				}
			}
		}
		for _, tu := range tuples {
			tys := []resolvedType{resolvedTypeOf(tu[0])}
			if tu[1] != scalarNone {
				tys = append(tys, resolvedTypeOf(tu[1]))
			}
			rk := o.kernelAt(tys)
			if rk == nil {
				panic("BUG: catalog operator " + o.Name + " has no engine kernel at one of its type tuples")
			}
			t.opKernels[opKernelKey{name: o.Name, a: tu[0], b: tu[1]}] = rk
			if op, ok := binOps[o.Name]; ok && o.Arity == 2 {
				t.binOpKernels[op][tu[0]][tu[1]] = rk
			}
		}
	}
}

// isPolymorphicRow reports a row with a polymorphic argument family (any, anyarray, …).
func isPolymorphicRow(o *operatorDesc) bool {
	for _, f := range o.ArgFamilies {
		if _, ok := polymorphicSlotKind(f); ok {
			return true
		}
	}
	return false
}

// operatorKernel is the kernel of operator row name (catalog.toml's internal name: "add", "eq", …)
// of arity 1 or 2 at the operand types, with b ignored for a unary row; nil when no row of name
// runs at them (a comparison over a type the catalog has no row for, compared by its type's order,
// D8). A bare NULL operand (rtNull) takes the row its sibling's type and, unless scalarNone, the
// call's result type select — the first such row in catalog order; with no typed operand there is
// none.
func (t *reservedTier) operatorKernel(name string, arity int, a, b resolvedType, result scalarType) *rowKernel {
	as, aok := resolvedToScalar(a)
	bs, bok := scalarNone, true
	unary := arity == 1
	if !unary {
		bs, bok = resolvedToScalar(b)
	}
	if aok && bok {
		return t.opKernels[opKernelKey{name: name, a: as, b: bs}]
	}
	aNull, bNull := a.kind == rtNull, !unary && b.kind == rtNull
	if (aNull && (unary || bNull)) || (!aok && !aNull) || (!bok && !bNull) {
		return nil
	}
	for _, o := range t.byName[name] {
		if o.Kind == "function" || len(o.ArgFamilies) != o.Arity || isPolymorphicRow(o) {
			continue
		}
		if (o.Arity == 1) != unary {
			continue
		}
		tys := []resolvedType{a, b}[:o.Arity]
		match := true
		for j, ty := range tys {
			match = match && (ty.kind == rtNull || familyMatches(o.ArgFamilies[j], ty))
		}
		if !match {
			continue
		}
		// The NULL operand assumes its sibling's type when its slot admits it (PostgreSQL's unknown
		// operand), else its family's first type.
		bound := make([]resolvedType, len(tys))
		for j, ty := range tys {
			bound[j] = ty
			if ty.kind == rtNull {
				if o.Arity == 2 && tys[1-j].kind != rtNull && familyMatches(o.ArgFamilies[j], tys[1-j]) {
					bound[j] = tys[1-j]
				} else if st, ok := familyParamType(o.ArgFamilies[j]); ok {
					bound[j] = resolvedTypeOf(st)
				}
			}
		}
		if result != scalarNone && scalarResultType(o.Result, bound) != result {
			continue
		}
		return o.kernelAt(bound)
	}
	return nil
}

// binaryOpKernel is operatorKernel for an arithmetic or comparison operator (opAdd … opGe), read
// from the dense index when both operands are typed.
func (t *reservedTier) binaryOpKernel(op binaryOp, a, b resolvedType, result scalarType) *rowKernel {
	if as, ok := resolvedToScalar(a); ok && as <= scalarTime {
		if bs, ok := resolvedToScalar(b); ok && bs <= scalarTime {
			return t.binOpKernels[op][as][bs]
		}
	}
	return t.operatorKernel(op.catalogName(), 2, a, b, result)
}

// polyKernel is the kernel of the polymorphic operator row name whose argument families are fams.
func (t *reservedTier) polyKernel(name string, fams ...string) *rowKernel {
	for _, o := range t.byName[name] {
		if o.Kind != "function" && slices.Equal(o.ArgFamilies, fams) {
			return &o.kernels[0]
		}
	}
	panic("BUG: no catalog operator " + name + " over " + strings.Join(fams, ", "))
}

// soleKernel is the kernel of operator row name, the name's only row (the connectives, the null
// tests, LIKE and the regular-expression matches): its resolver has already checked the operands.
func (t *reservedTier) soleKernel(name string) *rowKernel {
	rows := t.byName[name]
	if len(rows) != 1 || len(rows[0].kernels) != 1 {
		panic("BUG: catalog operator " + name + " is not one row with one kernel")
	}
	return &rows[0].kernels[0]
}

// bindOperator binds an operator row's kernel over its resolved operands (rhs nil for a unary row)
// at the call's result type (scalarNone when the node carries none), as a registration naming the
// kernel would be bound: the operator's own node (builtin-registration.md §7 step 6c item 1 (b)).
// elem is a range operator's element type.
func bindOperator(rk *rowKernel, lhs, rhs *rExpr, result, elem scalarType, s *scope, params *paramTypes) (*rExpr, error) {
	return rk.bind(kernelCall{k: rk.kernel, ops: [2]*rExpr{lhs, rhs}, result: result, elem: elem, s: s, params: params})
}

// mustBindOperator is bindOperator for a kernel whose binder cannot fail (every operator kernel but
// the regular-expression matches).
func mustBindOperator(rk *rowKernel, lhs, rhs *rExpr, result, elem scalarType) *rExpr {
	node, err := bindOperator(rk, lhs, rhs, result, elem, nil, nil)
	if err != nil {
		panic("BUG: operator kernel " + rk.kernel.name + " failed to bind: " + err.Error())
	}
	return node
}

// kernelAt is the kernel implementing row o at argument types tys; nil when none does (a row a
// resolver hook types).
func (o *operatorDesc) kernelAt(tys []resolvedType) *rowKernel {
	for i := range o.kernels {
		rk := &o.kernels[i]
		if rk.whole {
			return rk
		}
		match := len(rk.types) == len(tys)
		for j := 0; match && j < len(tys); j++ {
			st, ok := resolvedToScalar(tys[j])
			match = ok && st == rk.types[j]
		}
		if match {
			return rk
		}
	}
	return nil
}

// registerReservedTier registers the reserved component's function and operator tier (only while
// registerBuiltins seeds the builder, and once).
func (b *EnvironmentBuilder) registerReservedTier(t *reservedTier) {
	if !b.seeding || b.reserved != nil {
		panic("BUG: the reserved tier is registered once, by registerBuiltins")
	}
	b.reserved = t
}

// reservedTier is the registry's reserved tier. A place with no environment reads the process-wide
// built-in registry's (builtin-registration.md §2), which every environment shares. nil-safe.
func (r *hostRegistry) reservedTier() *reservedTier {
	if r == nil || r.reserved == nil {
		return builtinTier()
	}
	return r.reserved
}

// reservedTier is the builder's reserved tier (a scratch builder's is the process-wide one).
func (b *EnvironmentBuilder) reservedTier() *reservedTier {
	if b == nil || b.reserved == nil {
		return builtinTier()
	}
	return b.reserved
}

// reservedOf is the reserved tier of the statement's registry.
func reservedOf(s *scope) *reservedTier { return hostRegistryOf(s).reservedTier() }

// --- the name questions ----------------------------------------------------------------------

// isScalarFunc reports whether name (exact) is a registered scalar function (a kind = "function"
// row).
func (t *reservedTier) isScalarFunc(name string) bool { return t.names[name].scalar }

// isVariadicFunc reports whether name (exact) is a VARIADIC scalar function (array-functions.md
// §12): a kind = "function" row with Variadic set (num_nulls, concat, format, …).
func (t *reservedTier) isVariadicFunc(name string) bool { return t.names[name].variadic }

// isArrayFunc reports whether name (exact) is a polymorphic array function: a kind = "function" row
// whose slots mention anyarray or anyelement.
func (t *reservedTier) isArrayFunc(name string) bool { return t.names[name].arrayFunc }

// isRangeFunc reports whether name (exact) is a polymorphic range function: a kind = "function" row
// whose slots mention anyrange (range-functions.md §1).
func (t *reservedTier) isRangeFunc(name string) bool { return t.names[name].rangeFunc }

// isHandResolved reports a name catalog.toml lists in hand_resolved_functions.
func (t *reservedTier) isHandResolved(name string) bool { return t.names[name].handResolved }

// isAggregateName reports whether name (exact) is a built-in aggregate: a catalog aggregate's
// surface, a hand-resolved object aggregate (json[b]_object_agg[_unique]) or an ordered-set
// aggregate (mode, percentile_cont, percentile_disc), which fold a set of rows too.
func (t *reservedTier) isAggregateName(name string) bool {
	if len(t.aggregatesNamed[name]) > 0 || t.isPlainHandAggregate(name) {
		return true
	}
	return isOrderedSetAggregateName(name)
}

// isPlainHandAggregate reports a hand-resolved aggregate that is neither ordered-set nor
// hypothetical-set: json[b]_object_agg[_unique], whose kernels take a (key, value) pair.
func (t *reservedTier) isPlainHandAggregate(name string) bool {
	ks := t.handAggregates[name]
	return len(ks) > 0 && ks[0].kernel.directArgs < 0
}

// handAggregateKernel is the aggregate kernel of hand-resolved aggregate name whose slots admit
// the call's argument types args (an ordered-set aggregate's direct arguments, then its aggregated
// ones), in kernels.toml order; nil when none does.
func (t *reservedTier) handAggregateKernel(name string, args []resolvedType) *aggregateKernel {
	ks := t.handAggregates[name]
	for i := range ks {
		if ks[i].admits(args) {
			return &ks[i]
		}
	}
	return nil
}

// isWindowOnlyName reports whether name is a built-in window-only function (row_number, …), which
// requires an OVER clause (42809 without one, window.md §7). The catalog aggregates double as
// window functions but are not window rows, so they are valid without OVER.
func (t *reservedTier) isWindowOnlyName(name string) bool { return len(t.windowsNamed[name]) > 0 }

// isSetReturningName reports whether name is a built-in set-returning function: a [[set_returning]]
// row's name or a hand-resolved one returning a set (catalog.toml hand_resolved_set_returning).
func (t *reservedTier) isSetReturningName(name string) bool {
	return len(t.setReturningNamed[name]) > 0 || t.names[name].handSet
}

// --- the rows ------------------------------------------------------------------------------

// functionRows is the kind = "function" rows of name, in registration order.
func (t *reservedTier) functionRows(name string) []*operatorDesc { return t.functions[name] }

// functionRow is the first kind = "function" row of name (of arity arity, unless it is negative).
func (t *reservedTier) functionRow(name string, arity int) *operatorDesc {
	for _, o := range t.functions[name] {
		if arity < 0 || o.Arity == arity {
			return o
		}
	}
	return nil
}

// symbolRows is the rows spelled symbol, in registration order.
func (t *reservedTier) symbolRows(symbol string) []*operatorDesc { return t.bySymbol[symbol] }

// kindRows is the rows of kind kind, in registration order.
func (t *reservedTier) kindRows(kind string) []*operatorDesc { return t.byKind[kind] }

// namedRows is every row of name (all kinds), in registration order.
func (t *reservedTier) namedRows(name string) []*operatorDesc { return t.byName[name] }

// aggregateRows is the aggregate rows called name (a lower-cased surface).
func (t *reservedTier) aggregateRows(name string) []*aggregateDesc { return t.aggregatesNamed[name] }

// windowRows is the window rows called name (a lower-cased surface).
func (t *reservedTier) windowRows(name string) []*windowDesc { return t.windowsNamed[name] }

// setReturningRows is the [[set_returning]] rows of name.
func (t *reservedTier) setReturningRows(name string) []*setReturningDesc {
	return t.setReturningNamed[name]
}
