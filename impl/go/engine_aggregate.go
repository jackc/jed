package jed

import (
	"fmt"
	"strconv"
)

// Engine aggregate kernels named by a registration (builtin-registration.md §8 item 12 (a), §7 step
// 6c item 3; extensibility.md §4.2.5): a host aggregate whose implementation is one of jed's
// aggregate kernels (kernels.toml aggregate = true) rather than a step and a final. The kernel is
// the whole aggregate over a state the engine keeps outside the contract, so a call of such a
// registration binds the engine's own accumulator, as a call of the built-in aggregate does (D3):
// it is folded, charged, spilled and run as a window aggregate exactly as the built-in is, and pays
// no callback path.

// NewEngineKernelAggregate returns a host aggregate named name that takes arguments of argTypes,
// returns resultType, and is computed by the engine aggregate kernel named kernel — an aggregate
// listed by [EngineKernels] with Aggregate set — instead of Go callbacks:
// NewEngineKernelAggregate("total", []string{"money"}, "decimal", "int64_sum") sums an int64-class
// host type as sum(i64) does, at the same cost, with sum's overflow error. An aggregate over no
// argument types names a kernel over none (star_count) and is called as name(*).
//
// Argument and result types are named as a [HostAggregate]'s, and must meet the kernel's contract:
// a type its slot admits, or the polymorphic pseudo-type its slot names (anyelement, "any"), whose
// result the kernel decides per call as the built-in's (array_agg's anyarray). The aggregate's
// strictness, volatility and retained inputs are the kernel's; its cost is the kernel's alone.
// Registration fails with SQLSTATE 42883 for an unknown kernel; 0A000 for a kernel not offered to a
// registration, or a host result type; and 22023 for a kernel that is not an aggregate kernel, an
// argument count or type, or a result type the contract does not admit, a declared fact that differs
// from the kernel's, a declared cost, or a step's part a kernel replaces (an initial state, a final
// function, a moving implementation). The other rules are [EnvironmentBuilder.RegisterAggregate]'s.
func NewEngineKernelAggregate(name string, argTypes []string, resultType string, kernel string) *HostAggregate {
	return &HostAggregate{name: name, argTypeNames: argTypes, stateName: resultType, resultName: resultType, cost: 1, engineKernel: kernel}
}

// newAggregateKernel is aggregate kernel k as a call binds it: its accumulator plan and its result,
// a fixed type or the polymorphic pseudo-type its call decides.
func newAggregateKernel(k *engineKernelRow) aggregateKernel {
	plan, ok := aggregateKernelPlans[k.name]
	if !ok {
		panic("BUG: aggregate kernel " + k.name + " has no accumulator plan")
	}
	ak := aggregateKernel{kernel: k, plan: plan, resultPoly: k.result.polymorphic}
	if ak.resultPoly == "" {
		ak.result = kernelSlotTypeNamed(k.name, k.result.builtins[0])
	}
	return ak
}

// engineAggregateKernel is the aggregate kernel named name, as the aggregate subject names it (the
// lookup half of NewEngineKernelAggregate's and CREATE AGGREGATE … (KERNEL = …)'s checks): 42883
// for an unknown kernel, 0A000 for one not offered to a registration, 22023 for one that is not an
// aggregate kernel. subject is how messages name the aggregate ("host aggregate f", "aggregate f").
func engineAggregateKernel(subject, name string) (*engineKernelRow, error) {
	k, ok := engineKernelNamed(name)
	if !ok {
		return nil, newError(UndefinedFunction, fmt.Sprintf("%s: engine kernel \"%s\" does not exist", subject, name))
	}
	if !k.host {
		return nil, k.notOffered(subject)
	}
	if !k.aggregate {
		return nil, engineAggregateFail(subject, k, "is not an aggregate kernel")
	}
	return k, nil
}

// engineAggregateFail is a 22023 about aggregate kernel k, as the aggregate subject names it.
func engineAggregateFail(subject string, k *engineKernelRow, format string, args ...any) error {
	return newError(InvalidParameterValue, fmt.Sprintf("%s: engine kernel %s ", subject, k.name)+fmt.Sprintf(format, args...))
}

