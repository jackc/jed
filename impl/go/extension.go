package jed

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"
	"unicode/utf8"
)

// Host extensions (spec/design/extensibility.md §4.2 / §5.1 / §7) — the injection seam a host
// application uses to register its own SCALAR FUNCTIONS OVER EXISTING TYPES. This is delivery step 3
// (extensibility.md §14): runtime host functions, registered on an EnvironmentBuilder
// (environment.md §5) and resolved + evaluated through the frozen registry of the handle's
// Environment. Deliberately narrow
// (mirrors impl/rust/src/extension.rs):
//
//   - Functions only (no host types, no format bump).
//   - Ephemeral — reachable from ad-hoc queries while registered; NOT persisted (no DDL, no stored
//     index expression). The catalog-bound, versioned form is step 4.
//   - Strict by default — a NULL argument yields NULL without running the kernel (every argument is
//     still evaluated first). A function declared WithStrict(false) (PostgreSQL's CALLED ON NULL
//     INPUT) receives NULL arguments (builtin-registration.md §3.1 item 3).
//   - A call context — every kernel takes a *HostContext first (host_context.go,
//     builtin-registration.md §3.2 item 1, D4).
//   - Exact scalar signatures — (name, []scalarType) → scalarType, matched by equality (no implicit
//     promotion). A built-in overload always wins over a host one (§4.2).
//   - Batched kernels (§4.2.1) — every host function runs through ONE column-in → column-out batch
//     kernel ABI. A host registers a batch kernel (NewHostBatchFunction), a lane kernel over typed
//     columns (NewHostLaneFunction, §4.2.1 "Lane kernels"), or a single-row kernel (NewHostFunction),
//     which a batch evaluation loops over. The executor prefetches a batch at the
//     sites that hold a chunk of rows and replays the row-at-a-time evaluation against it, so cost,
//     error order, and results are identical to batch-of-one by construction.
//
// `Volatility` is read by the planner (folding, index admission, plan-time constants, batch
// prefetch); `traps` and `preservesEquality` by the safe-conjunct gate and body pushdown
// (planner.md §3.2, §3.5; builtin-registration.md §3.3 item 1). `Cost` IS enforced: the declared static weight (cost.md §6 design (a)) is charged per
// call, plus a declared per-byte charge over the arguments' sizes (design (b), WithSizeCost), and a
// kernel may charge as it works through its context (design (c)). extensibility.md §10's cross-core declaration and its taint are design only, not built, so
// the API has no such declaration.

// Volatility declares how stable a host function's results are, as PostgreSQL's function
// volatility does. Set it with [HostFunction.WithVolatility]; the default is VolatilityVolatile.
type Volatility int

// The volatility levels, from most to least stable.
const (
	// VolatilityImmutable declares that the function always returns the same result for the same
	// arguments. Only an immutable function may appear in an index expression.
	VolatilityImmutable Volatility = iota
	// VolatilityStable declares that the function returns the same result for the same arguments
	// within one statement, but not necessarily across statements.
	VolatilityStable
	// VolatilityVolatile declares that the function may return a different result on every call.
	// It is the default. A volatile function is always called exactly once per row it is
	// evaluated for; a more stable batch function may be called ahead on a batch of rows.
	VolatilityVolatile
)

// HostKernel computes a host function's result for one row. ctx is the call's context (see
// [HostContext]). args holds one value per declared argument, already converted to the declared
// types. A function is strict by default: when any argument is NULL the result is NULL and the
// kernel is not called, so args never contains a NULL. A function declared WithStrict(false)
// receives NULL arguments as NULL values ([Value.IsNull]). A returned error fails the statement. ctx
// and args are valid only during the call: the engine reuses their storage, so the kernel must not
// keep them.
type HostKernel func(ctx *HostContext, args []Value) (Value, error)

// HostBatchKernel computes a host function's results for a batch of rows in one call. ctx is the
// call's context, one for the whole batch (see [HostContext]). args is column-major: args[j][i] is
// argument j of row i. Every column has the same length n, at least 1. A strict function's columns
// hold no NULL: as with [HostKernel], a row with a NULL argument gets a NULL result without being
// sent. A function declared WithStrict(false) receives its NULL arguments as NULL values in the
// columns. A function with no arguments is always given exactly one row.
//
// The kernel appends one result per row, in row order, to out (passed in empty) and returns it.
// To fail, it returns the results of the rows before the failing one together with the error, so
// the number of results returned is the index of the failing row and the statement fails at the
// same row a one-row-at-a-time call would. Returning too few or too many results otherwise fails
// with SQLSTATE 22000. Result i must depend only on row i's arguments. ctx, args, its columns and
// out are valid only during the call: the engine reuses their storage, so the kernel must not keep
// them.
type HostBatchKernel func(ctx *HostContext, args [][]Value, out []Value) ([]Value, error)

// Lane is one argument of a [HostLaneKernel]: the argument's values for every row of the call, as
// a typed column with no per-value boxing. Which field is set follows the layout class of the
// argument's declared type, built-in or host alike; the other fields are empty:
//
//   - bool (boolean): Bool.
//   - int16, int32, int64: Int16, Int32 or Int64, holding each value as its class carries it — an
//     integer, a date's days since 1970-01-01, a timestamp's or timestamptz's microseconds since
//     1970-01-01 00:00:00, a time's microseconds since midnight, an integer host type's value.
//   - float32 (real), float64 (double precision): Float32 or Float64.
//   - bytes(n): Bytes, every row's n bytes back to back, and Stride = n, so row i is
//     Bytes[i*n : (i+1)*n] — a uuid's 16 bytes, a bytes host type's body.
//   - varbytes: Bytes, every row's content back to back, and Ends, where row i is
//     Bytes[Ends[i-1]:Ends[i]] with Ends[-1] read as 0 — text and bpchar as UTF-8, a bytea's
//     bytes, json and jsonpath as text, a varbytes host type's body.
//
// The interval, decimal and jsonb classes have no lane form.
//
// Nulls is nil when no row of the lane is NULL, which is always so for a strict function. For a
// function declared WithStrict(false) with a NULL argument in the batch, Nulls has one element per
// row, true for a NULL row, and the row's value is its class's zero: 0, false, n zero bytes for
// bytes(n), and an empty string for varbytes. A Lane and its slices are valid only during the call:
// the engine reuses their storage, so the kernel must neither keep nor modify them.
type Lane struct {
	Bool    []bool
	Int16   []int16
	Int32   []int32
	Int64   []int64
	Float32 []float32
	Float64 []float64
	Bytes   []byte
	Stride  int
	Ends    []uint32
	Nulls   []bool
}

// LaneOut is the output of a [HostLaneKernel]: room for one result per row, in the layout class of
// the declared result type (the forms of [Lane]). For a fixed-width class the class's field has
// length n, one zeroed element per row (Bytes holds n*Stride zeroed bytes for bytes(n)), and the
// kernel fills it by index. For varbytes, Var has length n with every element nil, and the kernel
// sets Var[i] to row i's content; the engine copies it after the call, so it may share storage. The
// other fields are empty. A LaneOut is valid only during the call.
type LaneOut struct {
	Bool    []bool
	Int16   []int16
	Int32   []int32
	Int64   []int64
	Float32 []float32
	Float64 []float64
	Bytes   []byte
	Stride  int
	Var     [][]byte
}

// LaneError is how a [HostLaneKernel] fails at a row: the rows before Row stand, and the statement
// fails at row Row with Err, exactly as if a one-row call had failed there. Return it as a pointer.
type LaneError struct {
	// Row is the index of the failing row, in [0, n).
	Row int
	// Err is the row's error. An [*EngineError] is raised as is.
	Err error
}

// Error reports the failing row and its error.
func (e *LaneError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("host lane kernel failed at row %d", e.Row)
	}
	return fmt.Sprintf("row %d: %v", e.Row, e.Err)
}

// Unwrap returns Err.
func (e *LaneError) Unwrap() error { return e.Err }

// HostLaneKernel computes a host function's results for a batch of rows in one call, as
// [HostBatchKernel] does, over typed columns instead of Values, so it can be written as a loop a
// compiler can optimize. ctx is the call's context, one for the whole batch (see [HostContext]).
// args holds one [Lane] per declared argument, each with the same row count n, at least 1. A strict
// function's lanes hold no NULL: as with [HostKernel], a row with a NULL argument gets a NULL result
// without being sent. A function declared WithStrict(false) receives its NULL arguments marked in
// the lane's Nulls. A function with no arguments is always given exactly one row.
//
// The kernel writes row i's result into element i of out's field for the result type's class and
// returns nil. To fail at row i it returns &LaneError{Row: i, Err: err}: the results of the rows
// before i stand and the statement fails at the same row a one-row-at-a-time call would. Any other
// error, or a LaneError whose Row is outside [0, n), fails at the first row of the batch (the latter
// with SQLSTATE 22000). Result i must depend only on row i's arguments. ctx, args and out are valid
// only during the call: the engine reuses their storage, so the kernel must not keep them.
type HostLaneKernel func(ctx *HostContext, args []Lane, out *LaneOut) error

