package jed

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Host aggregates (spec/design/extensibility.md §4.2.3, layout-classes.md §7.5 / §13.6 step 6b): a
// host registers PostgreSQL's CREATE AGGREGATE with a strict transition function — a state type, an
// optional initial state, a step and an optional final — and SQL calls it wherever a built-in
// aggregate may be called. The state is a SQL value, so a host aggregate is one more accumulator plan
// (planHostAgg) to every aggregation lane; it is never persisted.

// HostAggregateStep folds one row into a host aggregate's state and returns the new state. ctx is
// the call's context (see [HostContext]); an aggregate declares no volatility, so it may charge,
// reserve and check cancellation but reads no session input. state is never NULL; args holds one
// value per declared argument, already converted to the declared types and never NULL (a row with a
// NULL argument is skipped without a call, as PostgreSQL skips it for a strict transition function).
// Returning NULL makes the state NULL for the rest of the group: no later row is stepped. A returned
// error fails the statement. ctx, state and args are valid only during the call: the engine reuses
// their storage, so the step must not keep them.
type HostAggregateStep func(ctx *HostContext, state Value, args []Value) (Value, error)

// HostAggregateLaneStep folds a run of rows into a host aggregate's state, in row order, and returns
// the state after the last. ctx is the call's context, as for [HostAggregateStep]. args holds one
// [Lane] per declared argument, each with the same row
// count n, at least 1, and no NULL. Folding a run in one call or in several must give the same
// state; the engine currently passes runs of one row. Returning NULL ends the fold, as
// [HostAggregateStep] returning NULL does. To fail at row i, return &LaneError{Row: i, Err: err}:
// the statement fails at that row. Any other error fails at the run's first row. args are valid only
// during the call.
type HostAggregateLaneStep func(ctx *HostContext, state Value, args []Lane) (Value, error)

// HostAggregateFinal computes a host aggregate's result from its final state, which is never NULL
// (a NULL state gives a NULL result without a call). ctx is the call's context, as for
// [HostAggregateStep]. A returned error fails the statement.
type HostAggregateFinal func(ctx *HostContext, state Value) (Value, error)

// HostOrderedSetFinal computes an ordered-set aggregate's result from its final state and the call's
// direct arguments (see [NewHostOrderedSetAggregate]), one value per declared direct argument,
// converted to the declared types and evaluated once per group. ctx is the call's context, as for
// [HostAggregateStep]. A strict aggregate's final is not called when the state or a direct argument
// is NULL: the result is then NULL, as PostgreSQL calls no strict final function with a NULL
// argument. A returned error fails the statement. state and direct are valid only during the call.
type HostOrderedSetFinal func(ctx *HostContext, state Value, direct []Value) (Value, error)

// HostAggregate describes an aggregate function written in Go that SQL can call, as PostgreSQL's
// CREATE AGGREGATE with a strict transition function declares one. Create one with
// [NewHostAggregate] or [NewHostLaneAggregate], adjust it with the With methods, and register it
// with [EnvironmentBuilder.RegisterAggregate]. Like a host function, a host aggregate lives in the
// [Environment], not in the database file.
//
// A group folds as PostgreSQL folds a strict transition function: a row with any NULL argument is
// skipped; without an initial state, the first row that passes becomes the state without a step;
// every later row's step replaces the state, until a step returns NULL, which keeps the state NULL
// for the rest of the group. The result is NULL for a NULL state, otherwise the final function of
// the state, or the state itself when there is no final function. A group with no passing row ends
// in the initial state.
//
// Argument, state and result types are named as a [HostFunction]'s. A host aggregate may share a
// built-in aggregate's name (sum over a host type); when both have the same argument types, the
// built-in is called. It may not share a scalar function's name.
type HostAggregate struct {
	name           string
	argTypeNames   []string
	stateName      string
	resultName     string
	step           HostAggregateStep
	laneStep       HostAggregateLaneStep
	final          HostAggregateFinal
	initial        Value
	hasInitial     bool
	orderDependent bool
	cost           int64
	componentID    *string
	// nonStrict is WithStrict(false): the step sees NULL arguments and a NULL state, the final a
	// NULL state.
	nonStrict   bool
	volatility  Volatility
	keepsInputs bool
	// moving is the moving-aggregate implementation (WithMoving), nil for none.
	moving *hostMovingAgg
	// orderedSet marks an ordered-set aggregate (NewHostOrderedSetAggregate): argTypeNames' first
	// numDirect entries are its direct arguments, the rest its aggregated (WITHIN GROUP) ones.
	// hypothetical marks a hypothetical-set one (Hypothetical); osFinal is its final function
	// (WithOrderedSetFinal).
	orderedSet   bool
	numDirect    int
	hypothetical bool
	osFinal      HostOrderedSetFinal
	// engineKernel names the engine aggregate kernel that computes the aggregate
	// (NewEngineKernelAggregate), "" for a callback aggregate; declared marks the facts a With
	// method declared (declCost, declStrict, declVolatility, declKeepsInputs), which a kernel's
	// registration must leave undeclared or restate.
	engineKernel string
	declared     uint8
}

// hostMovingAgg is a host aggregate's moving-aggregate implementation (PostgreSQL's MSFUNC,
// MINVFUNC, MSTYPE, MFINALFUNC and MINITCOND).
type hostMovingAgg struct {
	stateName  string
	step       HostAggregateStep
	inverse    HostAggregateStep
	final      HostAggregateFinal
	initial    Value
	hasInitial bool
}

// NewHostAggregate returns a host aggregate named name that takes arguments of argTypes, keeps a
// state of stateType, returns resultType, and folds each row with step. It starts with no initial
// state, no final function, cost 1, not order-dependent and no component identity.
func NewHostAggregate(name string, argTypes []string, stateType, resultType string, step HostAggregateStep) *HostAggregate {
	return &HostAggregate{name: name, argTypeNames: argTypes, stateName: stateType, resultName: resultType, step: step, cost: 1}
}

// NewHostLaneAggregate is like [NewHostAggregate] but takes a lane step, which reads its arguments
// as typed columns. It has the same defaults. Every argument must be of a type with a lane form (see
// [Lane]); registering one over an interval, numeric or jsonb argument fails with SQLSTATE 22023.
func NewHostLaneAggregate(name string, argTypes []string, stateType, resultType string, step HostAggregateLaneStep) *HostAggregate {
	return &HostAggregate{name: name, argTypeNames: argTypes, stateName: stateType, resultName: resultType, laneStep: step, cost: 1}
}