// engineAggregateSlotMeets reports whether an aggregate's argument or result slot meets a kernel
// slot: a concrete type the kernel's slot admits, a family slot whose every member it admits, or
// exactly the pseudo-type its slot names.
func engineAggregateSlotMeets(sl hostSlot, ks engineKernelSlot) bool {
	if sl.polymorphic() || ks.polymorphic != "" {
		return sl.polymorphic() && sl.name() == ks.polymorphic
	}
	if sl.kind == slotFamily {
		for _, t := range slotSigTypes(sl) {
			if !ks.admits(t) {
				return false
			}
		}
		return true
	}
	return sl.concreteScalar() && ks.admits(sl.sig)
}

// checkEngineAggregateArgs checks an aggregate's argument slots against aggregate kernel k's
// contract (22023): its arity, then each slot. names spell the slots for messages; a nil slot (a
// type that is no signature type: a domain, a database type, an array) meets no kernel slot.
func checkEngineAggregateArgs(subject string, k *engineKernelRow, slots []*hostSlot, names []string) error {
	if len(slots) != len(k.args) {
		return engineAggregateFail(subject, k, "takes %d arguments, not %d", len(k.args), len(slots))
	}
	for i, sl := range slots {
		if sl == nil || !engineAggregateSlotMeets(*sl, k.args[i]) {
			return engineAggregateFail(subject, k, "does not accept %s as argument %d (it takes %s)", names[i], i+1, k.args[i].describe())
		}
	}
	return nil
}

// engineAggregateResultName is aggregate kernel k's result as a type spelling: the pseudo-type its
// polymorphic result slot names, or its fixed result type (a CREATE AGGREGATE … (KERNEL = …)
// definition's result, which no clause declares).
func engineAggregateResultName(k *engineKernelRow) string {
	if k.result.polymorphic != "" {
		return k.result.polymorphic
	}
	return k.result.builtins[0]
}

// resolveEngineAggregate checks host aggregate a, which names an engine aggregate kernel, against the
// kernel's contract and facts (the registration half of RegisterAggregate for NewEngineKernelAggregate):
// the entry binds the kernel and takes its facts (builtin-registration.md D2, D3).
func (b *EnvironmentBuilder) resolveEngineAggregate(a *HostAggregate) (hostAggEntry, error) {
	subject := "host aggregate " + a.name
	k, err := engineAggregateKernel(subject, a.engineKernel)
	if err != nil {
		return hostAggEntry{}, err
	}
	fail := func(format string, args ...any) (hostAggEntry, error) {
		return hostAggEntry{}, engineAggregateFail(subject, k, format, args...)
	}
	switch {
	case a.hasInitial, a.final != nil, a.moving != nil, a.osFinal != nil, a.laneStep != nil, a.orderedSet, a.hypothetical:
		return fail("is the whole aggregate; a registration naming it declares no step, initial state, final function or moving implementation")
	case a.declared&declCost != 0:
		return fail("charges its own cost; an aggregate naming it declares none")
	}
	mismatch := func(fact, kernel, declared string) (hostAggEntry, error) {
		return fail("has %s = %s; the registration declares %s = %s", fact, kernel, fact, declared)
	}
	if a.declared&declVolatility != 0 && a.volatility != k.volatility {
		return mismatch("volatility", volatilityName(k.volatility), volatilityName(a.volatility))
	}
	if a.declared&declStrict != 0 && !a.nonStrict != k.strict {
		return mismatch("strict", strconv.FormatBool(k.strict), strconv.FormatBool(!a.nonStrict))
	}
	if a.declared&declKeepsInputs != 0 && a.keepsInputs != k.keepsInputs {
		return mismatch("keeps_inputs", strconv.FormatBool(k.keepsInputs), strconv.FormatBool(a.keepsInputs))
	}
	if len(a.argTypeNames) != len(k.args) {
		return fail("takes %d arguments, not %d", len(k.args), len(a.argTypeNames))
	}
	// Each slot: a concrete type the kernel's slot admits, or the pseudo-type its slot names.
	slots := make([]*hostSlot, len(a.argTypeNames))
	names := make([]string, len(a.argTypeNames))
	for i, n := range a.argTypeNames {
		sl, err := b.parseHostSlot(n)
		if err != nil {
			return hostAggEntry{}, newError(UndefinedObject, "host aggregate "+a.name+": unknown argument type "+n)
		}
		slots[i], names[i] = &sl, sl.name()
	}
	if err := checkEngineAggregateArgs(subject, k, slots, names); err != nil {
		return hostAggEntry{}, err
	}
	rsl, err := b.parseHostSlot(a.resultName)
	if err != nil {
		return hostAggEntry{}, newError(UndefinedObject, "host aggregate "+a.name+": unknown result type "+a.resultName)
	}
	if rsl.concreteScalar() && rsl.sig.isHost() {
		// The engine's accumulator returns the class's carrier; binding it to a host type's own
		// values is not built (a kernel whose result slot names a class: bit_and).
		return hostAggEntry{}, newError(FeatureNotSupported, fmt.Sprintf("host aggregate %s: engine kernel %s cannot return host type %s", a.name, k.name, rsl.name()))
	}
	if !engineAggregateSlotMeets(rsl, k.result) {
		return fail("does not return %s (it returns %s)", rsl.name(), k.result.describe())
	}
	return b.engineAggregateEntry(a, k)
}

