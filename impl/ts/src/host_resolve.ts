// Host-call matching over host types (spec/design/host-types.md §6.2), host-operator resolution
// (spec/design/extensibility.md §4.2.2), the host casts (host-types.md §5) and the unavailable-type
// gates (§9) — mirrors impl/go/host_resolve.go.

import type { FuncKind } from "./host_aggregate.ts";
import type { HostContext, HostInputColl } from "./host_context.ts";
import type { AlterTable, BinaryOp, Expr } from "./ast.ts";
import {
  type ColType,
  type Column,
  colTypeHost,
  hostColType,
  scalarColType,
  type Table,
} from "./catalog.ts";
import { Meter } from "./cost.ts";
import { Environment, operatorProbeEnvironment } from "./environment.ts";
import { EngineError, atPosition, engineError } from "./errors.ts";
import { evalRangeCtor, exprLocation, resolveTypeAndTypmod } from "./eval_ops.ts";
import { applyFloatConv, evalExpr } from "./eval.ts";
import {
  bareStringLiterals,
  EMPTY_CTE_CTX,
  Engine,
  type EvalEnv,
  slotMatches,
  resolvedTypeEqual,
  type AggCtx,
  type FloatConv,
  type FuncCallArgs,
  type RExpr,
  type KeyMatch,
  keyMatches,
  estimatorLiteral,
  type ResolvedType,
  resolveCoercedHostCall,
  resolveHostLiteralCall,
  resolveFuncCall,
  resolvedToScalar,
  rexprIsConstant,
  valueToRExpr,
} from "./executor.ts";
import { type HostFuncEntry, type HostFunctions, lookupCast, sigCollatable } from "./extension.ts";
import { HostValueRun } from "./host_batch.ts";
import { InputZone, renderTimestamptzIn } from "./timezone.ts";
import { castAppliesIn, lookupPreloadedCast } from "./cast_registry.ts";
import {
  type HostCastEntry,
  type HostGistEntry,
  type HostGistPredicate,
  type HostSig,
  type HostTypeEntry,
  type HostValue,
  hostOutput,
  parseHost,
  parseTypeInputIn,
  preloadedNamed,
  sameSig,
  type HostOperand,
  arrayOperand,
  setOperatorHooks,
  sigEqual,
  sigIsHost,
  sigNodeScalar,
  sigIsRegistered,
  sigName,
  UUID_HOST,
  BYTEA_HOST,
  TIME_HOST,
  DATE_HOST,
  TIMESTAMP_HOST,
  TIMESTAMPTZ_HOST,
  INTERVAL_HOST,
  rtIsTime,
  rtIsDate,
  rtIsTimestamp,
  rtIsTimestamptz,
  rtIsInterval,
  parseTypeInput,
  readTypmodInput,
  rtRendersInZone,
  type TypmodParts,
} from "./host_type.ts";
import { hostTypmodIn, hostTypmodInputNode, hostTypmodNode } from "./host_typmod.ts";
import { COSTS } from "./costs.ts";
import { NEG_INFINITY, POS_INFINITY } from "./timestamp.ts";
import { constArgValue, prepareHostCall } from "./host_prepare.ts";
import { callInfoOf } from "./host_typeinfo.ts";
import { parseHostSlot, genericResult, NO_SIG, slotName } from "./host_signature.ts";
import { coerceDomainArgs, funcKey, funcTypeSpelling } from "./funcdef.ts";
import { defTypeOf, operKey } from "./opdef.ts";
import {
  callForms,
  checkNamedCall,
  finishHostCall,
  formIndexes,
  formSigs,
  namedCallNoMatch,
  operatorForms,
} from "./host_call_form.ts";
import {
  castsHostToBuiltin,
  hostSlotConvert,
  isHostRegistered,
  probeHostArg,
} from "./host_unify.ts";
import { HOST_PREDICATE_OPERATORS, type OperatorDesc } from "./operators.ts";
import { builtinTier, type ReservedTier } from "./reserved_tier.ts";
import { isAdaptableOperand, resolveParamNode } from "./kernels.ts";
import {
  adoptUnknownArg,
  binaryOpSymbol,
  castToBpchar,
  castToText,
  combineDeriv,
  type Deriv,
  deriveCollation,
  deriveTypmod,
  castMissingError,
  markProbe,
  resolve,
  resolveArg,
  resolveBuiltinBinary,
  rewindProbe,
} from "./resolve.ts";
import { ParamTypes, resolvedTypeOf, rtName, Scope } from "./scope.ts";
import type { StmtRng } from "./seam.ts";
import {
  type ScalarType,
  type Type,
  isBpchar,
  isDecimal,
  isText,
  isTextLike,
  typeHostEntry,
} from "./types.ts";
import { pushdownSafe } from "./rewrite.ts";
import { castTrapClass, hostTrapClass, nonTrapping } from "./trap_class.ts";
import {
  classCarrier,
  ENGINE_KERNEL_BINDERS,
  kernelArgs,
  type KernelBinding,
  kregOf,
} from "./engine_kernel.ts";
import { bpcharValue, textValue, type Value } from "./value.ts";

// ---- signature helpers -----------------------------------------------------------------------

// hostRegistryOf is the statement's frozen host registry (null when the environment registers no
// host function or type).
export function hostRegistryOf(scope: Scope): HostFunctions | null {
  return scope.bindings ?? scope.catalog.hostRegistry();
}

// reservedTierOf is registry reg's reserved tier (builtin-registration.md §7 step 6a). A place with
// no registry reads the process-wide built-in registry's (§2), which every environment shares.
export function reservedTierOf(reg: HostFunctions | null): ReservedTier {
  return reg === null ? builtinTier() : reg.reservedTier();
}

// reservedOf is the reserved tier of the statement's registry.
export function reservedOf(scope: Scope): ReservedTier {
  return reservedTierOf(hostRegistryOf(scope));
}

// hostTypeNamed is the type entry SQL finds by name on the host-type path: a preloaded type, else a
// registered host type (host-types.md §2.2).
export function hostTypeNamed(reg: HostFunctions | null, name: string): HostTypeEntry | null {
  return preloadedNamed(name) ?? reg?.hostType(name) ?? null;
}

// sigOfResolved maps a resolved type to a host signature type, the type a registry entry (a host
// function's parameter or result, a cast's source or target) names: every preloaded type, the json
// types included (host-types.md §2.2), and every host type. null for a container, NULL or any type no
// host signature can name (an enum, a composite). A preloaded type is named by its built-in scalar (a
// host function declares `uuid` as it declares any built-in type). The json types are mapped here, not
// by resolvedToScalar, whose callers read a scalar for rules the json types take no part in.
export function sigOfResolved(t: ResolvedType): HostSig | null {
  switch (t.kind) {
    case "host":
      return t.t.scalar ?? t.t;
    default:
      return resolvedToScalar(t);
  }
}

// The canonical operand key of an operator includes an array's element type.
export function operandOfResolved(t: ResolvedType): HostOperand | null {
  return t.kind === "array" ? `${rtName(t.elem)}[]` : sigOfResolved(t);
}

// sigResolved is a signature type as a resolved expression type.
export function sigResolved(t: HostSig): ResolvedType {
  return typeof t === "string" ? resolvedTypeOf(t) : { kind: "host", t };
}

// sigColType is a signature type as a storage type.
export function sigColType(t: HostSig): ColType {
  return typeof t === "string" ? scalarColType(t) : hostColType(t);
}

// hostCallNode builds the call node of host function id: a function call named label, or (op) a
// host operator spelled label. A function naming an engine kernel binds to the kernel's built-in node
// (engineKernelCallNode).
export function hostCallNode(
  reg: HostFunctions,
  id: number,
  label: string,
  args: RExpr[],
  op: boolean,
): { node: RExpr; type: ResolvedType } {
  const fn = reg.functionAt(id);
  if (fn.ekernel !== null) return engineKernelCallNode(fn, id, label, args, op);
  if (fn.rule !== null) {
    // A generic function matched exactly has only concrete scalar argument slots, so its rule is a
    // fixed (container) type or the type of one of them (extensibility.md §4.2.6).
    const result =
      fn.rule.kind === "sameAs"
        ? sigResolved(fn.argTypes[fn.rule.arg]!)
        : genericResult(fn, null, null);
    return genericHostCallNode(
      reg,
      id,
      label,
      args,
      fn.argTypes,
      fn.argTypes.map(sigResolved),
      result,
      op,
    );
  }
  return {
    node: {
      kind: "hostFunc",
      id,
      fn,
      name: label,
      args,
      result: fn.result,
      op,
      argTypes: fn.argTypes,
      volatile: fn.volatility === "volatile",
      trap: hostTrapClass(fn),
      cost: fn.cost,
      operator: op ? reg.operatorOf(label, id) : null,
      strict: fn.strict,
      coll: null,
      info: fn.staticInfo,
    },
    type: sigResolved(fn.result),
  };
}

// genericHostCallNode builds the call node of generic host function id (extensibility.md §4.2.6) for
// one call: argSigs are the per-call types its arguments convert to, argTypes the types its kernel
// receives them as (HostContext.argType), and result the type its rule decided, which the kernel's
// result is checked against.
export function genericHostCallNode(
  reg: HostFunctions,
  id: number,
  label: string,
  args: RExpr[],
  argSigs: readonly HostSig[],
  argTypes: readonly ResolvedType[],
  result: ResolvedType,
  op = false,
): { node: RExpr; type: ResolvedType } {
  const fn = reg.functionAt(id);
  if (fn.ekernel !== null) {
    // A generic function naming an engine kernel (family slots, builtin-registration.md §7 step 6c
    // item 3) is the built-in node running the kernel at the call's types.
    const sig = sigOfResolved(result) ?? NO_SIG;
    return engineKernelNode(fn, id, label, args, argTypes, sig, op, argSigs);
  }
  return {
    node: {
      kind: "hostFunc",
      id,
      fn,
      name: label,
      args,
      result: sigOfResolved(result) ?? NO_SIG,
      op,
      argTypes: argSigs,
      volatile: fn.volatility === "volatile",
      trap: hostTrapClass(fn),
      cost: fn.cost,
      operator: op ? reg.operatorOf(label, id) : null,
      strict: fn.strict,
      coll: null,
      res: result,
      info: callInfoOf(argTypes, result),
    },
    type: result,
  };
}

// engineKernelCallNode binds a call of host function fn (id), which names an engine kernel, to the
// built-in node that runs the kernel (engine_kernel.ts), carrying the registration on its kreg.
function engineKernelCallNode(
  fn: HostFuncEntry,
  id: number,
  label: string,
  args: RExpr[],
  op: boolean,
): { node: RExpr; type: ResolvedType } {
  return engineKernelNode(fn, id, label, args, fn.argTypes.map(sigResolved), fn.result, op);
}

// engineKernelNode is the built-in node running function fn's engine kernel over args, of types tys,
// at result type result, bound as registration id (engineKernelCallNode; a generic function's call
// passes the types its binding decided, genericHostCallNode).
function engineKernelNode(
  fn: HostFuncEntry,
  id: number,
  label: string,
  args: RExpr[],
  tys: readonly ResolvedType[],
  result: HostSig,
  op: boolean,
  argSigs: readonly HostSig[] = fn.argTypes,
): { node: RExpr; type: ResolvedType } {
  const k = fn.ekernel!;
  // The kernel computes at its result type: a built-in one, or a host type's class carrier.
  let carrier: ScalarType | null = null;
  let hostResult: HostTypeEntry | null = null;
  if (sigIsRegistered(result)) {
    hostResult = result;
    carrier = classCarrier(result.cls);
  } else if (result !== NO_SIG) {
    // A scalarless built-in result (uuid, bytea: builtin-registration.md §3.6 item 5) has no scalar;
    // an interval's computes at its class's carrier.
    carrier = sigNodeScalar(result);
  }
  // Only an unoffered kernel's binder may throw, and no registration names one.
  const node = ENGINE_KERNEL_BINDERS.get(k.name)!({
    k,
    args,
    tys,
    lhs: null,
    rhs: null,
    elem: null,
    result: carrier,
    scope: null,
    params: null,
  });
  const kreg: KernelBinding = {
    fn: id,
    argTypes: argSigs,
    usesHostTypes: hostResult !== null || argSigs.some(sigIsRegistered),
    label,
    op,
    hostResult,
    def: fn.def !== null,
    castKernel: fn.castKernel,
  };
  (node as { kreg?: KernelBinding }).kreg = kreg;
  return { node, type: sigResolved(result) };
}

// callEngineKernel runs function fn's engine kernel on one row of argument values: the per-value call
// of a cast's function (an array's elements, a reconciled IN list or subquery, a set operation's
// column, a store), whose loop has charged the kernel's cost, so the node runs on a scratch meter
// rather than charging it again. The node, built once per function, reads the values as its columns.
export function callEngineKernel(fn: HostFuncEntry, ctx: HostContext, vals: Value[]): Value {
  let node = engineKernelNodes.get(fn);
  if (node === undefined) {
    const cols: RExpr[] = fn.argTypes.map((_, i) => ({ kind: "column", index: i }));
    node = engineKernelCallNode(fn, -1, fn.ekernel!.name, cols, false).node;
    engineKernelNodes.set(fn, node);
  }
  const exec = ctx.boundExec();
  if (exec === null) return evalExpr(node, vals, kernelEvalEnv(null, null), new Meter());
  return evalExpr(node, vals, kernelEvalEnv(exec, ctx.boundRng()), exec.session.scratchMeter());
}

// engineKernelNodes caches callEngineKernel's node per function entry.
const engineKernelNodes = new WeakMap<HostFuncEntry, RExpr>();