// NewHostOrderedSetAggregate returns an ordered-set aggregate named name, PostgreSQL's CREATE
// AGGREGATE name (directArgs ORDER BY aggregatedArgs): SQL calls it as name(direct…) WITHIN GROUP
// (ORDER BY aggregated…). Each group's rows are sorted by the WITHIN GROUP keys — each key's ASC or
// DESC, NULLS FIRST or LAST and collation — and folded into the state with step in that order (ties
// keep the input order), the step seeing the aggregated arguments only; the direct arguments are
// evaluated once per group and passed to the final function ([HostAggregate.WithOrderedSetFinal]).
// The sort buffers the group's rows as an in-aggregate ORDER BY does, charged to query memory and
// spilled with the group on a file-backed database. aggregatedArgs must be non-empty; directArgs may
// be empty. It has [NewHostAggregate]'s defaults; it takes no moving implementation (an ordered-set
// aggregate is never a window function), no lane step and no [HostAggregate.WithFinal].
func NewHostOrderedSetAggregate(name string, directArgs, aggregatedArgs []string, stateType, resultType string, step HostAggregateStep) *HostAggregate {
	args := append(append([]string(nil), directArgs...), aggregatedArgs...)
	return &HostAggregate{
		name: name, argTypeNames: args, stateName: stateType, resultName: resultType, step: step, cost: 1,
		orderedSet: true, numDirect: len(directArgs),
	}
}

// WithOrderedSetFinal sets an ordered-set aggregate's final function, which turns the final state and
// the call's direct arguments into the result, and returns a. Without one the result is the state,
// and the state type must be the result type.
func (a *HostAggregate) WithOrderedSetFinal(f HostOrderedSetFinal) *HostAggregate {
	a.osFinal = f
	return a
}

// Hypothetical declares an ordered-set aggregate hypothetical-set, PostgreSQL's HYPOTHETICAL, and
// returns a: its last direct arguments, as many as it has aggregated ones, must be of the aggregated
// arguments' types, one by one (the hypothetical row). As in PostgreSQL it changes how the
// declaration is checked, not how the aggregate runs: the hypothetical row reaches the final function
// as its direct arguments and is not inserted into the sorted rows the step sees.
func (a *HostAggregate) Hypothetical() *HostAggregate { a.hypothetical = true; return a }

// WithInitial sets the initial state, a non-NULL value of the state type, and returns a. Without
// one, a group's first row that passes becomes its state, so the first argument must then be of the
// state type.
func (a *HostAggregate) WithInitial(v Value) *HostAggregate {
	a.initial, a.hasInitial = v, true
	return a
}

// WithFinal sets the final function, which turns the final state into the result, and returns a.
// Without one, the result is the state, and the state type must be the result type.
func (a *HostAggregate) WithFinal(f HostAggregateFinal) *HostAggregate { a.final = f; return a }

// OrderDependent declares that the aggregate's result depends on the order rows reach its step and
// returns a. It is recorded, so no later engine change may reorder such an aggregate's rows; use an
// ORDER BY inside the call to fix the order.
func (a *HostAggregate) OrderDependent() *HostAggregate { a.orderDependent = true; return a }

// WithCost sets the cost charged to the statement's execution-cost meter for each row passed to the
// step (default 1) and returns a. A negative cost fails at registration with SQLSTATE 22023.
func (a *HostAggregate) WithCost(c int64) *HostAggregate {
	a.cost, a.declared = c, a.declared|declCost
	return a
}

// WithComponentID sets the aggregate's component identity, a stable string naming its
// implementation independently of its SQL name, and returns a. It is recorded only: an aggregate is
// never part of a persisted expression. The empty identity is reserved for jed's own registrations:
// registering it fails with SQLSTATE 22023.
func (a *HostAggregate) WithComponentID(id string) *HostAggregate { a.componentID = &id; return a }

// WithStrict declares whether the aggregate folds as PostgreSQL's strict transition function does
// (the default, true) and returns a. A non-strict aggregate's step is called for every row, with
// its NULL arguments and a NULL state; without an initial state the state starts NULL (no first
// row is adopted), and a step returning NULL leaves a NULL state the next step receives. Its final
// function is called for every group, a NULL state included; without one a NULL state is a NULL
// result. Under DISTINCT a non-strict aggregate folds one NULL argument, as array_agg does. The
// declaration covers the moving-aggregate implementation too (PostgreSQL requires its forward and
// inverse functions' strictness to match).
func (a *HostAggregate) WithStrict(strict bool) *HostAggregate {
	a.nonStrict, a.declared = !strict, a.declared|declStrict
	return a
}

// WithVolatility sets the session inputs the aggregate's step and final functions may read through
// their [HostContext] (default VolatilityImmutable: none) and returns a. A stable aggregate reads
// the input collation (the collation its text arguments derive), the session time zone and the
// transaction clock; a volatile one also the random source. As in PostgreSQL, an aggregate is never
// evaluated at plan time, so the volatility only gates what its functions read — except that an
// aggregate whose arguments call a volatile function never uses its moving-aggregate
// implementation.
func (a *HostAggregate) WithVolatility(v Volatility) *HostAggregate {
	a.volatility, a.declared = v, a.declared|declVolatility
	return a
}

// KeepsInputs declares that the aggregate's state retains its inputs (a collection, as array_agg
// and string_agg keep theirs) and returns a. Each row stepped into a group then reserves its
// arguments' size against the statement's query-memory limit, as array_agg's value does, until the
// group is finalized or, in a moving window frame, the row leaves the frame (memory.md §6.3). An
// aggregate whose state stays small declares nothing.
func (a *HostAggregate) KeepsInputs() *HostAggregate {
	a.keepsInputs, a.declared = true, a.declared|declKeepsInputs
	return a
}