// engineAggregateEntry is the registry entry of aggregate a over aggregate kernel k, whose contract a
// meets: the kernel's facts and accumulator, over a's types — concrete ones, or a polymorphic
// signature (the result read back from the call's binding), as a callback aggregate's.
func (b *EnvironmentBuilder) engineAggregateEntry(a *HostAggregate, k *engineKernelRow) (hostAggEntry, error) {
	gen, _, err := b.resolveAggregateSignature(a)
	if err != nil {
		return hostAggEntry{}, err
	}
	entry := hostAggEntry{
		name: a.name, orderDependent: a.orderDependent, componentID: a.componentID,
		cost: k.cost, volatility: k.volatility, stepStrict: k.strict, finalStrict: k.strict, keepsInputs: k.keepsInputs,
		ekernel: k, eagg: newAggregateKernel(k),
	}
	if gen != nil {
		// The kernel decides a polymorphic result over the call (genericResult).
		gen.ekernel = k
		// No state type: the kernel's state is the engine's. The state rule is the result's, so a
		// call's binding (bindCall) reads it back without a transition type of its own.
		entry.argTypes, entry.state, entry.result, entry.gen, entry.genState = gen.argTypes, noSig, noSig, gen, gen
		return entry, nil
	}
	entry.argTypes = make([]hostSigType, len(a.argTypeNames))
	for i, n := range a.argTypeNames {
		entry.argTypes[i], _ = b.sigType(n)
	}
	entry.result, _ = b.sigType(a.resultName)
	entry.state = entry.result
	return entry, nil
}

// hostAggregatePlan is the accumulator of a call resolved to host aggregate h, whose result type is
// result: an engine kernel's plan and the result it binds over the call's first aggregated argument
// type, run as the built-in aggregate runs (no host entry), or a callback aggregate's fold
// (planHostAgg over h). jsonTypes are the call's argument types for an engine kernel's JSON plans.
// min and max over a type with no order are 42883, as the built-in's are (layout-classes.md §13.3).
func hostAggregatePlan(h *hostAggEntry, result resolvedType) (plan aggPlan, rt resolvedType, host *hostAggEntry, jsonTypes []resolvedType, err error) {
	if h.ekernel == nil {
		return planHostAgg, result, h, nil, nil
	}
	args := h.argResolved()
	var t resolvedType
	if len(args) > 0 {
		t = args[0]
	}
	plan, bound := h.eagg.bind(t)
	if (plan == planMin || plan == planMax) && !t.equatable() {
		return 0, resolvedType{}, nil, nil, noAggOverload(h.name)
	}
	if h.eagg.resultPoly != "" {
		// A polymorphic result is the kernel's, over the call's type (array_agg stacks an array
		// argument one dimension deeper).
		result = bound
	}
	if isJSONAggPlan(plan) {
		jsonTypes = args
	}
	return plan, result, nil, jsonTypes, nil
}