// HostFunction describes a scalar function written in Go that SQL can call. Create one with
// [NewHostFunction], [NewHostBatchFunction] or [NewHostLaneFunction], adjust it with the With
// methods, and register it
// with [EnvironmentBuilder.RegisterFunction]. Host functions take and return existing SQL types;
// they live in the [Environment], not in the database file, so every process that opens a
// database must register the functions its queries, indexes and CHECK constraints use.
//
// Argument and result types are lowercase SQL type names: "int2"/"smallint", "int4"/"int"/
// "integer", "int8"/"bigint", "numeric"/"decimal", "real"/"float4", "double precision"/"float8"/
// "float", "text"/"varchar", "boolean"/"bool", "bytea", "uuid", "date", "timestamp",
// "timestamptz", "interval", "json", "jsonb" and "jsonpath". Unknown names fail at registration.
//
// When a host function has the same name and argument types as a built-in function, the
// built-in is called.
type HostFunction struct {
	name         string
	argTypeNames []string
	resultName   string
	volatility   Volatility
	cost         int64
	// traps (default true) and preservesEquality (default false) are the planner facts a built-in
	// function's catalog row carries (functions.md §15), declared by the host and trusted as declared
	// (builtin-registration.md D2): see WithTraps / WithPreservesEquality.
	traps             bool
	preservesEquality bool
	// keepsInputs (default false) declares that, as an aggregate's transition function, the state the
	// function returns retains the row's arguments (WithKeepsInputs).
	keepsInputs bool
	// strict (default true) is PostgreSQL's RETURNS NULL ON NULL INPUT: a NULL argument gives NULL
	// without a call. WithStrict(false) is CALLED ON NULL INPUT (builtin-registration.md §3.1 item 3).
	strict bool
	// perByte is the declared size-scaled cost (extensibility.md §9 design (b)): units charged per
	// payload byte of the arguments, besides the static cost. 0 declares none.
	perByte int64
	// componentID is the host's stable COMPONENT IDENTITY (extensibility.md §7, step 4) — a string
	// naming this function's IMPLEMENTATION independently of its SQL name (e.g. "com.example/geo_hash").
	// nil (the default) is fine for an ad-hoc-query-only function; it is REQUIRED to use the function in
	// a PERSISTED index expression (§8.1), where it + semanticVersion form the resolved dependency the
	// file records and re-checks on reopen (a mismatch makes the dependent index unusable, never a
	// silent stale-key read).
	componentID *string
	// semanticVersion is the host's SEMANTIC VERSION (extensibility.md §7) — bump it whenever a change
	// to the function's results would invalidate values/keys derived from it. A dependent index persists
	// the version it was built against; a mismatch on reopen forces a rebuild, never a silent stale-key
	// read. Default 0.
	semanticVersion uint32
	// Exactly one of kernel / batchKernel / laneKernel / engineKernel is set — any callback shape
	// serves every evaluation (§4.2.1): a single-row kernel is looped over a batch, and a batch or
	// lane kernel is handed a one-row batch for a lone call. engineKernel names an engine kernel
	// (NewEngineKernelFunction, which sets namesKernel), bound as the built-in that uses it.
	kernel       HostKernel
	batchKernel  HostBatchKernel
	laneKernel   HostLaneKernel
	engineKernel string
	namesKernel  bool
	// declared records which facts a With method set (declVolatility, …), so a function naming an
	// engine kernel takes the kernel's value for the rest.
	declared uint8
	// paramNames, defaults and variadic are the call notation (builtin-registration.md §3.1 item 4,
	// extensibility.md §4.2.7): WithParamNames, WithDefaults, WithVariadic.
	paramNames []string
	defaults   []Value
	variadic   bool
	// prepare is the prepare hook (WithPrepare), or nil.
	prepare HostPrepare
	// setKernel is a set-returning function's row-producer kernel (NewHostSetFunction,
	// NewHostTableFunction; host_srf.go), nil for a scalar function. setColumns are a TABLE
	// function's declared columns (nil for SETOF t); rows is the declared row estimate (WithRows,
	// rowsDeclared when set).
	setKernel    HostSetKernel
	setColumns   []HostColumn
	rows         int64
	rowsDeclared bool
	// engineSet marks a set-returning function whose rows a set-returning engine kernel produces
	// (newEngineKernelSetFunction; jed's own registrations only, builtin-registration.md §7 step 6c
	// item 4): engineKernel names it and setKernel is nil.
	engineSet bool
	// windowKernel is a window function's kernel (NewHostWindowFunction; host_window.go), nil
	// otherwise; frameSensitive is WithFrameSensitive (frameDeclared when set).
	windowKernel   HostWindowKernel
	frameSensitive bool
	frameDeclared  bool
}

// NewHostFunction returns a host function named name that takes arguments of argTypes, returns
// resultType, and computes each row with kernel. It starts volatile, strict, with cost 1 and no
// size-scaled cost, possibly trapping, not preserving equality, and with no component identity. Use [NewHostBatchFunction] to process many rows per call instead.
func NewHostFunction(name string, argTypes []string, resultType string, kernel HostKernel) *HostFunction {
	return &HostFunction{
		name:         name,
		argTypeNames: argTypes,
		resultName:   resultType,
		volatility:   VolatilityVolatile,
		cost:         1,
		traps:        true,
		strict:       true,
		kernel:       kernel,
	}
}

// NewHostBatchFunction is like [NewHostFunction] but takes a batch kernel, called once for many
// rows, which amortizes per-call overhead. It has the same defaults.
func NewHostBatchFunction(name string, argTypes []string, resultType string, kernel HostBatchKernel) *HostFunction {
	return &HostFunction{
		name:         name,
		argTypeNames: argTypes,
		resultName:   resultType,
		volatility:   VolatilityVolatile,
		cost:         1,
		traps:        true,
		strict:       true,
		batchKernel:  kernel,
	}
}

// NewHostLaneFunction is like [NewHostBatchFunction] but takes a lane kernel, which reads its
// arguments and writes its results as typed columns. It has the same defaults. Every argument and
// the result must be of a type with a lane form (see [Lane]); registering one over an interval,
// numeric or jsonb fails with SQLSTATE 22023.
func NewHostLaneFunction(name string, argTypes []string, resultType string, kernel HostLaneKernel) *HostFunction {
	return &HostFunction{
		name:         name,
		argTypeNames: argTypes,
		resultName:   resultType,
		volatility:   VolatilityVolatile,
		cost:         1,
		traps:        true,
		strict:       true,
		laneKernel:   kernel,
	}
}

// NewEngineKernelFunction returns a host function named name that takes arguments of argTypes,
// returns resultType, and computes its result with the engine kernel named kernel — code compiled
// into jed, listed by [EngineKernels] — instead of a Go callback. The call is evaluated exactly as
// the built-in that uses the kernel: NewEngineKernelFunction("money_add", []string{"money",
// "money"}, "money", "int64_add") adds two values of an int64-class host type as `i64 + i64` adds,
// at the same cost, and raises money's own out-of-range error on overflow.
//
// The function's volatility, strictness and planner facts are the kernel's. The With methods may
// restate one, but a declared fact that differs from the kernel's, weaker or stronger
// (VolatilityStable on an immutable kernel, WithTraps(false) on one that can fail), fails
// registration with SQLSTATE 22023, as it does when an argument or the result type does not meet
// the kernel's contract, the argument count differs from the kernel's, or the function declares a
// cost (WithCost, WithSizeCost) — the kernel charges its own. An unknown kernel name
// fails with SQLSTATE 42883. A function naming a kernel cannot back a registered cast (0A000).
func NewEngineKernelFunction(name string, argTypes []string, resultType string, kernel string) *HostFunction {
	return &HostFunction{
		name:         name,
		argTypeNames: argTypes,
		resultName:   resultType,
		volatility:   VolatilityVolatile,
		cost:         1,
		traps:        true,
		strict:       true,
		engineKernel: kernel,
		namesKernel:  true,
	}
}

