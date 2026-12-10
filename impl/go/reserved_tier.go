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
// (D1). A scalar function row no resolver hook types names its engine kernels (kernels.toml builtin,
// §7 step 6c item 1), attached to the row here and bound by name (engine_kernel.go); the other rows'
// arms are still chosen by their resolvers. Either way a registered row binds the node it bound
// before, and it is still registered by an internal call (§5 item 4).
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
	// names holds each registered name's per-name facts.
	names map[string]reservedName
	// scalarHooks and setHooks hold the resolver hook each name is registered with, for a call in an
	// expression and in FROM (builtin-registration.md §7 step 6b, registerResolverHooks).
	// Each maps a name to its hook.
	scalarHooks map[string]resolverHookID
	setHooks    map[string]resolverHookID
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
	if len(t.aggregatesNamed[name]) > 0 {
		return true
	}
	if _, ok := objectAggClassify(name); ok {
		return true
	}
	return isOrderedSetAggregateName(name)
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
