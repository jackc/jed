// Host aggregates (spec/design/extensibility.md §4.2.3, layout-classes.md §7.5 / §13.6 step 6b): a
// host registers PostgreSQL's CREATE AGGREGATE with a strict transition function — a state type, an
// optional initial state, a step and an optional final — and SQL calls it wherever a built-in
// aggregate may be called. The state is a SQL value, so a host aggregate is one more accumulator plan
// ("hostAgg") to every aggregation lane; it is never persisted. Mirrors impl/go/host_aggregate.go.

import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter } from "./cost.ts";
import { type EngineError, engineError } from "./errors.ts";
import { coerceSigArg, valueMatchesResult } from "./extension.ts";
import { HostContext } from "./host_context.ts";
import { readHostJsonValue } from "./store.ts";
import {
  HostLaneError,
  HostLaneScratch,
  type Lane,
  type LaneForm,
  laneFormOf,
} from "./host_lane.ts";
import {
  checkHostForm,
  type HostSig,
  type HostTypeEntry,
  remapSig,
  retagHost,
  sigEqual,
  sigIsHost,
  sigName,
  sigType,
  uuidHostValue,
} from "./host_type.ts";
import {
  isAggregateName,
  isOrderedSetAggregateName,
  isRangeCtorName,
  isScalarFuncName,
  isVariadicFuncName,
  isWindowOnlyName,
} from "./executor.ts";
import { isSetReturningName } from "./generated.ts";
import { isHandResolvedName } from "./host_resolve.ts";
import { canonicalName, inRange } from "./types.ts";
import type { ResolvedType } from "./executor.ts";
import type { AggDef } from "./opdef.ts";
import { sigResolved } from "./host_resolve.ts";
import { byteaValue, type Value } from "./value.ts";

// HostAggregateStep folds one row into a host aggregate's state and returns the new state. `ctx` is the
// call's context (HostContext); an aggregate declares no volatility, so it may charge, reserve and
// check cancellation but reads no session input. `state` is never NULL; `args` holds one value per declared argument, already converted to the declared types
// and never NULL (a row with a NULL argument is skipped without a call, as PostgreSQL skips it for a
// strict transition function). Returning NULL makes the state NULL for the rest of the group: no later
// row is stepped. A throw fails the statement. `ctx` and `args` are valid only during the call: the
// engine reuses their storage, so the step must not keep them.
export type HostAggregateStep = (ctx: HostContext, state: Value, args: Value[]) => Value;

// HostAggregateLaneStep folds a run of rows into a host aggregate's state, in row order, and returns
// the state after the last. `ctx` is the call's context, as for HostAggregateStep. `args` holds one Lane per declared argument, each with the same row count
// n ≥ 1 and no NULL. Folding a run in one call or in several must give the same state; the engine
// currently passes runs of one row. Returning NULL ends the fold, as a HostAggregateStep returning
// NULL does. To fail at row i, throw `new HostLaneError(i, cause)`: the statement fails at that row.
// Any other throw fails at the run's first row. `args` are valid only during the call.
export type HostAggregateLaneStep = (ctx: HostContext, state: Value, args: Lane[]) => Value;

// HostAggregateFinal computes a host aggregate's result from its final state, which is never NULL (a
// NULL state gives a NULL result without a call). `ctx` is the call's context, as for
// HostAggregateStep. A throw fails the statement.
export type HostAggregateFinal = (ctx: HostContext, state: Value) => Value;