// kernelEvalEnv is the evaluation environment of callEngineKernel's node: the executing engine's
// session and statement (a stable kernel reads its time zone and clock), and no row source,
// parameter or subquery.
function kernelEvalEnv(exec: Engine | null, rng: StmtRng | null): EvalEnv {
  return {
    params: [],
    outer: [],
    runSubquery: () => {
      throw new Error("jed: a kernel cast's node runs no subquery");
    },
    environment: (exec?.session.environment ?? null) as Environment,
    rng: rng as StmtRng,
    ctes: EMPTY_CTE_CTX,
    exec: exec as Engine,
  };
}

// hostCallId is the host function a call node produced by hostCallNode calls: a hostFunc node's, or
// the registration on an engine kernel's built-in node; null for any other node.
export function hostCallId(node: RExpr): number | null {
  if (node.kind === "hostFunc") return node.id;
  return kregOf(node)?.fn ?? null;
}

// Record the selected catalog signature before a kernel can erase it from the plan. An
// operator depends on its implementation separately. Nested view traces are suspended.
export function noteViewCall(
  scope: Scope,
  params: ParamTypes | null,
  reg: HostFunctions,
  id: number,
  name: string,
  op: boolean,
): void {
  if (!params?.viewCalls || scope.catalog.viewTrace === null) return;
  if (op) {
    const d = reg.operatorOf(name, id)?.def;
    if (d) params.viewCalls.push("operator " + operKey(d));
  } else {
    const d = reg.functionAt(id).def;
    if (d) params.viewCalls.push("function " + funcKey(d));
  }
}

// noteHostCall records, on the statement being resolved, what a call of host function id implies
// for a lane attempt: a volatile function's effect cannot be taken back by a discarded attempt, so
// a subquery body that calls one is not attempt-safe (cost.md §6.1); a non-volatile one is, as a
// non-volatile built-in is (builtin-registration.md §3.3 item 4).
export function noteHostCall(params: ParamTypes | null, reg: HostFunctions, id: number): void {
  if (params === null) return;
  const fn = reg.functionAt(id);
  if (fn.volatility === "volatile") params.attemptUnsafe = true;
  if (fn.def !== null && fn.volatility !== "immutable") {
    // A database's function is a built-in's peer: one not immutable keeps its call out of an index
    // or generation expression by PostgreSQL's rule (42P17), where a preloaded host function's own
    // rule speaks (collectHostDeps).
    params.nonimmutable = true;
  }
}

// hostCastNode wraps arg in the registered cast's function call, which is strict whatever the
// function declares (HostFunctionSpec.strict).
export function hostCastNode(reg: HostFunctions, c: HostCastEntry, arg: RExpr): RExpr {
  const fn = reg.functionAt(c.fn);
  const label = fn.castKernel ? fn.ekernel!.name : fn.name;
  // A catalog cast calls its function over the cast's own resolved types.
  const node =
    c.dstRT === undefined
      ? hostCallNode(reg, c.fn, label, [arg], false).node
      : genericHostCallNode(reg, c.fn, label, [arg], fn.argTypes, [c.srcRT!], c.dstRT).node;
  if (node.kind === "hostFunc") {
    node.strict = true;
    node.viaCast = true;
  } else {
    kregOf(node)!.viaCast = true;
  }
  return node;
}

// castTargetType is the type cast c converts to.
export function castTargetType(c: HostCastEntry): ResolvedType {
  return c.dstRT ?? sigResolved(c.target);
}

// completeHostCall finishes host call node r of a call or operator whose arguments are args as
// written: its input collation, then its prepare hook (host_prepare.ts), which may read it.
export function completeHostCall(
  scope: Scope,
  params: ParamTypes | null,
  r: RExpr,
  args: readonly Expr[],
): void {
  noteHostInputCollation(scope, r, args);
  prepareHostCall(scope, params, r);
}

// noteHostInputCollation records host call node r's input collation (HostContext.collation): the
// derivation its collatable arguments combine to, as a built-in call's (collation.md §1). An explicit
// conflict is the derivation's own error; two implicit collations are recorded indeterminate, an
// error only when the kernel reads it (PostgreSQL's rule for a function's input collation).
export function noteHostInputCollation(scope: Scope, r: RExpr, args: readonly Expr[]): void {
  if (r.kind !== "hostFunc") return;
  const sigs = r.callSigs ?? r.argTypes;
  if (args.length !== sigs.length) return;
  const coll = hostInputCollation(scope, sigs, args);
  if (coll !== null) r.coll = coll;
}

// hostInputCollation is the input collation a host call's collatable arguments (of types sigs)
// derive, null when none is collatable (noteHostInputCollation; a host aggregate's call too).
export function hostInputCollation(
  scope: Scope,
  sigs: readonly HostSig[],
  args: readonly Expr[],
): HostInputColl | null {
  let collatable = false;
  let d: Deriv = { kind: "none" };
  for (let i = 0; i < args.length; i++) {
    if (!sigCollatable(sigs[i]!)) continue;
    collatable = true;
    d = combineDeriv(d, deriveCollation(scope, args[i]!));
  }
  if (!collatable) return null;
  switch (d.kind) {
    case "indeterminate":
    case "conflicted":
      return { name: "", indeterminate: true };
    case "implicit":
    case "explicit":
      return { name: d.name, indeterminate: false };
    default:
      return { name: "C", indeterminate: false };
  }
}

// hostExactMatch is the first host candidate whose declared types equal the argument types exactly.
export function hostExactMatch(
  reg: HostFunctions,
  ids: number[],
  tys: ResolvedType[],
): number | null {
  return hostExactSigMatch((id) => reg.functionAt(id).argTypes, ids, tys);
}

// hostExactSigMatch is hostExactMatch over candidates whose argument types sigOf reads (a host
// function's or a host aggregate's — extensibility.md §4.2.3).
export function hostExactSigMatch(
  sigOf: (id: number) => readonly HostSig[],
  ids: number[],
  tys: ResolvedType[],
): number | null {
  const sigs: HostSig[] = [];
  for (const t of tys) {
    const sig = sigOfResolved(t);
    if (sig === null) return null;
    sigs.push(sig);
  }
  for (const id of ids) {
    if (sameSig(sigOf(id), sigs)) return id;
  }
  return null;
}

// hostLiteralConst reads a bare string literal as a host type's input (a host-type constant), in
// scope's session (parseTypeInputIn). A scalarless inline built-in's value (json's, jsonpath's) is
// the constant of its inline kind; a literal naming the transaction clock (date's 'today') is its
// STABLE clock node (hostClockLiteral), which flags params non-immutable.
export function hostLiteralConst(
  scope: Scope,
  e: HostTypeEntry,
  arg: Expr,
  params: ParamTypes | null,
): RExpr {
  if (arg.kind !== "literal" || arg.literal.kind !== "text") {
    throw new Error("hostLiteralConst over a non-literal");
  }
  const text = arg.literal.text;
  const clock = hostClockLiteral(e, text, params);
  if (clock !== null) return clock;
  if (e.inline) {
    const iz = sessionZone(scope, e);
    const v = atPosition(exprLocation(arg), () => parseTypeInputIn(e, text, iz));
    noteSessionZone(params, iz);
    return valueToRExpr(v);
  }
  if (e.readsSession()) {
    // A host type whose input reads the session (host-types.md §5.1): read in it, its consult noted.
    const iz = scope.catalog.inputZone();
    const v = atPosition(exprLocation(arg), () => parseTypeInputIn(e, text, iz));
    noteSessionZone(params, iz);
    return { kind: "constHost", value: v as HostValue };
  }
  return { kind: "constHost", value: atPosition(exprLocation(arg), () => parseHost(e, text)) };
}

// hostClockLiteral is the node of a literal of e that names the transaction clock (its codec's
// clockLiteral: date's 'today', 'now', 'tomorrow', 'yesterday', date.md §6) — the STABLE dateClock
// node, computed at evaluation and never folded, which flags the plan non-immutable (42P17 in an
// index expression) — or the constant of 'epoch'; null for any other literal or type. (PostgreSQL
// folds the literal at parse — the frozen-'today' DEFAULT/index/prepared-statement footgun — a
// documented divergence; jed's node re-evaluates per execution, so a cached plan tracks the clock.)
export function hostClockLiteral(
  e: HostTypeEntry,
  text: string,
  params: ParamTypes | null,
): RExpr | null {
  if (e.clockLiteral === null) return null;
  const sp = e.clockLiteral(text);
  if (sp === null) return null;
  if (sp.epoch) return { kind: "constDate", value: 0n };
  if (params !== null) params.nonimmutable = true;
  return { kind: "dateClock", offsetDays: sp.offsetDays };
}

// sessionZone is the session input context for a literal read of e in scope, undefined when e's
// input reads no session (only a codec with a session or a zone input reads it: jsonpath's casing
// table, timestamptz's zone). A caller notes the zone consult it records (noteSessionZone).
export function sessionZone(scope: Scope, e: HostTypeEntry): InputZone | undefined {
  if (!e.readsSession()) return undefined;
  return scope.catalog.inputZone();
}

// noteSessionZone records a literal read's zone consult in params (ParamTypes.noteInputZone: an
// offset-less timestamptz literal keeps the plan uncacheable and non-immutable, timezones.md §9.3).
export function noteSessionZone(params: ParamTypes | null, iz: InputZone | undefined): void {
  if (params !== null && iz !== undefined) params.noteInputZone(iz);
}

// resolveAdopting resolves e with t as its context, a slot's or a sibling's: a scalar's is resolve's
// hint; for a type with no scalar member (json, builtin-registration.md §3.6 item 5) an unknown-typed
// operand adopts the type as the host path adopts it — a bare string literal read by its input, a
// bare $N typed as it — and any other operand resolves with no context.
export function resolveAdopting(
  scope: Scope,
  e: Expr,
  t: HostSig,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (!sigIsHost(t)) return resolve(scope, e, t, ag, params);
  if (e.kind === "literal" && e.literal.kind === "text") {
    return { node: hostLiteralConst(scope, t, e, params), type: sigResolved(t) };
  }
  if (e.kind === "param") return adoptUnknownArg(scope, e, sigColType(t), NULL_NODE, params);
  return resolve(scope, e, null, ag, params);
}

const NULL_NODE: RExpr = { kind: "constNull" };

// adoptHostSlot types an unknown-typed argument (a bare string literal when literal, else a bare $N
// or NULL) as slot.
export function adoptHostSlot(
  scope: Scope,
  arg: Expr,
  literal: boolean,
  slot: HostSig,
  node: RExpr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (literal) {
    if (sigIsHost(slot)) {
      return { node: hostLiteralConst(scope, slot, arg, params), type: sigResolved(slot) };
    }
    return resolve(scope, arg, slot, ag, params);
  }
  return adoptUnknownArg(scope, arg, sigColType(slot), node, params);
}

// ---- operators -------------------------------------------------------------------------------

// resolveHostOperator resolves `lhs SYMBOL rhs` against the host operators registered for the
// symbol, as host functions are matched (extensibility.md §4.2.2 step 2), and records the call's
// input collation. null when none matches.
function resolveHostOperator(
  scope: Scope,
  sym: string,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  const r = resolveHostOperatorCall(scope, sym, lhs, rhs, ag, params);
  if (r !== null) noteHostInputCollation(scope, r.node, [lhs, rhs]);
  return r;
}

// resolveHostOperatorCall is resolveHostOperator before the call's input collation is recorded.
function resolveHostOperatorCall(
  scope: Scope,
  sym: string,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  const reg = hostRegistryOf(scope);
  if (reg === null) return null;
  const ops = reg.operatorsFor(sym);
  if (ops.length === 0) return null;
  const ids = ops.map((o) => o.fn);
  const args = [lhs, rhs];
  const rargs: RExpr[] = [];
  const tys: ResolvedType[] = [];
  for (const a of args) {
    const r = resolveArg(scope, a, null, ag, params);
    rargs.push(r.node);
    tys.push(r.type);
  }
  // D8 requires a host-typed operand before adopting unknowns or inserting casts.
  if (HOST_PREDICATE_OPERATORS.includes(sym) && !tys.some(isHostRegistered)) return null;
  params.operatorCost = 0;
  const exact = hostExactMatch(reg, ids, tys);
  if (exact !== null) {
    noteHostCall(params, reg, exact);
    noteViewCall(scope, params, reg, exact, sym, true);
    coerceDomainArgs(scope, reg.functionAt(exact), rargs, params);
    const r = hostCallNode(reg, exact, sym, rargs, true);
    completeHostCall(scope, params, r.node, args);
    return r;
  }
  // PostgreSQL's operator rule: an unknown-typed operand (a bare string literal, NULL or $N) is
  // first assumed to have the other operand's type, and an exact match on that wins before any
  // implicit coercion is considered — PostgreSQL's exact-match step (host-types.md §6.2).
  const literals = bareStringLiterals(args);
  const unknown = (i: number) => literals?.[i] === true || tys[i]!.kind === "null";
  const known = unknown(0) !== unknown(1) ? operandOfResolved(tys[unknown(0) ? 1 : 0]!) : null;
  // Let ordinary call binding adopt the unknown at the exact scalar or array type.
  const pair =
    known === null
      ? undefined
      : ops.find((o) => sigEqual(o.left, known) && sigEqual(o.right, known));
  const forms = operatorForms(reg, pair === undefined ? ops : [pair]);
  const coerced = resolveCoercedHostCall(scope, sym, forms, true, args, rargs, tys, ag, params);
  if (coerced !== null) return coerced;
  if (literals !== null) {
    const r = resolveHostLiteralCall(
      scope,
      sym,
      forms,
      true,
      args,
      rargs,
      tys,
      literals,
      ag,
      params,
    );
    // The unknown-argument pass: no cost to rank (OPERATOR_UNKNOWN_PASS).
    params.operatorCost = pair === undefined ? OPERATOR_UNKNOWN_PASS : 0;
    return r;
  }
  return null;
}