// WithMoving declares the aggregate's moving-aggregate implementation and returns a: PostgreSQL's
// MSTYPE, MSFUNC and MINVFUNC. A window aggregate over a frame whose start is not UNBOUNDED
// PRECEDING folds with step from the moving state, and as the frame's start advances, removes each
// row leaving it with inverse, which must undo exactly what step did for that row: the result is the
// one a recompute over the frame gives. step must not return NULL (SQLSTATE 22004); inverse returns
// NULL to say it cannot remove that row, and the frame is then refolded with step. The last row of
// a frame is never removed with inverse: the moving state restarts instead. Without
// [HostAggregate.WithMovingFinal] the moving state is the result, so stateType must then be the
// result type. Strictness is the aggregate's own (WithStrict).
func (a *HostAggregate) WithMoving(stateType string, step, inverse HostAggregateStep) *HostAggregate {
	if a.moving == nil {
		a.moving = &hostMovingAgg{}
	}
	a.moving.stateName, a.moving.step, a.moving.inverse = stateType, step, inverse
	return a
}

// WithMovingInitial sets the moving implementation's initial state (PostgreSQL's MINITCOND), a
// non-NULL value of its state type, and returns a. It needs WithMoving.
func (a *HostAggregate) WithMovingInitial(v Value) *HostAggregate {
	if a.moving == nil {
		a.moving = &hostMovingAgg{}
	}
	a.moving.initial, a.moving.hasInitial = v, true
	return a
}

// WithMovingFinal sets the moving implementation's final function (PostgreSQL's MFINALFUNC), which
// must return the aggregate's result type, and returns a. It needs WithMoving.
func (a *HostAggregate) WithMovingFinal(f HostAggregateFinal) *HostAggregate {
	if a.moving == nil {
		a.moving = &hostMovingAgg{}
	}
	a.moving.final = f
	return a
}

// hostAggEntry is a registered host aggregate with its types resolved.
type hostAggEntry struct {
	name     string
	argTypes []hostSigType
	state    hostSigType
	result   hostSigType
	step     HostAggregateStep
	laneStep HostAggregateLaneStep
	// laneArgs are a lane step's argument lane forms, fixed at registration; nil otherwise.
	laneArgs       []laneForm
	final          HostAggregateFinal
	initial        Value
	hasInitial     bool
	orderDependent bool
	cost           int64
	componentID    *string
	// component is the extension-level component the aggregate was registered in, its D1 tier
	// (component_order.go).
	component string
	// def is the database's aggregate definition this entry binds (opdef.go), nil for a preloaded
	// one: its step and final call the functions the definition names.
	def *aggDef
	// argRTs and resultRT are a database aggregate's argument and result types (a database type, an
	// array or a range has no signature type: argTypes and result hold noSig there), or a generic
	// aggregate's as one call bound them; nil otherwise. stateRT is the state type in those cases.
	argRTs   []resolvedType
	resultRT *resolvedType
	stateRT  *resolvedType
	// stepStrict and finalStrict are PostgreSQL's strictness of the transition and final functions:
	// a preloaded aggregate's WithStrict, a database aggregate's functions' own.
	stepStrict, finalStrict bool
	volatility              Volatility
	keepsInputs             bool
	// moving is the moving-aggregate implementation (same arguments and result; its own state,
	// step, final and initial state), nil for none. On a moving entry, inverse is the inverse
	// transition and invStrict its strictness; isMoving marks it (a NULL from its step is 22004).
	moving    *hostAggEntry
	inverse   HostAggregateStep
	invStrict bool
	isMoving  bool
	// combine names a database aggregate's COMBINEFUNC: recorded and checked, never called (jed
	// combines no partial states, memory.md §6.6.1).
	combine string
	// gen and genState are a generic aggregate's signature as a function's (slots and the result,
	// or the state, as the rule), nil for a concrete one (resolveAggregateSignature).
	gen, genState *hostFuncEntry
	// sqlBind builds a polymorphic CREATE AGGREGATE's step, final and initial state over a call's
	// bound argument, state and result types (bindCall); nil otherwise.
	sqlBind func(c *hostAggEntry, ctys []resolvedType, state, result resolvedType) error
	// info and coll are a call's types and input collation (a per-call copy, resolveHostAggregate);
	// nil on the registered entry.
	info *hostCallInfo
	coll *hostInputColl
	// orderedSet marks an ordered-set aggregate: argTypes (and argRTs, gen's slots) are its direct
	// arguments, numDirect of them, then its aggregated ones; the step folds the aggregated ones in
	// the WITHIN GROUP order and osFinal (nil: the result is the state) takes the state and the direct
	// arguments. hypothetical marks a hypothetical-set aggregate (a declaration only).
	orderedSet   bool
	numDirect    int
	hypothetical bool
	osFinal      HostOrderedSetFinal
	// ekernel is the engine aggregate kernel computing the aggregate (NewEngineKernelAggregate), nil
	// for a callback one; eagg is it as a call binds it (its accumulator plan and result).
	ekernel *engineKernelRow
	eagg    aggregateKernel
}

// aggregatedTypes is the aggregate's aggregated arguments' signature types: every argument's, or an
// ordered-set aggregate's after its direct ones.
func (h *hostAggEntry) aggregatedTypes() []hostSigType { return h.argTypes[h.numDirect:] }

// kind is the aggregate's function kind (D10): an ordered-set aggregate's, or a plain aggregate's.
func (h *hostAggEntry) kind() funcKind {
	if h.orderedSet {
		return funcKindOrderedSet
	}
	return funcKindAggregate
}

// stateType is the aggregate's state type.
func (h *hostAggEntry) stateType() resolvedType {
	if h.stateRT != nil {
		return *h.stateRT
	}
	return h.state.resolved()
}

// resultType is the aggregate's result type.
func (h *hostAggEntry) resultType() resolvedType {
	if h.resultRT != nil {
		return *h.resultRT
	}
	return h.result.resolved()
}

// argResolved is the aggregate's argument types.
func (h *hostAggEntry) argResolved() []resolvedType {
	if h.argRTs != nil {
		return h.argRTs
	}
	out := make([]resolvedType, len(h.argTypes))
	for i, t := range h.argTypes {
		out[i] = t.resolved()
	}
	return out
}