// The spec a host passes to EnvironmentBuilder.registerAggregate (extensibility.md §4.2.3), as
// PostgreSQL's CREATE AGGREGATE with a strict transition function declares one. `args`, `state` and
// `result` name types as a host function's argTypes / result do. Exactly one of `step` (a row step)
// and `laneStep` (a step over typed columns; every argument must be of a type with a lane form) must
// be given.
//
// A group folds as PostgreSQL folds a strict transition function: a row with any NULL argument is
// skipped; without an initial state, the first row that passes becomes the state without a step;
// every later row's step replaces the state, until a step returns NULL, which keeps the state NULL for
// the rest of the group. The result is NULL for a NULL state, otherwise final(state), or the state
// itself without a final. A group with no passing row ends in the initial state.
//
// A host aggregate may share a built-in aggregate's name (sum over a host type); when both have the
// same argument types, the built-in is called. It may not share any other built-in function's name or
// a host function's.
export interface HostAggregateSpec {
  name: string;
  args: string[];
  state: string;
  result: string;
  step?: HostAggregateStep;
  laneStep?: HostAggregateLaneStep;
  // The initial state, a non-NULL value of the state type. Without one, a group's first row that
  // passes becomes its state, so the first argument must then be of the state type.
  initial?: Value;
  // Turns the final state into the result. Without one, the result is the state, and the state type
  // must be the result type.
  final?: HostAggregateFinal;
  // The result depends on the order rows reach the step. Recorded, so no later engine change may
  // reorder such an aggregate's rows; use an ORDER BY inside the call to fix the order.
  orderDependent?: boolean;
  // Charged to the statement's execution-cost meter for each row passed to the step (default 1n).
  cost?: bigint;
  // A stable string naming the aggregate's implementation independently of its SQL name. Recorded
  // only: an aggregate is never part of a persisted expression.
  componentId?: string;
}

// A registered host aggregate (the internal, defaults-resolved form).
export class HostAggEntry {
  readonly name: string;
  readonly argTypes: HostSig[];
  readonly state: HostSig;
  readonly result: HostSig;
  readonly orderDependent: boolean;
  readonly cost: bigint;
  readonly componentId: string | null;
  // The initial state, or null for none (a NULL state).
  readonly initial: Value | null;
  private readonly step: HostAggregateStep | null;
  private readonly laneStep: HostAggregateLaneStep | null;
  // A lane step's argument lane forms, fixed at registration; null otherwise.
  private readonly laneArgs: LaneForm[] | null;
  private readonly final: HostAggregateFinal | null;
  // A lane step's reusable one-row columns and lanes.
  private readonly cols: Value[][];
  private readonly lanes = new HostLaneScratch();
  // The call context every step and final is bound on (host_context.ts): a step runs to completion
  // before the next, so one context per entry serves every call.
  private readonly ctx = new HostContext();
  // def is the database's aggregate definition this entry binds (opdef.ts), null for a preloaded
  // one: its defStep and defFinal call the functions the definition names, under the fold's meter.
  def: AggDef | null = null;
  defStep: ((m: Meter, state: Value, args: Value[]) => Value) | null = null;
  defFinal: ((m: Meter | null, state: Value) => Value) | null = null;
  // argRTs and resultRT are a database aggregate's argument and result types (a database type, an
  // array or a range has no signature type: argTypes and result hold NO_SIG there); null otherwise.
  argRTs: ResolvedType[] | null = null;
  resultRT: ResolvedType | null = null;

  // resultType is the aggregate's result type.
  resultType(): ResolvedType {
    return this.resultRT ?? sigResolved(this.result);
  }

  // argResolved is the aggregate's argument types.
  argResolved(): ResolvedType[] {
    return this.argRTs ?? this.argTypes.map(sigResolved);
  }

  constructor(
    name: string,
    argTypes: HostSig[],
    state: HostSig,
    result: HostSig,
    initial: Value | null,
    step: HostAggregateStep | null,
    laneStep: HostAggregateLaneStep | null,
    laneArgs: LaneForm[] | null,
    final: HostAggregateFinal | null,
    orderDependent: boolean,
    cost: bigint,
    componentId: string | null,
  ) {
    this.name = name;
    this.argTypes = argTypes;
    this.state = state;
    this.result = result;
    this.initial = initial;
    this.step = step;
    this.laneStep = laneStep;
    this.laneArgs = laneArgs;
    this.final = final;
    this.orderDependent = orderDependent;
    this.cost = cost;
    this.componentId = componentId;
    this.cols = argTypes.map(() => new Array<Value>(1));
  }

  // remapped is this entry with its signature types (and a host-typed initial state) re-pointed
  // (freezing / thawing a registry's host type entries).
  remapped(remap: Map<HostTypeEntry, HostTypeEntry>): HostAggEntry {
    const state = remapSig(this.state, remap);
    let initial = this.initial;
    // A host-typed initial state carries the builder's entry; it is rebound to the copy.
    if (initial !== null && initial.kind === "host" && sigIsHost(state)) {
      initial = retagHost(initial, state);
    }
    const e = new HostAggEntry(
      this.name,
      this.argTypes.map((t) => remapSig(t, remap)),
      state,
      remapSig(this.result, remap),
      initial,
      this.step,
      this.laneStep,
      this.laneArgs,
      this.final,
      this.orderDependent,
      this.cost,
      this.componentId,
    );
    e.def = this.def;
    e.defStep = this.defStep;
    e.defFinal = this.defFinal;
    e.argRTs = this.argRTs;
    e.resultRT = this.resultRT;
    return e;
  }