// OPERATOR_UNKNOWN_PASS is ParamTypes.operatorCost for an operator the unknown-argument pass chose,
// which ranks by tier alone (builtin-registration.md D1 item 3).
const OPERATOR_UNKNOWN_PASS = -1;

// resolveHostPrefixOperator resolves a prefix operator over a database's prefix operators of sym
// (CREATE OPERATOR without LEFTARG, builtin-registration.md D12 item 7) as a one-argument call of
// their functions: an exact match, then implicit coercion, then an unknown-typed operand's adoption
// (PostgreSQL's oper_select_candidate over the prefix candidates). null when none applies.
export function resolveHostPrefixOperator(
  scope: Scope,
  sym: string,
  operand: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  const reg = hostRegistryOf(scope)!;
  const ops = reg.prefixOperatorsFor(sym);
  const ids = ops.map((o) => o.fn);
  const forms = operatorForms(reg, ops);
  const args = [operand];
  const r0 = resolveArg(scope, operand, null, ag, params);
  const rargs = [r0.node];
  const tys = [r0.type];
  const exact = hostExactMatch(reg, ids, tys);
  if (exact !== null) {
    noteHostCall(params, reg, exact);
    noteViewCall(scope, params, reg, exact, sym, true);
    coerceDomainArgs(scope, reg.functionAt(exact), rargs, params);
    const r = hostCallNode(reg, exact, sym, rargs, true);
    completeHostCall(scope, params, r.node, args);
    return r;
  }
  const coerced = resolveCoercedHostCall(scope, sym, forms, true, args, rargs, tys, ag, params);
  if (coerced !== null) return coerced;
  const literals = bareStringLiterals(args);
  if (literals !== null) {
    return resolveHostLiteralCall(scope, sym, forms, true, args, rargs, tys, literals, ag, params);
  }
  return null;
}

// resolveGenericOperator resolves a generic operator (spec/design/grammar.md §4): no built-in operator
// has its symbol, so an infix one is matched against the host operators registered for the symbol as
// extensibility.md §4.2.2 step 2 matches them, and is otherwise 42883, as is every prefix one (no
// registration names a prefix operator). The operands resolve first, so an operand's own error
// stands. lhs is null for a prefix operator.
export function resolveGenericOperator(
  scope: Scope,
  symbol: string,
  lhs: Expr | null,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (lhs === null) {
    const preg = hostRegistryOf(scope);
    if (preg !== null && preg.prefixOperatorsFor(symbol).length > 0) {
      const m = markProbe(ag, params);
      const r = resolveHostPrefixOperator(scope, symbol, rhs, ag, params);
      if (r !== null) return r;
      rewindProbe(ag, params, m);
    }
    const t = resolve(scope, rhs, null, ag, params).type;
    throw engineError("undefined_function", `operator does not exist: ${symbol} ${rtName(t)}`);
  }
  const reg = hostRegistryOf(scope);
  if (reg !== null && reg.operatorsFor(symbol).length > 0) {
    const m = markProbe(ag, params);
    const r = resolveHostOperator(scope, symbol, lhs, rhs, ag, params);
    if (r !== null) return r;
    rewindProbe(ag, params, m);
  }
  const lt = resolve(scope, lhs, null, ag, params).type;
  const rt = resolve(scope, rhs, null, ag, params).type;
  throw engineError(
    "undefined_function",
    `operator does not exist: ${rtName(lt)} ${symbol} ${rtName(rt)}`,
  );
}

// overloadableOperator reports whether a host may bind op.
function overloadableOperator(op: BinaryOp): boolean {
  switch (op) {
    case "eq":
    case "ne":
    case "lt":
    case "gt":
    case "le":
    case "ge":
    case "and":
    case "or":
      return false;
    default:
      return true;
  }
}

// hostBinaryCandidate reports whether a host operator could bind op in this scope: the environment
// registers one under its symbol. Otherwise (and when no host operand can convert,
// hostOperandCandidate) the built-in resolution is the whole answer, and the resolver calls it
// directly (no extra frame per nesting level — cost.md §7.1's stack budget).
export function hostBinaryCandidate(scope: Scope, op: BinaryOp): boolean {
  const reg = hostRegistryOf(scope);
  return (
    reg !== null && overloadableOperator(op) && reg.operatorsFor(binaryOpSymbol(op)).length > 0
  );
}

// hostOperandCandidate reports whether a host operand of op could convert through a registered
// implicit cast (extensibility.md §4.2.2 step 3): op is overloadable and the environment registers
// an implicit cast from a host type to a built-in one.
export function hostOperandCandidate(scope: Scope, op: BinaryOp): boolean {
  return overloadableOperator(op) && castsHostToBuiltin(hostRegistryOf(scope));
}

// resolveBinaryWithHosts resolves a binary operator over the reserved operators and, for an
// overloadable symbol with host operators registered, the host operators, ranked together (D1 items
// 2–3, builtin-registration.md §7 step 6c item 3): an exact match first, the reserved one before a
// host one; then the coercion pass's cheapest candidate, a tie going to the reserved tier; then the
// unknown-argument pass tier by tier. An operand of a host type is taken by the host operators as
// written and by the reserved operators converted through its implicit cast (extensibility.md
// §4.2.2 step 3), the cast's cost added. key is the operator's AST node (hostOperandStep's memo), or
// null for a synthesized one.
export function resolveBinaryWithHosts(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
  key: object | null = null,
): { node: RExpr; type: ResolvedType } {
  const reg = hostRegistryOf(scope);
  if (reg === null || !hostBinaryCandidate(scope, op)) {
    return resolveBuiltinBinaryStep(scope, op, lhs, rhs, ag, params, key);
  }
  let hostOperand = false;
  for (const e of [lhs, rhs]) {
    if (isAdaptableOperand(e)) continue;
    // A probe of the operand's type: whichever path resolves the operator resolves the operand
    // again, so what the probe collected is dropped. Only a host-registered type is a host operand:
    // a preloaded one (bytea, uuid) is a built-in type and resolves built-in first
    // (extensibility.md §4.2.2, host-types.md §2.2).
    const m = markProbe(ag, params);
    try {
      const t = resolve(scope, e, null, ag, params).type;
      if (t.kind === "host" && !t.t.preloaded()) hostOperand = true;
    } finally {
      rewindProbe(ag, params, m);
    }
  }
  // Each attempt that falls through is discarded and the next resolves the operands again, so what
  // it collected is dropped first; a ranked loser is resolved again only when it wins.
  const sym = binaryOpSymbol(op);
  const m = markProbe(ag, params);
  if (!hostOperand) {
    // The reserved operators over the operands as written.
    let builtinErr: unknown = null;
    try {
      const r = resolveBuiltinBinary(scope, op, lhs, rhs, ag, params);
      if (builtinOperatorCost(op, params) === 0) return r;
    } catch (err) {
      if (!isOperatorMismatch(err)) throw err;
      builtinErr = err;
    }
    const builtinCost = builtinOperatorCost(op, params);
    rewindProbe(ag, params, m);
    // A host operator's own error stands only when the reserved operators took nothing.
    let host: { node: RExpr; type: ResolvedType } | null;
    try {
      host = resolveHostOperator(scope, sym, lhs, rhs, ag, params);
    } catch (err) {
      if (builtinErr !== null || !(err instanceof EngineError)) throw err;
      host = null;
    }
    const hostCost = params.operatorCost;
    if (builtinErr !== null) {
      if (host !== null) return host; // only the host operators take the operands
      throw builtinErr;
    }
    if (host !== null && hostCost !== OPERATOR_UNKNOWN_PASS && hostCost < builtinCost) {
      return host; // a strictly cheaper host operator (D1 item 2)
    }
    rewindProbe(ag, params, m);
    return resolveBuiltinBinary(scope, op, lhs, rhs, ag, params);
  }
  // A host operand: the host operators over it as written, and the reserved operators over it
  // converted through its implicit cast (extensibility.md §4.2.2 step 3), ranked together.
  const host = resolveHostOperator(scope, sym, lhs, rhs, ag, params);
  const hostCost = params.operatorCost;
  if (host !== null && hostCost === 0) return host;
  rewindProbe(ag, params, m);
  params.hostCastCost = 0;
  if (host === null) return resolveBuiltinBinaryStep(scope, op, lhs, rhs, ag, params, key);
  try {
    const r = resolveBuiltinBinaryStep(scope, op, lhs, rhs, ag, params, key);
    const builtinCost = builtinOperatorCost(op, params) + params.hostCastCost;
    // The reserved tier decides an unknown-argument call first (D1 item 3), and takes a tie.
    if (hostCost === OPERATOR_UNKNOWN_PASS || builtinCost <= hostCost) return r;
  } catch (err) {
    if (!isOperatorMismatch(err)) throw err;
  }
  rewindProbe(ag, params, m);
  return resolveHostOperator(scope, sym, lhs, rhs, ag, params)!;
}

// builtinOperatorCost is the coercion cost of the reserved operator the built-in resolution of op
// just chose (with a host operand's conversion, retryWithHostOperands): the matcher's, for the
// symbols it chooses among by cost; 0 for one an operand type alone selects (`||`, containment).
function builtinOperatorCost(op: BinaryOp, params: ParamTypes): number {
  switch (op) {
    case "add":
    case "sub":
    case "mul":
    case "div":
    case "mod":
    case "bitAnd":
    case "bitOr":
    case "bitXor":
    case "strictlyLeft":
    case "strictlyRight":
      return params.operatorCost;
    default:
      return 0;
  }
}

// resolveBuiltinBinaryStep is the built-in resolution of a binary operator followed, when that
// declines, by extensibility.md §4.2.2's step 3 (hostOperandStep). A comparison keeps host-types.md
// §5.2's own rule.
function resolveBuiltinBinaryStep(
  scope: Scope,
  op: BinaryOp,
  lhs: Expr,
  rhs: Expr,
  ag: AggCtx,
  params: ParamTypes,
  key: object | null,
): { node: RExpr; type: ResolvedType } {
  if (!overloadableOperator(op)) {
    const r = resolveBuiltinBinary(scope, op, lhs, rhs, ag, params);
    params.hostCastCost = 0;
    return r;
  }
  const sym = binaryOpSymbol(op);
  return hostOperandStep(
    scope,
    key,
    [lhs, rhs],
    rowFamilies(reservedOf(scope).symbolRows(sym), (o) => o.kind !== "function" && o.arity === 2),
    (ops) => {
      if (ops !== null) return resolveBuiltinBinary(scope, op, ops[0]!, ops[1]!, ag, params);
      // The operands as written: no conversion, whatever a nested operator's left.
      const r = resolveBuiltinBinary(scope, op, lhs, rhs, ag, params);
      params.hostCastCost = 0;
      return r;
    },
    ag,
    params,
  );
}

// hostOperandStep resolves a built-in operator by resolveWith(null), its operands as written, then,
// when that declines them (operandsDecline), by extensibility.md §4.2.2's step 3
// (retryWithHostOperands), raising the first error when that fails too. families is the family of
// each operand position (rowFamilies over the operator's catalog rows). key is the operator's AST
// node: its outcome is memoized per scope (scope.hostOperandSteps), so a later resolution of the
// node takes the path the first took without resolving its operands for the other — nesting stays
// quadratic, not exponential. A null key (a synthesized node) is not memoized. T is what resolveWith
// produces: a resolved expression, or a set-returning function's relation (resolveSRF).
export function hostOperandStep<T>(
  scope: Scope,
  key: object | null,
  operands: Expr[],
  families: SlotFamilies,
  resolveWith: (ops: Expr[] | null) => T,
  ag: AggCtx,
  params: ParamTypes,
): T {
  if (!castsHostToBuiltin(hostRegistryOf(scope))) return resolveWith(null);
  const seen = key === null ? undefined : scope.hostOperandSteps?.get(key);
  if (seen === false) return resolveWith(null);
  if (seen === true) {
    // The operands as written declined before: step 3 directly.
    const r = retryWithHostOperands(scope, operands, families, resolveWith, ag, params);
    if (r !== null) return r;
    return resolveWith(null);
  }
  const m = markProbe(ag, params);
  let firstErr: unknown;
  try {
    return resolveWith(null);
  } catch (err) {
    if (!operandsDecline(err, operands)) throw err;
    firstErr = err;
  }
  rewindProbe(ag, params, m);
  const r = retryWithHostOperands(scope, operands, families, resolveWith, ag, params);
  if (key !== null) {
    scope.hostOperandSteps ??= new Map();
    scope.hostOperandSteps.set(key, r !== null);
  }
  if (r !== null) return r;
  throw firstErr;
}

// operandsDecline reports whether err, from a built-in operator's resolution over operands as
// written, declines them (extensibility.md §4.2.2 step 1): an operator mismatch, or a bare string
// literal operand the other operand's type does not read (22P02) — the literal is the other
// operand's type only as written, and is read as the converted type's when step 3 converts it, as
// PostgreSQL reads an unknown literal as the operator's chosen type (host-types.md §5.2).
function operandsDecline(err: unknown, operands: Expr[]): boolean {
  if (isOperatorMismatch(err)) return true;
  if (!(err instanceof EngineError) || err.state !== "invalid_text_representation") return false;
  return operands.some((a) => a.kind === "literal" && a.literal.kind === "text");
}