// RegisterAggregate adds the host aggregate a, callable from SQL by its name wherever a built-in
// aggregate may be called. A name may be overloaded across argument types; an aggregate of no
// argument types is called as name(*), as count(*) is. Argument types may be polymorphic (anyelement,
// anyarray, anycompatible, …) as a host function's are, and the state and result types then
// polymorphic too, read back from the call's binding. It fails with SQLSTATE 42704 for an unknown
// argument, state or result type name; 42P13 for a polymorphic state or result type no polymorphic
// argument determines; 22023 for a negative cost, a lane step over no arguments, a polymorphic
// argument or a type with no lane form, no final function when the state type is not the result
// type, no initial state for a strict aggregate when the first argument type is not the state type
// (or it has no arguments), an initial state that is NULL or not of the state type, an incomplete or
// inconsistent moving implementation (no step or inverse, a moving initial state or final without
// WithMoving, a moving result not of the result type, a lane step's or a polymorphic aggregate's
// moving implementation), or an empty component identity (reserved for jed's own registrations);
// and 42723 when an aggregate with the same name and argument types is already registered or a
// built-in or host function of another kind (a scalar, set-returning or window function, or an
// ordered-set aggregate) has the name. A plain host aggregate may share a non-built-in
// name with a host scalar when they accept disjoint argument counts (see [EnvironmentBuilder.RegisterFunction]).
func (b *EnvironmentBuilder) RegisterAggregate(a *HostAggregate) error {
	entry, err := b.resolveHostAggregate(a)
	if err != nil {
		return err
	}
	if err := b.checkBuiltinNameKind("host aggregate", entry.name, entry.kind()); err != nil {
		return err
	}
	for i := range b.aggregates {
		other := &b.aggregates[i]
		if other.name != entry.name {
			continue
		}
		if k := other.kind(); k != entry.kind() {
			return hostKindConflict("host aggregate", entry.name, k)
		}
		if sameAggSig(other, &entry) {
			return newError(DuplicateFunction, "host aggregate "+a.name+" already registered with this signature")
		}
	}
	for i := range b.functions {
		if f := &b.functions[i]; entry.conflictsWith(f) {
			return hostKindConflict("host aggregate", entry.name, f.funcKind())
		}
	}
	entry.component = b.noteComponent()
	b.aggregates = append(b.aggregates, entry)
	return nil
}

// resolveHostAggregate validates a host aggregate and resolves its type names (the registration half
// of RegisterAggregate, before the name checks).
func (b *EnvironmentBuilder) resolveHostAggregate(a *HostAggregate) (hostAggEntry, error) {
	refuse := func(msg string) (hostAggEntry, error) {
		return hostAggEntry{}, newError(InvalidParameterValue, "host aggregate "+a.name+": "+msg)
	}
	if a.cost < 0 {
		return refuse("cost must be non-negative")
	}
	if err := checkComponentID("host aggregate", a.name, a.componentID); err != nil {
		return hostAggEntry{}, err
	}
	if a.engineKernel != "" {
		return b.resolveEngineAggregate(a)
	}
	if a.volatility < VolatilityImmutable || a.volatility > VolatilityVolatile {
		return refuse(fmt.Sprintf("unknown volatility %d", int(a.volatility)))
	}
	if err := b.checkOrderedSetShape(a); err != nil {
		return hostAggEntry{}, err
	}
	gen, genState, err := b.resolveAggregateSignature(a)
	if err != nil {
		return hostAggEntry{}, err
	}
	if gen != nil {
		return b.resolveGenericAggregate(a, gen, genState)
	}
	argTypes := make([]hostSigType, len(a.argTypeNames))
	for i, n := range a.argTypeNames {
		st, err := b.sigType(n)
		if err != nil {
			return hostAggEntry{}, newError(UndefinedObject, "host aggregate "+a.name+": unknown argument type "+n)
		}
		argTypes[i] = st
	}
	state, err := b.sigType(a.stateName)
	if err != nil {
		return hostAggEntry{}, newError(UndefinedObject, "host aggregate "+a.name+": unknown state type "+a.stateName)
	}
	result, err := b.sigType(a.resultName)
	if err != nil {
		return hostAggEntry{}, newError(UndefinedObject, "host aggregate "+a.name+": unknown result type "+a.resultName)
	}
	var laneArgs []laneForm
	if a.laneStep != nil {
		if len(argTypes) == 0 {
			return refuse("a lane step takes at least one argument")
		}
		laneArgs = make([]laneForm, len(argTypes))
		for i, t := range argTypes {
			form, ok := laneFormOf(t)
			if !ok {
				return refuse("a lane step cannot take type " + t.CanonicalName())
			}
			laneArgs[i] = form
		}
	}
	if a.final == nil && a.osFinal == nil && !state.equal(result) {
		return refuse("without a final function the state type must be the result type")
	}
	strict := !a.nonStrict
	if strict && !a.hasInitial && (len(argTypes) == a.numDirect || !argTypes[a.numDirect].equal(state)) {
		return refuse("without an initial state a strict aggregate's first " + aggregatedWord(a) + "argument type must be the state type")
	}
	entry := hostAggEntry{
		name:           a.name,
		argTypes:       argTypes,
		state:          state,
		result:         result,
		step:           a.step,
		laneStep:       a.laneStep,
		laneArgs:       laneArgs,
		final:          a.final,
		hasInitial:     a.hasInitial,
		orderDependent: a.orderDependent,
		cost:           a.cost,
		componentID:    a.componentID,
		stepStrict:     strict,
		finalStrict:    strict,
		volatility:     a.volatility,
		keepsInputs:    a.keepsInputs,
		orderedSet:     a.orderedSet,
		numDirect:      a.numDirect,
		hypothetical:   a.hypothetical,
		osFinal:        a.osFinal,
	}
	if a.hasInitial {
		if a.initial.IsNull() {
			return refuse("the initial state must not be NULL")
		}
		v, err := checkSigValue(a.initial, state, nil)
		if err != nil {
			return refuse("the initial state is not a value of type " + state.CanonicalName())
		}
		entry.initial = v
	}
	if a.moving != nil {
		mv := a.moving
		if mv.step == nil || mv.inverse == nil {
			return refuse("a moving implementation needs WithMoving's step and inverse")
		}
		mstate, err := b.sigType(mv.stateName)
		if err != nil {
			return hostAggEntry{}, newError(UndefinedObject, "host aggregate "+a.name+": unknown moving state type "+mv.stateName)
		}
		if mv.final == nil && !mstate.equal(result) {
			return refuse("without a moving final function the moving state type must be the result type")
		}
		if strict && !mv.hasInitial && (len(argTypes) == 0 || !argTypes[0].equal(mstate)) {
			return refuse("without a moving initial state a strict aggregate's first argument type must be the moving state type")
		}
		m := &hostAggEntry{
			name: a.name, argTypes: argTypes, state: mstate, result: result, step: mv.step, final: mv.final,
			hasInitial: mv.hasInitial, orderDependent: a.orderDependent, cost: a.cost, componentID: a.componentID,
			stepStrict: strict, finalStrict: strict, volatility: a.volatility, keepsInputs: a.keepsInputs,
			inverse: mv.inverse, invStrict: strict, isMoving: true,
		}
		if mv.hasInitial {
			if mv.initial.IsNull() {
				return refuse("the moving initial state must not be NULL")
			}
			v, err := checkSigValue(mv.initial, mstate, nil)
			if err != nil {
				return refuse("the moving initial state is not a value of type " + mstate.CanonicalName())
			}
			m.initial = v
		}
		entry.moving = m
	}
	return entry, nil
}