  // fresh is a new group's state: the initial state (begun), or none.
  fresh(st: { cur: Value | null; seen: boolean }): void {
    st.cur = this.initial;
    st.seen = this.initial !== null;
  }

  // fold folds one row's arguments (v: the argument, or a Row of them for several) into the running
  // state st (cur: the state, null for NULL; seen: begun) (extensibility.md §4.2.3 "Folding"): a row
  // with a NULL argument is skipped; without a state yet, the first argument becomes it, uncharged; a
  // NULL state stays NULL; otherwise the declared cost is charged and guarded, the step is called, and
  // its result is checked against the state type.
  fold(st: { cur: Value | null; seen: boolean }, v: Value, m: Meter): void {
    let args: Value[];
    if (this.argTypes.length === 1) args = [v];
    else args = (v as { fields: Value[] }).fields;
    for (const a of args) if (a.kind === "null") return;
    args = args.map((a, i) => coerceSigArg(this.argTypes[i]!, a));
    if (!st.seen) {
      // The first argument's type is the state type (registration): adopt it in the engine's form.
      const first = args[0]!;
      st.cur =
        first.kind === "uuid"
          ? uuidHostValue(first.bytes)
          : first.kind === "bytea"
            ? byteaValue(first.bytes)
            : first;
      st.seen = true;
      return;
    }
    if (st.cur === null) return;
    m.charge(this.cost);
    m.guard();
    if (this.defStep !== null) {
      // A database aggregate's step is its transition function's call, whose result is checked
      // against the function's type, the state type.
      const next = this.defStep(m, st.cur, args);
      cancellationCheckpoint();
      st.cur = next.kind === "null" ? null : next;
      return;
    }
    const ctx = this.ctx;
    ctx.bindAgg(this, m);
    const next = this.callStep(ctx, coerceSigArg(this.state, st.cur), args);
    ctx.throwUnreported();
    cancellationCheckpoint();
    const checked = checkSigValue(next, this.state, () =>
      engineError(
        "data_exception",
        `host aggregate ${this.name} returned a state not of its declared state type ${sigName(this.state)}`,
      ),
    );
    st.cur = checked.kind === "null" ? null : checked;
  }

  // callStep runs the step over one row: the row step, or the lane step over one-row lanes. A lane
  // step's HostLaneError at row 0 raises its cause; any other row, or one with no cause, breaks the
  // run's shape (22000).
  private callStep(ctx: HostContext, state: Value, args: Value[]): Value {
    if (this.step !== null) return this.step(ctx, state, args);
    const cols = this.cols;
    for (let j = 0; j < args.length; j++) cols[j]![0] = args[j]!;
    const lanes = this.lanes.lanes(this.laneArgs!, cols);
    try {
      return this.laneStep!(ctx, state, lanes);
    } catch (e) {
      if (e instanceof HostLaneError) {
        if (e.row !== 0 || e.cause === undefined) {
          throw engineError(
            "data_exception",
            `host aggregate ${this.name} reported a failure at row ${e.row} of a run of 1 row`,
          );
        }
        throw e.cause;
      }
      throw e;
    }
  }

  // finalize is the aggregate's result from its final state: NULL for a NULL state (no call), else
  // final(state), called under a context on meter m (null where no meter is in reach), checked
  // against the result type, or the state.
  finalize(state: Value | null, m: Meter | null = null): Value {
    if (state === null) return { kind: "null" };
    // A database aggregate's final is checked by the final function's call.
    if (this.defFinal !== null) return this.defFinal(m, state);
    if (this.final === null) return state;
    const ctx = this.ctx;
    ctx.bindAgg(this, m);
    const out = this.final(ctx, coerceSigArg(this.state, state));
    ctx.throwUnreported();
    return checkSigValue(out, this.result, () =>
      engineError(
        "data_exception",
        `host aggregate ${this.name} returned a value not matching its declared result type ${sigName(this.result)}`,
      ),
    );
  }
}

