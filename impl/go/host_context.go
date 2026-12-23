package jed

import (
	"errors"
	"math"
)

// The host kernel call context (spec/design/builtin-registration.md §3.2 item 1, D4;
// extensibility.md §4.2.4): one HostContext is passed as the first parameter of every host kernel —
// a host function's row, batch and lane kernels (and so a host operator's and a registered cast's),
// and a host aggregate's row step, lane step and final. It reaches the inputs jed's own kernels
// read: the statement's deterministic meter and scalar-byte allowance, the cancellation check, and,
// gated by the registration's declared volatility, the session time zone, the call's input
// collation, the transaction clock and the environment's random source. It offers no catalog access.
//
// A context lives in storage the evaluation already reuses — the batch-of-one call scratch of an
// evalEnv, a prefetch slot, a value run, a host aggregate's accumulator — and is rebound before each
// kernel call, so a call allocates nothing for it.

// HostContext is the call context a host kernel receives as its first parameter. It meters the
// kernel's own work against the statement's deterministic cost meter and scalar-byte allowance,
// checks cancellation, and reads the session inputs the registration's volatility permits. A
// HostContext is valid only during the call: the engine reuses it, so a kernel must not keep it.
//
// Every method that fails returns an error the kernel must return (a [LaneError]'s Err for a lane
// kernel failing at a row), so the statement fails with it. A kernel that ignores such an error and
// returns a result is still failed: the engine checks the context after the call.
type HostContext struct {
	meter *costMeter
	db    *engine
	rng   *stmtRng
	// fn is the called host function, or agg the host aggregate (one is set): they name the
	// registration in messages and give the session inputs it may read (level).
	fn  *hostFuncEntry
	agg *hostAggEntry
	// input is the host type whose session-reading input is called (builtin-registration.md §7 step
	// 6c item 6c, C2): a STABLE registration reading the session time zone inputZone (UTC with no
	// session), every read of which sets inputRead, which the caller copies to its inputZone's
	// consulted flag (a value, not the inputZone, so the inputZone does not escape to the host).
	input     *hostTypeEntry
	inputZone zoneRef
	inputRead bool
	// coll is the call's input collation, recorded on the call node at resolve; nil for none.
	coll *hostInputColl
	// info is the call's types, VARIADIC-keyword flag and prepared state (host_typeinfo.go), from the
	// call node or the function's registration; nil for an aggregate.
	info *hostCallInfo
	// prep is set while a prepare hook runs at resolve (host_prepare.go): the call's constant
	// arguments, and the inputs a prepare may not read.
	prep *hostPrepareCall
	// speculative marks a call the batch prefetch makes ahead of replay (extensibility.md §4.2.1):
	// a charge, a reservation, a time-zone read (which charges) or a first transaction-clock read
	// would happen at a different point than in the one-row evaluation, so it abandons the
	// prefetch instead, and the engine calls the kernel row by row at replay.
	speculative bool
	abandoned   bool
	// failed is the first error a method returned, which fails the call even when the kernel
	// returns a result.
	failed error
}

// The session-input levels of HostContext.level.
const (
	hostReadsNone uint8 = iota
	hostReadsStable
	hostReadsVolatile
)

// hostInputColl is a host call's input collation (PostgreSQL's fncollation, collation.md §1),
// derived at resolve from the call's collatable arguments: a collation name, or indeterminate (two
// implicit collations met), which is 42P22 when the kernel reads it.
type hostInputColl struct {
	name          string
	indeterminate bool
}

// errHostSpeculation is what a speculative call's metering method returns: the engine discards the
// prefetch, whatever the kernel does with it.
var errHostSpeculation = errors.New("jed: a speculative host call used its context; it is replayed row by row")

// readsFor is the session-input level a host function of volatility v may read.
func readsFor(v Volatility) uint8 {
	switch v {
	case VolatilityStable:
		return hostReadsStable
	case VolatilityVolatile:
		return hostReadsVolatile
	}
	return hostReadsNone
}

// bindFunc readies c for one call of host function f under meter m: info is the call's types and
// prepared state (the call node's, or f.static for a call with none of its own).
func (c *HostContext) bindFunc(f *hostFuncEntry, db *engine, rng *stmtRng, m *costMeter, coll *hostInputColl, info *hostCallInfo, speculative bool) {
	*c = HostContext{meter: m, db: db, rng: rng, fn: f, coll: coll, info: info, speculative: speculative}
}