// sameAggSig reports two aggregates of one signature (the duplicate-registration check): their
// slots when generic, else their argument types.
func sameAggSig(a, b *hostAggEntry) bool {
	if a.gen != nil || b.gen != nil {
		return a.gen != nil && b.gen != nil && sameSlots(a.gen.slots, b.gen.slots)
	}
	return sameSig(a.argTypes, b.argTypes)
}

// resolveAggregateSignature reads a host aggregate's argument types as a host function's slots
// (extensibility.md §4.2.6) — a concrete, family (family:integer, every member at no cost),
// polymorphic or "any" slot: gen and genState are nil when every argument, the state and the result
// are concrete types, else the synthetic function entries whose result rules give the result and
// the state type a call binds (42P13 when no polymorphic argument determines one).
func (b *EnvironmentBuilder) resolveAggregateSignature(a *HostAggregate) (gen, genState *hostFuncEntry, err error) {
	slots := make([]hostSlot, len(a.argTypeNames))
	generic := false
	for i, n := range a.argTypeNames {
		sl, err := b.parseHostSlot(n)
		if err != nil {
			return nil, nil, newError(UndefinedObject, "host aggregate "+a.name+": unknown argument type "+n)
		}
		slots[i] = sl
		generic = generic || !sl.concreteScalar()
	}
	// A polymorphic, array or range state or result binds per call too (a container is not a
	// signature type).
	container := func(name string) bool {
		if _, ok := polymorphicSlotKind(name); ok {
			return true
		}
		ct, err := b.containerType(name)
		return err == nil && ct != nil
	}
	if !generic && !container(a.stateName) && !container(a.resultName) {
		return nil, nil, nil
	}
	rule := func(name, what string) (hostResultRule, error) {
		r, err := b.parseHostResult(a.name, name, slots)
		if err != nil {
			if ee, ok := err.(*EngineError); ok && ee.State == InvalidFunctionDefinition {
				return r, newError(InvalidFunctionDefinition, "host aggregate "+a.name+": cannot determine "+what+" data type")
			}
			if ee, ok := err.(*EngineError); ok && ee.State == UndefinedObject {
				return r, newError(UndefinedObject, "host aggregate "+a.name+": unknown "+strings.TrimSuffix(what, "ition")+" type "+name)
			}
			return r, err
		}
		if r.kind == resultPromoted || r.kind == resultSameAs {
			return r, newError(InvalidParameterValue, "host aggregate "+a.name+": a "+what+" type is a type or a polymorphic pseudo-type")
		}
		return r, nil
	}
	resRule, err := rule(a.resultName, "result")
	if err != nil {
		return nil, nil, err
	}
	stRule, err := rule(a.stateName, "transition")
	if err != nil {
		return nil, nil, err
	}
	argTypes := make([]hostSigType, len(slots))
	for i, sl := range slots {
		argTypes[i] = noSig
		if sl.concreteScalar() {
			argTypes[i] = sl.sig
		}
	}
	gen = &hostFuncEntry{name: a.name, argTypes: argTypes, result: noSig, slots: slots, rule: resRule}
	genState = &hostFuncEntry{name: a.name, argTypes: argTypes, result: noSig, slots: slots, rule: stRule}
	return gen, genState, nil
}

// aggRuleName spells a generic aggregate's result or state rule (a type or a polymorphic
// pseudo-type).
func aggRuleName(r hostResultRule) string {
	if r.kind == resultPoly {
		return hostSlot{kind: r.poly}.name()
	}
	return r.fixed.name()
}

// resolveGenericAggregate is resolveHostAggregate's half for a polymorphic aggregate: what can be
// checked before a call binds its types (the initial state and the state-is-result rules wait for
// the call, bindCall).
func (b *EnvironmentBuilder) resolveGenericAggregate(a *HostAggregate, gen, genState *hostFuncEntry) (hostAggEntry, error) {
	refuse := func(msg string) (hostAggEntry, error) {
		return hostAggEntry{}, newError(InvalidParameterValue, "host aggregate "+a.name+": "+msg)
	}
	if a.laneStep != nil {
		return refuse("a lane step takes concrete argument types")
	}
	if a.moving != nil {
		return refuse("a polymorphic aggregate has no moving implementation")
	}
	if a.final == nil && a.osFinal == nil && aggRuleName(gen.rule) != aggRuleName(genState.rule) {
		return refuse("without a final function the state type must be the result type")
	}
	strict := !a.nonStrict
	if strict && !a.hasInitial && (len(gen.slots) == a.numDirect || gen.slots[a.numDirect].name() != aggRuleName(genState.rule)) {
		return refuse("without an initial state a strict aggregate's first " + aggregatedWord(a) + "argument type must be the state type")
	}
	if a.hasInitial && a.initial.IsNull() {
		return refuse("the initial state must not be NULL")
	}
	return hostAggEntry{
		name: a.name, argTypes: gen.argTypes, state: noSig, result: noSig, step: a.step, final: a.final,
		initial: a.initial, hasInitial: a.hasInitial, orderDependent: a.orderDependent, cost: a.cost,
		componentID: a.componentID, stepStrict: strict, finalStrict: strict, volatility: a.volatility,
		keepsInputs: a.keepsInputs, gen: gen, genState: genState,
		orderedSet: a.orderedSet, numDirect: a.numDirect, hypothetical: a.hypothetical, osFinal: a.osFinal,
	}, nil
}