// WithVolatility sets the function's volatility (default VolatilityVolatile) and returns f.
func (f *HostFunction) WithVolatility(v Volatility) *HostFunction {
	f.volatility, f.declared = v, f.declared|declVolatility
	return f
}

// WithTraps declares whether the function may raise an error (default true) and returns f.
// WithTraps(false) asserts that the kernel raises nothing for any argument values of its declared
// types, so the planner may evaluate a call of it on rows the query as written would not reach: a
// WHERE or ON conjunct over it may move into one relation's scan or into a derived table's body,
// as a conjunct over a built-in function that cannot fail does. A volatile function is never moved,
// whatever it declares. The declaration also covers the function's use as a registered cast or
// operator. jed trusts it: a function declared WithTraps(false) that raises may raise an error the
// query as written avoids.
func (f *HostFunction) WithTraps(traps bool) *HostFunction {
	f.traps, f.declared = traps, f.declared|declTraps
	return f
}

// WithPreservesEquality declares whether equal arguments always give equal results (default false)
// and returns f. Equal means equal by the argument and result types' own equality, so a function
// that renders 1.5 and 1.50 differently does not preserve it. With WithTraps(false), it lets a
// conjunct over the function move into the body of a grouped, DISTINCT, windowed or set-operation
// query, where a function that can separate equal values could split rows that should match; it is
// read only together with WithTraps(false). jed trusts it as declared.
func (f *HostFunction) WithPreservesEquality(preserves bool) *HostFunction {
	f.preservesEquality, f.declared = preserves, f.declared|declPreservesEquality
	return f
}

// WithKeepsInputs declares whether, as an aggregate's transition function (CREATE AGGREGATE …
// SFUNC), the state the function returns retains the row's arguments (default false) and returns f.
// An aggregate over such a transition charges each added row's arguments to query memory, as
// array_agg's retained inputs are (builtin-registration.md §3.4 item 3). A function naming an engine
// kernel takes the kernel's value; declaring a different one fails with SQLSTATE 22023.
func (f *HostFunction) WithKeepsInputs(keeps bool) *HostFunction {
	f.keepsInputs, f.declared = keeps, f.declared|declKeepsInputs
	return f
}

// WithCost sets the cost charged to the statement's execution-cost meter for each call (default
// 1) and returns f. A negative cost fails at registration with SQLSTATE 22023.
func (f *HostFunction) WithCost(c int64) *HostFunction {
	f.cost, f.declared = c, f.declared|declCost
	return f
}

// WithSizeCost declares a cost that scales with the size of the arguments and returns f: each call
// also charges perByte units for every byte of its arguments' values — a text's UTF-8 bytes, a
// bytea's or a host type's body bytes, nothing for a fixed-width value or a NULL — as jed's own
// kernels charge their input. The charge is made once the arguments are evaluated and is checked
// against the cost ceiling before the kernel runs, so a call over a large value stops without
// running it. The default, 0, declares none. A negative value fails at registration with SQLSTATE
// 22023. A kernel can also charge as it works, through [HostContext.Charge].
func (f *HostFunction) WithSizeCost(perByte int64) *HostFunction {
	f.perByte, f.declared = perByte, f.declared|declSizeCost
	return f
}

// WithStrict sets whether the function is strict (default true) and returns f. A strict function,
// PostgreSQL's RETURNS NULL ON NULL INPUT, returns NULL for a NULL argument without calling its
// kernel. WithStrict(false) is PostgreSQL's CALLED ON NULL INPUT: the kernel receives NULL arguments
// and decides the result. A registered cast never calls its function for a NULL value, whatever it
// declares: a NULL casts to NULL.
func (f *HostFunction) WithStrict(strict bool) *HostFunction {
	f.strict, f.declared = strict, f.declared|declStrict
	return f
}

// WithParamNames names the function's parameters, one name per parameter in order, and returns f.
// A call may then pass arguments by name in PostgreSQL's named notation, f(a => 1, b => 2), or mix
// positional and named arguments, f(1, b => 2), positional ones first. A name is matched exactly
// against the call's (case-folded) identifier, so a name callable unquoted is lower case. An empty
// name leaves its parameter unnamed: it can be passed by position only. Registering a different
// number of names than parameters, or one name twice, fails with SQLSTATE 42P13.
func (f *HostFunction) WithParamNames(names ...string) *HostFunction {
	f.paramNames = append([]string{}, names...)
	return f
}

// WithDefaults gives the last len(values) parameters default values and returns f: a call may omit
// those arguments, trailing positional ones or named ones, and the kernel receives the default in
// their place. values[i] is the default of parameter len(params)-len(values)+i, so only trailing
// parameters have defaults, as PostgreSQL requires. A default is a constant of its parameter's type
// (a NULL Value is that type's NULL); one of another type fails at registration with SQLSTATE
// 42804, more defaults than parameters with 42P13, and a default for a family or polymorphic
// parameter, whose type only a call decides, with 0A000. When two functions of a name both match a
// call through defaults, the call is ambiguous (42725), as in PostgreSQL.
func (f *HostFunction) WithDefaults(values ...Value) *HostFunction {
	f.defaults = append([]Value{}, values...)
	return f
}

// WithVariadic marks the last parameter VARIADIC and returns f, as PostgreSQL's VARIADIC: the
// parameter is an array (T[], anyarray or anycompatiblearray), and a call passes it either as one or
// more trailing arguments of its element type, which the engine collects into an array of their
// bound element type — f(1, 2, 3) — or, with the VARIADIC keyword before the last argument, as an
// array directly — f(VARIADIC ARRAY[1, 2, 3]). The parameter may instead be "any" (VARIADIC "any"):
// a call passes one or more trailing arguments, each to the kernel as its own argument of its own
// type, unconverted ([HostContext.ArgType]), or with the keyword one array, which
// [HostContext.Variadic] reports. A VARIADIC parameter that is neither, or a function with no
// parameter, fails at registration with SQLSTATE 42P13. A call in named notation does not reach a
// variadic function.
func (f *HostFunction) WithVariadic() *HostFunction {
	f.variadic = true
	return f
}

// WithPrepare gives the function a prepare hook and returns f: PostgreSQL's fn_extra, made
// deterministic. The hook runs once when a call of the function is resolved — once per statement
// execution — with the call's resolved types and the arguments it passes as constants
// ([HostContext.ConstArg]; a column, an expression or a bind parameter is absent), and the value it
// returns is what every kernel call of that call reads through [HostContext.Prepared]: a pattern
// compiled once instead of per row, a parsed path, a resolved zone. Kernels must not modify it.
//
// The hook is part of the function: it must be a deterministic function of the call's types and
// constants and must not keep ctx. It may charge the statement's meter through ctx (counted as it
// runs, and charged to the statement once, when the call is first evaluated; a call never evaluated
// charges nothing) and read the session time zone and the input collation as the function's
// volatility permits. It cannot reserve scalar bytes or read the transaction clock or the random
// source (0A000): those belong where the statement's evaluation reaches the call. An error it
// returns is not raised at resolve: it is the call's error where execution first reaches the call,
// so a call no row reaches raises nothing, as a constant-pattern error does in PostgreSQL. A function
// naming an engine kernel cannot have a prepare hook (22023), nor can one that backs a registered
// cast (0A000).
func (f *HostFunction) WithPrepare(p HostPrepare) *HostFunction {
	f.prepare = p
	return f
}

// WithComponentID sets the function's component identity and returns f. The identity is a stable
// string naming the implementation independently of its SQL name, such as
// "com.example/geo_hash". It is required to use the function in an index expression or a CHECK
// constraint (otherwise creating the index or constraint fails with SQLSTATE 42P17); the database
// records it and checks it when the index or constraint is used. Default unset. The empty identity
// is reserved for jed's own registrations: registering it fails with SQLSTATE 22023.
func (f *HostFunction) WithComponentID(id string) *HostFunction { f.componentID = &id; return f }

// WithSemanticVersion sets the function's semantic version (default 0) and returns f. Increase it
// whenever a change to the function's results would invalidate stored data derived from it. An
// index or CHECK constraint records the component identity and version it was built with; when
// the registered function no longer matches, queries stop using the index, writes to the table
// and statements that evaluate the constraint fail with SQLSTATE XX002, and the index must be
// rebuilt or the constraint re-added.
func (f *HostFunction) WithSemanticVersion(v uint32) *HostFunction { f.semanticVersion = v; return f }

