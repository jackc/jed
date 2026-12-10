// Host aggregates (spec/design/extensibility.md §4.2.3, layout-classes.md §7.5 / §13.6 step 6b): a
// host registers PostgreSQL's CREATE AGGREGATE — a state type, an optional initial state, a step and
// an optional final, strict unless declared otherwise, optionally polymorphic, with a declared
// volatility, a "keeps its inputs" fact and a moving-aggregate implementation (builtin-registration.md
// §3.4 item 3) — and SQL calls it wherever a built-in aggregate may be called. The state is a SQL
// value, so a host aggregate is one more accumulator plan ("hostAgg") to every aggregation lane; it
// is never persisted. Mirrors impl/go/host_aggregate.go.

import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter } from "./cost.ts";
import { EngineError, engineError } from "./errors.ts";
import {
  coerceSigArg,
  type HostFunctions,
  HostFuncEntry,
  type HostFunctionSpec,
  valueMatchesResult,
  type Volatility,
} from "./extension.ts";
import { HostContext, type HostInputColl } from "./host_context.ts";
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
import { isAggregateName, isOrderedSetAggregateName, isRangeCtorName } from "./executor.ts";
import type { ReservedTier } from "./reserved_tier.ts";
import { canonicalName, inRange } from "./types.ts";
import { type Engine, type ResolvedType, resolvedToScalar } from "./executor.ts";
import type { AggDef } from "./opdef.ts";
import { sigResolved } from "./host_resolve.ts";
import {
  bindGeneric,
  checkValueOf,
  concreteScalar,
  containerType,
  genericResult,
  type HostResultRule,
  type HostSlot,
  NO_SIG,
  parseHostResult,
  parseHostSlot,
  polymorphicSlotKind,
  remapRule,
  remapSlot,
  slotName,
  slotPolymorphic,
} from "./host_signature.ts";
import type { HostCallInfo } from "./host_typeinfo.ts";
import { resolveEngineAggregate } from "./engine_aggregate.ts";
import type { AggregateKernel, EngineKernelRow } from "./engine_kernel.ts";
import { rtName } from "./scope.ts";
import type { StmtRng } from "./seam.ts";
import { byteaValue, nullValue, type Value } from "./value.ts";

// HostAggregateStep folds one row into a host aggregate's state and returns the new state. `ctx` is
// the call's context (HostContext): it may charge, reserve and check cancellation, and reads the
// session inputs the aggregate's volatility permits (a stable one the input collation, the session
// time zone and the transaction clock); argType, numArgs and resultType describe the aggregate call.
// For a strict aggregate (the default) `state` is never NULL and `args` holds one value per declared
// argument, already converted to the declared types and never NULL (a row with a NULL argument is
// skipped without a call, as PostgreSQL skips it for a strict transition function); returning NULL
// makes the state NULL for the rest of the group: no later row is stepped. A non-strict aggregate's
// step sees NULL arguments and a NULL state. A throw fails the statement. `ctx` and `args` are valid
// only during the call: the engine reuses their storage, so the step must not keep them.
export type HostAggregateStep = (ctx: HostContext, state: Value, args: Value[]) => Value;

// HostAggregateLaneStep folds a run of rows into a host aggregate's state, in row order, and returns
// the state after the last. `ctx` is the call's context, as for HostAggregateStep. `args` holds one Lane per declared argument, each with the same row count
// n ≥ 1 and no NULL. Folding a run in one call or in several must give the same state; the engine
// currently passes runs of one row. Returning NULL ends the fold, as a HostAggregateStep returning
// NULL does. To fail at row i, throw `new HostLaneError(i, cause)`: the statement fails at that row.
// Any other throw fails at the run's first row. `args` are valid only during the call.
export type HostAggregateLaneStep = (ctx: HostContext, state: Value, args: Lane[]) => Value;

// HostAggregateFinal computes a host aggregate's result from its final state, which is never NULL for
// a strict aggregate (a NULL state gives a NULL result without a call); a non-strict aggregate's final
// is called on a NULL state too. `ctx` is the call's context, as for HostAggregateStep. A throw fails
// the statement.
export type HostAggregateFinal = (ctx: HostContext, state: Value) => Value;

// HostOrderedSetFinal computes an ordered-set aggregate's result from its final state and the call's
// direct arguments (HostAggregateSpec.directArgs), one value per declared direct argument, converted
// to the declared types and evaluated once per group. `ctx` is the call's context, as for
// HostAggregateStep. A strict aggregate's final is not called when the state or a direct argument is
// NULL: the result is then NULL, as PostgreSQL calls no strict final function with a NULL argument. A
// throw fails the statement. `state` and `direct` are valid only during the call.
export type HostOrderedSetFinal = (ctx: HostContext, state: Value, direct: Value[]) => Value;

