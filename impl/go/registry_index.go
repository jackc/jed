package jed

// The host registry's name indexes (builtin-registration.md §7 step 6c item 2): a frozen registry's
// functions and aggregates by name and its operators by symbol, so every lookup a call's resolution
// makes is a map probe rather than a scan of every registration. Built once when a registry is
// frozen (freezeHosts) and again for a database's view with its definitions (funcRegistry), after
// which neither list changes.

// registryNames is a frozen registry's name indexes. Each list holds the indexes into the
// registry's own slice, in registration order.
type registryNames struct {
	functions  map[string][]int
	aggregates map[string][]int
	operators  map[string][]int
}

// indexNames builds r's name indexes from its functions, aggregates and operators.
func (r *hostRegistry) indexNames() {
	r.names = registryNames{
		functions:  indexByKey(len(r.functions), func(i int) string { return r.functions[i].name }),
		aggregates: indexByKey(len(r.aggregates), func(i int) string { return r.aggregates[i].name }),
		operators:  indexByKey(len(r.operators), func(i int) string { return r.operators[i].symbol }),
	}
}

// indexByKey groups the indexes 0…n-1 by key, each group in index order. The groups share one
// backing array, so an index is a few objects however many keys it has.
func indexByKey(n int, key func(int) string) map[string][]int {
	if n == 0 {
		return nil
	}
	counts := map[string]int{}
	for i := 0; i < n; i++ {
		counts[key(i)]++
	}
	backing := make([]int, 0, n)
	out := make(map[string][]int, len(counts))
	for i := 0; i < n; i++ {
		k := key(i)
		g, seen := out[k]
		if !seen {
			start := len(backing)
			backing = backing[:start+counts[k]]
			g = backing[start : start : start+counts[k]]
		}
		out[k] = append(g, i)
	}
	return out
}

// functionsNamed is the ids of the functions of name (every kind), in registration order. nil-safe.
func (r *hostRegistry) functionsNamed(name string) []int {
	if r == nil {
		return nil
	}
	return r.names.functions[name]
}

// aggregatesNamed is the ids of the aggregates of name, in registration order. nil-safe.
func (r *hostRegistry) aggregatesNamed(name string) []int {
	if r == nil {
		return nil
	}
	return r.names.aggregates[name]
}

// operatorsSpelled is the indexes of the operators of symbol (prefix and infix), in registration
// order. nil-safe.
func (r *hostRegistry) operatorsSpelled(symbol string) []int {
	if r == nil {
		return nil
	}
	return r.names.operators[symbol]
}
