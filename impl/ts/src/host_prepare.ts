// Prepare hooks (spec/design/builtin-registration.md §3.2 item 4; extensibility.md §4.2.8):
// PostgreSQL's fn_extra, made deterministic. A host function may register a hook that runs once when
// a call of it is resolved, with the call's resolved types and its constant arguments, and returns
// an opaque state the kernel reads on every call (HostContext.prepared) — a pattern compiled once, a
// path parsed once. The hook is the function's own code under the function's facts:
//
//   - it runs at resolve, once per statement execution (a statement that calls one is never served
//     from the plan cache), so its state is never shared between statements;
//   - its charges are counted while it runs and charged to the statement's meter once, when the
//     call is first evaluated (the precompiled regular expression's rule, regex.md §5); a call
//     never evaluated charges nothing;
//   - its error is the call's error where execution first reaches the call, never at resolve: a
//     raise is never folded or hoisted (D7), and a call no row reaches raises nothing, as
//     PostgreSQL's fn_extra set up on a function's first call;
//   - folding and EXPLAIN are unchanged: a folded call charges its prepare to the fold, and a call
//     whose prepare failed is left as written, failing where it runs.
//
// Mirrors impl/go/host_prepare.go.

import { Meter } from "./cost.ts";
import type { Engine, RExpr } from "./executor.ts";
import { coerceSigArg } from "./extension.ts";
import { HostContext } from "./host_context.ts";
import { hostRegistryOf } from "./host_resolve.ts";
import { ownCallInfo } from "./host_typeinfo.ts";
import type { ParamTypes, Scope } from "./scope.ts";
import {
  dateValue,
  decimalValue,
  float32Value,
  float64Value,
  intervalValue,
  intValue,
  jsonbValue,
  jsonPathValue,
  jsonValue,
  nullValue,
  textValue,
  timestamptzValue,
  timestampValue,
  timeValue,
  type Value,
} from "./value.ts";

// HostPrepare is a host function's prepare hook (HostFunctionSpec.prepare). It runs once when a call
// of the function is resolved, with ctx describing the call: ctx.numArgs, ctx.argType and
// ctx.resultType give its types and ctx.constArg the arguments the call passes as constants. It
// returns the state every kernel call of this call reads through ctx.prepared, or throws the call's
// error. ctx is valid only during the hook.
export type HostPrepare = (ctx: HostContext) => unknown;

// HostPrepared is one call's prepare outcome, kept on its call node (HostCallInfo.prep): the state,
// or the hook's error, the units the hook charged, and whether they were charged to the statement
// yet (the one-shot flag of the first evaluation, as a precompiled regex's compileCharged).
export class HostPrepared {
  state: unknown = undefined;
  failed = false;
  err: unknown = undefined;
  units = 0n;
  charged = false;

  // settle charges the prepare to the statement's meter at the call's first evaluation, guards, and
  // throws the prepare's error (every evaluation of a call whose prepare failed fails with it).
  settle(m: Meter): void {
    if (!this.charged) {
      this.charged = true;
      m.charge(this.units);
      m.guard();
    }
    if (this.failed) throw this.err;
  }
}

// HostPrepareCall is what a prepare hook's context reads beyond the call's types: the call's constant
// arguments (isConst false where an argument is computed per row).
export type HostPrepareCall = { consts: Value[]; isConst: boolean[] };

// prepareHostCall runs host call node r's prepare hook, when its function has one (resolve's last step
// for a call or operator, after its input collation is recorded): it marks the statement uncacheable
// (the prepared state and the one-shot charge are this execution's) and attempt-unsafe (a discarded
// lane attempt could not give the one-shot charge back), collects the constant arguments, and runs
// the hook under a meter counting its charges, recording its state or error.
export function prepareHostCall(scope: Scope, params: ParamTypes | null, r: RExpr): void {
  if (r.kind !== "hostFunc") return;
  const reg = hostRegistryOf(scope);
  if (reg === null) return;
  const fn = reg.functionAt(r.id);
  if (fn.prepare === null || (r.info?.prep ?? null) !== null) return;
  if (params !== null) {
    params.uncacheable = true;
    params.attemptUnsafe = true;
  }
  const info = ownCallInfo(r.info ?? null, fn.staticInfo);
  const prep = new HostPrepared();
  info.prep = prep;
  r.info = info;
  const n = r.args.length;
  const call: HostPrepareCall = {
    consts: new Array<Value>(n).fill(nullValue()),
    isConst: new Array<boolean>(n).fill(false),
  };
  for (let i = 0; i < n; i++) {
    let v = constArgValue(r.args[i]!);
    if (v === null) continue;
    // The value as the kernel receives it: converted to its slot's type.
    if (i < r.argTypes.length) v = coerceSigArg(r.argTypes[i]!, v);
    call.consts[i] = v;
    call.isConst[i] = true;
  }
  const exec = scope.catalog;
  const m = prepareMeter(exec);
  const ctx = new HostContext();
  ctx.bindPrepare(fn, exec, m, r.coll, info, call);
  try {
    const state = fn.prepare(ctx);
    ctx.throwUnreported();
    prep.state = state;
  } catch (e) {
    prep.failed = true;
    prep.err = e;
  }
  prep.units = m.accrued;
}

// constArgValue is a call argument's value when the resolved node is a constant: a literal, NULL, a
// constant array, range, enum or host value, or an omitted parameter's default (finishHostCall writes
// it as one). null for anything computed per row.
function constArgValue(a: RExpr): Value | null {
  switch (a.kind) {
    case "constInt":
      return intValue(a.value);
    case "constFloat":
      return a.ty === "f32" ? float32Value(a.value) : float64Value(a.value);
    case "constBool":
      return { kind: "bool", value: a.value };
    case "constText":
      return textValue(a.value);
    case "constBpchar":
      return { kind: "bpchar", text: a.value };
    case "constDecimal":
      return decimalValue(a.value);
    case "constTimestamp":
      return timestampValue(a.value);
    case "constTimestamptz":
      return timestamptzValue(a.value);
    case "constDate":
      return dateValue(a.value);
    case "constTime":
      return timeValue(a.value);
    case "constInterval":
      return intervalValue(a.value);
    case "constJson":
      return jsonValue(a.value);
    case "constJsonb":
      return jsonbValue(a.value);
    case "constJsonPath":
      return jsonPathValue(a.value);
    case "constNull":
      return nullValue();
    case "constEnum":
      return { kind: "enum", e: a.value };
    case "constHost":
    case "constArray":
    case "constRange":
      return a.value;
    default:
      return null;
  }
}

// prepareMeter is the meter a prepare hook charges at resolve: unattached to the session's totals
// (the units reach the statement's meter at the call's first evaluation), with a ceiling the
// statement's own — maxCost, or the lifetime budget's remainder when smaller — so a hook that charges
// without end stops part-way (cancellation is the process-wide checkpoint HostContext.checkCancel
// reads). Its units then trip the statement's own ceiling where they are charged.
function prepareMeter(exec: Engine): Meter {
  const sess = exec.session;
  let limit = sess.maxCost;
  const life = sess.lifetime;
  if (life.limit > 0n) {
    let rest = life.limit - life.total;
    if (rest < 1n) rest = 1n;
    if (limit <= 0n || rest < limit) limit = rest;
  }
  return new Meter(limit);
}