// The spec a host passes to EnvironmentBuilder.registerAggregate (extensibility.md §4.2.3), as
// PostgreSQL's CREATE AGGREGATE declares one. `args`, `state` and `result` name types as a host
// function's argTypes / result do; `args` may be empty, an aggregate called as name(*) (count(*)'s
// form), and may name polymorphic pseudo-types (anyelement, anyarray, anycompatible, …), the state
// and result then polymorphic too, read back from the call's binding. Exactly one of `step` (a row
// step) and `laneStep` (a step over typed columns; every argument must be of a type with a lane form)
// must be given.
//
// A strict aggregate's group folds as PostgreSQL folds a strict transition function: a row with any
// NULL argument is skipped; without an initial state, the first row that passes becomes the state
// without a step; every later row's step replaces the state, until a step returns NULL, which keeps
// the state NULL for the rest of the group. The result is NULL for a NULL state, otherwise
// final(state), or the state itself without a final. A group with no passing row ends in the initial
// state.
//
// A host aggregate may share a built-in aggregate's name (sum over a host type); when both have the
// same argument types, the built-in is called. It may not share any other built-in function's name or
// a host function's.
//
// Instead of a state and a step, an aggregate may name one of jed's aggregate kernels (engineKernel,
// below): `{ name: "total", args: ["money"], result: "decimal", engineKernel: "int64_sum" }` sums an
// int64-class host type as sum(i64) does.
export interface HostAggregateSpec {
  name: string;
  args: string[];
  // The state type; required unless engineKernel is given (which declares none).
  state?: string;
  result: string;
  step?: HostAggregateStep;
  laneStep?: HostAggregateLaneStep;
  // The initial state, a non-NULL value of the state type. Without one, a strict group's first row
  // that passes becomes its state, so the first argument must then be of the state type.
  initial?: Value;
  // Turns the final state into the result. Without one, the result is the state, and the state type
  // must be the result type.
  final?: HostAggregateFinal;
  // The result depends on the order rows reach the step. Recorded, so no later engine change may
  // reorder such an aggregate's rows; use an ORDER BY inside the call to fix the order.
  orderDependent?: boolean;
  // Charged to the statement's execution-cost meter for each row passed to the step (and each inverse
  // call) (default 1n).
  cost?: bigint;
  // A stable string naming the aggregate's implementation independently of its SQL name. Recorded
  // only: an aggregate is never part of a persisted expression.
  componentId?: string;
  // Whether the aggregate folds as PostgreSQL's strict transition function does (default true). A
  // non-strict aggregate's step is called for every row, with its NULL arguments and a NULL state;
  // without an initial state the state starts NULL (no first row is adopted), and a step returning
  // NULL leaves a NULL state the next step receives. Its final function is called for every group, a
  // NULL state included; without one a NULL state is a NULL result. Under DISTINCT a non-strict
  // aggregate folds one NULL argument, as array_agg does. The declaration covers the moving
  // implementation too.
  strict?: boolean;
  // The session inputs the step and final may read through their HostContext (default "immutable":
  // none). A stable aggregate reads the input collation (the collation its text arguments derive), the
  // session time zone and the transaction clock; a volatile one also the random source.
  volatility?: Volatility;
  // The aggregate's state retains its inputs (a collection, as array_agg's does): each row stepped
  // into a group then reserves its arguments' size against the statement's query-memory limit until
  // the group is finalized or, in a moving window frame, the row leaves the frame (memory.md §6.3).
  keepsInputs?: boolean;
  // The moving-aggregate implementation (PostgreSQL's MSTYPE, MSFUNC, MINVFUNC, MINITCOND,
  // MFINALFUNC): a window aggregate over a frame whose start is not UNBOUNDED PRECEDING folds with
  // movingStep from the moving state, and as the frame's start advances, removes each row leaving it
  // with movingInverse, which must undo exactly what movingStep did for that row. movingStep must not
  // return NULL (22004); movingInverse returns NULL to say it cannot remove that row, and the frame is
  // then refolded. Without movingFinal the moving state is the result, so movingState must then be
  // the result type. Strictness is the aggregate's own.
  movingState?: string;
  movingStep?: HostAggregateStep;
  movingInverse?: HostAggregateStep;
  movingInitial?: Value;
  movingFinal?: HostAggregateFinal;
  // orderedSet makes the aggregate an ordered-set aggregate, PostgreSQL's CREATE AGGREGATE name
  // (directArgs ORDER BY args) (extensibility.md §4.2.11): SQL calls it as name(direct…) WITHIN GROUP
  // (ORDER BY aggregated…), `args` its aggregated (WITHIN GROUP) arguments, non-empty, and
  // `directArgs` (default none) its direct ones. Each group's rows are sorted by the WITHIN GROUP keys
  // — each key's ASC or DESC, NULLS FIRST or LAST and collation — and folded into the state with
  // `step` in that order (ties keep the input order), the step seeing the aggregated arguments only;
  // the direct arguments are evaluated once per group and passed to `orderedSetFinal`. The sort
  // buffers the group's rows as an in-aggregate ORDER BY does, charged to query memory and spilled
  // with the group on a file-backed database. An ordered-set aggregate takes a row step (no
  // laneStep), no `final` (its final is `orderedSetFinal`) and no moving implementation (it is never
  // a window function).
  orderedSet?: boolean;
  directArgs?: string[];
  // orderedSetFinal is an ordered-set aggregate's final function, which turns the final state and the
  // call's direct arguments into the result. Without one the result is the state, and the state type
  // must be the result type.
  orderedSetFinal?: HostOrderedSetFinal;
  // hypothetical declares an ordered-set aggregate hypothetical-set, PostgreSQL's HYPOTHETICAL: its
  // last direct arguments, as many as it has aggregated ones, must be of the aggregated arguments'
  // types, one by one (the hypothetical row). As in PostgreSQL it changes how the declaration is
  // checked, not how the aggregate runs: the hypothetical row reaches the final function as its direct
  // arguments and is not inserted into the sorted rows the step sees.
  hypothetical?: boolean;
  // The name of an ENGINE AGGREGATE KERNEL (extensibility.md §4.2.5; engineKernels lists it with
  // `aggregate` set) that computes the aggregate instead of a step and a final: a call runs the
  // engine's own accumulator, as the built-in aggregate the kernel implements does — the same result,
  // errors, cost, DISTINCT, FILTER, ORDER BY and window forms. An aggregate over no argument types
  // names a kernel over none (star_count) and is called as name(*). The argument and result types
  // must meet the kernel's contract: a type its slot admits, or the polymorphic pseudo-type its slot
  // names (anyelement, "any"), whose result the kernel decides per call (array_agg's anyarray). The
  // aggregate's strictness, volatility and retained inputs are the kernel's (a declared one must
  // restate it); its cost is the kernel's alone. Registration fails with 42883 for an unknown kernel;
  // 0A000 for a kernel not offered to a registration, or a host result type; and 22023 for a kernel
  // that is not an aggregate kernel, an argument count or type or a result type the contract does not
  // admit, a declared fact that differs from the kernel's, a declared cost, or a step's part the
  // kernel replaces (a step, a state type, an initial state, a final function, a moving or
  // ordered-set part).
  engineKernel?: string;
}