// bindAgg readies c for one step or final call of host aggregate h under meter m, keeping the
// session and statement c was made for (acc.hostContext): the call's types and input collation are
// h's, a per-call entry's.
func (c *HostContext) bindAgg(h *hostAggEntry, m *costMeter) {
	*c = HostContext{meter: m, agg: h, db: c.db, rng: c.rng, coll: h.coll, info: h.info}
}

// level is the session inputs the registration may read: hostReadsNone (an immutable function or
// aggregate), hostReadsStable (session bindings, time zone, input collation and transaction clock) or
// hostReadsVolatile (the random source too).
func (c *HostContext) level() uint8 {
	switch {
	case c.fn != nil:
		return readsFor(c.fn.volatility)
	case c.input != nil:
		// A type's session-reading input is STABLE (host-types.md §5.1).
		return hostReadsStable
	case c.agg != nil && c.db != nil:
		// An aggregate's context reaches the session only where its accumulator was bound to one
		// (acc.bindHostSession); there it reads what its volatility permits.
		return readsFor(c.agg.volatility)
	}
	return hostReadsNone
}

// who names the registration in messages ("host function f").
func (c *HostContext) who() string {
	switch {
	case c.fn != nil:
		return "host function " + c.fn.name
	case c.agg != nil:
		return "host aggregate " + c.agg.name
	case c.input != nil:
		return "the input of host type " + c.input.name
	}
	return "host kernel"
}

// noteSessionRead records a session read of a type's input in its session (the literal it reads
// then consulted the session: not folded into a cached plan, not admitted where an immutable
// expression is required — paramTypes.noteInputZone).
func (c *HostContext) noteSessionRead() { c.inputRead = true }

// fail records err as the call's failure and returns it. A failure in a speculative call abandons
// it too: replay then calls the kernel row by row, and the error surfaces at its own row.
func (c *HostContext) fail(err error) error {
	if c.speculative {
		c.abandoned = true
	}
	if c.failed == nil {
		c.failed = err
	}
	return err
}

// abandon marks a speculative call abandoned (see speculative).
func (c *HostContext) abandon() error {
	c.abandoned = true
	return errHostSpeculation
}

// unreported is the failure a one-row call raises although its kernel returned success: a context
// method failed and the kernel did not return the error. nil otherwise, and for a speculative call,
// whose abandonment its caller handles.
func (c *HostContext) unreported() error {
	if c.speculative {
		return nil
	}
	return c.failed
}

// Charge adds units to the statement's deterministic cost meter and then checks the statement's
// cost ceiling and the session's lifetime budget, as jed's own kernels charge their work: past a
// ceiling it returns the meter's error (SQLSTATE 54P01 or 54P02). Charge as the work proceeds, so a
// long call stops part-way. The units must be a deterministic function of the arguments, never of
// time or memory addresses, so every core charges the same. A negative count fails with SQLSTATE
// 22023.
func (c *HostContext) Charge(units int64) error {
	if units < 0 {
		return c.fail(newError(InvalidParameterValue, c.who()+": a charge must be non-negative"))
	}
	if c.speculative {
		return c.abandon()
	}
	if c.meter == nil {
		return nil
	}
	c.meter.Charge(units)
	if err := c.meter.Guard(); err != nil {
		return c.fail(err)
	}
	return nil
}

// ReserveScalar reserves bytes against the statement's scalar allocation allowance (the session's
// max_scalar_bytes), as jed's amplifying kernels reserve the size of a result before building it:
// past the allowance it returns SQLSTATE 54P04. Reserve before allocating. A negative count fails
// with SQLSTATE 22023.
func (c *HostContext) ReserveScalar(bytes int64) error {
	if bytes < 0 {
		return c.fail(newError(InvalidParameterValue, c.who()+": a reservation must be non-negative"))
	}
	if c.prep != nil {
		return c.fail(c.notInPrepare("reserve scalar bytes"))
	}
	if c.speculative {
		return c.abandon()
	}
	if c.meter == nil {
		return nil
	}
	if err := c.meter.ReserveScalar(bytes); err != nil {
		return c.fail(err)
	}
	return nil
}