// aggregatedWord is "aggregated " for an ordered-set aggregate (whose step takes its aggregated
// arguments), "" otherwise, for a registration message.
func aggregatedWord(a *HostAggregate) string {
	if a.orderedSet {
		return "aggregated "
	}
	return ""
}

// checkOrderedSetShape checks what an ordered-set or hypothetical-set declaration adds
// (extensibility.md §4.2.11): an ordered-set aggregate takes an aggregated argument, a row step, its
// final through WithOrderedSetFinal and no moving implementation (22023); WithOrderedSetFinal needs an
// ordered-set aggregate (22023); only an ordered-set aggregate is hypothetical, and a hypothetical
// one's last direct arguments match its aggregated arguments type by type (PostgreSQL's 42P13s).
func (b *EnvironmentBuilder) checkOrderedSetShape(a *HostAggregate) error {
	refuse := func(msg string) error {
		return newError(InvalidParameterValue, "host aggregate "+a.name+": "+msg)
	}
	if !a.orderedSet {
		if a.hypothetical {
			return newError(InvalidFunctionDefinition, "host aggregate "+a.name+": only ordered-set aggregates can be hypothetical")
		}
		if a.osFinal != nil {
			return refuse("WithOrderedSetFinal needs an ordered-set aggregate")
		}
		return nil
	}
	nagg := len(a.argTypeNames) - a.numDirect
	switch {
	case nagg < 1:
		return refuse("an ordered-set aggregate takes at least one aggregated argument")
	case a.final != nil:
		return refuse("an ordered-set aggregate's final function is set with WithOrderedSetFinal")
	case a.moving != nil:
		return refuse("an ordered-set aggregate has no moving implementation")
	case a.laneStep != nil || a.step == nil:
		return refuse("an ordered-set aggregate takes a row step")
	}
	if a.hypothetical {
		match := a.numDirect >= nagg
		for i := 0; match && i < nagg; i++ {
			d, derr := b.parseHostSlot(a.argTypeNames[a.numDirect-nagg+i])
			g, gerr := b.parseHostSlot(a.argTypeNames[a.numDirect+i])
			match = derr != nil || gerr != nil || d.name() == g.name()
		}
		if !match {
			return newError(InvalidFunctionDefinition, "host aggregate "+a.name+": a hypothetical-set aggregate must have direct arguments matching its aggregated arguments")
		}
	}
	return nil
}

// bindCall is a generic aggregate's per-call entry, its argument, state and result types those the
// call bound (ctys, result): its initial state is checked against the bound state type (22023 when
// it is not of it, as a registration's is).
func (h *hostAggEntry) bindCall(reg *hostRegistry, ctys []resolvedType, result resolvedType) (*hostAggEntry, error) {
	args := make([]callArg, len(ctys))
	for i, t := range ctys {
		// Typed, so a concrete slot beside the polymorphic ones (an ordered-set aggregate's direct
		// argument, or every slot of an aggregate whose state is an array) takes its own type.
		src := argSource{kind: argTyped, rt: t}
		if t.kind == rtHost {
			src.host = t.host
		} else {
			src.scalar, src.scalarOK = resolvedToScalar(t)
		}
		args[i] = callArg{ty: t, src: src}
	}
	b, ok := bindGeneric(reg, h.genState, args, false)
	if !ok {
		return nil, newError(UndefinedFunction, "host aggregate "+h.name+": no transition type for these argument types")
	}
	state, err := genericResult(h.genState, b, ctys)
	if err != nil {
		return nil, err
	}
	c := *h
	c.argRTs, c.resultRT, c.stateRT = ctys, &result, &state
	if c.sqlBind != nil {
		// A polymorphic CREATE AGGREGATE: its functions' calls and its initial state over the bound
		// types.
		if err := c.sqlBind(&c, ctys, state, result); err != nil {
			return nil, err
		}
		return &c, nil
	}
	if c.hasInitial {
		v, _, ok, err := checkValueOf(c.initial, state)
		if err != nil || !ok {
			return nil, newError(InvalidParameterValue, "host aggregate "+h.name+": the initial state is not a value of type "+rtName(state))
		}
		c.initial = v
	}
	return &c, nil
}

// funcKind is the kind of a function registration (builtin-registration.md D10).
type funcKind int

const (
	funcKindNone         funcKind = iota // no function has the name
	funcKindScalar                       // a scalar function, a dedicated resolver's included
	funcKindAggregate                    // a plain aggregate
	funcKindOrderedSet                   // an ordered-set aggregate (WITHIN GROUP)
	funcKindWindow                       // a window function (the hypothetical-set names included)
	funcKindSetReturning                 // a set-returning function
)

// describe names a kind for a registration error.
func (k funcKind) describe() string {
	switch k {
	case funcKindAggregate:
		return "aggregate"
	case funcKindOrderedSet:
		return "ordered-set aggregate"
	case funcKindWindow:
		return "window function"
	case funcKindSetReturning:
		return "set-returning function"
	default:
		return "function"
	}
}

// kind is the kind the reserved tier fixed for name (builtin-registration.md D10), from its
// registrations: catalog.toml's [[window]], [[aggregate]] (and the hand-resolved json[b]_object_agg
// family and ordered-set aggregates), [[set_returning]] and hand_resolved_set_returning names, and,
// for the scalar kind, its function rows, the range constructors and hand_resolved_functions
// (extensibility.md §4.2.3). funcKindNone when no built-in function has the name.
func (t *reservedTier) kind(name string) funcKind {
	switch {
	case t.isWindowOnlyName(name):
		return funcKindWindow
	case isOrderedSetAggregateName(name):
		return funcKindOrderedSet
	case t.isAggregateName(name):
		return funcKindAggregate
	case t.isSetReturningName(name):
		return funcKindSetReturning
	case t.isScalarFunc(name) || isRangeCtorName(name) || t.isHandResolved(name):
		return funcKindScalar
	}
	return funcKindNone
}