// hostFuncEntry is a registered host function with its types RESOLVED (the internal form the
// resolver + evaluator use).
type hostFuncEntry struct {
	name       string
	argTypes   []hostSigType
	result     hostSigType
	volatility Volatility
	cost       int64
	// traps / preservesEquality are the declared planner facts (HostFunction.WithTraps,
	// WithPreservesEquality), read through hostTrapClass.
	traps             bool
	preservesEquality bool
	// keepsInputs is the declared transition fact (HostFunction.WithKeepsInputs, Kernel's, an engine
	// kernel's keeps_inputs), read when the function is an aggregate's transition.
	keepsInputs bool
	// strict and perByte are HostFunction.WithStrict and WithSizeCost.
	strict  bool
	perByte int64
	// componentID / semanticVersion carry the step-4 identity (extensibility.md §7/§8.1): the stable
	// implementation id + version an index-backing function pins into the file's dependency list. nil
	// componentID ⇒ the function may NOT back a persisted index expression (42P17 at CREATE INDEX).
	componentID     *string
	semanticVersion uint32
	// component is the extension-level component the function was registered in, its D1 tier
	// (EnvironmentBuilder.Component, component_order.go); distinct from componentID.
	component   string
	kernel      HostKernel      // the single-row kernel, or nil
	batchKernel HostBatchKernel // the batch kernel, or nil
	laneKernel  HostLaneKernel  // the lane kernel, or nil
	// ekernel is the engine kernel the function names (NewEngineKernelFunction), or nil: its calls
	// bind to the built-in node that runs it (engineKernelCallNode), never to a callback path.
	ekernel *engineKernelRow
	// castKernel marks the unnamed entry backing a cast computed directly by an engine kernel
	// (NewEngineKernelCast): no SQL call reaches it, and a persisted expression records no dependency
	// on it.
	castKernel bool
	// laneArgs and laneResult are a lane kernel's lane forms, one per argument and the result,
	// fixed at registration (extensibility.md §4.2.1 "Lane kernels"); nil/zero otherwise.
	laneArgs   []laneForm
	laneResult laneForm
	// paramNames (nil: none), defaults (the trailing parameters', validated against their types at
	// registration) and variadic (the last parameter collects trailing arguments; varElem is its
	// element slot) are the call notation of extensibility.md §4.2.7 (host_call_form.go).
	paramNames []string
	defaults   []Value
	variadic   bool
	varElem    hostSlot
	// variadicAny marks a VARIADIC "any" last parameter (extensibility.md §4.2.8): a spread passes
	// each trailing argument as its own kernel argument, of its own type, not collected in an array.
	variadicAny bool
	// prepare is the prepare hook (HostFunction.WithPrepare), or nil.
	prepare HostPrepare
	// static is a concrete function's declared types as its calls' kernels read them
	// (HostContext.ArgType), shared by every call without types or prepared state of its own; nil for
	// a generic function. Built when the registry is frozen.
	static *hostCallInfo
	// slots and rule are a generic function's signature (host_signature.go, extensibility.md §4.2.6):
	// a family, polymorphic or container slot, or a result rule. nil for a function of concrete
	// scalar types, whose argTypes and result then say everything; for a generic one argTypes and
	// result hold the concrete scalar slots and noSig elsewhere, and a call's node carries the
	// types its binding decided.
	slots []hostSlot
	rule  hostResultRule
	// def is the database's function definition this entry binds (funcdef.go), nil for a preloaded
	// function; defaultExprs are its trailing parameters' DEFAULT expressions, which a call that
	// omits them evaluates (defaults then holds placeholders of the same count).
	def          *funcDef
	defaultExprs []*defaultDef
	// unavailable says why a definition's kernel cannot run (not registered, another version): its
	// kernel then fails every call with XX002 (builtin-registration.md D12 item 3).
	unavailable string
	// set is a set-returning function's row producer and declared output (host_srf.go), nil for a
	// scalar function: a set function is called only as a FROM-clause row source, never as a value.
	set *hostSetInfo
	// window is a window function's kernel and frame sensitivity (host_window.go), nil for any other
	// function: a window function is called only with OVER, never as a value.
	window *hostWindowInfo
}

// scalar reports a scalar function: neither set-returning nor a window function (D10's kinds).
func (f *hostFuncEntry) scalar() bool { return f.set == nil && f.window == nil }

// batchable reports whether the executor may prefetch this function's results in a batch ahead of the
// row-at-a-time replay (§4.2.1): a batch or lane kernel (a single-row kernel is looped per row anyway,
// so prefetching it would only add work and speculative calls) of any rung but Volatile, whose call
// set must stay exactly the scalar one.
func (f *hostFuncEntry) batchable() bool {
	return (f.batchKernel != nil || f.laneKernel != nil) && f.volatility != VolatilityVolatile
}

// hostCallScratch is the reusable argument and result storage of the batch-of-one host calls made
// under one evaluation (extensibility.md §4.2.1 "The call path's floor"): a call copies its
// evaluated arguments in, runs the kernel, and reads its result out, and no engine evaluation runs
// between the copy and the read — so the calls nested in one another's arguments share it safely
// (each argument is evaluated, into the caller's own local storage, before the copy). It lives on an
// evalEnv, never on a plan node, so concurrent statements over one shared plan never share it.
type hostCallScratch struct {
	args  []Value
	cols  [][]Value
	out   []Value
	lanes hostLaneScratch
	// ctx is the call context the batch-of-one calls are bound on (host_context.go).
	ctx HostContext
}

// callScratch returns the evaluation's batch-of-one call storage, made on first use.
func (env *evalEnv) callScratch() *hostCallScratch {
	if env.hostScratch == nil {
		env.hostScratch = &hostCallScratch{}
	}
	return env.hostScratch
}

// callOneIn calls the kernel for ONE row (vals one per parameter, non-NULL unless the function is
// non-strict) under ctx, bound by the caller — the batch-of-one path of every site that does not
// prefetch — through sc's reusable storage: vals is copied in, so the caller's slice (often on its
// stack) never reaches the kernel. A batch kernel is handed a one-row batch and a lane kernel
// one-row lanes, held to the same shape rules as callBatch. A context method's failure the kernel
// did not return fails the call.
func (f *hostFuncEntry) callOneIn(ctx *HostContext, sc *hostCallScratch, vals []Value, argTypes []hostSigType) (Value, error) {
	// Unlike coerceSigRow, we always need a private copy. Convert into
	// its final slots directly, including any widened or retagged values.
	if cap(sc.args) < len(vals) {
		sc.args = make([]Value, len(vals))
	}
	args := sc.args[:len(vals):len(vals)]
	for i, v := range vals {
		args[i], _ = coerceSigArg(argTypes[i], v)
	}
	if f.ekernel != nil {
		return f.callEngineKernel(ctx, args)
	}
	if f.kernel != nil {
		v, err := f.kernel(ctx, args)
		if err == nil {
			err = ctx.unreported()
		}
		return v, err
	}
	if cap(sc.cols) < len(args) {
		sc.cols = make([][]Value, len(args))
	}
	cols := sc.cols[:len(args)]
	for j := range args {
		cols[j] = args[j : j+1 : j+1]
	}
	if sc.out == nil {
		sc.out = make([]Value, 0, 1)
	}
	results, err := f.callBatch(ctx, cols, 1, sc.out[:0], &sc.lanes, argTypes)
	if err != nil {
		return Value{}, err
	}
	return results[0], nil
}

// checkResult checks a kernel's result against the declared result type (22000 otherwise), reads a
// json or jsonpath result through its type's input, and binds a host value to the declared type's
// entry. A host value a kernel built by name or from its
// HostType carries a name-only entry; re-tagging it compares interned ids and the name — it looks
// nothing up and allocates nothing (extensibility.md §4.2.1 "The call path's floor").
func (f *hostFuncEntry) checkResult(out Value) (Value, error) {
	if out.kind == ValHost {
		res := f.result.host
		if res == nil {
			return Value{}, f.resultTypeError()
		}
		if out.hostType() == res {
			return out, nil
		}
		if out.hostType().name != res.name {
			return Value{}, f.resultTypeError()
		}
		// Bind it to the declared type, checking what its class can hold (host-types.md §2.1).
		return bindHost(out, res)
	}
	if !valueMatchesResult(out, f.result) {
		return Value{}, f.resultTypeError()
	}
	// A json or jsonpath result is read through its type's input (extensibility.md §4.2): json_in
	// checks a json text (22P02), jsonpath_in compiles a jsonpath and keeps its canonical text (42601).
	// A lane kernel's result reaches here after its UTF-8 check (callLanes).
	return readHostJSONValue(out, nil)
}

func (f *hostFuncEntry) resultTypeError() error {
	return newError(DataException, "host function returned a value not matching its declared result type "+f.result.CanonicalName())
}

