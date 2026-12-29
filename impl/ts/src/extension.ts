// Host extensions (spec/design/extensibility.md §4.2 / §5.1 / §7) — the injection seam a host
// application uses to register its own SCALAR FUNCTIONS OVER EXISTING TYPES. This is delivery step 3
// (extensibility.md §14): runtime host functions, registered on the EnvironmentBuilder
// (spec/design/environment.md §5), frozen in the built Environment, and resolved + evaluated through
// it by every database opened with that environment. Deliberately narrow
// (mirrors impl/rust/src/extension.rs and impl/go/extension.go):
//
//   - Functions only (no host types, no format bump).
//   - Ephemeral — reachable from ad-hoc queries while registered; NOT persisted (no DDL, no stored
//     index expression). The catalog-bound, versioned form is step 4.
//   - Strict by default — a NULL argument yields NULL without running the kernel (every argument is
//     still evaluated first). A function declared `strict: false` (PostgreSQL's CALLED ON NULL INPUT)
//     receives NULL arguments (builtin-registration.md §3.1 item 3).
//   - A call context — every kernel takes a HostContext first (host_context.ts,
//     builtin-registration.md §3.2 item 1, D4).
//   - Scalar signatures — (name, ScalarType[]) → ScalarType, matched exactly first, then through
//     the implicit argument-coercion pass (spec/design/arg-coercion.md §4.2). A built-in overload
//     always wins over a host one (§4.2).
//   - Batched kernels (§4.2.1) — every host function runs through ONE column-in → column-out batch
//     kernel ABI. A host registers a batch kernel (`batchKernel`), a lane kernel over typed columns
//     (`laneKernel`, §4.2.1 "Lane kernels", host_lane.ts) or a single-row kernel (`kernel`), which a
//     batch evaluation loops over. The executor prefetches a batch at the sites that hold a chunk of
//     rows and replays the row-at-a-time evaluation against it, so cost, error order, and results are
//     identical to batch-of-one by construction.
//
// `volatility` is read by the planner (folding, index admission, plan-time constants, batch
// prefetch); `traps` and `preservesEquality` by the safe-conjunct gate and body pushdown
// (planner.md §3.2, §3.5; builtin-registration.md §3.3 item 1). `cost` IS enforced: the declared static weight (cost.md §6 design (a)) is charged per
// call, plus a declared per-byte charge over the arguments' sizes (design (b), `sizeCost`), and a
// kernel may charge as it works through its context (design (c)). extensibility.md §10's cross-core declaration and its taint are design only, not built, so
// the API has no such declaration.

import { type EngineError, engineError } from "./errors.ts";
import { HostContext, sizeCharge } from "./host_context.ts";
import type { Meter } from "./cost.ts";
import {
  checkBuiltinNameKind,
  checkComponentId,
  type FuncKind,
  type HostAggEntry,
  hostKindConflict,
} from "./host_aggregate.ts";
import {
  type HostColumn,
  type HostSetInfo,
  type HostSetKernel,
  noResultRule,
  resolveHostSet,
  setSignatureResult,
} from "./host_srf.ts";
import { type HostWindowInfo, type HostWindowKernel, resolveHostWindow } from "./host_window.ts";
import { type CastEntry, CastIndex, lookupPreloadedCast } from "./cast_registry.ts";
import { isTextLike, type ScalarType, type Type } from "./types.ts";
import { Decimal } from "./decimal.ts";
import {
  type AggregateKernel,
  describeSlot,
  type EngineKernelFacts,
  type EngineKernelRow,
  engineKernelNamed,
  kernelNotOffered,
  resolveEngineKernel,
  slotAdmits,
} from "./engine_kernel.ts";
import { byteaValue, decimalValue, float64Value, type Value } from "./value.ts";
import { readHostJsonValue } from "./store.ts";
import {
  type HostLaneKernel,
  HostLaneError,
  HostLaneScratch,
  type LaneForm,
  laneOutHolds,
  laneResultValue,
  resolveLaneForms,
} from "./host_lane.ts";
import {
  BYTEA_HOST,
  UUID_HOST,
  type CastContext,
  type HostCastEntry,
  type HostOperatorEntry,
  type HostOperand,
  type HostSig,
  type HostTypeEntry,
  type HostLayout,
  type HostTypeRef,
  checkHostForm,
  hostLayoutName,
  placeholderEntry,
  retagHost,
  sameSig,
  sigIsHost,
  setNewHostContextHook,
  sigName,
  uuidHostValue,
} from "./host_type.ts";
import { resolveCallNotation } from "./host_call_form.ts";
import type { DefaultDef } from "./ast.ts";
import type { HostFuncDep } from "./catalog.ts";
import type { FuncDef } from "./funcdef.ts";
import type { KernelEntry } from "./kernel_registry.ts";
import { builtinTier, type ReservedTier } from "./reserved_tier.ts";
import { FILE_TIER_RANK } from "./component_order.ts";
import type { HostPrepare } from "./host_prepare.ts";
import { describeType, type HostCallInfo } from "./host_typeinfo.ts";
import { callEngineKernel, sigResolved } from "./host_resolve.ts";
import { type CallKindArgs, type ResolvedType, resolvedTypeEqual } from "./executor.ts";
import {
  depSigMatches,
  depTypesMatch,
  type HostResultRule,
  type HostSlot,
  NO_SIG,
  resolveGenericSignature,
  resultMayCollate,
  sameSignature,
} from "./host_signature.ts";

// A host type's session-reading input runs with a HostContext (host_type.ts readSessionInput).
setNewHostContextHook(() => new HostContext());

// A host function's planning volatility (PostgreSQL's notion). Recorded on registration; only
// "immutable" admits plan-time constant folding (planner.md §3.7) and an index-backing expression.
export type Volatility = "immutable" | "stable" | "volatile";

// A host scalar-function kernel: maps evaluated argument values to a result value, or throws an
// EngineError. `ctx` is the call's context (HostContext). A function is strict by default: it is never
// invoked with a NULL argument (the engine short-circuits NULL→NULL); a function declared
// `strict: false` receives NULL arguments as NULL values. `ctx` and `args` are valid only during the
// call: the engine reuses their storage, so the kernel must not keep them. A host-typed result is
// built with hostValue (by name); the engine binds it to the declared result type in place
// (host-types.md §3).
export type HostKernel = (ctx: HostContext, args: Value[]) => Value;

// A host BATCH kernel (extensibility.md §4.2.1) — the column-in → column-out ABI every host function
// is evaluated through. `ctx` is the call's context, one for the whole batch (HostContext). `args` is
// column-major: args[j][i] is argument j of row i; every column has the same length n ≥ 1. A strict
// function's columns hold no NULL (a row with a NULL argument is never sent); a function declared
// `strict: false` receives its NULL arguments as NULL values in the columns. The
// kernel pushes one result per row, in row order, to `out` (handed in empty). On a throw, out.length
// is the index of the failing row — the rows before it succeeded — so a batch raises for the same row
// a single-row call would. Must be the row-wise map of a scalar function: result i depends only on
// row i's arguments. A zero-argument kernel (no columns) is always handed exactly one row. `ctx`,
// `args`, its columns and `out` are valid only during the call: the engine reuses their storage, so
// the kernel must not keep them.
export type HostBatchKernel = (ctx: HostContext, args: Value[][], out: Value[]) => void;

// The error a batch call (HostFuncEntry.callBatch) ended with, for the row after the ones it answered.
// Boxed so a thrown undefined is still an error.
export type HostBatchFailure = { error: unknown };

// HostCallFrame is the reusable storage of one batch-of-one host call (extensibility.md §4.2.1 "The
// call path's floor"): the arguments, a batch kernel's one-row columns, its result buffer, a lane
// kernel's lanes, and the call's context (host_context.ts), rebound per call. A call takes a frame from its function's free list (HostFuncEntry.takeFrame), fills
// args, and the kernel call returns it — so a call allocates nothing once its function has a free
// frame. A call nested in another's arguments, or one held across an asynchronous argument, simply
// holds a different frame; a frame dropped by a throw is garbage, never reused. Frames hang off the function entry, never a
// plan node: JavaScript runs one evaluation at a time, and a frame is out of the free list for as long
// as a call holds it.
export class HostCallFrame {
  readonly args: Value[];
  readonly cols: Value[][];
  readonly out: Value[] = [];
  readonly lanes = new HostLaneScratch();
  readonly ctx = new HostContext();

  constructor(arity: number) {
    this.args = new Array<Value>(arity);
    this.cols = [];
    for (let i = 0; i < arity; i++) this.cols.push(new Array<Value>(1));
  }
}

// Whether coerceArg converts a value of a built-in declared type t.
function coercesValue(t: ScalarType, v: Value): boolean {
  return (t === "decimal" && v.kind === "int") || (t === "f64" && v.kind === "f32");
}