// HostAggState is the running state a fold reads and writes: the state (null for NULL), begun when
// seen; the session and statement the step's context reads (hostExec, hostRng: null where none); and
// for a moving implementation the rows added and not removed (PostgreSQL's transValueCount).
export type HostAggState = {
  cur: Value | null;
  seen: boolean;
  hostExec?: Engine | null;
  hostRng?: StmtRng | null;
  hostCount?: number;
};

// A registered host aggregate (the internal, defaults-resolved form).
export class HostAggEntry {
  readonly name: string;
  argTypes: HostSig[];
  state: HostSig;
  result: HostSig;
  readonly orderDependent: boolean;
  readonly cost: bigint;
  readonly componentId: string | null;
  // component is the extension-level component the aggregate was registered in, its D1 tier
  // (component_order.ts).
  component = "";
  // The initial state, or null for none (a NULL state).
  initial: Value | null;
  // hasInitial: an initial state is declared (a polymorphic aggregate's is checked, or a database
  // one's read, per call, so initial stays null on its registered entry).
  hasInitial: boolean;
  step: HostAggregateStep | null;
  private readonly laneStep: HostAggregateLaneStep | null;
  // A lane step's argument lane forms, fixed at registration; null otherwise.
  private readonly laneArgs: LaneForm[] | null;
  final: HostAggregateFinal | null;
  // A lane step's reusable one-row columns and lanes.
  private readonly cols: Value[][];
  private readonly lanes = new HostLaneScratch();
  // The call context every step and final is bound on (host_context.ts): a step runs to completion
  // before the next, so one context per entry serves every call.
  private readonly ctx = new HostContext();
  // def is the database's aggregate definition this entry binds (opdef.ts), null for a preloaded
  // one: its step and final call the functions the definition names.
  def: AggDef | null = null;
  // argRTs and resultRT are a database aggregate's argument and result types (a database type, an
  // array or a range has no signature type: argTypes and result hold NO_SIG there), or a generic
  // aggregate's as one call bound them; null otherwise. stateRT is the state type in those cases.
  argRTs: ResolvedType[] | null = null;
  resultRT: ResolvedType | null = null;
  stateRT: ResolvedType | null = null;
  // stepStrict and finalStrict are PostgreSQL's strictness of the transition and final functions: a
  // preloaded aggregate's `strict`, a database aggregate's functions' own.
  stepStrict = true;
  finalStrict = true;
  volatility: Volatility = "immutable";
  keepsInputs = false;
  // moving is the moving-aggregate implementation (same arguments and result; its own state, step,
  // final and initial state), null for none. On a moving entry, inverse is the inverse transition and
  // invStrict its strictness; isMoving marks it (a NULL from its step is 22004).
  moving: HostAggEntry | null = null;
  inverse: HostAggregateStep | null = null;
  invStrict = true;
  isMoving = false;
  // combine names a database aggregate's COMBINEFUNC: recorded and checked, never called (jed
  // combines no partial states, memory.md §6.6.1).
  combine = "";
  // gen and genState are a generic aggregate's signature as a function's (slots and the result, or
  // the state, as the rule), null for a concrete one (resolveAggregateSignature).
  gen: HostFuncEntry | null = null;
  genState: HostFuncEntry | null = null;
  // sqlBind builds a polymorphic CREATE AGGREGATE's step, final and initial state over a call's bound
  // argument, state and result types (bindCall); null otherwise.
  sqlBind:
    | ((c: HostAggEntry, ctys: ResolvedType[], state: ResolvedType, result: ResolvedType) => void)
    | null = null;
  // info and coll are a call's types and input collation (a per-call copy, resolveHostAggregateCall);
  // null on the registered entry.
  info: HostCallInfo | null = null;
  coll: HostInputColl | null = null;
  // orderedSet marks an ordered-set aggregate: argTypes (and argRTs, gen's slots) are its direct
  // arguments, numDirect of them, then its aggregated ones; the step folds the aggregated ones in the
  // WITHIN GROUP order and osFinal (null: the result is the state) takes the state and the direct
  // arguments. hypothetical marks a hypothetical-set aggregate (a declaration only).
  orderedSet = false;
  numDirect = 0;
  hypothetical = false;
  osFinal: HostOrderedSetFinal | null = null;
  // ekernel is the engine aggregate kernel computing the aggregate (HostAggregateSpec.engineKernel),
  // null for a callback one; eagg is it as a call binds it (its accumulator plan and result,
  // executor.ts hostAggregatePlan).
  ekernel: EngineKernelRow | null = null;
  eagg: AggregateKernel | null = null;

  // funcKind is the aggregate's function kind (D10): an ordered-set aggregate's, or a plain
  // aggregate's.
  funcKind(): FuncKind {
    return this.orderedSet ? "orderedSet" : "aggregate";
  }

  // aggregatedTypes is the aggregate's aggregated arguments' signature types: every argument's, or an
  // ordered-set aggregate's after its direct ones.
  aggregatedTypes(): HostSig[] {
    return this.numDirect === 0 ? this.argTypes : this.argTypes.slice(this.numDirect);
  }