// retryWithHostOperands runs a built-in operator's resolution once more (resolveWith) over its
// operands, each operand of a host-registered type written as a CAST through the registered
// implicit cast into its family (host-types.md §5.2 "A built-in operator's operand"):
// extensibility.md §4.2.2 step 3. families(pos) is the family of the operand at pos. null when no
// operand converts or the resolution still fails, with what the attempt collected dropped: the
// caller raises its step-1 error.
function retryWithHostOperands<T>(
  scope: Scope,
  operands: Expr[],
  families: SlotFamilies,
  resolveWith: (ops: Expr[] | null) => T,
  ag: AggCtx,
  params: ParamTypes,
): T | null {
  const reg = hostRegistryOf(scope);
  if (reg === null || !castsHostToBuiltin(reg)) return null;
  const ops = operands.slice();
  let converted = false;
  let castCost = 0;
  for (let i = 0; i < operands.length; i++) {
    const a = operands[i]!;
    if (isAdaptableOperand(a) || (a.kind === "literal" && a.literal.kind === "null")) continue;
    const pr = probeHostArg(scope, a, ag, params);
    // The operand itself fails to resolve: so would the retry.
    if (!pr.ok) return null;
    const { fams, known } = families(i);
    const c = hostFamiliesCast(reg, pr.t, fams, known);
    if (c === null) continue;
    const loc = (a as { loc?: number }).loc;
    ops[i] = {
      kind: "cast",
      inner: a,
      typeName: sigIsHost(c.target) ? c.target.name : c.target,
      typeMod: null,
      loc,
      castLoc: loc,
    };
    converted = true;
    castCost += c.cost;
  }
  if (!converted) return null;
  const m = markProbe(ag, params);
  try {
    const r = resolveWith(ops);
    // The conversion's cost joins the operator's, for resolveBinaryWithHosts's ranking (D1 item 2).
    params.hostCastCost = castCost;
    return r;
  } catch (err) {
    if (!(err instanceof EngineError)) throw err;
    rewindProbe(ag, params, m);
    return null;
  }
}

// SlotFamilies is the family of a built-in operator's operand or a resolver-routed function's
// argument at a position (host-types.md §5.2): the built-in families a host value there may convert
// into, or known=false for every built-in type.
export type SlotFamilies = (pos: number) => { fams: string[]; known: boolean };

// rowFamilies is the slot family read from the catalog rows of rows that keep selects
// (operatorFamilies).
export function rowFamilies(
  rows: readonly OperatorDesc[],
  keep: (o: OperatorDesc) => boolean,
): SlotFamilies {
  return (pos) => operatorFamilies(rows, keep, pos);
}

// resolveHandRoutedCall resolves a call of a resolver-routed built-in function (e, after
// hostSlotArgs; key is the call as parsed, the memo key) by its dedicated resolver over the
// arguments as written, then, when that declines them, by the host functions of the name
// (resolveFuncCall's "dispatch" mode), then once more by the resolver with each host argument
// converted through its one implicit cast into a built-in type: host-types.md §5.2 "A
// resolver-routed function's argument" — the order of a built-in operator's steps
// (extensibility.md §4.2.2). Such a function has no catalog rows to name a family, so every
// built-in type is one; the first error stands when the retry fails too.
export function resolveHandRoutedCall(
  scope: Scope,
  key: object,
  e: FuncCallArgs,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  return hostOperandStep(
    scope,
    key,
    e.args,
    anyBuiltinFamily,
    (ops) =>
      ops === null
        ? resolveFuncCall(scope, e, ag, params, "dispatch")
        : resolveFuncCall(scope, { ...e, args: ops }, ag, params, "builtinFirst"),
    ag,
    params,
  );
}

// GENERIC_FUNC_CALL is resolveFuncCall's "byName" report that no dedicated resolver owns the call:
// the catalog's scalar rows and the host functions resolve it (resolveScalarFunc).
export const GENERIC_FUNC_CALL = new Error("no dedicated resolver");

// resolveFuncCallWithHosts is resolveFuncCall's dispatch for a scalar call whose name has host
// functions. A name a dedicated resolver owns tries that resolver first, over the arguments as
// written, as jed's registrations precede a host's (builtin-registration.md D1); when it declines
// the call (an operator mismatch: 42883, 42804 or 42725), the host functions of the name are matched
// as any host function is (resolveHostFunctionCall); when none matches, the resolver runs once more
// over the host arguments converted into its catalog rows' slots (hostSlotConvert, which
// hostSlotArgs skipped because the name has host functions); and failing that the resolver's first
// error stands — a built-in operator's steps (extensibility.md §4.2 "A name a dedicated resolver
// owns", §4.2.2). A hand-routed name leaves the conversion to resolveHandRoutedCall's retry. A name
// no dedicated resolver owns resolves as before (resolveScalarFunc: the built-in rows, then the host
// functions).
export function resolveFuncCallWithHosts(
  scope: Scope,
  e: FuncCallArgs,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  // The VARIADIC keyword on a name with no built-in variadic function reaches the host variadic
  // functions alone (extensibility.md §4.2.7).
  if (e.variadic && !reservedOf(scope).isVariadicFunc(e.name)) {
    return resolveHostOnlyCall(scope, e, ag, params);
  }
  const m = markProbe(ag, params);
  let firstErr: unknown;
  try {
    return resolveFuncCall(scope, e, ag, params, "byName");
  } catch (err) {
    if (err === GENERIC_FUNC_CALL) return resolveFuncCall(scope, e, ag, params, "builtinFirst");
    if (!isOperatorMismatch(err)) throw err;
    firstErr = err;
  }
  rewindProbe(ag, params, m);
  const h = resolveHostFunctionCall(scope, e, ag, params);
  if (h !== null) return h;
  rewindProbe(ag, params, m);
  if (!reservedOf(scope).isHandResolved(e.name)) {
    const conv = hostSlotConvert(scope, e.name, e.args, e.star, ag, params);
    if (conv !== e.args) {
      try {
        return resolveFuncCall(scope, { ...e, args: conv }, ag, params, "builtinFirst");
      } catch (err) {
        if (!(err instanceof EngineError)) throw err;
      }
      rewindProbe(ag, params, m);
    }
  }
  throw firstErr;
}

// resolveHostFunctionCall matches a call against the host functions of its name alone, as
// resolveScalarFunc matches its host half (extensibility.md §4.2): an exact signature, the
// argument-coercion pass, then the bare-string-literal retry, over the forms the call's notation
// gives them (named arguments, defaults, VARIADIC; extensibility.md §4.2.7). It serves a name a
// dedicated resolver owns once that resolver declines the call (resolveFuncCall), and a call only a
// host function can take (named notation or the VARIADIC keyword where no built-in row takes it).
// null when none matches, and for `*`. kind picks the functions of one kind (D10): the scalar ones
// for a value, the set-returning ones for a FROM-clause row source (host_srf.ts), the window ones for
// a call with OVER (host_window.ts), whose arguments resolve in its window context ag.
export function resolveHostFunctionCall(
  scope: Scope,
  e: FuncCallArgs,
  ag: AggCtx,
  params: ParamTypes,
  kind: FuncKind = "scalar",
): { node: RExpr; type: ResolvedType } | null {
  if (e.star) return null;
  checkNamedCall(e);
  const reg = hostRegistryOf(scope);
  // A set-returning call is a FROM-clause row source, which takes no VARIADIC keyword.
  const variadicKw = kind === "setReturning" ? false : e.variadic;
  const forms = callForms(reg, e.name, e.args.length, e.argNames, variadicKw, kind);
  if (forms.length === 0) return null;
  const rargs: RExpr[] = [];
  const tys: ResolvedType[] = [];
  for (const a of e.args) {
    const r = resolveArg(scope, a, null, ag, params);
    rargs.push(r.node);
    tys.push(r.type);
  }
  const exact = hostExactSigMatch(formSigs(forms), formIndexes(forms), tys);
  if (exact !== null)
    return finishHostCall(scope, e.name, forms[exact]!, rargs, null, false, params, e.args);
  const coerced = resolveCoercedHostCall(
    scope,
    e.name,
    forms,
    false,
    e.args,
    rargs,
    tys,
    ag,
    params,
  );
  if (coerced !== null) return coerced;
  const literals = bareStringLiterals(e.args);
  if (literals !== null) {
    return resolveHostLiteralCall(
      scope,
      e.name,
      forms,
      false,
      e.args,
      rargs,
      tys,
      literals,
      ag,
      params,
    );
  }
  return null;
}

// resolveHostOnlyCall resolves a call only host functions can take — named notation on a name whose
// built-in rows have no parameter names, or the VARIADIC keyword on a name with no built-in variadic
// function — against the host functions of its name (extensibility.md §4.2.7). No match is 42883,
// naming an argument no function of the name has as a parameter when there is one.
export function resolveHostOnlyCall(
  scope: Scope,
  e: FuncCallArgs,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const r = resolveHostFunctionCall(scope, e, ag, params);
  if (r !== null) return r;
  if (e.star) throw engineError("syntax_error", "* is only valid as the argument of COUNT");
  throw namedCallNoMatch(hostRegistryOf(scope), e);
}

// anyBuiltinFamily is the slot family of a resolver-routed function's argument: every built-in type.
function anyBuiltinFamily(): { fams: string[]; known: boolean } {
  return { fams: [], known: false };
}

// setReturningFamilies is the slot family of a set-returning function's argument: the families of
// its [[set_returning]] rows at the position (a polymorphic slot taking none), or every built-in
// type when no row covers it.
export function setReturningFamilies(t: ReservedTier, name: string): SlotFamilies {
  return (pos) => {
    const fams: string[] = [];
    let known = false;
    for (const r of t.setReturningRows(name)) {
      if (pos >= r.argFamilies.length) continue;
      known = true;
      const f = r.argFamilies[pos]!;
      if (!polymorphicFamily(f) && !fams.includes(f)) fams.push(f);
    }
    return { fams, known };
  };
}

// operatorFamilies is the family of an operator's operand at position pos (host-types.md §5.2): the
// families of the slots at pos of the catalog rows of rows that keep selects, a polymorphic slot
// (anyelement, anyarray, anyrange, …) taking no conversion. known=false when the catalog has no row
// for the operator (the JSON operators): every built-in type is then its family.
export function operatorFamilies(
  rows: readonly OperatorDesc[],
  keep: (o: OperatorDesc) => boolean,
  pos: number,
): { fams: string[]; known: boolean } {
  const fams: string[] = [];
  let known = false;
  for (const o of rows) {
    if (!keep(o) || pos >= o.argFamilies.length) continue;
    known = true;
    const f = o.argFamilies[pos]!;
    if (!polymorphicFamily(f) && !fams.includes(f)) fams.push(f);
  }
  return { fams, known };
}

// polymorphicFamily reports a catalog slot family that is polymorphic ("any", "anyelement",
// "anyarray", "anycompatible", "anyrange", …).
export function polymorphicFamily(f: string): boolean {
  return f.startsWith("any");
}

// hostFamiliesCast is the registered implicit cast converting a value of type t into one of the
// built-in families fams (host-types.md §5.2): the one implicit cast from t whose target is a
// member type of one of them, or, with known=false, any built-in type. null when t is not
// host-registered, or no cast, or more than one, reaches them.
export function hostFamiliesCast(
  reg: HostFunctions | null,
  t: ResolvedType,
  fams: readonly string[],
  known: boolean,
): HostCastEntry | null {
  if (reg === null || !isHostRegistered(t)) return null;
  const src: HostSig = t.t.scalar ?? t.t;
  let found: HostCastEntry | null = null;
  for (const c of reg.casts) {
    if (c.context !== "implicit" || !sigEqual(c.source, src) || sigIsHost(c.target)) continue;
    if (known && !fams.some((f) => slotMatches(f, sigResolved(c.target)))) continue;
    if (found !== null) return null;
    found = c;
  }
  return found;
}

// isOperatorMismatch reports whether a built-in resolution error says the operand types do not fit
// the operator (so a host operator may still match), not that an operand itself is wrong.
export function isOperatorMismatch(err: unknown): boolean {
  if (!(err instanceof EngineError)) return false;
  return (
    err.state === "undefined_function" ||
    err.state === "datatype_mismatch" ||
    err.state === "ambiguous_function"
  );
}

// The binary operators a host may bind, for mapping a registered symbol to its operator.
const OVERLOADABLE_BINARY_OPS: readonly BinaryOp[] = [
  "tilde",
  "bitAnd",
  "bitOr",
  "bitXor",
  "add",
  "sub",
  "mul",
  "div",
  "mod",
  "concat",
  "contains",
  "containedBy",
  "overlaps",
  "strictlyLeft",
  "strictlyRight",
  "notExtendRight",
  "notExtendLeft",
  "adjacent",
  "jsonGet",
  "jsonGetText",
  "jsonGetPath",
  "jsonGetPathText",
  "jsonHasKey",
  "jsonHasAnyKey",
  "jsonHasAllKeys",
  "jsonDeletePath",
  "jsonPathExists",
  "jsonPathMatch",
];

// The engine the built-in-acceptance probe resolves against: an empty database in the default
// environment, made on first use.
let probeEngine: Engine | null = null;