// The spec a host passes to EnvironmentBuilder.registerFunction. `argTypes`/`result` are canonical
// ScalarType names ("i64", "text", …) or the names of registered host types (host-types.md §2). Optional fields default to safe values (Volatile,
// unit cost) — matching Rust/Go so a function registered identically on every core
// accrues the same cost.
export interface HostFunctionSpec {
  name: string;
  argTypes: string[];
  result: string;
  // Exactly ONE of `kernel` (a single-row kernel), `batchKernel` (a column-in → column-out batch
  // kernel, §4.2.1), `laneKernel` (a batch kernel over typed columns, §4.2.1 "Lane kernels") or
  // `engineKernel` (below) must be given; any callback shape serves every evaluation. Every argument
  // and the result of a lane kernel must be of a type with a lane form (see Lane); one over an
  // interval, numeric or jsonb is refused (22023).
  kernel?: HostKernel;
  batchKernel?: HostBatchKernel;
  laneKernel?: HostLaneKernel;
  volatility?: Volatility;
  cost?: bigint;
  // Whether the function may raise an error (default true). `traps: false` asserts that the kernel
  // raises nothing for any argument values of its declared types, so the planner may evaluate a call
  // of it on rows the query as written would not reach: a WHERE or ON conjunct over it may move into
  // one relation's scan or into a derived table's body, as a conjunct over a built-in function that
  // cannot fail does. A volatile function is never moved, whatever it declares. The declaration also
  // covers the function's use as a registered cast or operator. jed trusts it: a function declared
  // `traps: false` that raises may raise an error the query as written avoids.
  traps?: boolean;
  // Whether equal arguments always give equal results (default false). Equal means equal by the
  // argument and result types' own equality, so a function that renders 1.5 and 1.50 differently
  // does not preserve it. With `traps: false`, it lets a conjunct over the function move into the
  // body of a grouped, DISTINCT, windowed or set-operation query, where a function that can separate
  // equal values could split rows that should match; it is read only together with `traps: false`.
  // jed trusts it as declared.
  preservesEquality?: boolean;
  // Whether, as an aggregate's transition function (CREATE AGGREGATE … SFUNC), the state the function
  // returns retains the row's arguments (default false). An aggregate over such a transition charges
  // each added row's arguments to query memory, as array_agg's retained inputs are
  // (builtin-registration.md §3.4 item 3). A function naming an engine kernel takes the kernel's
  // value; declaring a different one fails with 22023.
  keepsInputs?: boolean;
  // The COMPONENT IDENTITY (extensibility.md §7, delivery step 4) — a stable string the host chooses
  // (e.g. "com.example.geo/geo_hash") that names this function's *implementation* independently of its
  // SQL name. undefined (the default) is fine for an ad-hoc-query-only function; it is REQUIRED to use
  // the function in a PERSISTED index expression (§8.1), where it + semanticVersion form the resolved
  // dependency the file records and re-checks on reopen. Two registrations of the same SQL
  // name+signature but a different componentId are different implementations (a mismatch on reopen
  // makes a dependent index unusable, never a silent stale-key read). The empty identity is reserved
  // for jed's own registrations: registering it fails with 22023.
  componentId?: string;
  // The SEMANTIC VERSION (extensibility.md §7) — bump it whenever a change to the function's results
  // would invalidate values/keys derived from it (a changed formula, a bug fix). A dependent index
  // persists the version it was built against; a mismatch on reopen forces a rebuild (the index is
  // unusable meanwhile), never a silent stale-key read. Default 0.
  semanticVersion?: number;
  // Whether the function is strict (default true): PostgreSQL's RETURNS NULL ON NULL INPUT, which
  // returns NULL for a NULL argument without calling the kernel. `strict: false` is CALLED ON NULL
  // INPUT: the kernel receives NULL arguments (a lane kernel the class's zero and a NULL mask, see
  // HostLaneKernel) and decides the result. A registered cast never calls its function for a NULL
  // value, whatever it declares: a NULL casts to NULL.
  strict?: boolean;
  // The name of an ENGINE KERNEL (extensibility.md §4.2.5; listed by engineKernels) — code compiled
  // into jed, such as "int64_add" or "text_upper" — in place of kernel, batchKernel or laneKernel. The
  // call is evaluated exactly as the built-in that uses the kernel: `{ name: "money_add", argTypes:
  // ["money", "money"], result: "money", engineKernel: "int64_add" }` adds two values of an
  // int64-class host type as `i64 + i64` adds, at the same cost, and raises money's own out-of-range
  // error on overflow. The function's volatility, strictness and planner facts are the kernel's; the
  // spec may restate one, but a declared fact that differs from the kernel's, weaker or stronger
  // (volatility "stable" on an immutable kernel, `traps: false` on one that can fail), fails
  // registration with 22023, as it does when an argument or the result type does not meet the
  // kernel's contract, the argument count differs from the kernel's, or the spec declares `cost` or
  // `sizeCost` — the kernel charges its own. An unknown kernel name (the empty one included) fails with 42883. A
  // function naming a kernel may back a registered cast, whose per-value calls run the kernel's node.
  engineKernel?: string;
  // A cost that scales with the size of the arguments (default 0n, none): each call also charges
  // sizeCost units for every byte of its arguments' values — a text's UTF-8 bytes, a bytea's or a host
  // type's body bytes, nothing for a fixed-width value or a NULL — as jed's own kernels charge their
  // input. The charge is made once the arguments are evaluated and is checked against the cost
  // ceiling before the kernel runs. A negative value fails at registration with 22023. A kernel can
  // also charge as it works, through HostContext.charge.
  sizeCost?: bigint;
  // The function's parameter names, one per parameter in order (default none): a call may then pass
  // arguments by name in PostgreSQL's named notation, f(a => 1, b => 2), or mix positional and named
  // arguments, f(1, b => 2), positional ones first. A name is matched exactly against the call's
  // (case-folded) identifier, so a name callable unquoted is lower case. An empty name leaves its
  // parameter unnamed: it can be passed by position only. A different number of names than
  // parameters, or one name twice, fails registration with 42P13.
  paramNames?: string[];
  // Default values for the last defaults.length parameters (default none): a call may omit those
  // arguments, trailing positional ones or named ones, and the kernel receives the default in their
  // place. defaults[i] is the default of parameter argTypes.length - defaults.length + i, so only
  // trailing parameters have defaults, as PostgreSQL requires. A default is a constant of its
  // parameter's type (a NULL value is that type's NULL); one of another type fails registration with
  // 42804, more defaults than parameters with 42P13, and a default for a family or polymorphic
  // parameter, whose type only a call decides, with 0A000. When two functions of a name both match a
  // call through defaults, the call is ambiguous (42725), as in PostgreSQL.
  defaults?: Value[];
  // Whether the last parameter is VARIADIC (default false), as PostgreSQL's VARIADIC: the parameter
  // is an array (T[], anyarray or anycompatiblearray), and a call passes it either as one or more
  // trailing arguments of its element type, which the engine collects into an array of their bound
  // element type — f(1, 2, 3) — or, with the VARIADIC keyword before the last argument, as an array
  // directly — f(VARIADIC ARRAY[1, 2, 3]). The parameter may instead be "any" (VARIADIC "any"): a call
  // passes one or more trailing arguments, each to the kernel as its own argument of its own type,
  // unconverted (HostContext.argType), or with the keyword one array, which HostContext.variadic
  // reports. A VARIADIC parameter that is neither, or a function with no parameter, fails
  // registration with 42P13. A call in named notation does not reach a variadic function.
  variadic?: boolean;
  // A prepare hook (default none): PostgreSQL's fn_extra, made deterministic. The hook runs once when
  // a call of the function is resolved — once per statement execution — with the call's resolved
  // types and the arguments it passes as constants (HostContext.constArg; a column, an expression or
  // a bind parameter is absent), and the value it returns is what every kernel call of that call
  // reads through HostContext.prepared: a pattern compiled once instead of per row, a parsed path, a
  // resolved zone. Kernels must not modify it.
  //
  // The hook is part of the function: it must be a deterministic function of the call's types and
  // constants and must not keep ctx. It may charge the statement's meter through ctx (counted as it
  // runs, and charged to the statement once, when the call is first evaluated; a call never
  // evaluated charges nothing) and read the session time zone and the input collation as the
  // function's volatility permits. It cannot reserve scalar bytes or read the transaction clock or
  // the random source (0A000): those belong where the statement's evaluation reaches the call. An
  // error it throws is not raised at resolve: it is the call's error where execution first reaches
  // the call, so a call no row reaches raises nothing, as a constant-pattern error does in
  // PostgreSQL. A function naming an engine kernel cannot have a prepare hook (22023), nor can one
  // that backs a registered cast (0A000).
  prepare?: HostPrepare;
  // A SET-RETURNING function's kernel (host_srf.ts; extensibility.md §4.2.9), in place of kernel,
  // batchKernel, laneKernel or engineKernel: PostgreSQL's RETURNS SETOF result. A call is a
  // FROM-clause row source of one column of type result, whose rows the kernel's stream returns; the
  // column is named by the table alias, else the function name. result may be a polymorphic
  // pseudo-type, decided by the call as for a scalar function, or "record": the call then declares
  // its columns with a column-definition list, FROM f(…) AS t(a int, b text), and each row holds one
  // value per declared column. The function starts as a scalar one does — volatile, strict, cost 1
  // — and with a row estimate of 1000 (rows). The cost is charged for every row the stream returns,
  // besides the generated_row every set-returning function charges per row. A set-returning function
  // is called only in FROM: a call in an expression fails with SQLSTATE 42883, as a built-in
  // set-returning function's does.
  setKernel?: HostSetKernel;
  // A set-returning function's named output columns, PostgreSQL's RETURNS TABLE(name type, …) (the
  // result is then not read; "record" by convention): each row holds one value per column, in
  // order. A one-column function's column keeps its name under a table alias, as in PostgreSQL. A
  // column's type is one concrete type (no family or polymorphic pseudo-type, 0A000); an empty,
  // missing or repeated column name fails registration with SQLSTATE 42P13.
  columns?: HostColumn[];
  // A set-returning function's row estimate, PostgreSQL's ROWS n (default 1000n): the number of rows
  // the planner assumes a call returns. It must be positive (SQLSTATE 22023 at registration);
  // declaring it on a function that does not return a set fails with 22023.
  rows?: bigint;
  // A WINDOW function's kernel (host_window.ts; extensibility.md §4.2.10), in place of the other
  // kernels: PostgreSQL's CREATE FUNCTION … WINDOW. A call f(args) OVER (…) computes each row's value
  // with it, reading the arguments through its HostWindow. It is called only with OVER: without one
  // it fails with SQLSTATE 42809, as a built-in window function does. It starts as a scalar function
  // does — volatile, cost 1 (charged per row) — and not frame-sensitive. Its strictness is recorded
  // but has no effect, as in PostgreSQL. Named parameters, defaults and VARIADIC work as for a scalar
  // function; a prepare hook or a size-scaled cost fails registration with SQLSTATE 0A000.
  windowKernel?: HostWindowKernel;
  // Whether a window function's value depends on the current row's frame (default false). Only a
  // frame-sensitive function reads its frame (HostWindow.argInFrame, frameBounds; SQLSTATE 0A000
  // otherwise); for any other the frame clause is ignored, as PostgreSQL's row_number ignores it.
  // Declaring it on a function that is not a window function fails registration with SQLSTATE 22023.
  frameSensitive?: boolean;
}