// CheckCancel returns the statement's cancellation error (SQLSTATE 57014) once its context has been
// canceled, else nil. Call it in long loops, as jed's own kernels do.
func (c *HostContext) CheckCancel() error {
	if c.meter == nil {
		return nil
	}
	if err := c.meter.Poll(); err != nil {
		return c.fail(err)
	}
	return nil
}

// needs refuses a session input the registration's volatility does not permit (SQLSTATE 38004).
func (c *HostContext) needs(level uint8, input string) error {
	if c.level() >= level {
		return nil
	}
	decl := "STABLE or VOLATILE"
	if level == hostReadsVolatile {
		decl = "VOLATILE"
	}
	return c.fail(newError(ReadingSQLDataNotPermitted, c.who()+" reads "+input+", which only a "+decl+" registration may read"))
}

// TimeZoneOffset returns the session time zone's offset from UTC, in seconds east, at the instant
// micros (microseconds since 1970-01-01 00:00:00 UTC, a timestamptz's value), as jed reads it to
// render a timestamptz. It charges one timezone unit, as a built-in's session-zone lookup does. Only
// a STABLE or VOLATILE function, or a type's session-reading input, may read it: from any other
// registration it fails with SQLSTATE 38004.
func (c *HostContext) TimeZoneOffset(micros int64) (int32, error) {
	if err := c.needs(hostReadsStable, "the session time zone"); err != nil {
		return 0, err
	}
	if err := c.Charge(costs.Timezone); err != nil {
		return 0, err
	}
	if c.input != nil {
		// A type's input reads the zone of the session it reads in (UTC with none).
		c.noteSessionRead()
		return offsetAtRef(c.inputZone, floorDiv(micros, 1_000_000)).Utoff, nil
	}
	return offsetAtRef(c.db.session.timeZone, floorDiv(micros, 1_000_000)).Utoff, nil
}

// Collation returns the name of the call's input collation: the collation its collatable (text)
// arguments derive, "C" when they derive none, and "" when no argument is collatable; a type's
// session-reading input reads "C". Arguments of two different implicit collations fail with SQLSTATE
// 42P22, as a comparison of them does. Only a STABLE or VOLATILE function, or a type's
// session-reading input, may read it: from any other registration it fails with SQLSTATE 38004.
func (c *HostContext) Collation() (string, error) {
	if err := c.needs(hostReadsStable, "the input collation"); err != nil {
		return "", err
	}
	c.noteSessionRead()
	switch {
	case c.coll == nil:
		return "", nil
	case c.coll.indeterminate:
		return "", c.fail(newError(IndeterminateCollation,
			"could not determine which collation to use for string comparison").hinted(hintIndeterminateCollation))
	}
	return c.coll.name, nil
}

// TransactionTime returns the transaction clock, in microseconds since 1970-01-01 00:00:00 UTC: the
// instant now() returns, read from the environment's clock source once per transaction. Only a
// STABLE or VOLATILE function, or a type's session-reading input, may read it: from any other
// registration it fails with SQLSTATE 38004. A session-reading input read where no transaction runs
// (an aggregate's INITCOND) fails with SQLSTATE 0A000.
func (c *HostContext) TransactionTime() (int64, error) {
	if err := c.needs(hostReadsStable, "the transaction clock"); err != nil {
		return 0, err
	}
	if c.prep != nil {
		return 0, c.fail(c.notInPrepare("read the transaction clock"))
	}
	if c.input != nil {
		c.noteSessionRead()
		if c.db == nil {
			// A read with no session in scope (an aggregate's INITCOND, read once for every session).
			return 0, c.fail(newError(FeatureNotSupported, c.who()+" reads the transaction clock, which is not available here"))
		}
	}
	rng := c.rng
	if rng == nil {
		rng = c.db.session.statementRng()
	}
	if c.speculative && !rng.tx.resolved {
		return 0, c.abandon()
	}
	return rng.transactionClockMicros(c.db.session.env), nil
}

// RandomFill fills buf from the environment's random source, the source uuidv4 draws from, so a
// seeded source makes the call reproducible. Only a VOLATILE function may read it: from any other
// registration it fails with SQLSTATE 38004.
func (c *HostContext) RandomFill(buf []byte) error {
	if err := c.needs(hostReadsVolatile, "the random source"); err != nil {
		return err
	}
	if c.prep != nil {
		return c.fail(c.notInPrepare("read the random source"))
	}
	if c.speculative {
		return c.abandon()
	}
	if err := c.db.session.env.fill(buf); err != nil {
		return c.fail(err)
	}
	return nil
}