// callBatch runs the kernel over args (column-major, n ≥ 1 rows, no NULLs), appending to out (the
// caller's reusable result storage, passed empty), and returns the results of the leading rows the
// kernel answered and, when that is fewer than n, the error of the row after them (every later row
// was never computed); so err == nil ⇒ len(results) == n. Enforces the ABI shape (§4.2.1, all 22000):
// a successful return with too few results fails at the first unanswered row; too many results, or an
// error after answering every row, fails at the first row. Results are NOT type-checked here — the
// replay does that per row, so a type error surfaces at its own row. A lane kernel runs through ls,
// the caller's reusable lane storage (callLanes). The kernel runs under ctx, bound by the caller: a
// speculative prefetch's when n > 1 (whose abandonment the caller checks), a one-row call's
// otherwise, where a context method's failure the kernel did not return fails the row.
func (f *hostFuncEntry) callBatch(ctx *HostContext, args [][]Value, n int, out []Value, ls *hostLaneScratch, argTypes []hostSigType) ([]Value, error) {
	args = coerceSigBatch(argTypes, args)
	var err error
	switch {
	case f.laneKernel != nil:
		f.fillLanes(ls, args)
		return f.callLanes(ctx, n, out, ls)
	case f.batchKernel != nil:
		out, err = f.batchKernel(ctx, args, out)
	default:
		row := make([]Value, len(args))
		for i := 0; i < n; i++ {
			for j, col := range args {
				row[j] = col[i]
			}
			var v Value
			if v, err = f.kernel(ctx, row); err != nil {
				break
			}
			out = append(out, v)
		}
	}
	if err == nil {
		if failed := ctx.unreported(); failed != nil {
			out, err = out[:0], failed
		}
	}
	got := len(out)
	if got > n || (got == n && err != nil) {
		return out[:0], f.shapeError(n, got)
	}
	if got < n && err == nil {
		err = f.shapeError(n, got)
	}
	return out, err
}

// coerceSigArg converts an argument the coercion pass admitted to its call's type at its position,
// slot (spec/design/arg-coercion.md §4): an integer for a decimal parameter at scale 0, an f32 for an
// f64 one, a host value retagged to the declared host type. Integer widths share one value form, so
// integer widening needs nothing. The kernel only ever sees values of its call's types: a function's
// declared types, or for a generic function the types its call's binding decided (noSig converts
// nothing). needed is false when v is already of that type. Shared by host functions and host
// aggregates (extensibility.md §4.2.3).
func coerceSigArg(slot hostSigType, v Value) (out Value, needed bool) {
	switch {
	case slot.host != nil:
		if v.kind == ValHost && v.hostType() != slot.host {
			return retagHost(v, slot.host), true
		}
		return v, false
	case slot.scalar == scalarDecimal && v.kind == ValInt:
		return DecimalValue(decimalFromInt64(v.num)), true
	case slot.scalar == scalarFloat64 && v.kind == ValFloat32:
		return Float64Value(float64(v.f32())), true
	}
	return v, false
}

// coerceSigRow applies coerceSigArg to one row's arguments against slots, copying the row only when a
// value converts (the caller's slice is never mutated).
func coerceSigRow(slots []hostSigType, args []Value) []Value {
	var out []Value
	for i, v := range args {
		c, needed := coerceSigArg(slots[i], v)
		if !needed {
			continue
		}
		if out == nil {
			out = append([]Value(nil), args...)
		}
		out[i] = c
	}
	if out == nil {
		return args
	}
	return out
}

// coerceSigBatch applies coerceSigArg to a column-major batch against slots, copying only the columns
// that hold a value that converts.
func coerceSigBatch(slots []hostSigType, args [][]Value) [][]Value {
	var out [][]Value
	for i, col := range args {
		coerced := coerceSigColumn(slots[i], col)
		if coerced == nil {
			continue
		}
		if out == nil {
			out = append([][]Value(nil), args...)
		}
		out[i] = coerced
	}
	if out == nil {
		return args
	}
	return out
}

// coerceSigColumn converts one column of a batch to slot, or returns nil when no value in it converts.
func coerceSigColumn(slot hostSigType, col []Value) []Value {
	var out []Value
	for j, v := range col {
		c, needed := coerceSigArg(slot, v)
		if !needed {
			continue
		}
		if out == nil {
			out = append([]Value(nil), col...)
		}
		out[j] = c
	}
	return out
}

func (f *hostFuncEntry) shapeError(n, got int) error {
	return newError(DataException, fmt.Sprintf("host function %s returned %d results for a batch of %d rows", f.name, got, n))
}

// ---- lane kernels (extensibility.md §4.2.1 "Lane kernels", layout-classes.md §13.6) -------------

// laneForm is the lane form of one declared type of a lane kernel: its layout class and, for
// bytes(n), the stride n.
type laneForm struct {
	class  layoutClass
	stride int
}

// laneFormOf is the lane form of a declared type; ok is false for a class with none (interval,
// decimal, jsonb).
func laneFormOf(t hostSigType) (laneForm, bool) {
	var class layoutClass
	stride := 0
	if t.host != nil {
		class, stride = t.host.class(), int(t.host.width)
	} else {
		row, ok := t.scalar.layout()
		if !ok {
			return laneForm{}, false
		}
		class, stride = row.class, int(row.param)
	}
	switch class {
	case layoutInterval, layoutDecimal, layoutJsonb:
		return laneForm{}, false
	case layoutBytes:
		return laneForm{class: class, stride: stride}, true
	}
	return laneForm{class: class}, true
}

// resolveLaneForms fixes a lane kernel's argument and result forms at registration: a type with no
// lane form is 22023.
func resolveLaneForms(name string, argTypes []hostSigType, result hostSigType) ([]laneForm, laneForm, error) {
	refuse := func(t hostSigType) error {
		return newError(InvalidParameterValue, fmt.Sprintf("host function %s: a lane kernel cannot take type %s", name, t.CanonicalName()))
	}
	args := make([]laneForm, len(argTypes))
	for i, t := range argTypes {
		form, ok := laneFormOf(t)
		if !ok {
			return nil, laneForm{}, refuse(t)
		}
		args[i] = form
	}
	res, ok := laneFormOf(result)
	if !ok {
		return nil, laneForm{}, refuse(result)
	}
	return args, res, nil
}

// hostLaneScratch is a lane kernel's reusable argument and output lanes, kept beside the Value
// frames a batch reuses (the prefetch slot, the value run, the batch-of-one call storage), so a call
// allocates only what a larger batch or a varbytes result needs (§4.2.1 "The call path's floor").
type hostLaneScratch struct {
	args []Lane
	out  LaneOut
	// A kernel may replace a slice header. Keep the engine's headers
	// separate so the next window never overwrites a replacement.
	callArgs []Lane
	// nulls is each argument lane's Nulls storage, reused as the lanes are.
	nulls [][]bool
}

func (ls *hostLaneScratch) prepareArgs(n int) {
	if cap(ls.args) < n {
		ls.args = append(ls.args[:cap(ls.args)], make([]Lane, n-cap(ls.args))...)
	}
	ls.args = ls.args[:n]
	if cap(ls.callArgs) < n {
		ls.callArgs = make([]Lane, n)
	}
	ls.callArgs = ls.callArgs[:n]
	if len(ls.nulls) < n {
		ls.nulls = append(ls.nulls, make([][]bool, n-len(ls.nulls))...)
	}
}

// reset empties every field of a lane, keeping its storage.
func (l *Lane) reset() {
	l.Bool, l.Int16, l.Int32, l.Int64 = l.Bool[:0], l.Int16[:0], l.Int32[:0], l.Int64[:0]
	l.Float32, l.Float64, l.Bytes, l.Ends = l.Float32[:0], l.Float64[:0], l.Bytes[:0], l.Ends[:0]
	l.Stride = 0
	l.Nulls = nil
}