// CallNotation is a registered function's call notation (builtin-registration.md §3.1 item 4,
// extensibility.md §4.2.7; host_call_form.ts): its parameter names (null: none), the defaults of its
// trailing parameters (validated against their types at registration), and whether its last
// parameter collects trailing arguments (variadic; varElem is its element slot). variadicAny marks a
// VARIADIC "any" last parameter (extensibility.md §4.2.8): a spread passes each trailing argument as
// its own kernel argument, of its own type, not collected in an array.
export type CallNotation = {
  paramNames: readonly string[] | null;
  defaults: readonly Value[];
  variadic: boolean;
  varElem: HostSlot | null;
  variadicAny: boolean;
};

// NO_NOTATION is the call notation of a function declaring none.
export const NO_NOTATION: CallNotation = {
  paramNames: null,
  defaults: [],
  variadic: false,
  varElem: null,
  variadicAny: false,
};

// A registered host function (the internal, defaults-resolved form).
export class HostFuncEntry {
  readonly name: string;
  readonly argTypes: HostSig[];
  readonly result: HostSig;
  readonly volatility: Volatility;
  readonly cost: bigint;
  // The declared planner facts (HostFunctionSpec.traps / preservesEquality; functions.md §15,
  // builtin-registration.md D2), read through hostTrapClass.
  readonly traps: boolean;
  readonly preservesEquality: boolean;
  // keepsInputs is the declared transition fact (HostFunctionSpec.keepsInputs, a kernel's, an engine
  // kernel's keeps_inputs), read when the function is an aggregate's transition.
  keepsInputs: boolean;
  // HostFunctionSpec.strict and sizeCost, resolved (default true and 0n).
  readonly strict: boolean;
  readonly perByte: bigint;
  // The host's stable component identity at registration, or null for an ad-hoc-query-only function
  // (extensibility.md §7, step 4). Required to back a persisted index (§8.1).
  readonly componentId: string | null;
  // The host's semantic version at registration (extensibility.md §7). Default 0.
  readonly semanticVersion: number;
  // component is the extension-level component the function was registered in, its D1 tier
  // (EnvironmentBuilder.component, component_order.ts); distinct from componentId.
  component = "";
  // The engine kernel the function names (HostFunctionSpec.engineKernel), or null: its calls bind to
  // the built-in node that runs it (hostCallNode), never to a callback path.
  readonly ekernel: EngineKernelRow | null;
  // aggKernel is, on a generic aggregate's signature entry (an aggregate naming an engine aggregate
  // kernel), that kernel as a call binds it: it decides a polymorphic result over the call
  // (host_signature.ts genericResult). null otherwise.
  aggKernel: AggregateKernel | null = null;
  // castKernel marks the unnamed entry backing a cast computed directly by an engine kernel
  // (HostCastSpec.engineKernel, newKernelCastFunction): no SQL call reaches it, and a persisted
  // expression records no dependency on it.
  castKernel = false;
  // The kernel the host registered — exactly one is set (§4.2.1), or none for a function naming an
  // engine kernel: a single-row kernel is looped over a batch, and a batch or lane kernel is handed a
  // one-row batch for a lone call.
  private readonly kernel: HostKernel | null;
  private readonly batchKernel: HostBatchKernel | null;
  private readonly laneKernel: HostLaneKernel | null;
  // A lane kernel's lane forms, one per argument and the result, fixed at registration
  // (extensibility.md §4.2.1 "Lane kernels"); null otherwise.
  readonly laneForms: { args: LaneForm[]; result: LaneForm } | null;
  private readonly spec: HostFunctionSpec;
  // Whether any declared argument type may need coerceArg (a host, decimal, f64 or uuid parameter of
  // a kernel other than a lane kernel).
  private readonly coerces: boolean;
  // The free batch-of-one call frames (HostCallFrame) of the function's arity, and of the other
  // argument counts a VARIADIC "any" spread passes (by count, made on first use).
  private readonly frames: HostCallFrame[] = [];
  private spreadFrames: Map<number, HostCallFrame[]> | null = null;
  // slots and rule are a generic function's signature (host_signature.ts, extensibility.md §4.2.6): a
  // family, polymorphic or container slot, or a result rule. null for a function of concrete scalar
  // types, whose argTypes and result then say everything; for a generic one argTypes and result hold
  // the concrete scalar slots and NO_SIG elsewhere, and a call's node carries the types its binding
  // decided.
  readonly slots: HostSlot[] | null;
  readonly rule: HostResultRule | null;
  // The call notation (CallNotation, extensibility.md §4.2.7; host_call_form.ts).
  readonly notation: CallNotation;
  readonly paramNames: readonly string[] | null;
  readonly defaults: readonly Value[];
  readonly variadic: boolean;
  readonly varElem: HostSlot | null;
  readonly variadicAny: boolean;
  // The prepare hook (HostFunctionSpec.prepare), or null.
  readonly prepare: HostPrepare | null;
  // A concrete function's declared types as its calls' kernels read them (HostContext.argType),
  // shared by every call without types or prepared state of its own; null for a generic function.
  readonly staticInfo: HostCallInfo | null;
  // def is the database's function definition this entry binds (funcdef.ts), null for a preloaded
  // function; defaultExprs are its trailing parameters' DEFAULT expressions, which a call that omits
  // them evaluates (defaults then holds placeholders of the same count).
  def: FuncDef | null = null;
  defaultExprs: readonly DefaultDef[] | null = null;
  // unavailable says why a definition's kernel cannot run (not registered, another version): its
  // kernel then fails every call with XX002 (builtin-registration.md D12 item 3).
  unavailable: string | null = null;
  // set is a set-returning function's row producer and declared output (host_srf.ts), null for a
  // scalar function: a set function is called only as a FROM-clause row source, never as a value.
  set: HostSetInfo | null = null;
  // window is a window function's kernel and frame sensitivity (host_window.ts), null for any other
  // function: a window function is called only with OVER, never as a value.
  window: HostWindowInfo | null = null;

  // scalar reports a scalar function: neither set-returning nor a window function (D10's kinds).
  scalar(): boolean {
    return this.set === null && this.window === null;
  }

  // funcKind is the entry's registration kind (builtin-registration.md D10).
  funcKind(): FuncKind {
    if (this.set !== null) return "setReturning";
    if (this.window !== null) return "window";
    return "scalar";
  }

  // withSigs is this entry with its signature types re-pointed (freezing / thawing a registry's host
  // type entries), or (host_call_form.ts) with its slots and result rule in a call's order.
  withSigs(
    argTypes: HostSig[],
    result: HostSig,
    slots: HostSlot[] | null = this.slots,
    rule: HostResultRule | null = this.rule,
    notation: CallNotation = this.notation,
  ): HostFuncEntry {
    const e = new HostFuncEntry(
      this.name,
      this.spec,
      argTypes,
      result,
      this.cost,
      this.kernel,
      this.batchKernel,
      this.laneKernel,
      this.laneForms,
      this.kfacts,
      slots,
      rule,
      notation,
    );
    e.castKernel = this.castKernel;
    e.aggKernel = this.aggKernel;
    e.component = this.component;
    e.def = this.def;
    e.defaultExprs = this.defaultExprs;
    e.unavailable = this.unavailable;
    e.set = this.set;
    e.window = this.window;
    return e;
  }

  // takesArgCount reports whether a call of n positional arguments may reach the function: its
  // parameter count, fewer down to the defaults, or, for a variadic function, more.
  takesArgCount(n: number): boolean {
    const arity = this.argTypes.length;
    return (
      n === arity ||
      (n < arity && n + this.defaults.length >= arity) ||
      (this.variadic && n >= arity)
    );
  }

  // generic reports a function whose signature uses a family, polymorphic or container slot or a
  // result rule (host_signature.ts).
  generic(): boolean {
    return this.slots !== null;
  }

  // The facts a function naming an engine kernel resolved to (resolveEngineKernel), or null.
  private readonly kfacts: EngineKernelFacts | null;