// NumArgs is the number of arguments the kernel receives: the function's parameter count, or for a
// VARIADIC "any" function called with a spread, its fixed parameters plus the spread arguments. In a
// host aggregate's step or final it is the aggregate call's argument count (0 for name(*)).
func (c *HostContext) NumArgs() int {
	if c.info == nil {
		return 0
	}
	return len(c.info.args)
}

// ArgType describes the resolved static type of argument i (0-based) as the kernel receives it: the
// declared type of a concrete parameter, and for a family, polymorphic or "any" parameter the type
// the call bound (an enum's labels, a composite's fields, an array's element type, a range's
// subtype, a host type's name and component) — PostgreSQL's get_fn_expr_argtype. It allocates
// nothing. In a host aggregate's step or final it describes the aggregate call's argument i (a
// polymorphic aggregate's as the call bound it). It panics when i is out of range, as an index
// expression does.
func (c *HostContext) ArgType(i int) TypeInfo {
	if c.info == nil {
		panic("jed: HostContext.ArgType: the context has no argument types")
	}
	return TypeInfo{d: c.info.args[i]}
}

// ResultType describes the call's resolved result type: the declared one, or for a generic function
// the type its result rule decided for the call (PostgreSQL's get_call_result_type). The kernel's
// result is checked against it. In a host aggregate's step or final, the aggregate call's result type
// (a polymorphic aggregate's as the call bound it).
func (c *HostContext) ResultType() TypeInfo {
	if c.info == nil {
		return TypeInfo{}
	}
	return TypeInfo{d: c.info.result}
}

// Variadic reports whether the call passed its VARIADIC parameter as one array with the VARIADIC
// keyword — f(VARIADIC ARRAY[1, 2]) — rather than as a spread of arguments (PostgreSQL's
// get_fn_expr_variadic). A VARIADIC "any" function reads it to tell f(VARIADIC ARRAY[1, 2]), whose
// one argument is the array of values, from f(ARRAY[1, 2]), whose one value is an array.
func (c *HostContext) Variadic() bool {
	return c.info != nil && c.info.variadic
}

// Prepared returns the state the function's prepare hook returned for this call (see
// [HostFunction.WithPrepare]), or nil when it has none. The state is the call's, made once per
// statement execution; the kernel must not modify it, since a batch of rows and every row of the
// statement share it.
func (c *HostContext) Prepared() any {
	if c.info == nil || c.info.prep == nil {
		return nil
	}
	return c.info.prep.state
}

// ConstArg returns the value of argument i (0-based) and true when the call passes a constant there
// — a literal, NULL, or an omitted parameter's default — and false when the argument is computed per
// row (a column, an expression, a bind parameter). It reads the call's constants in a prepare hook
// (see [HostFunction.WithPrepare]); in a kernel call, which receives the values, it reports false.
func (c *HostContext) ConstArg(i int) (Value, bool) {
	if c.prep == nil || !c.prep.isConst[i] {
		return Value{}, false
	}
	return c.prep.consts[i], true
}

// sizeCharge is a size-scaled function's argument charge (extensibility.md §9 design (b)): its
// declared units per byte times the arguments' payload bytes (memory.md §3's payload, the measure
// scalar_byte charges), saturating. A NULL argument has no payload.
func (f *hostFuncEntry) sizeCharge(args []Value) int64 {
	var bytes int64
	for _, a := range args {
		bytes = saturatingCostAdd(bytes, memPayloadBytes(a))
	}
	return saturatingCostMul(f.perByte, bytes)
}

// saturatingCostMul is a × b for non-negative a and b, saturating at the i64 maximum.
func saturatingCostMul(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if b > math.MaxInt64/a {
		return math.MaxInt64
	}
	return a * b
}

// chargeSize charges a size-scaled function's argument charge for one call and guards (no-op for a
// function without one).
func (f *hostFuncEntry) chargeSize(m *costMeter, args []Value) error {
	if f.perByte == 0 {
		return nil
	}
	m.Charge(f.sizeCharge(args))
	return m.Guard()
}