// fill sets lane l to column col (n ≥ 1 values of a type of form): each value as its class carries
// it. Every integer-class value — an integer, a date, a timestamp, a time, an integer host value —
// holds its integer in num, and every bool-class value (a boolean, a bool host value) its 0 or 1; a
// float its IEEE bits; every bytes(n) and varbytes value its content as a string in ref. A NULL (a
// non-strict function's argument) is marked in Nulls, whose storage nulls holds, and takes its
// class's zero.
func (l *Lane) fill(form laneForm, col []Value, nulls *[]bool) {
	l.reset()
	for i, v := range col {
		if v.kind != ValNull {
			continue
		}
		if l.Nulls == nil {
			*nulls = zeroed(*nulls, len(col))
			l.Nulls = *nulls
		}
		l.Nulls[i] = true
	}
	if l.Nulls != nil {
		l.Stride = form.stride
		for _, v := range col {
			l.appendNullable(form, v)
		}
		return
	}
	switch form.class {
	case layoutBool:
		for _, v := range col {
			l.Bool = append(l.Bool, v.num != 0)
		}
	case layoutInt16:
		for _, v := range col {
			l.Int16 = append(l.Int16, int16(v.num))
		}
	case layoutInt32:
		for _, v := range col {
			l.Int32 = append(l.Int32, int32(v.num))
		}
	case layoutInt64:
		for _, v := range col {
			l.Int64 = append(l.Int64, v.num)
		}
	case layoutFloat32:
		for _, v := range col {
			l.Float32 = append(l.Float32, v.f32())
		}
	case layoutFloat64:
		for _, v := range col {
			l.Float64 = append(l.Float64, v.f64())
		}
	case layoutBytes:
		l.Stride = form.stride
		for _, v := range col {
			l.Bytes = append(l.Bytes, v.str()...)
		}
	default: // layoutVarbytes
		for _, v := range col {
			l.Bytes = append(l.Bytes, v.str()...)
			l.Ends = append(l.Ends, uint32(len(l.Bytes)))
		}
	}
}

// appendNullable puts a boxed or repeated value into one lane position.
// A NULL row takes the class's zero.
func (l *Lane) appendNullable(form laneForm, v Value) {
	null := v.kind == ValNull
	num := v.num
	if null {
		num = 0
	}
	switch form.class {
	case layoutBool:
		l.Bool = append(l.Bool, num != 0)
	case layoutInt16:
		l.Int16 = append(l.Int16, int16(num))
	case layoutInt32:
		l.Int32 = append(l.Int32, int32(num))
	case layoutInt64:
		l.Int64 = append(l.Int64, num)
	case layoutFloat32:
		var f float32
		if !null {
			f = v.f32()
		}
		l.Float32 = append(l.Float32, f)
	case layoutFloat64:
		var f float64
		if !null {
			f = v.f64()
		}
		l.Float64 = append(l.Float64, f)
	case layoutBytes:
		if null {
			for range form.stride {
				l.Bytes = append(l.Bytes, 0)
			}
		} else {
			l.Bytes = append(l.Bytes, v.str()...)
		}
	default: // layoutVarbytes
		if !null {
			l.Bytes = append(l.Bytes, v.str()...)
		}
		l.Ends = append(l.Ends, uint32(len(l.Bytes)))
	}
}

// zeroed is s resized to n zeroed elements, reusing its storage when it is large enough.
func zeroed[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n)
	}
	s = s[:n]
	clear(s)
	return s
}

// prepare makes o the output lanes of n rows of form: the class's field n zeroed elements (n
// strides for bytes(n), n nil strings for varbytes), every other field empty.
func (o *LaneOut) prepare(form laneForm, n int) {
	o.Bool, o.Int16, o.Int32, o.Int64 = o.Bool[:0], o.Int16[:0], o.Int32[:0], o.Int64[:0]
	o.Float32, o.Float64, o.Bytes, o.Var = o.Float32[:0], o.Float64[:0], o.Bytes[:0], o.Var[:0]
	o.Stride = 0
	switch form.class {
	case layoutBool:
		o.Bool = zeroed(o.Bool, n)
	case layoutInt16:
		o.Int16 = zeroed(o.Int16, n)
	case layoutInt32:
		o.Int32 = zeroed(o.Int32, n)
	case layoutInt64:
		o.Int64 = zeroed(o.Int64, n)
	case layoutFloat32:
		o.Float32 = zeroed(o.Float32, n)
	case layoutFloat64:
		o.Float64 = zeroed(o.Float64, n)
	case layoutBytes:
		o.Stride = form.stride
		o.Bytes = zeroed(o.Bytes, n*form.stride)
	default: // layoutVarbytes
		o.Var = zeroed(o.Var, n)
	}
}

// holds reports whether o still holds rows rows of form — false only when a kernel replaced the
// field it was handed with a shorter one.
func (o *LaneOut) holds(form laneForm, rows int) bool {
	var have int
	switch form.class {
	case layoutBool:
		have = len(o.Bool)
	case layoutInt16:
		have = len(o.Int16)
	case layoutInt32:
		have = len(o.Int32)
	case layoutInt64:
		have = len(o.Int64)
	case layoutFloat32:
		have = len(o.Float32)
	case layoutFloat64:
		have = len(o.Float64)
	case layoutBytes:
		have = len(o.Bytes) / form.stride
	default:
		have = len(o.Var)
	}
	return have >= rows
}

// laneResultValue is output row i as a Value of the declared result type: the lane's typing fixes
// the class (an int32 lane cannot hold an i64), so the value is built straight in the result type's
// form — a host value bound to the declared entry, which the replay's checkResult then accepts as a
// batch kernel's bound value (its class check holds by construction: an integer lane is in its
// class's range, and a bytes(n) row is n bytes).
func (f *hostFuncEntry) laneResultValue(o *LaneOut, i int) Value {
	r := f.result
	var n int64
	switch f.laneResult.class {
	case layoutBool:
		if r.host != nil {
			return hostIntValueOf(r.host, boolNum(o.Bool[i]))
		}
		return BoolValue(o.Bool[i])
	case layoutInt16:
		n = int64(o.Int16[i])
	case layoutInt32:
		n = int64(o.Int32[i])
	case layoutInt64:
		n = o.Int64[i]
	case layoutFloat32:
		if r.host != nil {
			return hostClassValueOf(r.host, Float32Value(o.Float32[i]))
		}
		return Float32Value(o.Float32[i])
	case layoutFloat64:
		if r.host != nil {
			return hostClassValueOf(r.host, Float64Value(o.Float64[i]))
		}
		return Float64Value(o.Float64[i])
	case layoutBytes:
		s := f.laneResult.stride
		return hostValueOf(r.host, string(o.Bytes[i*s:(i+1)*s]))
	default: // layoutVarbytes
		body := string(o.Var[i])
		if r.host != nil {
			return hostValueOf(r.host, body)
		}
		// A string-valued built-in's body is its inline value (its codec's kind: text, bpchar,
		// jsonpath).
		return hostValueOf(preloadedOfScalar(r.scalar), body)
	}
	// An integer class.
	if r.host != nil {
		return hostIntValueOf(r.host, n)
	}
	return IntValue(n)
}

func (f *hostFuncEntry) fillLanes(ls *hostLaneScratch, args [][]Value) {
	ls.prepareArgs(len(args))
	for j, col := range args {
		ls.args[j].fill(f.laneArgs[j], col, &ls.nulls[j])
	}
}

// invokeLanes runs a lane kernel over ls.args (n ≥ 1 rows, already coerced), from boxed
// arguments or directly from a packed leaf. It returns callBatch's prefix: every
// row on success; the rows before a *LaneError's Row with its Err; none with any other error, which
// raises at the batch's first row. A Row outside [0, n), a LaneError with no Err, or an output lane
// the kernel replaced with a shorter one breaks the shape: 22000 at the first row, as callBatch's
// shape error.
func (f *hostFuncEntry) invokeLanes(ctx *HostContext, n int, ls *hostLaneScratch) (LaneOut, int, error) {
	ls.out.prepare(f.laneResult, n)
	copy(ls.callArgs, ls.args)
	storage := ls.out
	err := f.laneKernel(ctx, ls.callArgs, &ls.out)
	result := ls.out
	ls.out = storage
	if err == nil {
		err = ctx.unreported()
	}
	answered := n
	if err != nil {
		answered = 0
		var le *LaneError
		if errors.As(err, &le) {
			if le.Row < 0 || le.Row >= n || le.Err == nil {
				return result, 0, newError(DataException, fmt.Sprintf("host function %s reported a failure at row %d of a batch of %d rows", f.name, le.Row, n))
			}
			answered, err = le.Row, le.Err
		}
	}
	if !result.holds(f.laneResult, answered) {
		return result, 0, newError(DataException, fmt.Sprintf("host function %s replaced its output lane with a shorter one", f.name))
	}
	return result, answered, err
}