  constructor(
    name: string,
    spec: HostFunctionSpec,
    argTypes: HostSig[],
    result: HostSig,
    cost: bigint,
    kernel: HostKernel | null,
    batchKernel: HostBatchKernel | null,
    laneKernel: HostLaneKernel | null = null,
    laneForms: { args: LaneForm[]; result: LaneForm } | null = null,
    kfacts: EngineKernelFacts | null = null,
    slots: HostSlot[] | null = null,
    rule: HostResultRule | null = null,
    notation: CallNotation = NO_NOTATION,
  ) {
    this.name = name;
    this.slots = slots;
    this.rule = rule;
    this.notation = notation;
    this.paramNames = notation.paramNames;
    this.defaults = notation.defaults;
    this.variadic = notation.variadic;
    this.varElem = notation.varElem;
    this.variadicAny = notation.variadicAny;
    this.prepare = spec.prepare ?? null;
    this.spec = spec;
    this.argTypes = argTypes;
    this.result = result;
    this.kfacts = kfacts;
    this.ekernel = kfacts?.kernel ?? null;
    if (kfacts !== null) {
      // A function naming an engine kernel takes the facts resolveEngineKernel settled and charges
      // the kernel's own cost (builtin-registration.md D2, D3).
      this.volatility = kfacts.volatility;
      this.traps = kfacts.traps;
      this.preservesEquality = kfacts.preservesEquality;
      this.strict = kfacts.strict;
      this.keepsInputs = kfacts.keepsInputs;
      this.perByte = 0n;
    } else {
      this.volatility = spec.volatility ?? "volatile";
      this.traps = spec.traps ?? true;
      this.preservesEquality = spec.preservesEquality ?? false;
      this.strict = spec.strict ?? true;
      this.keepsInputs = spec.keepsInputs ?? false;
      this.perByte = spec.sizeCost ?? 0n;
    }
    this.cost = cost;
    this.staticInfo =
      slots === null
        ? {
            args: argTypes.map((t) => describeType(sigResolved(t))),
            result: describeType(sigResolved(result)),
            variadic: false,
            prep: null,
          }
        : null;
    this.componentId = spec.componentId ?? null;
    this.semanticVersion = spec.semanticVersion ?? 0;
    this.kernel = kernel;
    this.batchKernel = batchKernel;
    this.laneKernel = laneKernel;
    this.laneForms = laneForms;
    // A lane reads every value an argument of its slot's class can hold as the class carries it (an
    // f32 into a float64 lane, a host value under any entry, a uuid in either form), so a lane kernel's
    // arguments need no conversion.
    this.coerces =
      laneKernel === null && argTypes.some((t) => sigIsHost(t) || t === "decimal" || t === "f64");
  }

  // Whether the executor may prefetch this function's results in a batch ahead of the row-at-a-time
  // replay (§4.2.1): a batch or lane kernel (a single-row kernel is looped per row anyway, so
  // prefetching it would only add work and speculative calls) of any rung but "volatile", whose call
  // set must stay exactly the scalar one.
  batchable(): boolean {
    return (
      (this.batchKernel !== null || this.laneKernel !== null) && this.volatility !== "volatile"
    );
  }

  // takeFrame hands out reusable storage for one batch-of-one call (HostCallFrame): a free frame of
  // this function's, or a new one when every frame is in use (a call of this function nested in
  // another's arguments, or one held across an asynchronous argument). n is the call's argument
  // count: the function's arity, or a VARIADIC "any" spread's.
  takeFrame(n: number = this.argTypes.length): HostCallFrame {
    return this.freeFrames(n).pop() ?? new HostCallFrame(n);
  }

  // freeFrames is the free list of frames of n arguments.
  private freeFrames(n: number): HostCallFrame[] {
    if (n === this.argTypes.length) return this.frames;
    this.spreadFrames ??= new Map();
    let fs = this.spreadFrames.get(n);
    if (fs === undefined) {
      fs = [];
      this.spreadFrames.set(n, fs);
    }
    return fs;
  }

  // The environment owns the free list. Drop the session reference before returning a frame.
  releaseFrame(frame: HostCallFrame): void {
    frame.ctx.releaseSession();
    this.freeFrames(frame.args.length).push(frame);
  }

  // callFrame calls the kernel for ONE row — the batch-of-one path of every site that does not
  // prefetch — whose arguments (one per parameter, non-NULL unless the function is non-strict) fill
  // frame.args, under frame.ctx, bound by the caller, and returns the frame to the free list. A
  // single-row kernel's throw propagates unchanged (the frame is then dropped); a batch kernel is
  // handed a one-row batch built in the frame, and a lane kernel one-row lanes, held to the same shape
  // rules as callBatch. A context method's failure the kernel did not let propagate fails the call.
  // argTypes are the call's argument types the values convert to: the declared ones, or for a generic
  // function the per-call types its binding decided (host_signature.ts).
  callFrame(frame: HostCallFrame, argTypes: readonly HostSig[] = this.argTypes): Value {
    const args = frame.args;
    if (argTypes !== this.argTypes) {
      for (let i = 0; i < args.length; i++) args[i] = coerceSigArg(argTypes[i]!, args[i]!);
    } else if (this.coerces) {
      for (let i = 0; i < args.length; i++) args[i] = this.coerceArg(i, args[i]!);
    }
    let out: Value;
    const ctx = frame.ctx;
    if (this.ekernel !== null) {
      // A cast's per-value call of a function naming an engine kernel runs the kernel's node.
      out = callEngineKernel(this, ctx, args);
    } else if (this.kernel !== null) {
      out = this.kernel(ctx, args);
      ctx.throwUnreported();
    } else {
      const cols = frame.cols;
      for (let i = 0; i < args.length; i++) cols[i]![0] = args[i]!;
      const results = frame.out;
      results.length = 0;
      const failure = this.runBatch(ctx, cols, 1, results, frame.lanes);
      if (failure !== null) throw failure.error;
      out = results[0]!;
      results.length = 0;
    }
    this.releaseFrame(frame);
    return out;
  }

  // sizeCharge is this function's size-scaled argument charge for one call over args (0n when it
  // declares none).
  sizeCharge(args: readonly Value[]): bigint {
    return this.perByte === 0n ? 0n : sizeCharge(this.perByte, args);
  }

  // chargeSize charges this function's size-scaled argument charge for one call and guards (nothing
  // for a function without one).
  chargeSize(m: Meter, args: readonly Value[]): void {
    if (this.perByte === 0n) return;
    m.charge(sizeCharge(this.perByte, args));
    m.guard();
  }

  // Run the kernel over `args` (column-major, n ≥ 1 rows, no NULLs unless the function is non-strict)
  // under ctx, bound by the caller — a speculative prefetch's when n > 1 (whose abandonment the caller
  // checks), a one-row call's otherwise, where a context method's failure the kernel did not let
  // propagate fails the row — pushing to `out` (the caller's
  // reusable result storage, handed in empty) the results of the leading rows the kernel answered,
  // and return null when it answered all n, else the error of row out.length (every later row was
  // never computed). Enforces the ABI shape (§4.2.1, all 22000): a normal return with too few results
  // fails at the first unanswered row; too many results, or a throw after answering every row, fails
  // at the first row (out is emptied). Results are NOT type-checked here — the replay does that per
  // row, so a type error surfaces at its own row. A lane kernel runs through `lanes`, the caller's
  // reusable lane storage (runLanes). argTypes are the call's argument types (callFrame).
  callBatch(
    ctx: HostContext,
    args: Value[][],
    n: number,
    out: Value[],
    lanes: HostLaneScratch,
    argTypes: readonly HostSig[] = this.argTypes,
  ): HostBatchFailure | null {
    if (argTypes !== this.argTypes) {
      args = args.map((col, i) => col.map((v) => coerceSigArg(argTypes[i]!, v)));
    } else if (this.coerces && this.needsCoercion(args)) {
      args = args.map((col, i) => col.map((v) => this.coerceArg(i, v)));
    }
    return this.runBatch(ctx, args, n, out, lanes);
  }

  // runBatch is callBatch over arguments already of the declared types.
  private runBatch(
    ctx: HostContext,
    args: Value[][],
    n: number,
    out: Value[],
    lanes: HostLaneScratch,
  ): HostBatchFailure | null {
    if (this.laneKernel !== null) {
      lanes.lanes(this.laneForms!.args, args);
      return this.runLanes(ctx, n, out, lanes);
    }
    let failed = false;
    let err: unknown;
    try {
      if (this.batchKernel !== null) {
        this.batchKernel(ctx, args, out);
      } else {
        const k = this.kernel!;
        for (let i = 0; i < n; i++)
          out.push(
            k(
              ctx,
              args.map((col) => col[i]!),
            ),
          );
      }
    } catch (e) {
      failed = true;
      err = e;
    }
    if (!failed) {
      const unreported = ctx.unreported();
      if (unreported !== null) {
        out.length = 0;
        failed = true;
        err = unreported.error;
      }
    }
    const got = out.length;
    if (got > n || (got === n && failed)) {
      out.length = 0;
      return { error: this.shapeError(n, got) };
    }
    if (got < n) return { error: failed ? err : this.shapeError(n, got) };
    return null;
  }

  // runLanes runs the lane kernel over filled lanes (n ≥ 1 rows, already coerced; a NULL row
  // of a non-strict function's argument is its lane's zero, marked in the lane's NULL mask) under ctx
  // through ls's reusable lanes, and pushes the results to out with runBatch's prefix meaning: every
  // row on success; the rows before a HostLaneError's row, failing with its cause; none on any other
  // throw, which fails at the batch's first row. A row outside [0, n), or an output lane the kernel
  // shortened, breaks the shape: 22000 at the first row, as runBatch's shape error.
  runLanes(
    ctx: HostContext,
    n: number,
    out: Value[],
    ls: HostLaneScratch,
  ): HostBatchFailure | null {
    const forms = this.laneForms!;
    const lo = ls.out(forms.result, n);
    let answered = n;
    let failure: HostBatchFailure | null = null;
    try {
      this.laneKernel!(ctx, ls.args, lo, ls.nulls);
      failure = ctx.unreported();
      if (failure !== null) answered = 0;
    } catch (e) {
      answered = 0;
      failure = { error: e };
      if (e instanceof HostLaneError) {
        const row = e.row;
        if (!Number.isInteger(row) || row < 0 || row >= n || e.cause === undefined) {
          return {
            error: engineError(
              "data_exception",
              `host function ${this.name} reported a failure at row ${row} of a batch of ${n} rows`,
            ),
          };
        }
        answered = row;
        failure = { error: e.cause };
      }
    }
    if (
      !laneOutHolds(forms.result, lo, answered) ||
      (ArrayBuffer.isView(lo) && lo.length < answered)
    ) {
      return {
        error: engineError(
          "data_exception",
          `host function ${this.name} replaced its output lane with a shorter one`,
        ),
      };
    }
    if (ls.numeric && ArrayBuffer.isView(lo)) {
      ls.numeric.values = lo;
      ls.numeric.answered = answered;
      return failure;
    }
    for (let i = 0; i < answered; i++) {
      let v: Value | null;
      try {
        v = laneResultValue(forms.result, this.result, lo, i);
      } catch (e) {
        // A text-family row that is not valid UTF-8 (22021) fails at its row, the rows before it
        // standing (extensibility.md §4.2.1 "The output").
        return { error: e };
      }
      if (v === null) {
        out.length = 0;
        return { error: resultTypeError(this.result) };
      }
      out.push(v);
    }
    return failure;
  }