// builtinOperatorAccepts (registered with host_type.ts) runs the built-in resolution of a symbol
// over two typed NULLs of built-in types (extensibility.md §4.2.2: a registration it would always
// shadow is 42723).
setOperatorHooks({
  slotName,
  operand(types, name) {
    const slot = parseHostSlot(types, name);
    if (slot.kind === "exact") {
      if (slot.ctype === null) return slot.sig;
      if (slot.ctype.kind === "array") return `${rtName(slot.ctype.elem)}[]`;
    }
    throw engineError("undefined_object", `type "${name}" does not exist`);
  },
  accepts(symbol, left, right, types) {
    const op = OVERLOADABLE_BINARY_OPS.find((o) => binaryOpSymbol(o) === symbol);
    if (op === undefined) return false;
    probeEngine ??= new Engine(new Environment());
    const engine =
      arrayOperand(left) || arrayOperand(right)
        ? new Engine(operatorProbeEnvironment(types))
        : probeEngine;
    const scope = new Scope([], engine, null, true);
    // A built-in with no scalar member (uuid, bytea) is named by its own name.
    const typed = (st: HostOperand): Expr => ({
      kind: "cast",
      inner: { kind: "literal", literal: { kind: "null" } },
      typeName: sigName(st),
      typeMod: null,
    });
    const ag: AggCtx = { collecting: false, groupKeys: [], specs: [] };
    try {
      resolveBuiltinBinary(scope, op, typed(left), typed(right), ag, new ParamTypes());
      return true;
    } catch {
      return false;
    }
  },
});

// ---- casts -----------------------------------------------------------------------------------

// registeredCastTypmod coerces a registered cast's result to a built-in target's type modifier, as
// the built-in cast to that modifier does (host-types.md §5.2): PostgreSQL's length-coercion step.
function registeredCastTypmod(
  node: RExpr,
  target: ScalarType,
  typmod: ReturnType<typeof resolveTypeAndTypmod>[1],
  varcharLen: ReturnType<typeof resolveTypeAndTypmod>[2],
  temporal: ReturnType<typeof resolveTypeAndTypmod>[3],
  params: ParamTypes,
): RExpr {
  if (isTextLike(target) && varcharLen !== null) {
    return isBpchar(target)
      ? castToBpchar(node, { kind: "text" }, varcharLen, params)
      : castToText(node, { kind: "text" }, target, varcharLen, params);
  }
  if (isDecimal(target) && typmod !== null) {
    // numeric(p,s) rounds and checks the precision (22003), the decimal identity cast.
    return {
      kind: "cast",
      target,
      typmod,
      varcharLen: null,
      temporal: null,
      operand: node,
      trap: castTrapClass(resolvedTypeOf(target), target, typmod),
    };
  }
  if (temporal !== null) {
    // timestamp(p) / timestamptz(p) / time(p) / a qualified interval rounds or cuts the value, as
    // the built-in cast's scaling cast does.
    return { kind: "cast", target, typmod: null, varcharLen: null, temporal, operand: node };
  }
  return node;
}

// resolveCastToTime resolves a cast into time, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; time.md §7): a string literal is read by its input (a
// time(p) target rounds the constant); runtime text / bpchar parses per row (STABLE — 42P17 in an
// index expression, like PostgreSQL's time_in); timestamp / interval take their time of day
// (immutable); timestamptz does so in the session zone (stable); a time operand is the identity (a
// time(p) target rounds it). `$1::time` declares the parameter as time; a NULL adapts. A host
// type's registered cast into time applies, then the typmod. Any other source is a forbidden pair
// (42804).
function resolveCastToTime(
  scope: Scope,
  h: HostTypeEntry,
  e: Expr & { kind: "cast" },
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const tm: TypmodParts =
    e.typeMod === null
      ? { decimal: null, varcharLen: null, temporal: null }
      : h.declTypmod(e.typeMod);
  const target: ResolvedType = { kind: "host", t: h };
  const temporal = tm.temporal;
  const scale = (operand: RExpr): RExpr =>
    temporal === null
      ? operand
      : {
          kind: "cast",
          target: h.carrier,
          typmod: null,
          varcharLen: null,
          temporal,
          operand,
          to: h,
        };
  const inner = e.inner;
  if (inner.kind === "literal" && inner.literal.kind === "text") {
    const text = inner.literal.text;
    const v = atPosition(exprLocation(inner), () =>
      h.applyInlineTypmod(parseTypeInput(h, text), tm),
    );
    return { node: valueToRExpr(v), type: target };
  }
  if (inner.kind === "param") {
    const p = resolveParamNode(scope, inner, hostColType(h), target, params);
    return { node: scale(p.node), type: target };
  }
  const r = resolve(scope, inner, null, ag, params);
  const ity = r.type;
  if (ity.kind === "host" && ity.t !== h) {
    // A host type's registered cast into time, then the target's typmod (host-types.md §5.2).
    const reg = hostRegistryOf(scope);
    const src = sigOfResolved(ity);
    const hc = reg !== null && src !== null ? reg.cast(src, h) : null;
    if (hc !== null) {
      noteHostCall(params, reg!, hc.fn);
      return { node: scale(hostCastNode(reg!, hc, r.node)), type: target };
    }
  }
  switch (ity.kind) {
    case "null":
      return { node: r.node, type: target };
    case "host":
      if (ity.t === h) return { node: scale(r.node), type: target };
      // An interval's (or a timestamp's) time of day (time.md §7, immutable); a timestamptz's in
      // the session zone (stable).
      if (rtIsInterval(ity) || rtIsTimestamp(ity) || rtIsTimestamptz(ity)) {
        params.nonimmutable ||= rtIsTimestamptz(ity);
        return { node: scale({ kind: "dateConvert", inner: r.node, to: "time" }), type: target };
      }
      break;
    case "text":
    case "bpchar":
      params.nonimmutable = true;
      return { node: scale({ kind: "dateConvert", inner: r.node, to: "time" }), type: target };
  }
  throw castMissingError(ity, h.name);
}

// resolveCastToTimestamp resolves a cast into timestamp, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; timestamp.md §3, timezones.md §9.3): a string literal is read
// by its input (a timestamp(p) target rounds the constant); runtime text / bpchar parses per row
// (STABLE — 42P17 in an index expression, like PostgreSQL's timestamp_in); a date is its midnight
// (immutable); a timestamptz its wall clock in the session zone (stable); a timestamp operand is the
// identity (a timestamp(p) target rounds it). `$1::timestamp` declares the parameter as timestamp; a
// NULL adapts. Any other source is a forbidden pair (42804).
function resolveCastToTimestamp(
  scope: Scope,
  h: HostTypeEntry,
  e: Expr & { kind: "cast" },
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const tm: TypmodParts =
    e.typeMod === null
      ? { decimal: null, varcharLen: null, temporal: null }
      : h.declTypmod(e.typeMod);
  const target: ResolvedType = { kind: "host", t: h };
  const temporal = tm.temporal;
  // A timestamp(p) target rounds the converted value (timestamp.md §8).
  const scale = (operand: RExpr): RExpr =>
    temporal === null
      ? operand
      : {
          kind: "cast",
          target: h.carrier,
          typmod: null,
          varcharLen: null,
          temporal,
          operand,
          to: h,
        };
  const inner = e.inner;
  if (inner.kind === "literal" && inner.literal.kind === "text") {
    const text = inner.literal.text;
    const v = atPosition(exprLocation(inner), () =>
      h.applyInlineTypmod(parseTypeInput(h, text), tm),
    );
    return { node: valueToRExpr(v), type: target };
  }
  if (inner.kind === "param") {
    const p = resolveParamNode(scope, inner, hostColType(h), target, params);
    return { node: scale(p.node), type: target };
  }
  const r = resolve(scope, inner, null, ag, params);
  const ity = r.type;
  if (ity.kind === "host" && ity.t !== h) {
    // A host type's registered cast into timestamp, then the target's typmod (host-types.md §5.2).
    const reg = hostRegistryOf(scope);
    const src = sigOfResolved(ity);
    const hc = reg !== null && src !== null ? reg.cast(src, h) : null;
    if (hc !== null) {
      noteHostCall(params, reg!, hc.fn);
      return { node: scale(hostCastNode(reg!, hc, r.node)), type: target };
    }
  }
  switch (ity.kind) {
    case "null":
      return { node: r.node, type: target };
    case "host":
      if (ity.t === h) return { node: scale(r.node), type: target };
      // A date's midnight (immutable); a timestamptz's wall clock in the session zone (stable).
      if (rtIsDate(ity) || rtIsTimestamptz(ity)) {
        params.nonimmutable ||= rtIsTimestamptz(ity);
        return {
          node: scale({ kind: "dateConvert", inner: r.node, to: "timestamp" }),
          type: target,
        };
      }
      break;
    case "text":
    case "bpchar":
      // A runtime-text conversion (timezones.md §9.3): text parses per row (STABLE, as
      // PostgreSQL's timestamp_in).
      params.nonimmutable = true;
      return {
        node: scale({ kind: "dateConvert", inner: r.node, to: "timestamp" }),
        type: target,
      };
  }
  throw castMissingError(ity, h.name);
}

// resolveCastToTimestamptz resolves a cast into timestamptz, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; timestamp.md §3, timezones.md §9.3): a string literal is read
// by its session-zone input (an offset-less one in the session zone, which makes the plan uncacheable
// and non-immutable — noteInputZone; a timestamptz(p) target rounds the constant); runtime text /
// bpchar parses per row in the session zone (STABLE — 42P17 in an index expression, like
// PostgreSQL's timestamptz_in); a date or a timestamp reads its wall clock in the session zone
// (stable); a timestamptz operand is the identity (a timestamptz(p) target rounds it).
// `$1::timestamptz` declares the parameter as timestamptz; a NULL adapts. Any other source is a
// forbidden pair (42804).
function resolveCastToTimestamptz(
  scope: Scope,
  h: HostTypeEntry,
  e: Expr & { kind: "cast" },
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const tm: TypmodParts =
    e.typeMod === null
      ? { decimal: null, varcharLen: null, temporal: null }
      : h.declTypmod(e.typeMod);
  const target: ResolvedType = { kind: "host", t: h };
  const temporal = tm.temporal;
  // A timestamptz(p) target rounds the converted value (timestamp.md §8).
  const scale = (operand: RExpr): RExpr =>
    temporal === null
      ? operand
      : {
          kind: "cast",
          target: h.carrier,
          typmod: null,
          varcharLen: null,
          temporal,
          operand,
          to: h,
        };
  const inner = e.inner;
  if (inner.kind === "literal" && inner.literal.kind === "text") {
    const text = inner.literal.text;
    const iz = scope.catalog.inputZone();
    const v = atPosition(exprLocation(inner), () =>
      h.applyInlineTypmod(parseTypeInputIn(h, text, iz), tm),
    );
    params.noteInputZone(iz);
    return { node: valueToRExpr(v), type: target };
  }
  if (inner.kind === "param") {
    const p = resolveParamNode(scope, inner, hostColType(h), target, params);
    return { node: scale(p.node), type: target };
  }
  const r = resolve(scope, inner, null, ag, params);
  const ity = r.type;
  if (ity.kind === "host" && ity.t !== h) {
    // A host type's registered cast into timestamptz, then the target's typmod (host-types.md
    // §5.2).
    const reg = hostRegistryOf(scope);
    const src = sigOfResolved(ity);
    const hc = reg !== null && src !== null ? reg.cast(src, h) : null;
    if (hc !== null) {
      noteHostCall(params, reg!, hc.fn);
      return { node: scale(hostCastNode(reg!, hc, r.node)), type: target };
    }
  }
  // A cross-family or runtime-text conversion (timezones.md §9.3): each reads the session zone.
  const convert = (): { node: RExpr; type: ResolvedType } => {
    params.nonimmutable = true;
    return {
      node: scale({ kind: "dateConvert", inner: r.node, to: "timestamptz" }),
      type: target,
    };
  };
  switch (ity.kind) {
    case "null":
      return { node: r.node, type: target };
    case "host":
      if (ity.t === h) return { node: scale(r.node), type: target };
      // A date or a timestamp: its wall clock in the session zone (stable).
      if (rtIsDate(ity) || rtIsTimestamp(ity)) return convert();
      break;
    case "text":
    case "bpchar":
      return convert();
  }
  throw castMissingError(ity, h.name);
}

// resolveCastToDate resolves a cast into date, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; date.md §6, types.md §5): a string literal is read by its
// input, a clock-relative one ('today', 'now', …) the STABLE clock node; runtime text / bpchar parses
// per row (STABLE — 42P17 in an index expression, like PostgreSQL's date_in); a timestamp takes its
// day (immutable), a timestamptz its day in the session zone (stable). A date operand is the
// identity, with no node; `$1::date` declares the parameter as date; a NULL adapts. A host type's
// registered cast into date applies. Any other source is a forbidden pair (42804). date takes no
// typmod (0A000).
function resolveCastToDate(
  scope: Scope,
  h: HostTypeEntry,
  e: Expr & { kind: "cast" },
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  if (e.typeMod !== null) h.declTypmod(e.typeMod);
  const target: ResolvedType = { kind: "host", t: h };
  const inner = e.inner;
  if (inner.kind === "literal" && inner.literal.kind === "text") {
    const text = inner.literal.text;
    const clock = hostClockLiteral(h, text, params);
    if (clock !== null) return { node: clock, type: target };
    const v = atPosition(exprLocation(inner), () => parseTypeInput(h, text));
    return { node: valueToRExpr(v), type: target };
  }
  if (inner.kind === "param") return resolveParamNode(scope, inner, hostColType(h), target, params);
  const r = resolve(scope, inner, null, ag, params);
  const ity = r.type;
  if (ity.kind === "host" && ity.t !== h) {
    // A host type's registered cast into date (host-types.md §5.2).
    const reg = hostRegistryOf(scope);
    const src = sigOfResolved(ity);
    const hc = reg !== null && src !== null ? reg.cast(src, h) : null;
    if (hc !== null) {
      noteHostCall(params, reg!, hc.fn);
      return { node: hostCastNode(reg!, hc, r.node), type: target };
    }
  }
  switch (ity.kind) {
    case "null":
      return { node: r.node, type: target };
    case "host":
      if (ity.t === h) return { node: r.node, type: target };
      // A timestamp's day (immutable); a timestamptz's in the session zone (stable).
      if (rtIsTimestamp(ity) || rtIsTimestamptz(ity)) {
        params.nonimmutable ||= rtIsTimestamptz(ity);
        return { node: { kind: "dateConvert", inner: r.node, to: "date" }, type: target };
      }
      break;
    case "text":
    case "bpchar":
      params.nonimmutable = true;
      return { node: { kind: "dateConvert", inner: r.node, to: "date" }, type: target };
  }
  throw castMissingError(ity, h.name);
}