func (f *hostFuncEntry) callLanes(ctx *HostContext, n int, out []Value, ls *hostLaneScratch) ([]Value, error) {
	result, answered, err := f.invokeLanes(ctx, n, ls)
	// A text-family result is UTF-8 checked as convert_from checks its input (extensibility.md §4.2.1
	// "The output"): an invalid row fails there, the rows before it standing. The check is a property
	// of the result type — its output is text that must be UTF-8 (layout-classes.md §13.7 item 5).
	checkText := f.result.outputIsUTF8Text()
	for i := range answered {
		if checkText {
			if b := result.Var[i]; !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
				_, bad := decodeUTF8Text(string(b))
				return out, bad
			}
		}
		out = append(out, f.laneResultValue(&result, i))
	}
	return out, err
}

// hostRegistry is the frozen set of host functions an Environment holds (extensibility.md §7,
// environment.md §5) — built once by EnvironmentBuilder.Build and never mutated, so it is shared (by
// pointer) across every session of every handle using that environment; a function's index is its
// stable resolved id.
type hostRegistry struct {
	functions []hostFuncEntry
	// types is every registered host type (host-types.md §2), by name in typesByName.
	types       []*hostTypeEntry
	typesByName map[string]*hostTypeEntry
	// builtins are jed's own types, which registerBuiltins registers first (builtin-registration.md
	// §3.6), in registration order: process-wide entries, shared by every environment and never
	// copied. SQL still names them through the built-in names (scalarTypeFromName, preloadedNamed), so
	// they are kept apart from the host types the name lookups above search.
	builtins []*hostTypeEntry
	casts    []hostCastEntry
	// catalogCasts are a database's casts whose source or target is no signature type (an enum,
	// composite or table row type, an array or a range: CREATE CAST, builtin-registration.md D12b),
	// matched by resolved type (catalogCast). Only a database's registry view has them.
	catalogCasts []hostCastEntry
	// castIndex is the cast registry (layout-classes.md §13.9): casts.toml's preloaded entries and
	// every registered cast, by (source, target) name; built once by indexCasts.
	castIndex map[castKey]castEntry
	operators []hostOperatorEntry
	// aggregates is every registered host aggregate (extensibility.md §4.2.3); an index is its id.
	aggregates []hostAggEntry
	// ph caches the unavailable entries bindType makes for persisted identities the environment does
	// not provide (keyed by name, component and version). A pointer, so a database's view of the
	// registry with its own function definitions (snapshot.hostRegistry) shares it.
	ph *hostPlaceholders
	// kernels is every kernel registered by name (RegisterKernel, builtin-registration.md D12), in
	// registration order; kernelsByName indexes it.
	kernels       []*kernelEntry
	kernelsByName map[string]*kernelEntry
	// reserved is the reserved component's function and operator tier (reserved_tier.go): the
	// catalog rows registerBuiltins registers, the first tier resolution consults (D1). Shared by
	// every environment, never copied.
	reserved *reservedTier
	// fileBase is the id of the first function definition of a database's view of the registry
	// (snapshot.hostRegistry): ids below it are the environment's preloaded functions, ids from it
	// the file's definitions (funcdef.go). len(functions) on the environment's own registry.
	fileBase int
	// aggFileBase is fileBase for the aggregates: ids from it are the database's (opdef.go).
	aggFileBase int
	// componentOrder is the host components in the order of their first registrations, and
	// componentRank each one's place in it: the tiers of D1 (component_order.go).
	componentOrder []string
	componentRank  map[string]int
	// names indexes the functions and aggregates by name and the operators by symbol
	// (registry_index.go), built once the lists are final.
	names registryNames
}

// hostPlaceholders is the placeholder cache of a hostRegistry, under mu.
type hostPlaceholders struct {
	mu sync.Mutex
	m  map[string]*hostTypeEntry
}

// freezeHosts builds the frozen registry of an Environment from the builder: the host type entries
// are copied, and every signature type in the functions, casts, operators and opclasses is remapped
// to the copies, so later builder changes never reach a built Environment.
func (b *EnvironmentBuilder) freezeHosts() *hostRegistry {
	r := &hostRegistry{typesByName: make(map[string]*hostTypeEntry, len(b.types)), ph: &hostPlaceholders{}, reserved: b.reserved}
	r.indexComponents(b.componentOrder)
	remap := make(map[*hostTypeEntry]*hostTypeEntry, len(b.types))
	for _, e := range b.types {
		if e.preloaded() {
			// A built-in's entry is process-wide and immutable (builtin-registration.md §3.6 item 2).
			r.builtins = append(r.builtins, e)
			continue
		}
		c := e.clone()
		remap[e] = c
		r.types = append(r.types, c)
		r.typesByName[c.name] = c
	}
	sig := func(t hostSigType) hostSigType {
		// A preloaded type (uuid) is not a builder entry and stays as it is.
		if c, ok := remap[t.host]; ok {
			t.host = c
		}
		return t
	}
	freezeOps := func(ops []hostGistOp) []hostGistOp {
		out := slices.Clone(ops)
		for i := range out {
			out[i].right = remapSlot(out[i].right, sig)
		}
		return out
	}
	freezeGist := func(src *hostGistEntry) *hostGistEntry {
		if src == nil {
			return nil
		}
		g := *src
		g.ops = freezeOps(src.ops)
		return &g
	}
	for _, c := range r.types {
		c.gist = freezeGist(c.gist)
		if c.gin != nil {
			g := *c.gin
			g.ops = freezeOps(g.ops)
			c.gin = &g
		}
		for i, g := range c.namedGist {
			c.namedGist[i] = freezeGist(g)
		}
	}
	r.functions = make([]hostFuncEntry, len(b.functions))
	for i, f := range b.functions {
		f.argTypes = append([]hostSigType(nil), f.argTypes...)
		for j := range f.argTypes {
			f.argTypes[j] = sig(f.argTypes[j])
		}
		f.result = sig(f.result)
		if f.slots != nil {
			f.slots = append([]hostSlot(nil), f.slots...)
			for j := range f.slots {
				f.slots[j] = remapSlot(f.slots[j], sig)
			}
			f.rule.fixed = remapSlot(f.rule.fixed, sig)
			f.varElem = remapSlot(f.varElem, sig)
		}
		f.rebindDefaults()
		f.set = remapSetInfo(f.set, sig)
		f.static = f.staticCallInfo()
		r.functions[i] = f
	}
	for _, c := range b.casts {
		c.source, c.target = sig(c.source), sig(c.target)
		r.casts = append(r.casts, c)
	}
	r.indexCasts()
	r.kernelsByName = make(map[string]*kernelEntry, len(b.kernels))
	for _, k := range b.kernels {
		c := remapKernel(k, sig)
		r.kernels = append(r.kernels, c)
		r.kernelsByName[c.name] = c
	}
	r.fileBase = len(r.functions)
	for _, o := range b.operators {
		o.left, o.right = remapSlot(o.left, sig), remapSlot(o.right, sig)
		r.operators = append(r.operators, o)
	}
	r.aggregates = make([]hostAggEntry, len(b.aggregates))
	for i, a := range b.aggregates {
		a.argTypes = append([]hostSigType(nil), a.argTypes...)
		for j := range a.argTypes {
			a.argTypes[j] = sig(a.argTypes[j])
		}
		a.state, a.result = sig(a.state), sig(a.result)
		// A host-typed initial state carries the builder's entry; it is rebound to the copy.
		if a.hasInitial && a.initial.kind == ValHost && a.state.host != nil {
			a.initial = retagHost(a.initial, a.state.host)
		}
		r.aggregates[i] = a
	}
	r.aggFileBase = len(r.aggregates)
	r.indexNames()
	return r
}

// thawHosts fills a builder from a frozen registry (Environment.ToBuilder): the entries are copied
// back the same way, so the builder never mutates the Environment's.
func (b *EnvironmentBuilder) thawHosts(r *hostRegistry) {
	types := append(append([]*hostTypeEntry(nil), r.builtins...), r.types...)
	frozen := &EnvironmentBuilder{types: types, functions: r.functions[:r.fileBase], casts: r.casts, operators: r.operators, aggregates: r.aggregates, kernels: r.kernels}
	copied := frozen.freezeHosts()
	b.reserved = r.reserved
	b.componentOrder = append([]string(nil), r.componentOrder...)
	b.types = append(append([]*hostTypeEntry(nil), copied.builtins...), copied.types...)
	b.functions, b.casts, b.operators = copied.functions, copied.casts, copied.operators
	b.aggregates, b.kernels = copied.aggregates, copied.kernels
}