  // Convert an argument the coercion pass admitted to this function's declared type
  // (spec/design/arg-coercion.md §4): an integer for a decimal parameter at scale 0, an f32 for an
  // f64 one. Integer widths share one value form, so integer widening needs nothing. The kernel
  // only ever sees values of its declared types.
  private coerceArg(i: number, v: Value): Value {
    return coerceSigArg(this.argTypes[i]!, v);
  }

  // Whether any column of a batch holds a value coerceArg converts.
  private needsCoercion(args: Value[][]): boolean {
    for (let i = 0; i < args.length; i++) {
      const t = this.argTypes[i]!;
      for (const v of args[i]!) {
        if (
          sigIsHost(t) ? v.kind === "host" && (v.entry !== t || t.preloaded()) : coercesValue(t, v)
        )
          return true;
      }
    }
    return false;
  }

  private shapeError(n: number, got: number): EngineError {
    return engineError(
      "data_exception",
      `host function ${this.name} returned ${got} results for a batch of ${n} rows`,
    );
  }
}

// coerceSigArg converts v to declared type t as a host function's argument is converted — shared by
// host functions and host aggregates (extensibility.md §4.2.3).
export function coerceSigArg(t: HostOperand, v: Value): Value {
  if (sigIsHost(t)) {
    if (t.preloaded()) {
      // A uuid or bytea argument (a preloaded type with no scalar member, builtin-registration.md
      // §3.6 item 5) reaches the kernel in the API's form (host-types.md §2.2).
      if (v.kind !== "host") return v;
      return t === UUID_HOST ? { kind: "uuid", bytes: v.body! } : { kind: "bytea", bytes: v.body! };
    }
    // A host argument is bound to the declared type (an implicit cast's result carries its own).
    if (v.kind === "host" && v.entry !== t) return retagHost(v, t);
    return v;
  }
  if (t === "decimal" && v.kind === "int") return decimalValue(Decimal.fromBigInt(v.int));
  if (t === "f64" && v.kind === "f32") return float64Value(v.value);
  return v;
}

// newHostFunction validates a host scalar-function registration against the functions already
// registered (`existing`) and returns its defaults-resolved entry — the check behind
// EnvironmentBuilder.registerFunction (spec/design/environment.md §5). Throws on a negative cost, an
// empty component identity (reserved for jed's own registrations) or not exactly one of kernel /
// batchKernel / laneKernel (22023), an unknown argument/result type (42704), a lane kernel over a
// type with no lane form (22023), or a second function with an identical (name, argTypes) signature
// or a name conflicting with another kind (42723, D10). A host may overload a name across argument types, a
// built-in function's name included (§4.2). A signature that shadows a built-in is accepted but never
// reached (built-ins win). seeding marks jed's own registrations (reserved_functions.ts), which may
// name a kernel not offered to a host; engineSet one of them returning a set whose rows the
// set-returning engine kernel spec names produces (reserved_set_functions.ts, builtin-registration.md
// §7 step 6c item 4): a SETOF registration, or, with columns, a TABLE one, as a host's setKernel is.
export function newHostFunction(
  existing: readonly HostFuncEntry[],
  types: readonly HostTypeEntry[],
  spec: HostFunctionSpec,
  aggregates: readonly HostAggEntry[],
  reserved: ReservedTier,
  seeding = false,
  engineSet = false,
): HostFuncEntry {
  const name = spec.name; // exact — host-API names are verbatim (grammar.md §3)
  const cost = spec.cost ?? 1n;
  if (cost < 0n)
    throw engineError(
      "invalid_parameter_value",
      `host function ${name}: cost must be non-negative`,
    );
  if ((spec.sizeCost ?? 0n) < 0n)
    throw engineError(
      "invalid_parameter_value",
      `host function ${name}: size cost must be non-negative`,
    );
  checkComponentId("host function", name, spec.componentId);
  const kernel = spec.kernel ?? null;
  const batchKernel = spec.batchKernel ?? null;
  const laneKernel = spec.laneKernel ?? null;
  // An empty engine kernel name still names one (and is 42883 below).
  const namesKernel = spec.engineKernel !== undefined;
  if (
    (kernel !== null ? 1 : 0) +
      (batchKernel !== null ? 1 : 0) +
      (laneKernel !== null ? 1 : 0) +
      (spec.setKernel !== undefined ? 1 : 0) +
      (spec.windowKernel !== undefined ? 1 : 0) +
      (namesKernel ? 1 : 0) !==
    1
  )
    throw engineError(
      "invalid_parameter_value",
      `host function ${name}: exactly one of kernel, batchKernel, laneKernel, setKernel, windowKernel or engineKernel must be given`,
    );
  // The signature: concrete scalar types, or a generic one (host_signature.ts) with family,
  // polymorphic or container slots or a result rule. A TABLE or record function's arguments resolve
  // against a placeholder result (host_srf.ts).
  const sig = resolveGenericSignature(
    types,
    name,
    spec.argTypes,
    setSignatureResult(spec, engineSet),
    laneKernel !== null ? "lane" : namesKernel ? "engine" : null,
    seeding,
  );
  const { argTypes } = sig;
  let result = sig.result;
  const laneForms = laneKernel === null ? null : resolveLaneForms(name, argTypes, result);
  const kfacts = namesKernel ? resolveEngineKernel(spec, sig, seeding, engineSet) : null;
  if (namesKernel && spec.prepare !== undefined) {
    throw engineError(
      "invalid_parameter_value",
      `host function ${name}: a function naming an engine kernel cannot have a prepare hook`,
    );
  }
  // The call notation (extensibility.md §4.2.7), checked as CREATE FUNCTION checks it.
  const notation = resolveCallNotation(spec, { slots: sig.slots, argTypes, rule: sig.rule });
  // A set-returning function's output (host_srf.ts): a TABLE or record function has no one result
  // type, so the placeholder result is cleared.
  const set = resolveHostSet(types, spec, engineSet);
  let rule = sig.rule;
  if (set !== null && set.form !== "of") {
    result = NO_SIG;
    if (sig.slots !== null) rule = noResultRule();
  }
  // A window function's kernel (host_window.ts).
  const window = resolveHostWindow(spec);
  const entry = new HostFuncEntry(
    name,
    spec,
    argTypes,
    result,
    kfacts !== null ? BigInt(kfacts.kernel.cost) : cost,
    kernel,
    batchKernel,
    laneKernel,
    laneForms,
    kfacts,
    sig.slots,
    rule,
    notation,
  );
  entry.set = set;
  entry.window = window;
  const kind = entry.funcKind();
  checkBuiltinNameKind("host function", name, kind, reserved);
  for (const a of aggregates) {
    if (a.conflictsWith(entry)) throw hostKindConflict("host function", name, a.funcKind());
  }
  for (const g of existing) {
    if (g.name !== name) continue;
    if (g.funcKind() !== kind) throw hostKindConflict("host function", name, g.funcKind());
    if (sameSignature(g, entry)) {
      throw engineError(
        "duplicate_function",
        `host function ${name} already registered with this signature`,
      );
    }
  }
  return entry;
}

// newKernelCastFunction is the function entry backing a cast computed directly by engine kernel name
// from src to dst (HostCastSpec.engineKernel, builtin-registration.md §3.5 item 3): an unnamed entry
// naming the kernel, which no SQL call reaches (no identifier is empty) and on which a persisted
// expression records no dependency (a kernel's behavior is public API, kernels.toml). 42883 for an
// unknown kernel, 0A000 for one kernels.toml does not offer to a registration, 22023 when its
// contract does not admit the types.
export function newKernelCastFunction(name: string, src: HostSig, dst: HostSig): HostFuncEntry {
  const k = engineKernelNamed(name);
  if (k === null) {
    throw engineError("undefined_function", `engine kernel "${name}" does not exist`);
  }
  if (!k.host) throw kernelNotOffered(k, `cast from type ${sigName(src)} to type ${sigName(dst)}`);
  const fail = (msg: string): EngineError =>
    engineError(
      "invalid_parameter_value",
      `cast from type ${sigName(src)} to type ${sigName(dst)}: engine kernel ${k.name} ${msg}`,
    );
  if (k.aggregate === true) throw fail("is an aggregate kernel");
  if (k.args.length !== 1) throw fail(`takes ${k.args.length} arguments, not 1`);
  if (!slotAdmits(k.args[0]!, src)) {
    throw fail(`does not accept ${sigName(src)} (it takes ${describeSlot(k.args[0]!)})`);
  }
  if (!slotAdmits(k.result, dst)) {
    throw fail(`does not return ${sigName(dst)} (it returns ${describeSlot(k.result)})`);
  }
  const spec: HostFunctionSpec = { name: "", argTypes: [], result: "", engineKernel: k.name };
  const kfacts: EngineKernelFacts = {
    kernel: k,
    volatility: k.volatility,
    traps: k.traps,
    preservesEquality: k.preservesEquality,
    strict: k.strict,
    keepsInputs: k.keepsInputs,
  };
  const entry = new HostFuncEntry(
    "",
    spec,
    [src],
    dst,
    BigInt(k.cost),
    null,
    null,
    null,
    null,
    kfacts,
  );
  entry.castKernel = true;
  return entry;
}