// resolveCastToInterval resolves a cast into interval, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; interval.md §6, types.md §5): a string literal is read under
// the target's qualifier (interval.md §6.1); runtime text / bpchar parses the per-row string with the
// literal's own parseInterval (22007/22008 per row), then cuts it to the qualifier — STABLE, like
// PostgreSQL's interval_in, so it flags the plan non-immutable (42P17 in an index expression); a time
// is the span since midnight (time.md §7). An interval operand is the identity (a qualified target
// cuts it); `$1::interval` declares the parameter as interval; a NULL adapts. Any other source is a
// forbidden pair (42804).
function resolveCastToInterval(
  scope: Scope,
  h: HostTypeEntry,
  e: Expr & { kind: "cast" },
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const tm: TypmodParts =
    e.typeMod === null
      ? { decimal: null, varcharLen: null, temporal: null }
      : h.declTypmod(e.typeMod);
  const target: ResolvedType = { kind: "host", t: h };
  const temporal = tm.temporal;
  const carrier = h.carrier;
  // A qualified or precise target cuts the converted value — PostgreSQL's interval_scale
  // (interval.md §6.1): a non-literal operand gets a scaling cast over its conversion.
  const scale = (operand: RExpr): RExpr =>
    temporal === null
      ? operand
      : { kind: "cast", target: carrier, typmod: null, varcharLen: null, temporal, operand };
  const inner = e.inner;
  if (inner.kind === "literal" && inner.literal.kind === "text") {
    const text = inner.literal.text;
    const v = atPosition(exprLocation(inner), () => h.readUnderTypmod(text, tm, undefined));
    return { node: valueToRExpr(v), type: target };
  }
  if (inner.kind === "param") {
    const p = resolveParamNode(scope, inner, hostColType(h), target, params);
    return { node: scale(p.node), type: target };
  }
  const r = resolve(scope, inner, null, ag, params);
  const ity = r.type;
  if (ity.kind === "host" && ity.t !== h) {
    // A host type's registered cast into interval, then the target's typmod (host-types.md §5.2).
    const reg = hostRegistryOf(scope);
    const src = sigOfResolved(ity);
    const hc = reg !== null && src !== null ? reg.cast(src, h) : null;
    if (hc !== null) {
      noteHostCall(params, reg!, hc.fn);
      return { node: scale(hostCastNode(reg!, hc, r.node)), type: target };
    }
  }
  switch (ity.kind) {
    case "null":
      return { node: r.node, type: target };
    case "host":
      if (ity.t === h) return { node: scale(r.node), type: target };
      // time → interval: the span since midnight (time.md §7), then any qualifier/precision cut.
      if (rtIsTime(ity)) {
        return {
          node: scale({ kind: "dateConvert", inner: r.node, to: "interval" }),
          type: target,
        };
      }
      break;
    case "text":
    case "bpchar":
      // A qualified target cuts the parsed text (interval.md §6.1), so the one cast both parses and
      // scales.
      params.nonimmutable = true;
      return {
        node: {
          kind: "cast",
          target: carrier,
          typmod: null,
          varcharLen: null,
          temporal,
          operand: r.node,
        },
        type: target,
      };
  }
  throw castMissingError(ity, h.name);
}

// resolveTypmodInputCast resolves a cast of text to host type h written with typmod tm, h having a
// typmod input (host-types.md §2.5): a string literal is read under the typmod at resolve — a
// constant, in the session when the input reads one, its consult noted — and runtime text (text or
// bpchar) is a hostTypmod node reading it under the typmod at evaluation, STABLE when the input reads
// the session. null for any other operand, which takes the I/O cast and typmod_apply.
function resolveTypmodInputCast(
  scope: Scope,
  h: HostTypeEntry,
  tm: number,
  inner: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  const target: ResolvedType = { kind: "host", t: h };
  if (inner.kind === "literal" && inner.literal.kind === "text") {
    const text = inner.literal.text;
    const iz = h.typmodReadsSession ? scope.catalog.inputZone() : undefined;
    const v = atPosition(exprLocation(inner), () => readTypmodInput(h, text, tm, iz));
    noteSessionZone(params, iz);
    return { node: { kind: "constHost", value: v }, type: target };
  }
  if (inner.kind === "literal" || inner.kind === "param" || isAdaptableOperand(inner)) return null;
  const m = markProbe(ag, params);
  const r = resolve(scope, inner, null, ag, params);
  if (r.type.kind !== "text" && r.type.kind !== "bpchar") {
    rewindProbe(ag, params, m);
    return null;
  }
  params.nonimmutable ||= h.typmodReadsSession;
  return { node: hostTypmodInputNode(r.node, h, tm), type: target };
}

// resolveCastToHost resolves a cast of inner to host type h (host-types.md §5): a registered cast of
// the pair wins over the I/O casts.
function resolveCastToHost(
  scope: Scope,
  reg: HostFunctions | null,
  h: HostTypeEntry,
  inner: Expr,
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const target: ResolvedType = { kind: "host", t: h };
  if (inner.kind === "literal" && inner.literal.kind === "text") {
    return { node: hostLiteralConst(scope, h, inner, params), type: target };
  }
  if (inner.kind === "literal" && inner.literal.kind === "null") {
    return { node: { kind: "constNull" }, type: target };
  }
  if (inner.kind === "param") {
    return resolveParamNode(scope, inner, hostColType(h), target, params);
  }
  const r = resolve(scope, inner, null, ag, params);
  const ity = r.type;
  if (ity.kind === "host" && ity.t === h && h.inline && !h.castIdentityBare) {
    // An inline built-in's identity cast keeps its node, as a scalar's does (its cost), unless its
    // codec's is bare (jsonpath's, as PostgreSQL's): then it is its operand, below.
    return { node: inlineCastNode(h, r.node), type: target };
  }
  if (ity.kind === "null" || (ity.kind === "host" && ity.t.name === h.name)) {
    return { node: r.node, type: target };
  }
  const src = sigOfResolved(ity);
  if (reg !== null && src !== null) {
    const hc = reg.cast(src, h.scalar ?? h);
    if (hc !== null) {
      noteHostCall(params, reg, hc.fn);
      return { node: hostCastNode(reg, hc, r.node), type: target };
    }
  }
  if (h.inline) {
    // A built-in type with no scalar member whose values are inline (json, jsonb, jsonpath):
    // casts.toml's casts into it (text, bpchar, jsonb → json) are I/O casts (castIntoEntry, json.md
    // §6.1; a codec's session input compiles a jsonpath per row, metered); any other source has no
    // cast (42846, as PostgreSQL).
    if (src !== null && lookupPreloadedCast(src, h) !== null) {
      return { node: inlineCastNode(h, r.node), type: target };
    }
    throw castMissingError(ity, h.name);
  }
  if (ity.kind === "text" || ity.kind === "bpchar") {
    // The I/O cast runs the input, STABLE when it reads the session (host-types.md §5.1).
    params.nonimmutable ||= h.stableInput();
    return { node: { kind: "compositeCast", to: hostColType(h), operand: r.node }, type: target };
  }
  if (src !== null && ity.kind === "host" && h.preloaded()) {
    const ce = lookupCast(reg, src, h);
    if (ce !== null && ce.host === null) {
      // A preloaded cast between the bytes(n) and varbytes classes' preloaded types (uuid ⇄ bytea,
      // jed's intrinsic casts, host-types.md §2.2, types.md §14): the raw bytes, 22P02 on another
      // length into bytes(n) (castBetweenByteClasses). The target is its entry (it has no scalar
      // member, builtin-registration.md §3.6 item 5): the node carries it as `to`.
      return {
        node: {
          kind: "cast",
          target: h.carrier,
          typmod: null,
          varcharLen: null,
          temporal: null,
          operand: r.node,
          to: h,
        },
        type: target,
      };
    }
  }
  // No cast to the host type: 42846, as PostgreSQL and as for a built-in target
  // (builtin-registration.md §7 step 6c item 6, 6a; an integer to bytea is PostgreSQL 18's cast,
  // a deferral).
  throw castMissingError(ity, h.name);
}

// inlineCastNode is a cast of operand into h, a built-in type with no scalar member whose values are
// inline (json, jsonb, jsonpath): its target is the entry (castIntoEntry), and `target` its class's
// carrier.
export function inlineCastNode(h: HostTypeEntry, operand: RExpr): RExpr {
  return {
    kind: "cast",
    target: h.carrier,
    typmod: null,
    varcharLen: null,
    temporal: null,
    operand,
    to: h,
  };
}

// resolveHostCast resolves a CAST whose target or operand is a host type (host-types.md §5): null
// leaves every other cast to the built-in resolution. A registered cast of the pair wins over the
// I/O casts.
export function resolveHostCast(
  scope: Scope,
  e: Expr & { kind: "cast" },
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  // A database's cast over a catalog type (CREATE CAST, builtin-registration.md D12b).
  const catalog = resolveCatalogCast(scope, e, ag, params);
  if (catalog !== null) return catalog;
  const reg = hostRegistryOf(scope);
  const inner = e.inner;
  const h = hostTypeNamed(reg, e.typeName);
  if (h !== null) {
    // A cast into time is a datetime conversion (time.md §7), its typmod the codec's.
    if (h === TIME_HOST) return resolveCastToTime(scope, h, e, ag, params);
    // A cast into timestamp (timestamp.md §3, timezones.md §9.3), its typmod the codec's.
    if (h === TIMESTAMP_HOST) return resolveCastToTimestamp(scope, h, e, ag, params);
    // A cast into timestamptz (timestamp.md §3, timezones.md §9.3), its typmod the codec's.
    if (h === TIMESTAMPTZ_HOST) return resolveCastToTimestamptz(scope, h, e, ag, params);
    // A cast into date (date.md §6).
    if (h === DATE_HOST) return resolveCastToDate(scope, h, e, ag, params);
    // A cast into interval (interval.md §6), its typmod the codec's.
    if (h === INTERVAL_HOST) return resolveCastToInterval(scope, h, e, ag, params);
    if (e.typeMod === null) return resolveCastToHost(scope, reg, h, inner, ag, params);
    if (h.preloaded() || !h.hasTypmod()) {
      throw engineError(
        "feature_not_supported",
        `a type modifier is not supported for type ${h.name}`,
      );
    }
    // A target written with a typmod (host-types.md §2.5): the cast, then typmod_apply under the
    // explicit rule — unless the operand already has that typmod.
    const htm = hostTypmodIn(h, e.typeMod);
    if (htm !== null && h.hasTypmodInput()) {
      // A type with a typmod input reads text under the typmod in place of the I/O cast and
      // typmod_apply (host-types.md §2.5, builtin-registration.md §7 step 6c item 6c).
      const t = resolveTypmodInputCast(scope, h, htm, inner, ag, params);
      if (t !== null) return t;
    }
    const r = resolveCastToHost(scope, reg, h, inner, ag, params);
    return {
      node: hostTypmodNode(r.node, h, htm, deriveTypmod(scope, inner), false),
      type: r.type,
    };
  }
  // A host operand to a non-host target: a registered cast, else the I/O cast to text, else the
  // built-in cast resolution reports it exactly as for a built-in island source (layout-classes.md
  // §13.1): no cast, 42846.
  if (reg === null || reg.types.length === 0 || isAdaptableOperand(inner)) return null;
  if (e.typeName.endsWith("[]")) return null;
  // Reuse the source type across nested probes. The chosen cast still
  // resolves its input for bindings and any error from the real pass.
  const source = probeHostArg(scope, inner, ag, params);
  if (source.ok && source.t.kind !== "host") return null;
  const m = markProbe(ag, params);
  const r = resolve(scope, inner, null, ag, params);
  const ity = r.type;
  if (ity.kind !== "host") {
    // Not a host operand: the built-in cast resolves it again, so drop what this probe collected.
    rewindProbe(ag, params, m);
    return null;
  }
  const [target, typmod, varcharLen, temporal] = resolveTypeAndTypmod(e.typeName, e.typeMod);
  const hc = reg.cast(sigOfResolved(ity)!, target);
  if (hc !== null) {
    noteHostCall(params, reg, hc.fn);
    // A target with a type modifier coerces the cast function's result to it, as the built-in cast
    // to that modifier does (host-types.md §5.2): PostgreSQL's length-coercion step.
    const node = registeredCastTypmod(
      hostCastNode(reg, hc, r.node),
      target,
      typmod,
      varcharLen,
      temporal,
      params,
    );
    return { node, type: resolvedTypeOf(target) };
  }
  if (isBpchar(target)) {
    return { node: castToBpchar(r.node, ity, varcharLen, params), type: { kind: "bpchar" } };
  }
  if (isText(target)) {
    return { node: castToText(r.node, ity, target, varcharLen, params), type: { kind: "text" } };
  }
  // No cast: the built-in resolution reports it, so drop what this probe collected.
  rewindProbe(ag, params, m);
  return null;
}

