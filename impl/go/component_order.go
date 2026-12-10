package jed

import "math"

// Component order (builtin-registration.md D1, §8 item 10): precedence among host registrations is
// by component, each component a tier placed by its first registration. A component is an
// extension-level identity a host names with [EnvironmentBuilder.Component]; it is distinct from a
// function's or type's own component identity (WithComponentID, NewHostType's argument), which
// names one implementation for a persisted dependency (extensibility.md §7). The reserved component
// (jed's own registrations, reserved_tier.go) is always first; the host components follow in the
// order of their first registrations; a database's definitions come last (D12 item 4).
// Registrations made outside every Component scope form the host's default component, keyed
// defaultComponent.

// defaultComponent is the key of the host's default component: the registrations made outside every
// Component scope. No named component has it, since Component refuses the empty name (the reserved
// component's, D5), and the reserved component is never placed in the order.
const defaultComponent = ""

// fileTierRank is the rank of a database's definitions: after every host component.
const fileTierRank = math.MaxInt

// Component runs register with every registration it makes on b belonging to the component id: an
// extension-level identity that orders resolution between extensions (builtin-registration.md D1).
// The components are tiers in the order of their first registrations, after jed's own: a call is
// resolved by the cheapest candidate of all of them, a tie between components goes to the one
// registered first (within one component it is SQLSTATE 42725), and a call with unknown-typed
// arguments is decided by the first component that has a candidate. So an extension's overloads
// never change how a call resolves under an earlier extension's, except by a strictly cheaper
// match. A cast or GiST operator class is registered by the component that registered its type
// (42501 otherwise). Registrations made outside every Component call form the host's default
// component, placed by its first registration like any other.
//
// A component may be entered more than once; it keeps the place of its first registration. A
// nested call scopes its own registrations and restores the outer component when it returns.
// Component returns register's error. It fails with SQLSTATE 22023 for an empty id, which is
// reserved for jed's own registrations.
func (b *EnvironmentBuilder) Component(id string, register func(*EnvironmentBuilder) error) error {
	if id == "" {
		return newError(InvalidParameterValue, "a component name must not be empty")
	}
	outer := b.scope
	b.scope = id
	defer func() { b.scope = outer }()
	return register(b)
}

// noteComponent places the current component at its first registration and returns its key. The
// reserved component's own registrations (while seeding) are not placed: that component precedes
// every other.
func (b *EnvironmentBuilder) noteComponent() string {
	key := b.scope
	if b.seeding {
		return key
	}
	for _, c := range b.componentOrder {
		if c == key {
			return key
		}
	}
	b.componentOrder = append(b.componentOrder, key)
	return key
}

// indexComponents builds the registry's component ranks from the builder's order.
func (r *hostRegistry) indexComponents(order []string) {
	r.componentOrder = append([]string(nil), order...)
	r.componentRank = make(map[string]int, len(order))
	for i, c := range order {
		r.componentRank[c] = i
	}
}

// functionTier is host function id's tier: its component's rank, or fileTierRank for a database's
// definition.
func (r *hostRegistry) functionTier(id int) int {
	if r.isFileTier(id) {
		return fileTierRank
	}
	return r.componentRank[r.functions[id].component]
}

// aggregateTier is host aggregate id's tier, as functionTier.
func (r *hostRegistry) aggregateTier(id int) int {
	if id >= r.aggFileBase {
		return fileTierRank
	}
	return r.componentRank[r.aggregates[id].component]
}

// operatorTier is host operator o's tier: its own component's rank (not its function's), or
// fileTierRank for a database's operator definition.
func (r *hostRegistry) operatorTier(o *hostOperatorEntry) int {
	if o.def != nil {
		return fileTierRank
	}
	return r.componentRank[o.component]
}

// formTiers reports the tier of each form by form index; nil when every form is of one tier, so the
// matchers skip the partition.
func formTiers(forms []hostCallForm) func(int) int {
	for k := 1; k < len(forms); k++ {
		if forms[k].tier != forms[0].tier {
			return func(k int) int { return forms[k].tier }
		}
	}
	return nil
}

// aggregateTiers is formTiers over host aggregate ids.
func aggregateTiers(reg *hostRegistry, ids []int) func(int) int {
	if reg == nil || len(ids) < 2 {
		return nil
	}
	first := reg.aggregateTier(ids[0])
	for _, id := range ids[1:] {
		if reg.aggregateTier(id) != first {
			return reg.aggregateTier
		}
	}
	return nil
}

// earliestTier keeps the members of cands of the earliest tier (all of them when tierOf is nil).
func earliestTier[T any](cands []T, tierOf func(T) int) []T {
	if tierOf == nil || len(cands) < 2 {
		return cands
	}
	min := tierOf(cands[0])
	for _, c := range cands[1:] {
		if t := tierOf(c); t < min {
			min = t
		}
	}
	out := cands[:0:0]
	for _, c := range cands {
		if tierOf(c) == min {
			out = append(out, c)
		}
	}
	return out
}