// sigCollatable reports a signature type that carries a collation (text or bpchar, collation.md §1);
// a host type carries none.
export function sigCollatable(t: HostSig): boolean {
  return typeof t === "string" && isTextLike(t);
}

// HostFunctions is the immutable set of host scalar functions an Environment carries
// (spec/design/environment.md §5, extensibility.md §7) — frozen when the environment is built and
// shared (by reference) by every database and session using it. Internal: a host registers through
// EnvironmentBuilder.registerFunction.
export class HostFunctions {
  private readonly functions: readonly HostFuncEntry[];
  // Every registered host type (host-types.md §2), by name in typesByName; the registered casts and
  // host operators. All frozen with the environment.
  readonly types: readonly HostTypeEntry[];
  private readonly typesByName: Map<string, HostTypeEntry>;
  readonly casts: readonly HostCastEntry[];
  // catalogCasts are a database's casts whose source or target is no signature type (an enum,
  // composite or table row type, an array or a range: CREATE CAST, builtin-registration.md D12b),
  // matched by resolved type (catalogCast). Only a database's registry view has them.
  readonly catalogCasts: readonly HostCastEntry[] = [];
  // The cast registry (layout-classes.md §13.9): casts.toml's preloaded entries and every registered
  // cast, by (source, target) name; built once with the environment.
  private readonly castIndex: CastIndex;
  readonly operators: readonly HostOperatorEntry[];
  // Every registered host aggregate (extensibility.md §4.2.3); an index is its id.
  readonly aggregates: readonly HostAggEntry[];
  // The unavailable placeholders bindType makes for persisted identities the environment does not
  // provide, keyed by name, component and version, so every reference to one identity shares one.
  private readonly placeholders = new Map<string, HostTypeEntry>();
  // kernels is every kernel registered by name (registerKernel, builtin-registration.md D12), in
  // registration order; kernelsByName indexes it.
  readonly kernels: readonly KernelEntry[];
  private readonly kernelsByName: Map<string, KernelEntry>;
  // fileBase is the id of the first function definition of a database's view of the registry
  // (withDefinitions): ids below it are the environment's preloaded functions, ids from it the
  // file's definitions (funcdef.ts). functions.length on the environment's own registry.
  readonly fileBase: number;
  // reserved is the reserved component's function and operator tier (reserved_tier.ts): the catalog
  // rows registerBuiltins registers, the first tier resolution consults (D1). Shared by every
  // environment, never copied; null on a registry built without a builder (reservedTier falls back to
  // the process-wide tier).
  private readonly reserved: ReservedTier | null;
  // aggFileBase is fileBase for the aggregates: ids from it are a database's (opdef.ts).
  readonly aggFileBase: number;
  // componentOrder is the host components in the order of their first registrations, and
  // componentRank each one's place in it: the tiers of D1 (component_order.ts).
  readonly componentOrder: readonly string[];
  private readonly componentRank: Map<string, number>;
  // The name indexes (builtin-registration.md §7 step 6c item 2): the functions and aggregates by
  // name and the operators by symbol, each list the ids in registration order, so a call's
  // resolution probes a map rather than scanning every registration. Built with the registry and
  // again for a database's view (withDefinitions, withBoundDefinitions), after which neither list
  // changes.
  private readonly functionNames: ReadonlyMap<string, readonly number[]>;
  private readonly aggregateNames: ReadonlyMap<string, readonly number[]>;
  private readonly operatorNames: ReadonlyMap<string, readonly number[]>;

  constructor(
    functions: readonly HostFuncEntry[],
    types: readonly HostTypeEntry[] = [],
    casts: readonly HostCastEntry[] = [],
    operators: readonly HostOperatorEntry[] = [],
    aggregates: readonly HostAggEntry[] = [],
    kernels: readonly KernelEntry[] = [],
    reserved: ReservedTier | null = null,
    componentOrder: readonly string[] = [],
  ) {
    this.reserved = reserved;
    this.componentOrder = componentOrder;
    this.componentRank = new Map(componentOrder.map((c, i) => [c, i]));
    this.functions = functions;
    this.kernels = kernels;
    this.kernelsByName = new Map(kernels.map((k) => [k.name, k]));
    this.fileBase = functions.length;
    this.types = types;
    this.typesByName = new Map(types.map((t) => [t.name, t]));
    this.casts = casts;
    this.castIndex = new CastIndex(casts);
    this.operators = operators;
    this.aggregates = aggregates;
    this.aggFileBase = aggregates.length;
    this.functionNames = indexByKey(functions, (f) => f.name);
    this.aggregateNames = indexByKey(aggregates, (a) => a.name);
    this.operatorNames = indexByKey(operators, (o) => o.symbol);
  }

  // functionsNamed is the ids of the functions of name (every kind), in registration order.
  functionsNamed(name: string): readonly number[] {
    return this.functionNames.get(name) ?? NO_IDS;
  }

  // aggregatesNamed is the ids of the aggregates of name, in registration order.
  aggregatesNamed(name: string): readonly number[] {
    return this.aggregateNames.get(name) ?? NO_IDS;
  }

  // operatorsSpelled is the indexes of the operators of symbol (prefix and infix), in registration
  // order.
  operatorsSpelled(symbol: string): readonly number[] {
    return this.operatorNames.get(symbol) ?? NO_IDS;
  }

  // reservedTier is the registry's reserved tier (builtin-registration.md §7 step 6a); a registry
  // with none reads the process-wide built-in registry's (§2), which every environment shares.
  reservedTier(): ReservedTier {
    return this.reserved ?? builtinTier();
  }

  // functionResultCollatable reports whether a host function of this name and arity declares a
  // collatable result (collation.md §1 "Function results": its call carries its arguments'
  // collation).
  functionResultCollatable(name: string, arity: number): boolean {
    for (const id of this.functionsNamed(name)) {
      const f = this.functions[id]!;
      if (f.scalar() && f.takesArgCount(arity) && resultMayCollate(f)) return true;
    }
    return false;
  }

  // aggregateResultCollatable is functionResultCollatable for the host aggregates.
  aggregateResultCollatable(name: string, arity: number): boolean {
    for (const id of this.aggregatesNamed(name)) {
      const a = this.aggregates[id]!;
      if (a.argTypes.length === arity && sigCollatable(a.result)) return true;
    }
    return false;
  }

  // operatorResultCollatable is functionResultCollatable for the host operators of a symbol.
  operatorResultCollatable(symbol: string): boolean {
    return this.operatorsFor(symbol).some((o) => sigCollatable(this.functionAt(o.fn).result));
  }

  // DDL checks the name independently of the call's argument count (D12).
  isAggregate(name: string): boolean {
    return this.aggregatesNamed(name).length > 0;
  }

  // Only a preloaded scalar and a preloaded plain aggregate may share a name (D10).
  hasMixedKinds(name: string): boolean {
    const agg = this.aggregatesNamed(name)[0];
    const fn = this.functionsNamed(name)[0];
    return agg !== undefined && agg < this.aggFileBase && fn !== undefined && fn < this.fileBase;
  }

  // Classify shared names by arity before grouping. On reopen a database's own aggregate
  // definition cannot redirect a call to a preloaded scalar.
  isHostAggregateCall(e: CallKindArgs): boolean {
    const ids = this.aggregatesNamed(e.name);
    if (ids.length === 0) return false;
    if (!this.hasMixedKinds(e.name)) return true;
    // Star has no arguments. WITHIN GROUP contributes its keys, unlike ordinary ORDER BY.
    const arity = e.args.length + (e.withinGroup?.length ?? 0);
    for (const id of ids) {
      if (id >= this.aggFileBase) break;
      if (this.aggregates[id]!.argTypes.length === arity) return true;
    }
    return false;
  }

  // isOrderedSetAggregate reports whether name is a host ordered-set aggregate's (one kind per name,
  // D10, so every overload of it is one).
  isOrderedSetAggregate(name: string): boolean {
    const ids = this.aggregatesNamed(name);
    return ids.length > 0 && this.aggregates[ids[0]!]!.orderedSet;
  }

  // aggregateOverloads lists the ids of every host aggregate with this name and arity, in
  // registration order.
  aggregateOverloads(name: string, arity: number): number[] {
    const ids: number[] = [];
    for (const id of this.aggregatesNamed(name)) {
      if (this.aggregates[id]!.argTypes.length === arity) ids.push(id);
    }
    return ids;
  }

  // aggregateAt is the registered aggregate at id.
  aggregateAt(id: number): HostAggEntry {
    const a = this.aggregates[id];
    if (!a) throw new Error(`host aggregate id ${id} out of range`);
    return a;
  }

  // hostType looks up a registered host type by name; null if none.
  hostType(name: string): HostTypeEntry | null {
    return this.typesByName.get(name) ?? null;
  }

  // sharedPlaceholder is the unavailable placeholder cached under key, made by make on first use, so
  // every file's directory entry of one identity and reason shares one (layout-classes.md §13.8).
  sharedPlaceholder(key: string, make: () => HostTypeEntry): HostTypeEntry {
    const cached = this.placeholders.get(key);
    if (cached !== undefined) return cached;
    const p = make();
    this.placeholders.set(key, p);
    return p;
  }

