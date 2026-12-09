package jed

import (
	"errors"
	"fmt"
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
func (a *HostAggregate) WithCost(c int64) *HostAggregate { a.cost = c; return a }

// WithComponentID sets the aggregate's component identity, a stable string naming its
// implementation independently of its SQL name, and returns a. It is recorded only: an aggregate is
// never part of a persisted expression. The empty identity is reserved for jed's own registrations:
// registering it fails with SQLSTATE 22023.
func (a *HostAggregate) WithComponentID(id string) *HostAggregate { a.componentID = &id; return a }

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
	// def is the database's aggregate definition this entry binds (opdef.go), nil for a preloaded
	// one: its step and final call the functions the definition names.
	def *aggDef
	// argRTs and resultRT are a database aggregate's argument and result types (a database type, an
	// array or a range has no signature type: argTypes and result hold noSig there); nil otherwise.
	argRTs   []resolvedType
	resultRT *resolvedType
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
// aggregate may be called. A name may be overloaded across argument types. It fails with SQLSTATE
// 42704 for an unknown argument, state or result type name; 22023 for a negative cost, no argument
// types, a lane step over a type with no lane form, no final function when the state type is not the
// result type, no initial state when the first argument type is not the state type, an initial
// state that is NULL or not of the state type, or an empty component identity (reserved for jed's
// own registrations); and 42723 when an aggregate with the same name and argument types is already
// registered or a built-in or host function of another kind (a scalar, set-returning or window
// function, or an ordered-set aggregate) has the name.
func (b *EnvironmentBuilder) RegisterAggregate(a *HostAggregate) error {
	entry, err := b.resolveHostAggregate(a)
	if err != nil {
		return err
	}
	if err := b.checkNameKind("host aggregate", entry.name, funcKindAggregate); err != nil {
		return err
	}
	for i := range b.aggregates {
		if b.aggregates[i].name == entry.name && sameSig(b.aggregates[i].argTypes, entry.argTypes) {
			return newError(DuplicateFunction, "host aggregate "+a.name+" already registered with this signature")
		}
	}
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
	if len(a.argTypeNames) == 0 {
		return refuse("an aggregate takes at least one argument")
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
		laneArgs = make([]laneForm, len(argTypes))
		for i, t := range argTypes {
			form, ok := laneFormOf(t)
			if !ok {
				return refuse("a lane step cannot take type " + t.CanonicalName())
			}
			laneArgs[i] = form
		}
	}
	if a.final == nil && !state.equal(result) {
		return refuse("without a final function the state type must be the result type")
	}
	if !a.hasInitial && !argTypes[0].equal(state) {
		return refuse("without an initial state the first argument type must be the state type")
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
	return entry, nil
}

// funcKind is the kind of a function name (builtin-registration.md D10): every registration under a
// name is of the kind the first one fixed, and jed's own names come first.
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

// builtinFuncKind is the kind of a built-in function name, from the shared data: catalog.toml's
// [[window]], [[aggregate]] (and the hand-resolved json[b]_object_agg family and ordered-set
// aggregates), [[set_returning]] and hand_resolved_set_returning names, and, for the scalar kind, its
// function rows, the range constructors and hand_resolved_functions (extensibility.md §4.2.3).
// funcKindNone when no built-in function has the name.
func builtinFuncKind(name string) funcKind {
	switch {
	case isWindowOnlyName(name):
		return funcKindWindow
	case isOrderedSetAggregateName(name):
		return funcKindOrderedSet
	case isAggregateName(name):
		return funcKindAggregate
	case isSetReturningName(name):
		return funcKindSetReturning
	case isScalarFuncName(name) || isVariadicFuncName(name) || isRangeCtorName(name) || isHandResolvedName(name):
		return funcKindScalar
	}
	return funcKindNone
}

// nameKind is the kind of name in the builder: a built-in name's, else the kind of the host
// registration that took it first (a host function's or a host aggregate's).
func (b *EnvironmentBuilder) nameKind(name string) (funcKind, bool) {
	if k := builtinFuncKind(name); k != funcKindNone {
		return k, true
	}
	for i := range b.aggregates {
		if b.aggregates[i].name == name {
			return funcKindAggregate, false
		}
	}
	for i := range b.functions {
		if b.functions[i].name == name {
			return funcKindScalar, false
		}
	}
	return funcKindNone, false
}

// checkNameKind is the one-kind-per-name rule at registration (builtin-registration.md D10): what (a
// "host function" or a "host aggregate") registers a name of kind want, 42723 when a built-in or an
// earlier host registration fixed the name as another kind.
func (b *EnvironmentBuilder) checkNameKind(what, name string, want funcKind) error {
	k, builtin := b.nameKind(name)
	if k == funcKindNone || k == want {
		return nil
	}
	origin := "a host "
	if builtin {
		origin = "a built-in "
	}
	return newError(DuplicateFunction, what+" "+name+": "+origin+k.describe()+" has this name")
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

// fold folds one row's arguments (v: the argument, or a Row of them for several) into the running
// state (cur, started), returning the new pair (extensibility.md §4.2.3 "Folding"): a row with a NULL
// argument is skipped; without a state yet, the first argument becomes it, uncharged; a NULL state
// stays NULL; otherwise the declared cost is charged and guarded, the step is called under ctx, and
// its result is checked against the state type.
func (h *hostAggEntry) fold(cur Value, started bool, v Value, m *costMeter, ctx *HostContext) (Value, bool, error) {
	var one [1]Value
	var args []Value
	if len(h.argTypes) == 1 {
		one[0] = v
		args = one[:]
	} else {
		args = *v.composite()
	}
	for _, a := range args {
		if a.IsNull() {
			return cur, started, nil
		}
	}
	args = coerceSigRow(h.argTypes, args)
	if !started {
		return args[0], true, nil
	}
	if cur.IsNull() {
		return cur, started, nil
	}
	m.Charge(h.cost)
	if err := m.Checkpoint(); err != nil {
		return cur, started, err
	}
	ctx.bindAgg(h, m)
	next, err := h.callStep(ctx, cur, args)
	if err == nil {
		err = ctx.unreported()
	}
	if err != nil {
		return cur, started, err
	}
	if err := m.Poll(); err != nil {
		return cur, started, err
	}
	if h.def == nil {
		// A database aggregate's step is its transition function's call, whose result is checked
		// against the function's type, the state type.
		next, err = checkSigValue(next, h.state, func() error {
			return newError(DataException, "host aggregate "+h.name+" returned a state not of its declared state type "+h.state.CanonicalName())
		})
		if err != nil {
			return cur, started, err
		}
	}
	return next, true, nil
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
		var nulls []bool // never used: a step's arguments are never NULL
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

// finalize is the aggregate's result from its final state: NULL for a NULL state (no call), else
// final(state), called under a context on meter m, checked against the result type, or the state.
func (h *hostAggEntry) finalize(state Value, m *costMeter, ctx *HostContext) (Value, error) {
	if state.IsNull() || h.final == nil {
		return state, nil
	}
	ctx.bindAgg(h, m)
	out, err := h.final(ctx, state)
	if err == nil {
		err = ctx.unreported()
	}
	if err != nil {
		return Value{}, err
	}
	if h.def != nil {
		return out, nil // checked by the final function's call
	}
	return checkSigValue(out, h.result, func() error {
		return newError(DataException, "host aggregate "+h.name+" returned a value not matching its declared result type "+h.result.CanonicalName())
	})
}

// fresh is a new group's state: the initial state (started), or none.
func (h *hostAggEntry) fresh() (Value, bool) {
	if h.hasInitial {
		return h.initial, true
	}
	return NullValue(), false
}

// isAggregate reports whether a host aggregate of this name is registered — the classification gate
// beside the built-in aggregate names (isAggregateCall). nil-safe, and free when none is registered.
func (r *hostRegistry) isAggregate(name string) bool {
	if r == nil {
		return false
	}
	for i := range r.aggregates {
		if r.aggregates[i].name == name {
			return true
		}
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
	for i := range r.aggregates {
		if r.aggregates[i].name == name && len(r.aggregates[i].argTypes) == arity {
			ids = append(ids, i)
		}
	}
	return ids
}

// aggregate returns the registered aggregate at id.
func (r *hostRegistry) aggregate(id int) *hostAggEntry { return &r.aggregates[id] }

// isAggregateCall reports whether a call of name is an aggregate call in an environment with host
// registry hosts: a built-in aggregate's name or a host aggregate's (extensibility.md §4.2.3). Every
// syntactic aggregate check goes through it.
func isAggregateCall(name string, hosts *hostRegistry) bool {
	return isAggregateName(name) || hosts.isAggregate(name)
}