// checkSigValue checks a value a host kernel returned against declared type t, as a host function's
// result is checked (extensibility.md §4.2): NULL passes; a value of another kind is 22000 (mismatch's
// error, or a generic one when mismatch is null); an integer outside t's width is 22003; a host value is
// bound to t's entry, which applies its class check; the API's uuid form becomes the engine's.
export function checkSigValue(v: Value, t: HostSig, mismatch: (() => EngineError) | null): Value {
  const wrong = (): EngineError =>
    mismatch !== null
      ? mismatch()
      : engineError("data_exception", `a value not of type ${sigName(t)}`);
  if (v.kind === "host") {
    if (v.entry === t) return v;
    if (!sigIsHost(t) || v.type !== t.name) throw wrong();
    checkHostForm(v, t);
    if (v.entry === undefined) {
      v.entry = t;
      return v;
    }
    return retagHost(v, t);
  }
  if (!valueMatchesResult(v, t)) throw wrong();
  if (v.kind === "uuid") return uuidHostValue(v.bytes);
  if (v.kind === "bytea") return byteaValue(v.bytes);
  if (v.kind === "int" && typeof t === "string" && !inRange(t, v.int)) {
    throw engineError(
      "numeric_value_out_of_range",
      "value out of range for type " + canonicalName(t),
    ).withDataType(canonicalName(t));
  }
  // A json or jsonpath state or result is read through its type's input, as a host function's
  // result is (extensibility.md §4.2).
  return readHostJsonValue(v, null);
}

// newHostAggregate validates a host aggregate registration against the aggregates and functions
// already registered and returns its entry — the check behind EnvironmentBuilder.registerAggregate.
// Throws 42704 for an unknown argument, state or result type name; 22023 for a negative cost, no
// argument types, not exactly one step, a lane step over a type with no lane form, no final when the
// state type is not the result type, no initial state when the first argument type is not the state
// type, an initial state that is NULL or not of the state type, or an empty component identity
// (reserved for jed's own registrations); and 42723 when an aggregate with the same name and argument
// types is already registered or a built-in or host function of another kind (a scalar,
// set-returning or window function, or an ordered-set aggregate) has the name.
export function newHostAggregate(
  existing: readonly HostAggEntry[],
  functionNames: readonly string[],
  types: readonly HostTypeEntry[],
  spec: HostAggregateSpec,
): HostAggEntry {
  const name = spec.name;
  const refuse = (msg: string): EngineError =>
    engineError("invalid_parameter_value", `host aggregate ${name}: ${msg}`);
  const cost = spec.cost ?? 1n;
  if (cost < 0n) throw refuse("cost must be non-negative");
  checkComponentId("host aggregate", name, spec.componentId);
  if (spec.args.length === 0) throw refuse("an aggregate takes at least one argument");
  const step = spec.step ?? null;
  const laneStep = spec.laneStep ?? null;
  if ((step === null) === (laneStep === null))
    throw refuse("exactly one of step or laneStep must be given");
  const argTypes: HostSig[] = [];
  for (const t of spec.args) {
    try {
      argTypes.push(sigType(types, t));
    } catch {
      throw engineError("undefined_object", `host aggregate ${name}: unknown argument type ${t}`);
    }
  }
  let state: HostSig;
  try {
    state = sigType(types, spec.state);
  } catch {
    throw engineError(
      "undefined_object",
      `host aggregate ${name}: unknown state type ${spec.state}`,
    );
  }
  let result: HostSig;
  try {
    result = sigType(types, spec.result);
  } catch {
    throw engineError(
      "undefined_object",
      `host aggregate ${name}: unknown result type ${spec.result}`,
    );
  }
  let laneArgs: LaneForm[] | null = null;
  if (laneStep !== null) {
    laneArgs = [];
    for (const t of argTypes) {
      const form = laneFormOf(t);
      if (form === null) throw refuse(`a lane step cannot take type ${sigName(t)}`);
      laneArgs.push(form);
    }
  }
  const final = spec.final ?? null;
  if (final === null && !sigEqual(state, result))
    throw refuse("without a final function the state type must be the result type");
  const hasInitial = spec.initial !== undefined;
  if (!hasInitial && !sigEqual(argTypes[0]!, state))
    throw refuse("without an initial state the first argument type must be the state type");
  let initial: Value | null = null;
  if (hasInitial) {
    const v = spec.initial!;
    if (v.kind === "null") throw refuse("the initial state must not be NULL");
    try {
      initial = checkSigValue(v, state, null);
    } catch {
      throw refuse(`the initial state is not a value of type ${sigName(state)}`);
    }
  }
  checkNameKind(
    "host aggregate",
    name,
    "aggregate",
    existing.map((a) => a.name),
    functionNames,
  );
  for (const a of existing) {
    if (
      a.name === name &&
      a.argTypes.length === argTypes.length &&
      a.argTypes.every((t, i) => sigEqual(t, argTypes[i]!))
    ) {
      throw engineError(
        "duplicate_function",
        `host aggregate ${name} already registered with this signature`,
      );
    }
  }
  return new HostAggEntry(
    name,
    argTypes,
    state,
    result,
    initial,
    step,
    laneStep,
    laneArgs,
    final,
    spec.orderDependent ?? false,
    cost,
    spec.componentId ?? null,
  );
}