// resolveCatalogCast resolves CAST(x AS T) by a database's catalog cast of the pair (a CREATE CAST
// whose source or target is an enum, composite or table row type, an array or a range,
// builtin-registration.md D12b): the cast function's call. As in PostgreSQL, a database cast of the
// pair wins over jed's own (an I/O cast, an element-wise array cast). null leaves the cast to the
// other resolutions: an untyped literal, NULL or parameter operand (read by the target's input, not
// cast), a target with a modifier or a domain target, or no catalog cast of the pair, rewinding what
// the probe collected.
function resolveCatalogCast(
  scope: Scope,
  e: Expr & { kind: "cast" },
  ag: AggCtx,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } | null {
  const reg = hostRegistryOf(scope);
  if (reg === null || reg.catalogCasts.length === 0) return null;
  if (isAdaptableOperand(e.inner) || e.inner.kind === "param" || e.typeMod !== null) return null;
  const snap = scope.catalog.typeCatalogSnap();
  let sp: string;
  try {
    sp = funcTypeSpelling(snap, e.typeName, false);
  } catch {
    return null;
  }
  const t = defTypeOf(snap, sp);
  if (t === null || t.b.domain !== "") return null;
  const target = t.b.rt;
  if (!reg.catalogCasts.some((c) => resolvedTypeEqual(c.dstRT!, target))) return null;
  const source = probeHostArg(scope, e.inner, ag, params);
  if (!source.ok) return null;
  const cc = reg.catalogCast(source.t, target, "explicit");
  if (cc === null) return null;
  const r = resolve(scope, e.inner, null, ag, params);
  noteHostCall(params, reg, cc.fn);
  return { node: hostCastNode(reg, cc, r.node), type: target };
}

// hostAssignCast converts node (of type from) to the assignment target `to` by a registered
// assignment or implicit cast (host-types.md §5.2); null when none applies.
export function hostAssignCast(
  scope: Scope,
  node: RExpr,
  from: ResolvedType,
  to: ResolvedType,
): RExpr | null {
  const reg = hostRegistryOf(scope);
  const cc = reg?.catalogCast(from, to, "assignment") ?? null;
  if (cc !== null) return hostCastNode(reg!, cc, node);
  const src = sigOfResolved(from);
  const dst = sigOfResolved(to);
  if (reg === null || src === null || dst === null) return null;
  const c = reg.cast(src, dst);
  if (c === null || c.context === "explicit") return null;
  return hostCastNode(reg, c, node);
}

// hostAssignToScalar converts node, a host-typed value — or a built-in value of a pair with a
// registered cast between two built-in types (layout-classes.md §13.9) — stored into a built-in scalar
// target (a column, a composite field, or a domain over that type) by a registered assignment or
// implicit cast (host-types.md §5.2). The store then coerces the cast's result to the target's type
// modifier, as it does any assigned value of that type. Node and type come back unchanged when no such
// cast is registered: the caller's assignment gate then raises its 42804, as it does for an
// explicit-only cast.
export function hostAssignToScalar(
  scope: Scope,
  node: RExpr,
  type: ResolvedType,
  target: ScalarType,
  params: ParamTypes | null,
): { node: RExpr; type: ResolvedType } {
  const to = resolvedTypeOf(target);
  let cast: RExpr | null;
  if (type.kind === "host") {
    cast = hostAssignCast(scope, node, type, to);
  } else {
    // A catalog type's value stores through a database's catalog cast (D12b).
    const reg = hostRegistryOf(scope);
    const hc = reg?.catalogCast(type, to, "assignment") ?? null;
    cast = hc === null ? null : hostCastNode(reg!, hc, node);
  }
  if (cast === null) return { node, type };
  if (cast.kind === "hostFunc") noteHostCall(params, hostRegistryOf(scope)!, cast.id);
  return { node: cast, type: to };
}

// reconcileHostComparison applies a registered implicit cast between the operands of a comparison
// whose types differ and include a host type (host-types.md §5.2): S → T when only that direction is
// implicit, T → S when only the reverse is. With neither or both, the operands are returned
// unchanged and classifyComparable rejects them (42883).
export function reconcileHostComparison(
  scope: Scope,
  p: { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType },
  params: ParamTypes,
): { rl: RExpr; lt: ResolvedType; rr: RExpr; rt: ResolvedType } {
  const { toR, toL } = hostComparisonCasts(scope, p.lt, p.rt);
  const reg = hostRegistryOf(scope);
  if (toR !== null) {
    noteHostCall(params, reg!, toR.fn);
    return { rl: hostCastNode(reg!, toR, p.rl), lt: castTargetType(toR), rr: p.rr, rt: p.rt };
  }
  if (toL !== null) {
    noteHostCall(params, reg!, toL.fn);
    return { rl: p.rl, lt: p.lt, rr: hostCastNode(reg!, toL, p.rr), rt: castTargetType(toL) };
  }
  return p;
}

// hostComparisonCasts is the implicit cast reconciling a comparison of a left operand of type lt
// with a right operand (or element) of type rt (host-types.md §5.2): toR casts the left operand to
// rt when only that direction is implicit, toL casts the right to lt when only the reverse is. With
// neither, a host operand beside an integer converts through its one implicit cast into the integer
// family, whose widths then compare (`amt_col = 5` through amt → i64, as PostgreSQL's int84eq): toR
// or toL then targets that integer type. Both null when the types are equal, involve no host type,
// or no rule applies.
function hostComparisonCasts(
  scope: Scope,
  lt: ResolvedType,
  rt: ResolvedType,
): { toR: HostCastEntry | null; toL: HostCastEntry | null } {
  const none = { toR: null, toL: null };
  if (lt.kind !== "host" && rt.kind !== "host") return none;
  const reg = hostRegistryOf(scope);
  const ls = sigOfResolved(lt);
  const rs = sigOfResolved(rt);
  if (reg === null || ls === null || rs === null || sigEqual(ls, rs)) return none;
  const r = reg.implicitCast(ls, rs);
  const l = reg.implicitCast(rs, ls);
  if (r !== null && l === null) return { toR: r, toL: null };
  if (l !== null && r === null) return { toR: null, toL: l };
  if (r === null && l === null && lt.kind === "host" && rt.kind === "int") {
    return { toR: hostFamiliesCast(reg, lt, ["integer"], true), toL: null };
  }
  if (r === null && l === null && rt.kind === "host" && lt.kind === "int") {
    return { toR: null, toL: hostFamiliesCast(reg, rt, ["integer"], true) };
  }
  return none;
}

// reconcileHostArrayComparison is reconcileHostComparison for `lhs op ANY/ALL (array)`, whose right
// type is the array's element type (host-types.md §5.2): the left operand is cast to the element
// type, or every element of the array to the left operand's type (an element-wise array cast).
export function reconcileHostArrayComparison(
  scope: Scope,
  p: { rl: RExpr; lt: ResolvedType; ra: RExpr; at: ResolvedType },
  params: ParamTypes,
): { rl: RExpr; lt: ResolvedType; ra: RExpr; at: ResolvedType } {
  if (p.at.kind !== "array") return p;
  const elem = p.at.elem;
  const { toR, toL } = hostComparisonCasts(scope, p.lt, elem);
  const reg = hostRegistryOf(scope);
  if (toR !== null) {
    noteHostCall(params, reg!, toR.fn);
    return { rl: hostCastNode(reg!, toR, p.rl), lt: castTargetType(toR), ra: p.ra, at: p.at };
  }
  if (toL !== null) {
    noteHostCall(params, reg!, toL.fn);
    // The cast's target is the left operand's type, a built-in one (label → text) or a host one,
    // or the integer type a host element reaches beside an integer left operand.
    const node: RExpr = {
      kind: "arrayCast",
      toElem: sigColType(toL.target),
      operand: p.ra,
      typmod: null,
      hostElem: "call",
      hostFn: toL.fn,
    };
    return { rl: p.rl, lt: p.lt, ra: node, at: { kind: "array", elem: castTargetType(toL) } };
  }
  return p;
}

// reconcileHostMembership is reconcileHostComparison for `lhs IN (subquery)` and `lhs op ANY/ALL
// (subquery)`, whose right type is the body's single column elem (host-types.md §5.2): the left
// operand is cast to elem, or (elemFn ≥ 0) every value the body produces is converted by the cast
// function elemFn to the left operand's type, as an element-wise array cast converts each element.
export function reconcileHostMembership(
  scope: Scope,
  rl: RExpr,
  lt: ResolvedType,
  elem: ResolvedType,
  params: ParamTypes,
): { rl: RExpr; lt: ResolvedType; elem: ResolvedType; elemFn: number } {
  const { toR, toL } = hostComparisonCasts(scope, lt, elem);
  if (toR !== null) {
    noteHostCall(params, hostRegistryOf(scope)!, toR.fn);
    const node = hostCastNode(hostRegistryOf(scope)!, toR, rl);
    return { rl: node, lt: castTargetType(toR), elem, elemFn: -1 };
  }
  if (toL !== null) {
    noteHostCall(params, hostRegistryOf(scope)!, toL.fn);
    return { rl, lt, elem: castTargetType(toL), elemFn: toL.fn };
  }
  return { rl, lt, elem, elemFn: -1 };
}

// convertMembershipValues converts the values a membership subquery's body produced to the left
// operand's type by the implicit cast reconciling them (reconcileHostMembership: hostFn), in place,
// prefetching the run in chunks (extensibility.md §4.2.1 "per-value cast loops"). Each non-NULL value
// costs the cast function's declared cost and size-scaled cost, and what its kernel charges through
// its context; the total is returned for the caller to charge. A node with no conversion (hostFn
// undefined) returns 0. With elemConv (floatMembershipOperands) each value is instead converted by
// the implicit cast to f64 (a row's fields beside a float), charged nothing.
export function convertMembershipValues(
  exec: Engine,
  hostFn: number | undefined,
  vals: Value[],
  elemConv: FloatConv | undefined,
): bigint {
  if (elemConv !== undefined) {
    for (let i = 0; i < vals.length; i++) vals[i] = applyFloatConv(elemConv, vals[i]!);
    return 0n;
  }
  const reg = exec.hostRegistry();
  if (hostFn === undefined || reg === null) return 0n;
  const hf = reg.functionAt(hostFn);
  const run = new HostValueRun(hf, exec);
  const at = (k: number): Value => vals[k]!;
  // The summed cost is charged by the caller, so nothing here can abort mid-run: the run's meter has
  // no ceiling, and a kernel's own charges accrue into it.
  const m = exec.session.scratchMeter();
  for (let i = 0; i < vals.length; i++) {
    if (vals[i]!.kind === "null") continue;
    m.charge(hf.cost);
    if (hf.perByte > 0n) m.charge(hf.sizeCharge(vals.slice(i, i + 1)));
    vals[i] = run.call(i, vals.length, at, m, false);
  }
  return m.accrued;
}

// HostStoreCastAt is a registered assignment cast applied to one source column of INSERT … SELECT.
export type HostStoreCastAt = { pos: number; cast: HostCastEntry };

// inlineAssignable reports a value of type from assignable to to, a built-in type with no scalar
// member whose values are inline (json), by a casts.toml assignment or implicit cast (jsonb → json,
// json.md §6.1): the value is assigned as is and the store converts it (storeInline), unmetered, as
// the store converts any assigned value.
export function inlineAssignable(from: ResolvedType, to: ResolvedType): boolean {
  if (to.kind !== "host" || !to.t.inline || to.t.scalar !== null) return false;
  const src = sigOfResolved(from);
  if (src === null) return false;
  const c = lookupPreloadedCast(src, to.t);
  return c !== null && castAppliesIn(c, "assignment");
}

// hostStoreCast returns the registered assignment-or-implicit cast storing a value of type from into
// a slot of type to, when they differ and at least one is a host type; null otherwise.
export function hostStoreCast(
  reg: HostFunctions | null,
  from: ResolvedType,
  to: ResolvedType,
): HostCastEntry | null {
  if (reg === null) return null;
  // No host registers a cast between two built-in types (D1).
  if (from.kind !== "host" && to.kind !== "host") return null;
  const src = sigOfResolved(from);
  const dst = sigOfResolved(to);
  if (src === null || dst === null || sigEqual(src, dst)) return null;
  const c = reg.cast(src, dst);
  if (c === null || c.context === "explicit") return null;
  return c;
}

// applyHostStoreCasts runs each column's cast function over the materialized source rows, charging
// the function's declared cost per non-NULL value, as a call would. The rows are in hand, so each
// column's run prefetches in chunks (extensibility.md §4.2.1 "per-value cast loops").
export function applyHostStoreCasts(
  exec: Engine,
  casts: HostStoreCastAt[],
  rows: Value[][],
  m: Meter,
): void {
  const reg = exec.hostRegistry();
  if (reg === null) return;
  for (const c of casts) {
    const hf = reg.functionAt(c.cast.fn);
    const run = new HostValueRun(hf, exec);
    const pos = c.pos;
    const at = (k: number): Value => rows[k]![pos]!;
    for (let k = 0; k < rows.length; k++) {
      const row = rows[k]!;
      if (row[pos]!.kind === "null") continue;
      m.charge(hf.cost);
      m.guard();
      if (hf.perByte > 0n) hf.chargeSize(m, row.slice(pos, pos + 1));
      row[pos] = run.call(k, rows.length, at, m, true);
    }
  }
}

// hostElemCall makes the element-wise array cast node convert each element by the registered cast
// function fn. The cast calls fn, which a lane attempt treats as it does the scalar cast
// (noteHostCall; cost.md §6.1, host-types.md §5.2).
export function hostElemCall(
  node: RExpr & { kind: "arrayCast" },
  reg: HostFunctions,
  fn: number,
  params: ParamTypes,
): RExpr {
  noteHostCall(params, reg, fn);
  return { ...node, hostElem: "call", hostFn: fn };
}