  // bindType binds a persisted host type identity to this environment: the registered entry when the
  // name, component, version and layout (class, width, GiST flag and kind) match — and, for a use
  // recorded with a typmod, the registered type takes one (host-types.md §2.5) — else an unavailable
  // placeholder naming the reason (host-types.md §9).
  bindType(ref: {
    name: string;
    componentId: string;
    version: number;
    layout: HostLayout;
    typmod?: number | null;
  }): HostTypeEntry {
    const e = this.hostType(ref.name);
    const l = ref.layout;
    const same = e !== null && e.componentId === ref.componentId && e.version === ref.version;
    const hasTypmod = ref.typmod !== undefined && ref.typmod !== null;
    // The class a use records is its typmod's under the type's class rule, else the registered class
    // (layout-classes.md §13.7 7i item 7); a use recorded with a typmod of a type now registered
    // without one is unavailable below, whatever its class.
    const use = e === null ? null : e.useClass(hasTypmod && e.hasTypmod() ? ref.typmod! : null);
    const identical =
      same &&
      use !== null &&
      use.classCode === l.classCode &&
      use.width === l.width &&
      e.ownGist() === l.gist &&
      e.decPack === (l.decPack === true) &&
      e.kind === l.kind;
    if (identical && (!hasTypmod || e.hasTypmod())) return e;
    const key = `${ref.name}\0${ref.componentId}\0${ref.version}\0${l.classCode}\0${l.width}\0${l.gist}\0${l.decPack === true}\0${l.kind}\0${hasTypmod ? ref.typmod : ""}`;
    const cached = this.placeholders.get(key);
    if (cached !== undefined) return cached;
    let reason: string;
    if (e === null) reason = "it is not registered";
    else if (identical) {
      // A use recorded with a typmod of a type now registered without one (host-types.md §9).
      reason = "the database was written with a type modifier, but the registered type takes none";
    } else if (same) {
      // The rule names no class of the registered value form for the recorded typmod: the
      // registered class is named.
      const u = use ?? { classCode: e.classCode, width: e.width };
      reason = `the database was written with layout ${hostLayoutName(l)}, but layout ${hostLayoutName({ ...e.layout(), classCode: u.classCode, width: u.width })} is registered`;
    } else {
      reason = `the database was written with component "${ref.componentId}" version ${ref.version}, but component "${e.componentId}" version ${e.version} is registered`;
    }
    const p = placeholderEntry(ref.name, ref.componentId, ref.version, reason, l);
    this.placeholders.set(key, p);
    return p;
  }

  // cast returns the registered cast from source to target, or null: the cast registry's entry for
  // the pair when it is a registered one (layout-classes.md §13.9).
  cast(source: HostSig, target: HostSig): HostCastEntry | null {
    return this.castIndex.lookup(source, target)?.host ?? null;
  }

  // lookupCast is the cast registry's entry for the pair (source, target), or null when it has none
  // (layout-classes.md §13.9).
  lookupCast(source: HostSig, target: HostSig): CastEntry | null {
    return this.castIndex.lookup(source, target);
  }

  // implicitCast returns the registered implicit cast from source to target, or null.
  implicitCast(source: HostSig, target: HostSig): HostCastEntry | null {
    const c = this.cast(source, target);
    return c !== null && c.context === "implicit" ? c : null;
  }

  // storesNonHostInto reports whether a registered assignment or implicit cast stores a non-host value
  // into host type e (host-types.md §5.2). A preloaded type's scalar (uuid) is a host type here
  // (§2.2).
  storesNonHostInto(e: HostTypeEntry): boolean {
    for (const c of this.casts) {
      if (c.context === "explicit") continue;
      const nonHostSource = !sigIsHost(c.source);
      const target = sigIsHost(c.target) ? c.target : null;
      if (nonHostSource && target !== null && target.name === e.name) return true;
    }
    return false;
  }

  // operatorOf is the host operator symbol whose function is fn (within one symbol a function's exact
  // signature names one operator), or null.
  operatorOf(symbol: string, fn: number): HostOperatorEntry | null {
    for (const i of this.operatorsSpelled(symbol)) {
      const o = this.operators[i]!;
      if (o.fn === fn) return o;
    }
    return null;
  }

  // operatorsFor lists the binary host operators registered for symbol, in registration order.
  operatorsFor(symbol: string): HostOperatorEntry[] {
    const out: HostOperatorEntry[] = [];
    for (const i of this.operatorsSpelled(symbol)) {
      const o = this.operators[i]!;
      if (o.prefix !== true) out.push(o);
    }
    return out;
  }

  // prefixOperatorsFor lists the prefix operators of symbol (preloaded, then a database's), in order.
  prefixOperatorsFor(symbol: string): HostOperatorEntry[] {
    const out: HostOperatorEntry[] = [];
    for (const i of this.operatorsSpelled(symbol)) {
      const o = this.operators[i]!;
      if (o.prefix === true) out.push(o);
    }
    return out;
  }

  // catalogCast is a database's catalog cast from `from` to `to` that applies in context ctx (an
  // assignment cast in an assignment, an implicit one anywhere), or null (builtin-registration.md
  // D12b).
  catalogCast(from: ResolvedType, to: ResolvedType, ctx: CastContext): HostCastEntry | null {
    const rank = { explicit: 0, assignment: 1, implicit: 2 };
    for (const c of this.catalogCasts) {
      if (
        rank[c.context] >= rank[ctx] &&
        resolvedTypeEqual(c.srcRT!, from) &&
        resolvedTypeEqual(c.dstRT!, to)
      ) {
        return c;
      }
    }
    return null;
  }

  // The registered entries in registration order (an id is an index into it).
  entries(): readonly HostFuncEntry[] {
    return this.functions;
  }

  // Whether any registered host function has this (exact) name — the resolve-time routing gate.
  hasFunction(name: string): boolean {
    for (const id of this.functionsNamed(name)) if (this.functions[id]!.scalar()) return true;
    return false;
  }

  // hasSetFunction reports whether a registered set-returning host function has this name (a
  // FROM-clause row source, host_srf.ts).
  hasSetFunction(name: string): boolean {
    for (const id of this.functionsNamed(name)) if (this.functions[id]!.set !== null) return true;
    return false;
  }

  // hasWindowFunction reports whether a registered host window function has this name (called only
  // with OVER, host_window.ts).
  hasWindowFunction(name: string): boolean {
    for (const id of this.functionsNamed(name))
      if (this.functions[id]!.window !== null) return true;
    return false;
  }

  // Resolve (name, arg types) to a host-function id (a stable index) by exact scalar signature.
  // null ⇒ no host overload (the caller falls through to 42883).
  resolveHost(name: string, argTypes: HostSig[]): number | null {
    for (const id of this.functionsNamed(name)) {
      const f = this.functions[id]!;
      if (f.scalar() && sameSig(f.argTypes, argTypes)) return id;
    }
    return null;
  }

  // takesCall reports whether a registered function of this name may take a call of n arguments: its
  // parameter count, or fewer down to its defaults, or more into its variadic parameter
  // (extensibility.md §4.2.7) — a host candidate of the argument-coercion pass
  // (spec/design/arg-coercion.md §4.2).
  takesCall(name: string, n: number): boolean {
    for (const id of this.functionsNamed(name)) {
      const f = this.functions[id]!;
      if (f.scalar() && f.takesArgCount(n)) return true;
    }
    return false;
  }

  // hasVariadic reports a variadic scalar host function of name, which the VARIADIC keyword may
  // call.
  hasVariadic(name: string): boolean {
    for (const id of this.functionsNamed(name)) {
      const f = this.functions[id]!;
      if (f.scalar() && f.variadic) return true;
    }
    return false;
  }

  // kernel is the kernel registered under name, or null.
  kernel(name: string): KernelEntry | null {
    return this.kernelsByName.get(name) ?? null;
  }

  // isFileTier reports whether function id is a database's definition, not a preloaded function
  // (D1's tiers).
  isFileTier(id: number): boolean {
    return id >= this.fileBase;
  }

  // functionTier is host function id's tier (builtin-registration.md D1, component_order.ts): its
  // component's rank, or FILE_TIER_RANK for a database's definition.
  functionTier(id: number): number {
    if (id >= this.fileBase) return FILE_TIER_RANK;
    return this.componentRank.get(this.functions[id]!.component) ?? 0;
  }

  // aggregateTier is host aggregate id's tier, as functionTier.
  aggregateTier(id: number): number {
    if (id >= this.aggFileBase) return FILE_TIER_RANK;
    return this.componentRank.get(this.aggregates[id]!.component) ?? 0;
  }

  // operatorTier is host operator o's tier: its own component's rank (not its function's), or
  // FILE_TIER_RANK for a database's operator definition.
  operatorTier(o: HostOperatorEntry): number {
    if (o.def !== undefined) return FILE_TIER_RANK;
    return this.componentRank.get(o.component ?? "") ?? 0;
  }

  // hasDefinitions reports a database's view holding definitions.
  hasDefinitions(): boolean {
    return this.fileBase !== this.functions.length;
  }

  // Find the original overload by origin and declared signature, independently of its
  // component/version, which an explicit rebuild can refresh.
  resolveDep(dep: HostFuncDep): number | undefined {
    return this.functionsNamed(dep.name).find((id) => {
      const f = this.functionAt(id);
      return f.scalar() && depSigMatches(dep, f);
    });
  }