// conflictsWith allows a host-only scalar and plain aggregate to share a name if every
// call's kind is determined by its argument count, including defaulted and variadic calls.
func (a *hostAggEntry) conflictsWith(f *hostFuncEntry) bool {
	return a.name == f.name && (a.orderedSet || !f.scalar() || f.takesArgCount(len(a.argTypes)))
}

func hostKindConflict(what, name string, k funcKind) error {
	return newError(DuplicateFunction, what+" "+name+": a host "+k.describe()+" has this name")
}

func (b *EnvironmentBuilder) checkBuiltinNameKind(what, name string, want funcKind) error {
	if k := b.reservedTier().kind(name); k != funcKindNone && k != want {
		return newError(DuplicateFunction, what+" "+name+": a built-in "+k.describe()+" has this name")
	}
	return nil
}

// checkComponentID rejects the reserved empty component identity (builtin-registration.md D5, §3.6
// item 3): it is jed's own registrations', so a host's must name one (22023, as for a host type).
func checkComponentID(what, name string, id *string) error {
	if id != nil && *id == "" {
		return newError(InvalidParameterValue, what+" "+name+": component identity must not be empty")
	}
	return nil
}

// checkSigValue checks a value a host kernel returned against declared type t, as a host function's
// result is checked (extensibility.md §4.2): NULL passes; a value of another kind is 22000 (mismatch's
// error, or a generic one when mismatch is nil); an integer outside t's width is 22003; a host value is
// bound to t's entry, which applies its class check.
func checkSigValue(v Value, t hostSigType, mismatch func() error) (Value, error) {
	wrong := func() (Value, error) {
		if mismatch != nil {
			return Value{}, mismatch()
		}
		return Value{}, newError(DataException, "a value not of type "+t.CanonicalName())
	}
	if v.kind == ValHost {
		if t.host == nil {
			return wrong()
		}
		if v.hostType() == t.host {
			return v, nil
		}
		if v.hostType().name != t.host.name {
			return wrong()
		}
		return bindHost(v, t.host)
	}
	if !valueMatchesResult(v, t) {
		return wrong()
	}
	if v.kind == ValInt && !t.scalar.InRange(v.num) {
		return Value{}, overflowErr(t.scalar)
	}
	// A json or jsonpath state or result is read through its type's input, as a host function's
	// result is (extensibility.md §4.2).
	return readHostJSONValue(v, nil)
}

// rowArgs splits one row's operand v into the aggregate's (aggregated) arguments: none for name(*),
// the value for one argument, a Row's fields for several.
func (h *hostAggEntry) rowArgs(v Value) []Value {
	switch len(h.argTypes) - h.numDirect {
	case 0:
		return nil
	case 1:
		return []Value{v}
	}
	return *v.composite()
}

// fold folds one row's arguments (v: the argument, or a Row of them for several) into the running
// state (cur, started), returning the new pair and whether the row was added (extensibility.md
// §4.2.3 "Folding"). A strict aggregate skips a row with a NULL argument; without a state yet, the
// first argument becomes it, uncharged; a NULL state stays NULL. Otherwise — and for every row of a
// non-strict aggregate — the declared cost is charged and guarded, the step is called under ctx,
// and its result is checked against the state type; a moving implementation's step may not return
// NULL (22004).
func (h *hostAggEntry) fold(cur Value, started bool, v Value, m *costMeter, ctx *HostContext) (Value, bool, bool, error) {
	args := h.rowArgs(v)
	if h.stepStrict {
		for _, a := range args {
			if a.IsNull() {
				return cur, started, false, nil
			}
		}
	}
	args = coerceSigRow(h.aggregatedTypes(), args)
	if !started {
		return args[0], true, true, nil
	}
	if h.stepStrict && cur.IsNull() {
		return cur, started, false, nil
	}
	next, err := h.callCharged(h.step == nil, h.step, cur, args, m, ctx)
	if err != nil {
		return cur, started, false, err
	}
	if h.isMoving && next.IsNull() {
		return cur, started, false, newError(NullValueNotAllowed, "moving-aggregate transition function must not return null")
	}
	return next, true, true, nil
}

// callCharged charges the declared cost, guards, calls fn (the lane step when lane) under ctx and
// checks the returned state against the state type (a database aggregate's function call checks
// its own result).
func (h *hostAggEntry) callCharged(lane bool, fn HostAggregateStep, cur Value, args []Value, m *costMeter, ctx *HostContext) (Value, error) {
	m.Charge(h.cost)
	if err := m.Checkpoint(); err != nil {
		return cur, err
	}
	ctx.bindAgg(h, m)
	var next Value
	var err error
	if lane {
		next, err = h.callStep(ctx, cur, args)
	} else {
		next, err = fn(ctx, cur, args)
	}
	if err == nil {
		err = ctx.unreported()
	}
	if err != nil {
		return cur, err
	}
	if err := m.Poll(); err != nil {
		return cur, err
	}
	return h.checkState(next)
}

// checkState checks a state a step returned against the state type: a database aggregate's step is
// its transition function's call, which checked it already.
func (h *hostAggEntry) checkState(next Value) (Value, error) {
	if h.def != nil {
		return next, nil
	}
	if h.stateRT != nil {
		v, _, ok, err := checkValueOf(next, *h.stateRT)
		if err != nil {
			return Value{}, err
		}
		if !ok {
			return Value{}, newError(DataException, "host aggregate "+h.name+" returned a state not of its state type "+rtName(*h.stateRT))
		}
		return v, nil
	}
	return checkSigValue(next, h.state, func() error {
		return newError(DataException, "host aggregate "+h.name+" returned a state not of its declared state type "+h.state.CanonicalName())
	})
}

// unfold removes one row leaving a moving window frame from the moving state (cur, started) of
// count added rows, PostgreSQL's inverse transition (advance_windowaggregate_base): a strict
// inverse skips a row with a NULL argument, as the step skipped it; the last added row is not
// removed but the state restarts; otherwise the declared cost is charged and the inverse is called.
// ok=false when the inverse returned NULL: the frame must be refolded.
func (h *hostAggEntry) unfold(cur Value, started bool, count int64, v Value, m *costMeter, ctx *HostContext) (Value, bool, int64, bool, error) {
	args := h.rowArgs(v)
	if h.invStrict {
		for _, a := range args {
			if a.IsNull() {
				return cur, started, count, true, nil
			}
		}
	}
	if count <= 1 {
		fresh, fstarted := h.fresh()
		return fresh, fstarted, 0, true, nil
	}
	args = coerceSigRow(h.aggregatedTypes(), args)
	next, err := h.callCharged(false, h.inverse, cur, args, m, ctx)
	if err != nil {
		return cur, started, count, false, err
	}
	if next.IsNull() {
		return cur, started, count, false, nil
	}
	return next, started, count - 1, true, nil
}