// resolveHostArrayCast completes an element-wise array cast with a host element on either side: a
// registered cast of the element pair (any context — this is an explicit cast), else text[] → H[] by
// the input or H[] → text[] by the output, else no cast, 42846 (host-types.md §5).
export function resolveHostArrayCast(
  scope: Scope,
  from: ResolvedType,
  elemCol: ColType,
  to: ResolvedType,
  node: RExpr & { kind: "arrayCast" },
  params: ParamTypes,
): RExpr {
  const reg = hostRegistryOf(scope);
  const src = sigOfResolved(from);
  const dst = sigOfResolved(to);
  if (reg !== null && src !== null && dst !== null) {
    const c = reg.cast(src, dst);
    if (c !== null) return hostElemCall(node, reg, c.fn, params);
  }
  const elemHost = colTypeHost(elemCol);
  const toTextLike =
    elemHost === null &&
    elemCol.kind === "scalar" &&
    (elemCol.scalar === "text" || elemCol.scalar === "bpchar");
  // text / bpchar → host: the type's input per element (a bpchar element read padded, as by every
  // built-in input cast — bpchar.md §6).
  if ((from.kind === "text" || from.kind === "bpchar") && elemHost !== null) {
    // A STABLE input reads the session (host-types.md §5.1).
    params.nonimmutable ||= elemHost.stableInput();
    return { ...node, hostElem: "input" };
  }
  // host → text / bpchar: the type's output per element, as the scalar element cast renders — in
  // the session zone for a type naming timestamptz_io, STABLE then.
  if (from.kind === "host" && toTextLike) {
    params.nonimmutable ||= rtRendersInZone(from);
    return { ...node, hostElem: "output" };
  }
  // bytea ⇄ uuid, jed's intrinsic casts bound to the preloaded type (host-types.md §2.2): the
  // scalar element cast.
  if (
    (from.kind === "host" && from.t === BYTEA_HOST && elemHost === UUID_HOST) ||
    (from.kind === "host" && from.t === UUID_HOST && elemHost === BYTEA_HOST)
  ) {
    return node;
  }
  throw castMissingError({ kind: "array", elem: from }, `${rtName(to)}[]`);
}

// hostCallElements converts every present element of the (non-NULL) array v by the cast function
// hf, each charged hf's declared cost before its call (host-types.md §5.2); a NULL element stays
// NULL and the dimensions and bounds are kept. The elements are in hand, so the run prefetches them
// in chunks (extensibility.md §4.2.1).
export function hostCallElements(
  exec: Engine,
  hf: HostFuncEntry,
  v: Value & { kind: "array" },
  m: Meter,
): Value {
  const run = new HostValueRun(hf, exec);
  const elements = v.elements;
  const at = (k: number): Value => elements[k]!;
  const out: Value[] = [];
  for (let i = 0; i < elements.length; i++) {
    const el = elements[i]!;
    if (el.kind === "null") {
      out.push(el);
      continue;
    }
    m.charge(hf.cost);
    m.guard();
    if (hf.perByte > 0n) hf.chargeSize(m, elements.slice(i, i + 1));
    out.push(run.call(i, elements.length, at, m, true));
  }
  return { kind: "array", dims: v.dims.slice(), lbounds: v.lbounds.slice(), elements: out };
}

// hostTextIn is a host value's text as a cast to text renders it: its type's output, but a type
// naming timestamptz_io's in the session zone, one timezone unit per finite instant
// (builtin-registration.md §7 step 6c item 6c).
export function hostTextIn(v: HostValue, exec: Engine, m: Meter): string {
  if (v.entry?.zoneOutput !== true || v.int === undefined) return hostOutput(v);
  if (v.int !== NEG_INFINITY && v.int !== POS_INFINITY) {
    m.charge(COSTS.timezone);
    m.guard();
  }
  return renderTimestamptzIn(exec.session.timeZone, v.int);
}

// evalHostArrayCast converts every present element of an array by the node's host element mode.
export function evalHostArrayCast(
  e: RExpr & { kind: "arrayCast" },
  v: Value & { kind: "array" },
  exec: Engine,
  m: Meter,
): Value {
  if (e.hostElem === "call") {
    const reg = exec.hostRegistry();
    return hostCallElements(exec, reg!.functionAt(e.hostFn!), v, m);
  }
  const out: Value[] = [];
  for (const el of v.elements) {
    if (el.kind === "null") {
      out.push(el);
    } else if (e.hostElem === "input") {
      const h = colTypeHost(e.toElem!)!;
      const text = (el as Value & { kind: "text" }).text;
      // A STABLE input reads the session (host-types.md §5.1).
      out.push(
        !h.isPreloaded && h.readsSession()
          ? parseTypeInputIn(h, text, exec.meteredInputZone(m))
          : parseHost(h, text),
      );
    } else {
      const text = hostTextIn(el as HostValue, exec, m);
      if (
        e.toElem !== undefined &&
        e.toElem !== null &&
        e.toElem.kind === "scalar" &&
        e.toElem.scalar === "bpchar"
      ) {
        out.push(bpcharValue(text));
      } else {
        out.push(textValue(text));
      }
    }
  }
  return { kind: "array", dims: v.dims.slice(), lbounds: v.lbounds.slice(), elements: out };
}

// ---- GiST --------------------------------------------------------------------------------------

// Range overlap and containment on already typed ranges are total. Preserve
// multicolumn host/range plans when both operands are safe.
function gistConjunctSafe(e: RExpr): boolean {
  if (e.kind === "and" && kregOf(e) === undefined) {
    return gistConjunctSafe(e.lhs) && gistConjunctSafe(e.rhs);
  }
  if (
    e.kind === "rangeOp" &&
    (e.op === "overlaps" || e.op === "contains" || e.op === "containedBy")
  ) {
    return e.args.every(gistRangeOperandSafe);
  }
  return pushdownSafe(e);
}

function gistRangeOperandSafe(e: RExpr): boolean {
  if (e.kind !== "rangeCtor") return nonTrapping(e);
  // Text bounds can read the session zone. Check other literal constructors
  // for invalid flags, reversed bounds and overflow without raising at plan time.
  const vals: Value[] = [];
  for (const [i, a] of e.args.entries()) {
    if (i < 2 && (a.kind === "constText" || a.kind === "constBpchar")) return false;
    const v = constArgValue(a);
    if (v === null) return false;
    vals.push(v);
  }
  try {
    evalRangeCtor(e.elem, vals, new InputZone({ fixed: true, off: 0 }));
    return true;
  } catch (err) {
    if (!(err instanceof EngineError)) throw err;
    return false;
  }
}

// The plan retains the strategy and resolved signature, never an evaluated probe.
export type HostGistProbe =
  | { symbol: string; type: HostOperand }
  | { id: number; prepare: HostGistPredicate["prepare"]; indexedArg: number; types: HostSig[] };

export function sameHostGistProbe(a: HostGistProbe, b: HostGistProbe): boolean {
  if ("symbol" in a) {
    return "symbol" in b && a.symbol === b.symbol && sigEqual(a.type, b.type);
  }
  return "id" in b && a.id === b.id && a.indexedArg === b.indexedArg;
}

// Match a direct predicate call, the indexed type's equality, or a listed operator (possibly
// commuted). The live expression supplies the query operands again on each execution.
export function gistHostMatch(
  filter: RExpr | null,
  key: KeyMatch,
  g: HostGistEntry | null,
  sibling?: (e: RExpr) => boolean,
): { query: RExpr; probe: HostGistProbe } | null {
  if (filter === null || g === null) return null;
  // A kernel registration may lower to an AND or a comparison. Match only the registered
  // predicate, never an apparent conjunction or the type's own equality.
  const reg = kregOf(filter);
  if (reg?.op || reg?.def || reg?.castKernel) return null;
  if (reg === undefined && filter.kind === "and") {
    // Either sibling can run on a row omitted by the probe, including a NULL key.
    if (gistConjunctSafe(filter.rhs)) {
      const match = gistHostMatch(filter.lhs, key, g, sibling);
      if (match !== null) return match;
    }
    return gistConjunctSafe(filter.lhs) ? gistHostMatch(filter.rhs, key, g, sibling) : null;
  }
  const call =
    reg !== undefined
      ? { id: reg.fn, args: kernelArgs(filter), argTypes: reg.argTypes }
      : filter.kind === "hostFunc" && !filter.op
        ? filter
        : null;
  if (call !== null) {
    const positions = g.predicates.get(call.id);
    if (!positions || call.args.length !== call.argTypes.length) return null;
    for (const [i, arg] of call.args.entries()) {
      const prepare = positions.get(i);
      if (!prepare || !keyMatches(key, arg)) continue;
      const fields = call.args.filter((_, j) => j !== i);
      // A parameterized bound can include literal operands, but at least one operand
      // must come from the current outer row. Skip a purely constant conjunct.
      if (sibling && !fields.some(sibling)) continue;
      if (!fields.every((e) => estimatorLiteral(e) || sibling?.(e))) continue;
      const types = call.argTypes.filter((_, j) => j !== i);
      return {
        query: { kind: "row", fields },
        probe: { id: call.id, prepare, indexedArg: i, types },
      };
    }
    return null;
  }
  // A binary probe has a single query operand. For joins it must be an earlier column.
  const queryOK = sibling ?? rexprIsConstant;
  if (filter.kind === "compare" && filter.op === "eq") {
    const type = g.equalType();
    if (type === undefined) return null;
    const l = filter.lhs;
    const r = filter.rhs;
    if (keyMatches(key, l) && queryOK(r)) {
      return { query: r, probe: { symbol: "=", type } };
    }
    if (keyMatches(key, r) && queryOK(l)) {
      return { query: l, probe: { symbol: "=", type } };
    }
    return null;
  }
  // GiST skips NULL keys and probes, and can skip calls on rejected rows.
  // Check the actual call even when using its commutator's strategy.
  if (
    filter.kind === "hostFunc" &&
    filter.op &&
    filter.strict &&
    !filter.volatile &&
    filter.args.length === 2 &&
    filter.operator !== null
  ) {
    const a = filter.args[0]!;
    const b = filter.args[1]!;
    const o = filter.operator;
    if (keyMatches(key, a) && queryOK(b) && g.accelerates(filter.name, o.right)) {
      return { query: b, probe: { symbol: filter.name, type: o.right } };
    }
    // The commutator of `Q SYMBOL col` is registered over (col's type, Q's type), so the opclass is
    // asked for it with Q's type as its right operand.
    if (
      o.commutator !== "" &&
      keyMatches(key, b) &&
      queryOK(a) &&
      g.accelerates(o.commutator, o.left)
    ) {
      return { query: a, probe: { symbol: o.commutator, type: o.left } };
    }
  }
  return null;
}

// ---- availability (§9) -----------------------------------------------------------------------

// unavailableHost returns the first unavailable host type t is or contains (an array element, a
// composite field, transitively), or null.
export function unavailableHost(t: Type, db: Engine): HostTypeEntry | null {
  switch (t.kind) {
    case "host": {
      const e = typeHostEntry(t);
      return e.unavailable !== "" ? e : null;
    }
    case "array":
      return unavailableHost(t.elem, db);
    case "composite": {
      const ct = db.compositeType(t.name);
      if (ct === undefined) return null;
      for (const f of ct.fields) {
        const e = unavailableHost(f.type, db);
        if (e !== null) return e;
      }
      return null;
    }
    default:
      return null;
  }
}

// unavailableHostColumn is the XX002 of a table with a column whose type is or contains an
// unavailable host type (host-types.md §9), or null.
export function unavailableHostColumn(t: Table, db: Engine): EngineError | null {
  for (const c of t.columns) {
    const e = unavailableHost(c.type, db);
    if (e !== null) return e.unavailableErr();
  }
  return null;
}

// starColumnAvailable throws the XX002 of expanding (`*`, `t.*`) a column whose type is or contains
// an unavailable host type (host-types.md §9).
export function starColumnAvailable(scope: Scope, ty: Type): void {
  const e = unavailableHost(ty, scope.catalog);
  if (e !== null) throw e.unavailableErr();
}

// missingGistErr is the error of indexing a host type with no GiST opclass in this environment: the
// type's XX002 when it is unavailable, else XX002 naming the missing opclass (host-types.md §9).
export function missingGistErr(h: HostTypeEntry): EngineError {
  if (h.unavailable !== "") return h.unavailableErr();
  return engineError(
    "collation_version_mismatch",
    `type "${h.name}" is not available: it registers no GiST operator class`,
  );
}

// A written opclass must belong to this type and access method (host-types.md §7.3).
// ci < 0 (an unknown column) answers false; the column error is raised later.
export function opclassKnown(
  kind: "btree" | "gin" | "gist",
  columns: readonly Column[],
  ci: number,
  name: string,
): boolean {
  if (kind === "gin" && ci >= 0) {
    // A host type's own GIN opclass (builtin-registration.md §7 step 7e).
    const t = columns[ci]!.type;
    return t.kind === "host" && t.entry !== null && t.entry.gin?.name === name;
  }
  return kind === "gist" && ci >= 0 && gistClassKnown(columns[ci]!.type, name);
}

export function gistClassKnown(t: Type, name: string): boolean {
  if (t.kind !== "host" || t.entry === null) return false;
  return t.entry.gistClass(name) !== null;
}

// alterHostGate is the XX002 of an ALTER TABLE on a table with a column of an unavailable host type
// (host-types.md §9), or null: the one ALTER allowed there drops such columns and nothing else.
export function alterHostGate(t: Table, at: AlterTable, db: Engine): EngineError | null {
  const err = unavailableHostColumn(t, db);
  if (err === null) return null;
  if (at.action.kind !== "actions" || at.action.actions.length === 0) return err;
  for (const a of at.action.actions) {
    if (a.kind !== "dropColumn") return err;
    const drops = t.columns.some((c) => c.name === a.name && unavailableHost(c.type, db) !== null);
    if (!drops) return err;
  }
  return null;
}