  // Keep the registry's IDs and the reserved tier. A function used solely in one role must never
  // become a candidate for another role on reopen (extensibility.md §8.0).
  withBindings(deps: readonly HostFuncDep[], refresh = false): HostFunctions {
    if (
      !deps.length &&
      !this.functionNames.size &&
      !this.operatorNames.size &&
      !this.casts.length &&
      !this.catalogCasts.length
    )
      return this;
    const functions = new Map<string, number[]>();
    const operators = new Map<string, number[]>();
    const castFunctions = new Map<number, boolean>();
    const add = (names: Map<string, number[]>, key: string, id: number) => {
      const list = names.get(key);
      if (list === undefined) names.set(key, [id]);
      else list.push(id);
    };
    for (const dep of deps) {
      const fn = this.resolveDep(dep);
      if (fn === undefined) {
        if (!this.functionsNamed(dep.name).length)
          throw engineError("undefined_function", "function does not exist: " + dep.name);
        throw engineError(
          "collation_version_mismatch",
          "stored function signature no longer matches the file: " + dep.name,
        );
      }
      // Verify every stored type before resolving a literal or selecting between
      // recorded overloads. A rebuild rechecks all rows with the new types.
      if (!refresh && !depTypesMatch(dep, this.functionAt(fn))) {
        throw engineError(
          "collation_version_mismatch",
          "stored function type no longer matches the file: " + dep.name,
        );
      }
      for (const role of dep.roles) {
        if (role === "::") {
          castFunctions.set(fn, false);
          continue;
        }
        if (role === "") {
          add(functions, dep.name, fn);
          continue;
        }
        const ids = this.operatorsSpelled(role);
        const op = ids.find((i) => this.operators[i]!.fn === fn);
        if (op === undefined) {
          if (!ids.length)
            throw engineError("undefined_function", "operator does not exist: " + role);
          throw engineError(
            "collation_version_mismatch",
            "stored operator binding no longer matches the file: " + role,
          );
        }
        add(operators, role, op);
      }
    }
    // The catalog is in signature order. Candidate iteration uses registration order.
    for (const list of functions.values()) list.sort((a, b) => a - b);
    for (const list of operators.values()) list.sort((a, b) => a - b);
    // Family matching scans the entries directly, while scalar resolution looks up a pair.
    // Anonymous direct kernel casts have no named function dependency.
    const keepCast = (c: HostCastEntry) => {
      if (!castFunctions.has(c.fn)) return this.functionAt(c.fn).castKernel;
      castFunctions.set(c.fn, true);
      return true;
    };
    const casts = this.casts.filter(keepCast);
    const catalogCasts = this.catalogCasts.filter(keepCast);
    for (const [id, found] of castFunctions) {
      if (!found) {
        throw engineError(
          "collation_version_mismatch",
          "stored cast binding no longer matches the file: " + this.functionAt(id).name,
        );
      }
    }
    return Object.assign(Object.create(this) as HostFunctions, {
      functionNames: functions,
      operatorNames: operators,
      casts,
      catalogCasts,
      castIndex: casts.length === this.casts.length ? this.castIndex : new CastIndex(casts),
    });
  }

  // withDefinitions is a database's view of this registry: its preloaded functions followed by defs
  // (the file's function definitions, bound to their kernels), sharing every other part — the
  // placeholder cache included.
  withDefinitions(defs: readonly HostFuncEntry[]): HostFunctions {
    const v = Object.create(this) as HostFunctions;
    const functions = [...this.functions.slice(0, this.fileBase), ...defs];
    const w = v as unknown as {
      functions: readonly HostFuncEntry[];
      functionNames: ReadonlyMap<string, readonly number[]>;
    };
    w.functions = functions;
    w.functionNames = indexByKey(functions, (f) => f.name);
    return v;
  }

  // withBoundDefinitions is a database's view (withDefinitions) whose operators, aggregates and casts
  // are its own: the preloaded ones followed by the database's (opdef.ts bindDefinitions). A view's
  // casts re-index the cast registry over them.
  withBoundDefinitions(parts: {
    operators: readonly HostOperatorEntry[];
    aggregates: readonly HostAggEntry[];
    casts: readonly HostCastEntry[];
    catalogCasts: readonly HostCastEntry[];
  }): HostFunctions {
    const v = this as unknown as {
      operators: readonly HostOperatorEntry[];
      aggregates: readonly HostAggEntry[];
      casts: readonly HostCastEntry[];
      catalogCasts: readonly HostCastEntry[];
      castIndex: CastIndex;
      operatorNames: ReadonlyMap<string, readonly number[]>;
      aggregateNames: ReadonlyMap<string, readonly number[]>;
    };
    v.operators = parts.operators;
    v.aggregates = parts.aggregates;
    v.operatorNames = indexByKey(parts.operators, (o) => o.symbol);
    v.aggregateNames = indexByKey(parts.aggregates, (a) => a.name);
    if (parts.casts !== this.casts) {
      v.casts = parts.casts;
      v.castIndex = new CastIndex(parts.casts);
    }
    v.catalogCasts = parts.catalogCasts;
    return this;
  }

  // The registered function at `id` (an index from resolveHost).
  functionAt(id: number): HostFuncEntry {
    const f = this.functions[id];
    if (!f) throw new Error(`host function id ${id} out of range`);
    return f;
  }
}

const NO_IDS: readonly number[] = [];
const NO_NAMES: ReadonlyMap<string, readonly number[]> = new Map();

// indexByKey groups the indexes of items by key, each group in index order (a registry's name
// indexes, HostFunctions.functionsNamed).
function indexByKey<T>(
  items: readonly T[],
  key: (item: T) => string,
): ReadonlyMap<string, readonly number[]> {
  if (items.length === 0) return NO_NAMES;
  const out = new Map<string, number[]>();
  for (let i = 0; i < items.length; i++) {
    const k = key(items[i]!);
    const g = out.get(k);
    if (g === undefined) out.set(k, [i]);
    else g.push(i);
  }
  return out;
}

// lookupCast is the cast registry's entry for the pair (source, target), or null: nil-safe, so without
// an environment the registry is the preloaded entries alone (layout-classes.md §13.9).
export function lookupCast(
  reg: HostFunctions | null,
  source: HostSig,
  target: HostSig,
): CastEntry | null {
  return reg === null ? lookupPreloadedCast(source, target) : reg.lookupCast(source, target);
}

// bindRefType binds a persisted host type reference to a registry (an unbound reference in an
// environment with none is a not-registered placeholder).
export function bindRefType(reg: HostFunctions | null, ref: HostTypeRef): HostTypeEntry {
  if (ref.entry === null) {
    ref.entry =
      reg === null
        ? placeholderEntry(
            ref.name,
            ref.componentId,
            ref.version,
            "it is not registered",
            ref.layout,
          )
        : reg.bindType(ref);
  }
  return ref.entry;
}

// bindTypeHosts binds every persisted host type reference in t (an array element included) to reg
// (host-types.md §9). A reference bound already is left as is.
export function bindTypeHosts(reg: HostFunctions | null, t: Type): void {
  if (t.kind === "host") {
    if (t.entry === null) t.entry = bindRefType(reg, t);
  } else if (t.kind === "array") {
    bindTypeHosts(reg, t.elem);
  }
}

// Whether `v` is a valid value for declared scalar result type `ty` — used to check a host kernel's
// return against its declared result type, so a misbehaving host function cannot leak a wrong-typed
// value into jed's strict type system (defense of jed's own invariants — the host owns its
// consequences, CLAUDE.md §13, but jed's codecs/comparators must never see a type violation). NULL is
// always valid (a strict function may still return NULL for non-null args).
// checkHostResult defends jed's own strict type system against a misbehaving host kernel (CLAUDE.md
// §13): the returned value must be NULL or match the declared result type (22000 otherwise), and a
// host value is bound to the declared type's entry. A kernel builds a host value with hostValue, by
// name and with no entry; it is bound IN PLACE — a comparison of the entry, then the name, with no
// lookup and no new value (extensibility.md §4.2.1 "The call path's floor", host-types.md §3). Only a
// value already bound to another entry of the same name (another environment's) is rebuilt.
export function checkHostResult(result: HostSig, out: Value): Value {
  if (out.kind === "host") {
    if (out.entry === result) return out;
    if (!sigIsHost(result) || out.type !== result.name) throw resultTypeError(result);
    // Bind it to the declared type, checking what its class can hold (host-types.md §2.1).
    checkHostForm(out, result);
    if (out.entry === undefined) {
      out.entry = result;
      return out;
    }
    return retagHost(out, result);
  }
  if (!valueMatchesResult(out, result)) throw resultTypeError(result);
  // The API's uuid form enters the engine as the preloaded uuid type's value (host-types.md §2.2).
  if (out.kind === "uuid") return uuidHostValue(out.bytes);
  if (out.kind === "bytea") return byteaValue(out.bytes);
  // A json or jsonpath result is read through its type's input (extensibility.md §4.2): json_in
  // checks a json text (22P02), jsonpath_in compiles a jsonpath and keeps its canonical text (42601).
  // A lane kernel's result reaches here after its UTF-8 check (laneResultValue).
  return readHostJsonValue(out, null);
}

function resultTypeError(result: HostSig): EngineError {
  return engineError(
    "data_exception",
    `host function returned a value not matching its declared result type ${sigIsHost(result) ? result.name : result}`,
  );
}

export function valueMatchesResult(v: Value, sig: HostSig): boolean {
  // The API's uuid and bytea forms are values of the preloaded types (host-types.md §2.2), which
  // have no scalar member (builtin-registration.md §3.6 item 5).
  if (v.kind === "uuid") return sig === UUID_HOST;
  if (v.kind === "bytea") return sig === BYTEA_HOST;
  if (sigIsHost(sig) && sig.inline && sig.scalar === null) {
    // A scalarless inline built-in (json, jsonb): a value of its inline kind.
    return v.kind === "null" || v.kind === sig.valueKind;
  }
  if (sigIsHost(sig) || v.kind === "host") {
    return v.kind === "null" || (v.kind === "host" && sigIsHost(sig) && v.type === sig.name);
  }
  const ty: ScalarType = sig;
  switch (v.kind) {
    case "null":
      return true;
    case "int":
      return ty === "i16" || ty === "i32" || ty === "i64";
    case "bool":
      return ty === "boolean";
    case "f32":
      return ty === "f32";
    case "f64":
      return ty === "f64";
    case "text":
      return ty === "text";
    case "bpchar":
      return ty === "bpchar";
    case "decimal":
      return ty === "decimal";
    default:
      // composite / array / range / unfetched: a host scalar function declares a scalar result.
      return false;
  }
}