  // stateType is the aggregate's state type.
  stateType(): ResolvedType {
    return this.stateRT ?? sigResolved(this.state);
  }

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
    this.hasInitial = initial !== null;
    this.step = step;
    this.laneStep = laneStep;
    this.laneArgs = laneArgs;
    this.final = final;
    this.orderDependent = orderDependent;
    this.cost = cost;
    this.componentId = componentId;
    this.cols = argTypes.map(() => new Array<Value>(1));
  }

  // copy is a copy of this entry (a call's own, which binding and the call's types change), with its
  // own call context.
  copy(): HostAggEntry {
    const e = new HostAggEntry(
      this.name,
      this.argTypes,
      this.state,
      this.result,
      this.initial,
      this.step,
      this.laneStep,
      this.laneArgs,
      this.final,
      this.orderDependent,
      this.cost,
      this.componentId,
    );
    e.copyExtras(this);
    e.moving = this.moving;
    return e;
  }

  // copyExtras copies from's fields beyond the constructor's (not moving, which the caller sets).
  private copyExtras(from: HostAggEntry): void {
    this.hasInitial = from.hasInitial;
    this.component = from.component;
    this.def = from.def;
    this.argRTs = from.argRTs;
    this.resultRT = from.resultRT;
    this.stateRT = from.stateRT;
    this.stepStrict = from.stepStrict;
    this.finalStrict = from.finalStrict;
    this.volatility = from.volatility;
    this.keepsInputs = from.keepsInputs;
    this.inverse = from.inverse;
    this.invStrict = from.invStrict;
    this.isMoving = from.isMoving;
    this.combine = from.combine;
    this.gen = from.gen;
    this.genState = from.genState;
    this.sqlBind = from.sqlBind;
    this.info = from.info;
    this.coll = from.coll;
    this.orderedSet = from.orderedSet;
    this.numDirect = from.numDirect;
    this.hypothetical = from.hypothetical;
    this.osFinal = from.osFinal;
    this.ekernel = from.ekernel;
    this.eagg = from.eagg;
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
    e.copyExtras(this);
    const gen = (f: HostFuncEntry | null): HostFuncEntry | null =>
      f === null
        ? null
        : f.withSigs(
            f.argTypes.map((t) => remapSig(t, remap)),
            f.result,
            f.slots!.map((sl) => remapSlot(sl, remap)),
            remapRule(f.rule!, remap),
          );
    e.gen = gen(this.gen);
    e.genState = gen(this.genState);
    e.moving = this.moving === null ? null : this.moving.remapped(remap);
    return e;
  }

  // bindCall is a generic aggregate's per-call entry, its argument, state and result types those the
  // call bound (ctys, result): its initial state is checked against the bound state type (22023 when
  // it is not of it, as a registration's is).
  bindCall(reg: HostFunctions | null, ctys: ResolvedType[], result: ResolvedType): HostAggEntry {
    // Typed, so a concrete slot beside the polymorphic ones (an ordered-set aggregate's direct
    // argument, or every slot of an aggregate whose state is an array) takes its own type.
    const args = ctys.map((ty) => ({
      src:
        ty.kind === "host"
          ? { kind: "typed" as const, ty: null, host: ty.t, rt: ty }
          : { kind: "typed" as const, ty: resolvedToScalar(ty), rt: ty },
      ty,
      literal: false,
    }));
    const b = bindGeneric(reg, this.genState!, args, false);
    if (b === null) {
      throw engineError(
        "undefined_function",
        `host aggregate ${this.name}: no transition type for these argument types`,
      );
    }
    const state = genericResult(this.genState!, b, ctys);
    const c = this.copy();
    c.argRTs = ctys;
    c.resultRT = result;
    c.stateRT = state;
    if (c.sqlBind !== null) {
      // A polymorphic CREATE AGGREGATE: its functions' calls and its initial state over the bound
      // types.
      c.sqlBind(c, ctys, state, result);
      return c;
    }
    if (c.initial !== null) {
      const v = checkValueOf(c.initial, state);
      if (v === null) {
        throw engineError(
          "invalid_parameter_value",
          `host aggregate ${this.name}: the initial state is not a value of type ${rtName(state)}`,
        );
      }
      c.initial = v;
    }
    return c;
  }

  // fresh is a new group's state: the initial state (begun); a non-strict aggregate's NULL state
  // (begun: its first row is stepped, not adopted); or none.
  fresh(st: HostAggState): void {
    st.cur = this.initial;
    st.seen = this.initial !== null || !this.stepStrict;
    st.hostCount = 0;
  }

  // rowArgs splits one row's operand v into the aggregate's (aggregated) arguments: none for name(*),
  // the value for one argument, a Row's fields for several.
  private rowArgs(v: Value): Value[] {
    switch (this.argTypes.length - this.numDirect) {
      case 0:
        return [];
      case 1:
        return [v];
      default:
        return (v as { fields: Value[] }).fields;
    }
  }

  // fold folds one row's arguments (v: the argument, or a Row of them for several) into the running
  // state st and reports whether the row was added (extensibility.md §4.2.3 "Folding"). A strict
  // aggregate skips a row with a NULL argument; without a state yet, the first argument becomes it,
  // uncharged; a NULL state stays NULL. Otherwise — and for every row of a non-strict aggregate — the
  // declared cost is charged and guarded, the step is called, and its result is checked against the
  // state type; a moving implementation's step may not return NULL (22004).
  fold(st: HostAggState, v: Value, m: Meter): boolean {
    let args = this.rowArgs(v);
    if (this.stepStrict) for (const a of args) if (a.kind === "null") return false;
    const types = this.numDirect === 0 ? this.argTypes : this.aggregatedTypes();
    args = args.map((a, i) => coerceSigArg(types[i]!, a));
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
      if (st.cur.kind === "null") st.cur = null;
      return true;
    }
    if (this.stepStrict && st.cur === null) return false;
    const next = this.callCharged(
      this.step === null,
      this.step,
      st.cur ?? nullValue(),
      args,
      m,
      st.hostExec ?? null,
      st.hostRng ?? null,
    );
    if (this.isMoving && next.kind === "null") {
      throw engineError(
        "null_value_not_allowed",
        "moving-aggregate transition function must not return null",
      );
    }
    st.cur = next.kind === "null" ? null : next;
    st.seen = true;
    return true;
  }

  // unfold removes one row leaving a moving window frame from the moving state st, PostgreSQL's
  // inverse transition (advance_windowaggregate_base): a strict inverse skips a row with a NULL
  // argument, as the step skipped it; the last added row is not removed but the state restarts;
  // otherwise the declared cost is charged and the inverse is called. false when the inverse returned
  // NULL: the frame must be refolded.
  unfold(st: HostAggState, v: Value, m: Meter): boolean {
    let args = this.rowArgs(v);
    if (this.invStrict) for (const a of args) if (a.kind === "null") return true;
    if ((st.hostCount ?? 0) <= 1) {
      this.fresh(st);
      return true;
    }
    const types = this.numDirect === 0 ? this.argTypes : this.aggregatedTypes();
    args = args.map((a, i) => coerceSigArg(types[i]!, a));
    const next = this.callCharged(
      false,
      this.inverse,
      st.cur ?? nullValue(),
      args,
      m,
      st.hostExec ?? null,
      st.hostRng ?? null,
    );
    if (next.kind === "null") return false;
    st.cur = next;
    st.hostCount = (st.hostCount ?? 0) - 1;
    return true;
  }

  // callCharged charges the declared cost, guards, calls fn (the lane step when lane) under the
  // entry's context in the session exec and statement rng, and checks the returned state against the
  // state type (a database aggregate's function call checks its own result).
  private callCharged(
    lane: boolean,
    fn: HostAggregateStep | null,
    cur: Value,
    args: Value[],
    m: Meter,
    exec: Engine | null,
    rng: StmtRng | null,
  ): Value {
    m.charge(this.cost);
    m.guard();
    const ctx = this.ctx;
    ctx.bindAgg(this, m, exec, rng);
    const state = this.def !== null ? cur : coerceSigArg(this.state, cur);
    const next = lane ? this.callStep(ctx, state, args) : fn!(ctx, state, args);
    ctx.throwUnreported();
    cancellationCheckpoint();
    return this.checkState(next);
  }

  // checkState checks a state a step returned against the state type: a database aggregate's step is
  // its transition function's call, which checked it already.
  private checkState(next: Value): Value {
    if (this.def !== null) return next;
    if (this.stateRT !== null) {
      const v = checkValueOf(next, this.stateRT);
      if (v === null) {
        throw engineError(
          "data_exception",
          `host aggregate ${this.name} returned a state not of its state type ${rtName(this.stateRT)}`,
        );
      }
      return v;
    }
    return checkSigValue(next, this.state, () =>
      engineError(
        "data_exception",
        `host aggregate ${this.name} returned a state not of its declared state type ${sigName(this.state)}`,
      ),
    );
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

  // retainedBytes is what one row's arguments retain in the state (memory.md §6.3): a keepsInputs
  // aggregate's argument value_bytes, or its arguments' key_bytes when it has several; nothing
  // otherwise. Charged only for a row the fold added.
  retainedBytes(
    v: Value,
    valueBytes: (v: Value) => number,
    keyBytes: (vs: Value[]) => number,
  ): number {
    const n = this.argTypes.length - this.numDirect;
    if (!this.keepsInputs || n === 0) return 0;
    if (n === 1) return valueBytes(v);
    return keyBytes((v as { fields: Value[] }).fields);
  }

  // finalize is the aggregate's result from its final state (null for NULL): the state without a
  // final function; NULL for a NULL state under a strict final (no call); else final(state), called
  // under a context on meter m (null where no meter is in reach) in the session exec and statement
  // rng, and checked against the result type. An ordered-set aggregate's final also takes the call's
  // direct arguments, and under a strict final a NULL one gives NULL without a call (PostgreSQL's
  // finalize_aggregate).
  finalize(
    state: Value | null,
    m: Meter | null = null,
    exec: Engine | null = null,
    rng: StmtRng | null = null,
    direct: Value[] | null = null,
  ): Value {
    let out: Value;
    if (this.orderedSet) {
      if (this.osFinal === null) return state ?? nullValue();
      const dvals = (direct ?? []).map((a, i) => coerceSigArg(this.argTypes[i]!, a));
      if (this.finalStrict && (state === null || dvals.some((a) => a.kind === "null"))) {
        return nullValue();
      }
      const ctx = this.ctx;
      ctx.bindAgg(this, m, exec, rng);
      const st = state ?? nullValue();
      out = this.osFinal(ctx, this.def !== null ? st : coerceSigArg(this.state, st), dvals);
    } else {
      if (this.final === null) return state ?? nullValue();
      if (state === null && this.finalStrict) return nullValue();
      const ctx = this.ctx;
      ctx.bindAgg(this, m, exec, rng);
      const st = state ?? nullValue();
      out = this.final(ctx, this.def !== null ? st : coerceSigArg(this.state, st));
    }
    this.ctx.throwUnreported();
    // A database aggregate's final is checked by the final function's call.
    if (this.def !== null) return out;
    if (this.resultRT !== null) {
      const v = checkValueOf(out, this.resultRT);
      if (v === null) {
        throw engineError(
          "data_exception",
          `host aggregate ${this.name} returned a value not matching its result type ${rtName(this.resultRT)}`,
        );
      }
      return v;
    }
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

// sameAggSig reports two aggregates of one signature (the duplicate-registration check): their slots
// when generic, else their argument types.
export function sameAggSig(a: HostAggEntry, b: HostAggEntry): boolean {
  if (a.gen !== null || b.gen !== null) {
    if (a.gen === null || b.gen === null) return false;
    const x = a.gen.slots!;
    const y = b.gen.slots!;
    return x.length === y.length && x.every((sl, i) => slotName(sl) === slotName(y[i]!));
  }
  return (
    a.argTypes.length === b.argTypes.length &&
    a.argTypes.every((t, i) => sigEqual(t, b.argTypes[i]!))
  );
}

// aggRuleName spells a generic aggregate's result or state rule (a type or a polymorphic
// pseudo-type).
export function aggRuleName(r: HostResultRule): string {
  if (r.kind === "poly") return r.poly;
  if (r.kind === "fixed") return slotName(r.fixed);
  return "";
}

// genericSpec is the minimal function spec a synthetic signature entry carries.
function genericSpec(name: string): HostFunctionSpec {
  return { name, argTypes: [], result: "" };
}

// genericAggEntry is a synthetic function entry holding a generic aggregate's slots and one rule (its
// result's or its state's): what a call binds through (bindGeneric, genericResult).
export function genericAggEntry(
  name: string,
  argTypes: HostSig[],
  slots: HostSlot[],
  rule: HostResultRule,
): HostFuncEntry {
  return new HostFuncEntry(
    name,
    genericSpec(name),
    argTypes,
    NO_SIG,
    0n,
    null,
    null,
    null,
    null,
    null,
    slots,
    rule,
  );
}

// resolveAggregateSignature reads a host aggregate's argument types as a host function's slots
// (extensibility.md §4.2.6): null when every argument, the state and the result are concrete types,
// else the synthetic function entries whose result rules give the result and the state type a call
// binds (42P13 when no polymorphic argument determines one).
function resolveAggregateSignature(
  types: readonly HostTypeEntry[],
  spec: HostAggregateSpec,
  stateName: string,
): { gen: HostFuncEntry; genState: HostFuncEntry } | null {
  const name = spec.name;
  const slots: HostSlot[] = [];
  let generic = false;
  for (const n of allArgs(spec)) {
    let sl: HostSlot;
    try {
      sl = parseHostSlot(types, n);
    } catch {
      throw engineError("undefined_object", `host aggregate ${name}: unknown argument type ${n}`);
    }
    if (sl.kind !== "exact" && !slotPolymorphic(sl)) {
      throw engineError(
        "invalid_parameter_value",
        `host aggregate ${name}: a family or "any" argument type is not supported`,
      );
    }
    slots.push(sl);
    generic ||= !concreteScalar(sl);
  }
  // A polymorphic, array or range state or result binds per call too (a container is not a
  // signature type).
  const container = (n: string): boolean => {
    if (polymorphicSlotKind(n) !== null) return true;
    try {
      return containerType(types, n) !== null;
    } catch {
      return false;
    }
  };
  if (!generic && !container(stateName) && !container(spec.result)) return null;
  const rule = (tname: string, what: string): HostResultRule => {
    let r: HostResultRule;
    try {
      r = parseHostResult(types, name, tname, slots);
    } catch (err) {
      const code = err instanceof EngineError ? err.state : null;
      if (code === "invalid_function_definition") {
        throw engineError(
          "invalid_function_definition",
          `host aggregate ${name}: cannot determine ${what} data type`,
        );
      }
      if (code === "undefined_object") {
        const w = what.endsWith("ition") ? what.slice(0, -"ition".length) : what;
        throw engineError("undefined_object", `host aggregate ${name}: unknown ${w} type ${tname}`);
      }
      throw err;
    }
    if (r.kind === "promoted" || r.kind === "sameAs") {
      throw engineError(
        "invalid_parameter_value",
        `host aggregate ${name}: a ${what} type is a type or a polymorphic pseudo-type`,
      );
    }
    return r;
  };
  const resRule = rule(spec.result, "result");
  const stRule = rule(stateName, "transition");
  const argTypes = slots.map((sl) => (concreteScalar(sl) ? sl.sig : NO_SIG));
  return {
    gen: genericAggEntry(name, argTypes, slots, resRule),
    genState: genericAggEntry(name, argTypes, slots, stRule),
  };
}

// newHostAggregate validates a host aggregate registration against the aggregates and functions
// already registered and returns its entry — the check behind EnvironmentBuilder.registerAggregate.
// Throws 42704 for an unknown argument, state or result type name; 42P13 for a polymorphic state or
// result type no polymorphic argument determines; 22023 for a negative cost, an unknown volatility,
// not exactly one step, a family or "any" argument, a lane step over no arguments, a polymorphic
// argument or a type with no lane form, no final when the state type is not the result type, no
// initial state for a strict aggregate when the first argument type is not the state type (or it has
// no arguments), an initial state that is NULL or not of the state type, an incomplete or
// inconsistent moving implementation, or an empty component identity (reserved for jed's own
// registrations); and 42723 when an aggregate with the same name and argument types is already
// registered or a built-in or host function of another kind (a scalar, set-returning or window
// function, or an ordered-set aggregate) has the name.
export function newHostAggregate(
  existing: readonly HostAggEntry[],
  functions: readonly KindedFunction[],
  types: readonly HostTypeEntry[],
  spec: HostAggregateSpec,
  reserved: ReservedTier,
): HostAggEntry {
  const entry = resolveHostAggregate(types, spec);
  checkNameKind("host aggregate", spec.name, entry.funcKind(), existing, functions, reserved);
  for (const a of existing) {
    if (a.name === entry.name && sameAggSig(a, entry)) {
      throw engineError(
        "duplicate_function",
        `host aggregate ${spec.name} already registered with this signature`,
      );
    }
  }
  return entry;
}

// allArgs is every declared argument of the spec: an ordered-set aggregate's direct ones, then its
// aggregated ones.
function allArgs(spec: HostAggregateSpec): string[] {
  return spec.directArgs === undefined ? spec.args : [...spec.directArgs, ...spec.args];
}

// aggregatedWord is "aggregated " for an ordered-set aggregate (whose step takes its aggregated
// arguments), "" otherwise, for a registration message.
function aggregatedWord(spec: HostAggregateSpec): string {
  return spec.orderedSet === true ? "aggregated " : "";
}

// checkOrderedSetShape checks what an ordered-set or hypothetical-set declaration adds
// (extensibility.md §4.2.11): an ordered-set aggregate takes an aggregated argument, a row step, its
// final through orderedSetFinal and no moving implementation (22023); orderedSetFinal and directArgs
// need an ordered-set aggregate (22023); only an ordered-set aggregate is hypothetical, and a
// hypothetical one's last direct arguments match its aggregated arguments type by type (PostgreSQL's
// 42P13s).
function checkOrderedSetShape(types: readonly HostTypeEntry[], spec: HostAggregateSpec): void {
  const name = spec.name;
  const refuse = (msg: string): EngineError =>
    engineError("invalid_parameter_value", `host aggregate ${name}: ${msg}`);
  if (spec.orderedSet !== true) {
    if (spec.hypothetical === true) {
      throw engineError(
        "invalid_function_definition",
        `host aggregate ${name}: only ordered-set aggregates can be hypothetical`,
      );
    }
    if (spec.orderedSetFinal !== undefined) {
      throw refuse("orderedSetFinal needs an ordered-set aggregate");
    }
    if (spec.directArgs !== undefined) throw refuse("directArgs needs an ordered-set aggregate");
    return;
  }
  const direct = spec.directArgs ?? [];
  const nagg = spec.args.length;
  if (nagg < 1) throw refuse("an ordered-set aggregate takes at least one aggregated argument");
  if (spec.final !== undefined) {
    throw refuse("an ordered-set aggregate's final function is set with orderedSetFinal");
  }
  if (hasMoving(spec)) throw refuse("an ordered-set aggregate has no moving implementation");
  if (spec.laneStep !== undefined || spec.step === undefined) {
    throw refuse("an ordered-set aggregate takes a row step");
  }
  if (spec.hypothetical === true) {
    let match = direct.length >= nagg;
    for (let i = 0; match && i < nagg; i++) {
      try {
        const d = parseHostSlot(types, direct[direct.length - nagg + i]!);
        const g = parseHostSlot(types, spec.args[i]!);
        match = slotName(d) === slotName(g);
      } catch {
        match = true;
      }
    }
    if (!match) {
      throw engineError(
        "invalid_function_definition",
        `host aggregate ${name}: a hypothetical-set aggregate must have direct arguments matching its aggregated arguments`,
      );
    }
  }
}

// hasMoving reports a spec declaring any part of a moving implementation.
function hasMoving(spec: HostAggregateSpec): boolean {
  return (
    spec.movingState !== undefined ||
    spec.movingStep !== undefined ||
    spec.movingInverse !== undefined ||
    spec.movingInitial !== undefined ||
    spec.movingFinal !== undefined
  );
}

// resolveKernelAggregate resolves host aggregate spec, which names an engine aggregate kernel, as
// registerAggregate does (a CREATE AGGREGATE … (KERNEL = …) definition binds through it).
export function resolveKernelAggregate(
  types: readonly HostTypeEntry[],
  spec: HostAggregateSpec,
): HostAggEntry {
  return resolveEngineAggregate(types, spec, (state) =>
    resolveAggregateSignature(types, spec, state),
  );
}

// resolveHostAggregate validates a host aggregate and resolves its type names (the registration half
// of newHostAggregate, before the name checks).
function resolveHostAggregate(
  types: readonly HostTypeEntry[],
  spec: HostAggregateSpec,
): HostAggEntry {
  const name = spec.name;
  const refuse = (msg: string): EngineError =>
    engineError("invalid_parameter_value", `host aggregate ${name}: ${msg}`);
  const cost = spec.cost ?? 1n;
  if (cost < 0n) throw refuse("cost must be non-negative");
  checkComponentId("host aggregate", name, spec.componentId);
  if (spec.engineKernel !== undefined) {
    return resolveEngineAggregate(types, spec, (state) =>
      resolveAggregateSignature(types, spec, state),
    );
  }
  const stateName = spec.state;
  if (stateName === undefined) throw refuse("a state type must be given");
  const volatility = spec.volatility ?? "immutable";
  if (volatility !== "immutable" && volatility !== "stable" && volatility !== "volatile") {
    throw refuse(`unknown volatility ${String(volatility)}`);
  }
  checkOrderedSetShape(types, spec);
  const step = spec.step ?? null;
  const laneStep = spec.laneStep ?? null;
  if ((step === null) === (laneStep === null))
    throw refuse("exactly one of step or laneStep must be given");
  const strict = spec.strict ?? true;
  const numDirect = spec.orderedSet === true ? (spec.directArgs ?? []).length : 0;
  const osFinal = spec.orderedSetFinal ?? null;
  const ordered = (e: HostAggEntry): HostAggEntry => {
    e.orderedSet = spec.orderedSet === true;
    e.numDirect = numDirect;
    e.hypothetical = spec.hypothetical === true;
    e.osFinal = osFinal;
    return e;
  };
  const sig = resolveAggregateSignature(types, spec, stateName);
  if (sig !== null) {
    // A polymorphic aggregate: what can be checked before a call binds its types (the initial state
    // and the state-is-result rules wait for the call, bindCall).
    const { gen, genState } = sig;
    if (laneStep !== null) throw refuse("a lane step takes concrete argument types");
    if (hasMoving(spec)) throw refuse("a polymorphic aggregate has no moving implementation");
    if (
      spec.final === undefined &&
      osFinal === null &&
      aggRuleName(gen.rule!) !== aggRuleName(genState.rule!)
    ) {
      throw refuse("without a final function the state type must be the result type");
    }
    if (
      strict &&
      spec.initial === undefined &&
      (gen.slots!.length === numDirect ||
        slotName(gen.slots![numDirect]!) !== aggRuleName(genState.rule!))
    ) {
      throw refuse(
        `without an initial state a strict aggregate's first ${aggregatedWord(spec)}argument type must be the state type`,
      );
    }
    if (spec.initial !== undefined && spec.initial.kind === "null") {
      throw refuse("the initial state must not be NULL");
    }
    const e = new HostAggEntry(
      name,
      gen.argTypes,
      NO_SIG,
      NO_SIG,
      spec.initial ?? null,
      step,
      null,
      null,
      spec.final ?? null,
      spec.orderDependent ?? false,
      cost,
      spec.componentId ?? null,
    );
    e.stepStrict = strict;
    e.finalStrict = strict;
    e.volatility = volatility;
    e.keepsInputs = spec.keepsInputs ?? false;
    e.gen = gen;
    e.genState = genState;
    return ordered(e);
  }
  const argTypes: HostSig[] = [];
  for (const t of allArgs(spec)) {
    try {
      argTypes.push(sigType(types, t));
    } catch {
      throw engineError("undefined_object", `host aggregate ${name}: unknown argument type ${t}`);
    }
  }
  let state: HostSig;
  try {
    state = sigType(types, stateName);
  } catch {
    throw engineError(
      "undefined_object",
      `host aggregate ${name}: unknown state type ${stateName}`,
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
    if (argTypes.length === 0) throw refuse("a lane step takes at least one argument");
    laneArgs = [];
    for (const t of argTypes) {
      const form = laneFormOf(t);
      if (form === null) throw refuse(`a lane step cannot take type ${sigName(t)}`);
      laneArgs.push(form);
    }
  }
  const final = spec.final ?? null;
  if (final === null && osFinal === null && !sigEqual(state, result))
    throw refuse("without a final function the state type must be the result type");
  const hasInitial = spec.initial !== undefined;
  if (
    strict &&
    !hasInitial &&
    (argTypes.length === numDirect || !sigEqual(argTypes[numDirect]!, state))
  ) {
    throw refuse(
      `without an initial state a strict aggregate's first ${aggregatedWord(spec)}argument type must be the state type`,
    );
  }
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
  const entry = new HostAggEntry(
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
  entry.stepStrict = strict;
  entry.finalStrict = strict;
  entry.volatility = volatility;
  entry.keepsInputs = spec.keepsInputs ?? false;
  if (hasMoving(spec)) {
    if (spec.movingStep === undefined || spec.movingInverse === undefined) {
      throw refuse("a moving implementation needs a moving step and inverse");
    }
    let mstate: HostSig;
    try {
      mstate = sigType(types, spec.movingState ?? "");
    } catch {
      throw engineError(
        "undefined_object",
        `host aggregate ${name}: unknown moving state type ${spec.movingState ?? ""}`,
      );
    }
    const mfinal = spec.movingFinal ?? null;
    if (mfinal === null && !sigEqual(mstate, result)) {
      throw refuse("without a moving final function the moving state type must be the result type");
    }
    const mHasInitial = spec.movingInitial !== undefined;
    if (strict && !mHasInitial && (argTypes.length === 0 || !sigEqual(argTypes[0]!, mstate))) {
      throw refuse(
        "without a moving initial state a strict aggregate's first argument type must be the moving state type",
      );
    }
    let minitial: Value | null = null;
    if (mHasInitial) {
      const v = spec.movingInitial!;
      if (v.kind === "null") throw refuse("the moving initial state must not be NULL");
      try {
        minitial = checkSigValue(v, mstate, null);
      } catch {
        throw refuse(`the moving initial state is not a value of type ${sigName(mstate)}`);
      }
    }
    const m = new HostAggEntry(
      name,
      argTypes,
      mstate,
      result,
      minitial,
      spec.movingStep,
      null,
      null,
      mfinal,
      spec.orderDependent ?? false,
      cost,
      spec.componentId ?? null,
    );
    m.stepStrict = strict;
    m.finalStrict = strict;
    m.volatility = volatility;
    m.keepsInputs = spec.keepsInputs ?? false;
    m.inverse = spec.movingInverse;
    m.invStrict = strict;
    m.isMoving = true;
    entry.moving = m;
  }
  return ordered(entry);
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

// builtinFuncKind is the kind reserved tier t fixed for name (builtin-registration.md D10), from its
// registrations: catalog.toml's [[window]], [[aggregate]] (and the hand-resolved json[b]_object_agg
// family and ordered-set aggregates), [[set_returning]] and hand_resolved_set_returning names, and,
// for the scalar kind, its function rows, the range constructors and hand_resolved_functions
// (extensibility.md §4.2.3). "none" when no built-in function has the name.
export function builtinFuncKind(t: ReservedTier, name: string): FuncKind {
  if (t.isWindowOnlyName(name)) return "window";
  if (isOrderedSetAggregateName(name)) return "orderedSet";
  if (isAggregateName(t, name)) return "aggregate";
  if (t.isSetReturningName(name)) return "setReturning";
  if (t.isScalarFunc(name) || isRangeCtorName(name) || t.isHandResolved(name)) return "scalar";
  return "none";
}

// nameKind is the kind of name among the registrations so far: a built-in name's, else the kind of
// the host registration that took it first (a host aggregate's or a host function's).
function nameKind(
  name: string,
  hostAggregates: readonly KindedFunction[],
  hostFunctions: readonly KindedFunction[],
  reserved: ReservedTier,
): { kind: FuncKind; builtin: boolean } {
  const k = builtinFuncKind(reserved, name);
  if (k !== "none") return { kind: k, builtin: true };
  const a = hostAggregates.find((g) => g.name === name);
  if (a !== undefined) return { kind: a.funcKind(), builtin: false };
  const f = hostFunctions.find((g) => g.name === name);
  if (f !== undefined) return { kind: f.funcKind(), builtin: false };
  return { kind: "none", builtin: false };
}

// KindedFunction is a registered host function as the one-kind-per-name rule reads it: its name
// and its kind (HostFuncEntry).
export type KindedFunction = { readonly name: string; funcKind(): FuncKind };

// checkNameKind is the one-kind-per-name rule at registration (builtin-registration.md D10): what (a
// "host function" or a "host aggregate") registers a name of kind want, 42723 when a built-in or an
// earlier host registration fixed the name as another kind. reserved is the builder's reserved tier.
export function checkNameKind(
  what: string,
  name: string,
  want: FuncKind,
  hostAggregates: readonly KindedFunction[],
  hostFunctions: readonly KindedFunction[],
  reserved: ReservedTier,
): void {
  const { kind, builtin } = nameKind(name, hostAggregates, hostFunctions, reserved);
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