// callStep runs the step over one row: the row step, or the lane step over one-row lanes. A lane
// step's *LaneError at row 0 raises its Err; any other row, or one with no Err, breaks the run's
// shape (22000).
func (h *hostAggEntry) callStep(ctx *HostContext, state Value, args []Value) (Value, error) {
	if h.step != nil {
		return h.step(ctx, state, args)
	}
	lanes := make([]Lane, len(args))
	for j := range args {
		var nulls []bool // a non-strict step's NULL argument is marked in its lane's Nulls
		lanes[j].fill(h.laneArgs[j], args[j:j+1], &nulls)
	}
	out, err := h.laneStep(ctx, state, lanes)
	if err != nil {
		var le *LaneError
		if errors.As(err, &le) {
			if le.Row != 0 || le.Err == nil {
				return Value{}, newError(DataException, fmt.Sprintf("host aggregate %s reported a failure at row %d of a run of 1 row", h.name, le.Row))
			}
			return Value{}, le.Err
		}
		return Value{}, err
	}
	return out, nil
}

// finalize is the aggregate's result from its final state: the state without a final function; NULL
// for a NULL state under a strict final (no call); else final(state), called under a context on
// meter m and checked against the result type. An ordered-set aggregate's final also takes the
// call's direct arguments, and under a strict final a NULL one gives NULL without a call
// (PostgreSQL's finalize_aggregate).
func (h *hostAggEntry) finalize(state Value, direct []Value, m *costMeter, ctx *HostContext) (Value, error) {
	var out Value
	var err error
	if h.orderedSet {
		if h.osFinal == nil {
			return state, nil
		}
		direct = coerceSigRow(h.argTypes[:h.numDirect], direct)
		if h.finalStrict && (state.IsNull() || slices.ContainsFunc(direct, Value.IsNull)) {
			return NullValue(), nil
		}
		ctx.bindAgg(h, m)
		out, err = h.osFinal(ctx, state, direct)
	} else {
		if h.final == nil || (state.IsNull() && h.finalStrict) {
			return state, nil
		}
		ctx.bindAgg(h, m)
		out, err = h.final(ctx, state)
	}
	if err == nil {
		err = ctx.unreported()
	}
	if err != nil {
		return Value{}, err
	}
	if h.def != nil {
		return out, nil // checked by the final function's call
	}
	if h.resultRT != nil {
		v, _, ok, err := checkValueOf(out, *h.resultRT)
		if err != nil {
			return Value{}, err
		}
		if !ok {
			return Value{}, newError(DataException, "host aggregate "+h.name+" returned a value not matching its result type "+rtName(*h.resultRT))
		}
		return v, nil
	}
	return checkSigValue(out, h.result, func() error {
		return newError(DataException, "host aggregate "+h.name+" returned a value not matching its declared result type "+h.result.CanonicalName())
	})
}

// fresh is a new group's state: the initial state (started); a non-strict aggregate's NULL state
// (started: its first row is stepped, not adopted); or none.
func (h *hostAggEntry) fresh() (Value, bool) {
	if h.hasInitial {
		return h.initial, true
	}
	return NullValue(), !h.stepStrict
}

// isAggregate checks the name alone for SQL definitions (D12). Calls use isAggregateCall.
func (r *hostRegistry) isAggregate(name string) bool {
	if r == nil {
		return false
	}
	return len(r.aggregatesNamed(name)) > 0
}

// isOrderedSetAggregate reports whether name is a host ordered-set aggregate's. Every overload
// of an ordered-set name is one (D10). nil-safe.
func (r *hostRegistry) isOrderedSetAggregate(name string) bool {
	if r == nil {
		return false
	}
	for _, id := range r.aggregatesNamed(name) {
		return r.aggregates[id].orderedSet
	}
	return false
}

// aggregateOverloads lists the ids of every host aggregate with this name and arity, in registration
// order. nil-safe.
func (r *hostRegistry) aggregateOverloads(name string, arity int) []int {
	if r == nil {
		return nil
	}
	var ids []int
	for _, id := range r.aggregatesNamed(name) {
		if len(r.aggregates[id].argTypes) == arity {
			ids = append(ids, id)
		}
	}
	return ids
}

// aggregate returns the registered aggregate at id.
func (r *hostRegistry) aggregate(id int) *hostAggEntry { return &r.aggregates[id] }

// isAggregateCall classifies by name except for a host scalar and aggregate sharing a name.
// Registration ensures the latter can be disambiguated by arity before grouping is resolved.
func isAggregateCall(fc *funcCallExpr, hosts *hostRegistry) bool {
	return hosts.reservedTier().isAggregateName(fc.Name) || hosts.isHostAggregateCall(fc)
}

// Only preloaded pairs share a name by arity. A database's definitions follow the
// environment's registrations in each index.
func (r *hostRegistry) sharedAggregateName(name string) bool {
	aggs, fns := r.aggregatesNamed(name), r.functionsNamed(name)
	return len(aggs) > 0 && aggs[0] < r.aggFileBase && len(fns) > 0 && fns[0] < r.fileBase
}

func (r *hostRegistry) isHostAggregateCall(fc *funcCallExpr) bool {
	aggs := r.aggregatesNamed(fc.Name)
	if len(aggs) == 0 {
		return false
	}
	if !r.sharedAggregateName(fc.Name) {
		return true
	}
	// As in resolveHostOrderedSet, WITHIN GROUP keys count as arguments. Star has none.
	arity := len(fc.Args) + len(fc.WithinGroup)
	for _, id := range aggs {
		if id >= r.aggFileBase {
			break // A file aggregate cannot redirect a preloaded scalar call on reopen.
		}
		if len(r.aggregates[id].argTypes) == arity {
			return true
		}
	}
	return false
}