// FuncKind is the kind of a function name (builtin-registration.md D10): every registration under a
// name is of the kind the first one fixed, and jed's own names come first. "none" when no function
// has the name; "scalar" includes a dedicated resolver's; "window" the hypothetical-set names.
export type FuncKind = "none" | "scalar" | "aggregate" | "orderedSet" | "window" | "setReturning";

// describeFuncKind names a kind for a registration error.
export function describeFuncKind(k: FuncKind): string {
  switch (k) {
    case "aggregate":
      return "aggregate";
    case "orderedSet":
      return "ordered-set aggregate";
    case "window":
      return "window function";
    case "setReturning":
      return "set-returning function";
    default:
      return "function";
  }
}

// builtinFuncKind is the kind of a built-in function name, from the shared data: catalog.toml's
// [[window]], [[aggregate]] (and the hand-resolved json[b]_object_agg family and ordered-set
// aggregates), [[set_returning]] and hand_resolved_set_returning names, and, for the scalar kind, its
// function rows, the range constructors and hand_resolved_functions (extensibility.md §4.2.3).
// "none" when no built-in function has the name.
export function builtinFuncKind(name: string): FuncKind {
  if (isWindowOnlyName(name)) return "window";
  if (isOrderedSetAggregateName(name)) return "orderedSet";
  if (isAggregateName(name)) return "aggregate";
  if (isSetReturningName(name)) return "setReturning";
  if (
    isScalarFuncName(name) ||
    isVariadicFuncName(name) ||
    isRangeCtorName(name) ||
    isHandResolvedName(name)
  )
    return "scalar";
  return "none";
}

// nameKind is the kind of name among the registrations so far: a built-in name's, else the kind of
// the host registration that took it first (a host aggregate's or a host function's).
function nameKind(
  name: string,
  hostAggregateNames: readonly string[],
  hostFunctionNames: readonly string[],
): { kind: FuncKind; builtin: boolean } {
  const k = builtinFuncKind(name);
  if (k !== "none") return { kind: k, builtin: true };
  if (hostAggregateNames.includes(name)) return { kind: "aggregate", builtin: false };
  if (hostFunctionNames.includes(name)) return { kind: "scalar", builtin: false };
  return { kind: "none", builtin: false };
}

// checkNameKind is the one-kind-per-name rule at registration (builtin-registration.md D10): what (a
// "host function" or a "host aggregate") registers a name of kind want, 42723 when a built-in or an
// earlier host registration fixed the name as another kind.
export function checkNameKind(
  what: string,
  name: string,
  want: FuncKind,
  hostAggregateNames: readonly string[],
  hostFunctionNames: readonly string[],
): void {
  const { kind, builtin } = nameKind(name, hostAggregateNames, hostFunctionNames);
  if (kind === "none" || kind === want) return;
  const origin = builtin ? "a built-in " : "a host ";
  throw engineError(
    "duplicate_function",
    `${what} ${name}: ${origin}${describeFuncKind(kind)} has this name`,
  );
}

// checkComponentId rejects the reserved empty component identity (builtin-registration.md D5, §3.6
// item 3): it is jed's own registrations', so a host's must name one (22023, as for a host type).
export function checkComponentId(what: string, name: string, id: string | undefined): void {
  if (id === "")
    throw engineError(
      "invalid_parameter_value",
      `${what} ${name}: component identity must not be empty`,
    );
}