// resolveHostFunction validates a host function and resolves its type names (the registration half
// of EnvironmentBuilder.RegisterFunction): a negative cost is 22023, an unknown argument/result type
// name 42704, and a lane kernel over a type with no lane form 22023.
func (b *EnvironmentBuilder) resolveHostFunction(f *HostFunction) (hostFuncEntry, error) {
	if f.cost < 0 {
		return hostFuncEntry{}, newError(InvalidParameterValue, "host function "+f.name+": cost must be non-negative")
	}
	if f.perByte < 0 {
		return hostFuncEntry{}, newError(InvalidParameterValue, "host function "+f.name+": size cost must be non-negative")
	}
	if err := checkComponentID("host function", f.name, f.componentID); err != nil {
		return hostFuncEntry{}, err
	}
	// The signature: concrete scalar types, or a generic one (host_signature.go) with family,
	// polymorphic or container slots or a result rule.
	var sigEntry hostFuncEntry
	if err := b.resolveGenericSignature(setSignatureFunction(f), &sigEntry); err != nil {
		return hostFuncEntry{}, err
	}
	argTypes, result := sigEntry.argTypes, sigEntry.result
	var laneArgs []laneForm
	var laneResult laneForm
	if f.laneKernel != nil {
		var err error
		if laneArgs, laneResult, err = resolveLaneForms(f.name, argTypes, result); err != nil {
			return hostFuncEntry{}, err
		}
	}
	entry := hostFuncEntry{
		name:              f.name,
		argTypes:          argTypes,
		result:            result,
		slots:             sigEntry.slots,
		rule:              sigEntry.rule,
		volatility:        f.volatility,
		cost:              f.cost,
		traps:             f.traps,
		preservesEquality: f.preservesEquality,
		keepsInputs:       f.keepsInputs,
		strict:            f.strict,
		perByte:           f.perByte,
		componentID:       f.componentID,
		semanticVersion:   f.semanticVersion,
		kernel:            f.kernel,
		batchKernel:       f.batchKernel,
		laneKernel:        f.laneKernel,
		laneArgs:          laneArgs,
		laneResult:        laneResult,
	}
	if f.namesKernel {
		if err := resolveEngineKernel(f, &entry, b.seeding); err != nil {
			return hostFuncEntry{}, err
		}
		if f.prepare != nil {
			return hostFuncEntry{}, newError(InvalidParameterValue, "host function "+f.name+": a function naming an engine kernel cannot have a prepare hook")
		}
	}
	entry.prepare = f.prepare
	if err := resolveCallNotation(f, &entry); err != nil {
		return hostFuncEntry{}, err
	}
	// A set-returning function's output (host_srf.go).
	if err := b.resolveHostSet(f, &entry); err != nil {
		return hostFuncEntry{}, err
	}
	// A window function's kernel (host_window.go).
	if err := resolveHostWindow(f, &entry); err != nil {
		return hostFuncEntry{}, err
	}
	return entry, nil
}

// hasFunction reports whether any registered host function has this (exact) name — the
// resolve-time routing gate. nil-safe.
func (r *hostRegistry) hasFunction(name string) bool {
	if r == nil {
		return false
	}
	for _, id := range r.functionsNamed(name) {
		if r.functions[id].scalar() {
			return true
		}
	}
	return false
}

// hasSetFunction reports whether a registered set-returning host function has this name (a
// FROM-clause row source, host_srf.go). nil-safe.
func (r *hostRegistry) hasSetFunction(name string) bool {
	if r == nil {
		return false
	}
	for _, id := range r.functionsNamed(name) {
		if r.functions[id].set != nil {
			return true
		}
	}
	return false
}

// hasWindowFunction reports whether a registered host window function has this name (called only
// with OVER, host_window.go). nil-safe.
func (r *hostRegistry) hasWindowFunction(name string) bool {
	if r == nil {
		return false
	}
	for _, id := range r.functionsNamed(name) {
		if r.functions[id].window != nil {
			return true
		}
	}
	return false
}

// resolveDep finds the registered function a persisted dependency names: its name and signature, a
// generic function's slots by spelling (builtin-registration.md §7 step 7b). Reports false when none
// is registered. nil-safe.
func (r *hostRegistry) resolveDep(dep hostFuncDep) (int, bool) {
	if r == nil {
		return 0, false
	}
	for _, id := range r.functionsNamed(dep.Name) {
		if r.functions[id].scalar() && depSigMatches(dep, &r.functions[id]) {
			return id, true
		}
	}
	return 0, false
}

// takesCall reports whether a registered function of this name may take a call of n arguments: its
// parameter count, or fewer down to its defaults, or more into its variadic parameter
// (extensibility.md §4.2.7) — a host candidate of the argument-coercion pass
// (spec/design/arg-coercion.md §4.2). nil-safe.
func (r *hostRegistry) takesCall(name string, n int) bool {
	if r == nil {
		return false
	}
	for _, id := range r.functionsNamed(name) {
		if r.functions[id].scalar() && r.functions[id].takesArgCount(n) {
			return true
		}
	}
	return false
}

// functionResultCollatable reports whether a host function of this name and arity declares a
// collatable result (collation.md §1 "Function results": its call carries its arguments'
// collation). nil-safe.
func (r *hostRegistry) functionResultCollatable(name string, arity int) bool {
	if r == nil {
		return false
	}
	for _, id := range r.functionsNamed(name) {
		if f := &r.functions[id]; f.scalar() && f.takesArgCount(arity) && f.resultMayCollate() {
			return true
		}
	}
	return false
}

// resultMayCollate reports whether the function's result may be of a collatable type: a declared
// text result, or a generic one that may be text (a family, same-as or polymorphic element rule over
// a slot that admits text). Collation is derived over the parse tree, before resolution decides a
// generic call's result (collation.md §1).
func (f *hostFuncEntry) resultMayCollate() bool {
	if !f.generic() {
		return f.result.collatable()
	}
	switch f.rule.kind {
	case resultFixed:
		return f.rule.fixed.concreteScalar() && f.rule.fixed.sig.collatable()
	case resultSameAs:
		sl := f.slots[f.rule.arg]
		return sl.kind == slotAnyElement || sl.kind == slotAnyCompatible || sl.kind == slotAny || (sl.concreteScalar() && sl.sig.collatable())
	case resultPoly:
		return f.rule.poly == slotAnyElement || f.rule.poly == slotAnyCompatible
	}
	return false
}

// aggregateResultCollatable is functionResultCollatable for the host aggregates. nil-safe.
func (r *hostRegistry) aggregateResultCollatable(name string, arity int) bool {
	if r == nil {
		return false
	}
	for _, id := range r.aggregatesNamed(name) {
		if a := &r.aggregates[id]; len(a.argTypes) == arity && a.result.collatable() {
			return true
		}
	}
	return false
}

// operatorResultCollatable is functionResultCollatable for the host operators of a symbol. nil-safe.
func (r *hostRegistry) operatorResultCollatable(symbol string) bool {
	if r == nil {
		return false
	}
	for _, o := range r.operatorsFor(symbol) {
		if r.function(o.fn).result.collatable() {
			return true
		}
	}
	return false
}

// function returns the registered function at id (an index from resolveHost).
func (r *hostRegistry) function(id int) *hostFuncEntry { return &r.functions[id] }

// valueMatchesResult reports whether v is a valid value for declared scalar result type ty — used
// to check a host kernel's return against its declared result type, so a misbehaving host function
// cannot leak a wrong-typed value into jed's strict type system (defense of jed's own invariants —
// the host owns its consequences, CLAUDE.md §13, but jed's codecs/comparators must never see a type
// violation). NULL is always valid (a strict function may still return NULL for non-null args).
func valueMatchesResult(v Value, sig hostSigType) bool {
	if sig.host != nil && sig.host.inline && sig.host.scalar == scalarNone {
		// A scalarless string-valued built-in (json): a value of its inline kind.
		return v.kind == ValNull || v.kind == sig.host.valueKind
	}
	if sig.host != nil || v.kind == ValHost {
		return v.kind == ValNull || (v.kind == ValHost && sig.host != nil && v.hostType().name == sig.host.name)
	}
	ty := sig.scalar
	switch v.kind {
	case ValNull:
		return true
	case ValInt:
		return ty == scalarInt16 || ty == scalarInt32 || ty == scalarInt64
	case ValBool:
		return ty == scalarBool
	case ValFloat32:
		return ty == scalarFloat32
	case ValFloat64:
		return ty == scalarFloat64
	case ValText:
		return ty == scalarText
	case ValBpchar:
		return ty == scalarBpchar
	case ValDecimal:
		return ty == scalarDecimal
	default:
		// ValComposite / ValArray / ValRange / ValUnfetched: a host scalar function declares a
		// scalar result; a container/unfetched value never matches.
		return false
	}
}
