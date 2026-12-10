// Operator, aggregate and cast definitions (spec/design/builtin-registration.md D12 item 7, step
// D12b): CREATE OPERATOR, CREATE AGGREGATE and CREATE CAST bind a database's operator, aggregate or
// cast to functions — a database's function definitions (funcdef.ts) or the environment's preloaded
// functions — as registerOperator, registerAggregate and registerCast bind the preloaded tier's. A
// definition is a catalog object written to the file (format.md *Operator entry*, *Aggregate entry*,
// *Cast entry*). Its operand, argument, state and cast types are any type a function definition's
// parameter takes concretely. A database's view of the host registry (funcRegistry) appends its
// operators, aggregates and casts after the preloaded ones, bound to the functions they name; one
// whose function or types the environment does not provide is left out, and SQL then finds no such
// operator, aggregate or cast. Mirrors impl/go/opdef.go and opdef_ddl.go.

import type { FuncParamDecl } from "./ast.ts";
import { isBuiltinCastSig } from "./cast_registry.ts";
import { Meter } from "./cost.ts";
import type { Environment } from "./environment.ts";
import { atPosition, engineError } from "./errors.ts";
import { evalExpr } from "./eval.ts";
import {
  type EvalEnv,
  EMPTY_CTE_CTX,
  type Engine,
  type RExpr,
  type ResolvedType,
  resolvedTypeEqual,
} from "./executor.ts";
import { checkHostResult, type HostFunctions, type HostFuncEntry } from "./extension.ts";
import {
  boundSlot,
  cutArraySuffix,
  type FuncBoundType,
  type FuncDef,
  funcDefKey,
  funcType,
  funcTypeSpelling,
} from "./funcdef.ts";
import { HostAggEntry } from "./host_aggregate.ts";
import { hostCallNode, sigOfResolved, sigResolved } from "./host_resolve.ts";
import { checkGenericResult, concreteScalar, NO_SIG } from "./host_signature.ts";
import {
  builtinOperatorAccepts,
  type CastContext,
  type HostCastEntry,
  type HostOperatorEntry,
  type HostSig,
  type OperatorSelectivity,
  parseHost,
  sameSig,
  sigEqual,
  sigIsHost,
  sigName,
} from "./host_type.ts";
import { callInfoOf } from "./host_typeinfo.ts";
import { coerceStringLiteral, coerceStringToRangeExpr } from "./kernels.ts";
import { rangeForElement } from "./range.ts";
import type { Snapshot } from "./snapshot.ts";
import type { StmtRng } from "./seam.ts";
import { coerceArrayElementText, overflow } from "./store.ts";
import { InputZone } from "./timezone.ts";
import { inRange, type ScalarType } from "./types.ts";
import { compareTextC, type Value } from "./value.ts";

// OperDef is an operator definition (CREATE OPERATOR). Never mutated in place.
export type OperDef = {
  // name is the operator's symbol.
  name: string;
  // left is the left operand's type spelling, "" for a prefix operator; right the right operand's.
  left: string;
  right: string;
  // func names the function computing the operator, taking (left, right), or (right) for a prefix
  // operator: its signature is implied, as PostgreSQL's CREATE OPERATOR implies it.
  func: string;
  // commutator and negator are the declared partner symbols ("" for none): the commutator is the
  // operator of the symbol over (right, left), the negator the one over (left, right). A partner
  // that does not exist yet is PostgreSQL's shell operator: the link holds once it is created.
  commutator: string;
  negator: string;
  // restrict is the declared selectivity class (RESTRICT = match | matching | opaque).
  restrict: OperatorSelectivity;
};

// AggDef is an aggregate definition (CREATE AGGREGATE). Never mutated in place.
export type AggDef = {
  name: string;
  // args are the argument types' spellings (at least one).
  args: string[];
  // sfunc names the transition function, taking (stype, args…) and returning stype.
  sfunc: string;
  stype: string;
  // finalFunc names the final function, taking (stype), or "" for none: the result is the state.
  finalFunc: string;
  // initCond is the initial state's text (null: none, a NULL initial state).
  initCond: string | null;
};

// CastDef is a cast definition (CREATE CAST … WITH FUNCTION). Never mutated in place.
export type CastDef = {
  source: string;
  target: string;
  // func names the cast function, taking (source) and returning target.
  func: string;
  context: CastContext;
};

// ---- keys, names and statements -----------------------------------------------------------------

// operDefKey is the catalog key of an operator: symbol(left,right), the left spelling empty for a
// prefix operator.
export function operDefKey(sym: string, left: string, right: string): string {
  return `${sym}(${left},${right})`;
}

export function operKey(d: OperDef): string {
  return operDefKey(d.name, d.left, d.right);
}

// operPrefix reports a prefix operator (no left operand).
export function operPrefix(d: OperDef): boolean {
  return d.left === "";
}

// operDisplay is the operator as messages name it: sym(left, right), NONE for a prefix operator's left.
export function operDisplay(d: OperDef): string {
  return `${d.name}(${d.left === "" ? "NONE" : d.left}, ${d.right})`;
}

// operArgTypes are the spellings of the operator function's parameters.
export function operArgTypes(d: OperDef): string[] {
  return operPrefix(d) ? [d.right] : [d.left, d.right];
}

// operCreateStatement is a CREATE OPERATOR statement that recreates the definition (jed_operators'
// definition column, introspection.md §5.7).
export function operCreateStatement(d: OperDef): string {
  let s = `CREATE OPERATOR ${d.name} (FUNCTION = ${d.func}`;
  if (!operPrefix(d)) s += `, LEFTARG = ${d.left}`;
  s += `, RIGHTARG = ${d.right}`;
  if (d.commutator !== "") s += `, COMMUTATOR = ${d.commutator}`;
  if (d.negator !== "") s += `, NEGATOR = ${d.negator}`;
  if (d.restrict !== "opaque") s += `, RESTRICT = ${d.restrict}`;
  return s + ")";
}

export function aggKey(d: AggDef): string {
  return funcDefKey(d.name, d.args);
}

export function aggDisplay(d: AggDef): string {
  return `${d.name}(${d.args.join(", ")})`;
}

// aggCreateStatement is a CREATE AGGREGATE statement that recreates the definition (jed_aggregates'
// definition column, introspection.md §5.8).
export function aggCreateStatement(d: AggDef): string {
  let s = `CREATE AGGREGATE ${d.name}(${d.args.join(", ")}) (SFUNC = ${d.sfunc}, STYPE = ${d.stype}`;
  if (d.finalFunc !== "") s += `, FINALFUNC = ${d.finalFunc}`;
  if (d.initCond !== null) s += `, INITCOND = '${d.initCond.replaceAll("'", "''")}'`;
  return s + ")";
}

// castDefKey is the catalog key of a cast: source,target.
export function castDefKey(source: string, target: string): string {
  return `${source},${target}`;
}

export function castKey(d: CastDef): string {
  return castDefKey(d.source, d.target);
}

export function castDisplay(d: CastDef): string {
  return `cast from type ${d.source} to type ${d.target}`;
}

// castCreateStatement is a CREATE CAST statement that recreates the definition (jed_casts'
// definition column, introspection.md §5.9).
export function castCreateStatement(d: CastDef): string {
  let s = `CREATE CAST (${d.source} AS ${d.target}) WITH FUNCTION ${d.func}(${d.source})`;
  if (d.context === "implicit") s += " AS IMPLICIT";
  else if (d.context === "assignment") s += " AS ASSIGNMENT";
  return s;
}

// sortedDefs is m's values in ascending key byte order (CLAUDE.md §8).
export function sortedDefs<T>(m: ReadonlyMap<string, T>): T[] {
  return [...m.keys()].sort(compareTextC).map((k) => m.get(k)!);
}

// ---- types --------------------------------------------------------------------------------------

// DefType is a type an operator, aggregate or cast definition names: its stored spelling (a
// *Function entry* type spelling) and its binding in the database, as a function definition's
// parameter type is bound (funcType): a built-in or host type, a database's enum, composite or
// domain type, a table's row type, or an array of one.
export type DefType = { sp: string; b: FuncBoundType };

// defTypeSig is the type as a signature type: a built-in scalar or host type that is not a domain
// (null for a database type, an array or a range, which have none).
export function defTypeSig(t: DefType): HostSig | null {
  if (t.b.domain !== "" || t.b.table !== "") return null;
  const sl = boundSlot(t.b);
  return concreteScalar(sl) ? sl.sig : null;
}

// sigOrNone is t's signature type, or NO_SIG for a type that has none.
function sigOrNone(t: DefType): HostSig {
  return defTypeSig(t) ?? NO_SIG;
}

// defTypeOf binds a stored spelling (null when it no longer resolves, or names a pseudo-type).
export function defTypeOf(snap: Snapshot, text: string): DefType | null {
  let b: FuncBoundType;
  try {
    b = funcType(snap, text);
  } catch {
    return null;
  }
  return b.pseudo ? null : { sp: text, b };
}

// defTypesOf binds stored spellings (null when one does not resolve).
export function defTypesOf(snap: Snapshot, texts: readonly string[]): DefType[] | null {
  const out: DefType[] = [];
  for (const t of texts) {
    const d = defTypeOf(snap, t);
    if (d === null) return null;
    out.push(d);
  }
  return out;
}

// declaredDefType resolves a declared type of an operator, aggregate or cast definition to its
// stored spelling and binding: 42704 for a type that does not exist, 0A000 for a pseudo-type (a
// definition's types are concrete, as a preloaded registration's are).
export function declaredDefType(snap: Snapshot, what: string, decl: FuncParamDecl): DefType {
  return atPosition(decl.typeLoc, () => {
    const sp = funcTypeSpelling(snap, decl.typeName, decl.array);
    const t = defTypeOf(snap, sp);
    if (t === null) {
      throw engineError("feature_not_supported", `${what} over pseudo-type ${sp} is not supported`);
    }
    return t;
  });
}

// defTypesDisplay is a type list for a message.
export function defTypesDisplay(ts: readonly DefType[]): string {
  return ts.map((t) => t.sp).join(", ");
}

// defRTs is the types of ts.
export function defRTs(ts: readonly DefType[]): ResolvedType[] {
  return ts.map((t) => t.b.rt);
}

// resolvedTypesEqual reports two type lists equal position by position.
export function resolvedTypesEqual(
  a: readonly ResolvedType[],
  b: readonly ResolvedType[],
): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) if (!resolvedTypeEqual(a[i]!, b[i]!)) return false;
  return true;
}

// defFunction is the id of the function named name taking exactly the types ts, PostgreSQL's
// LookupFuncName with the argument types given: a preloaded function over the same built-in or host
// types first, then the database's definition whose parameters are spelled ts (a domain, a database
// type or an array matches only a definition naming it). null for none.
export function defFunction(
  reg: HostFunctions | null,
  name: string,
  ts: readonly DefType[],
): number | null {
  if (reg === null) return null;
  const sigs = ts.map(defTypeSig);
  const plain = sigs.every((s) => s !== null);
  const fns = reg.entries();
  for (let i = 0; i < fns.length; i++) {
    const f = fns[i]!;
    if (f.name !== name) continue;
    if (f.def === null) {
      if (plain && !f.generic() && sameSig(f.argTypes, sigs as HostSig[])) return i;
      continue;
    }
    if (f.def.params.length !== ts.length) continue;
    if (f.def.params.every((p, j) => p.type === ts[j]!.sp)) return i;
  }
  return null;
}

// functionResult is function fn's result type: a definition's declared type (bound in snap), a
// preloaded function's signature type.
export function functionResult(snap: Snapshot, fn: HostFuncEntry): ResolvedType {
  if (fn.def !== null) {
    const t = defTypeOf(snap, fn.def.result);
    if (t !== null) return t.b.rt;
  }
  return sigResolved(fn.result);
}

// functionArgTypes is function fn's argument types as its kernel receives them.
export function functionArgTypes(snap: Snapshot, fn: HostFuncEntry): ResolvedType[] {
  return fn.argTypes.map((a, i) => {
    if (fn.def !== null && i < fn.def.params.length) {
      const t = defTypeOf(snap, fn.def.params[i]!.type);
      if (t !== null) return t.b.rt;
    }
    return sigResolved(a);
  });
}

// ---- binding into the database's registry view --------------------------------------------------

// bindDefinitions binds the database's operators, aggregates and casts into reg, a fresh view of the
// registry (HostFunctions.withDefinitions) whose functions already hold the database's function
// definitions.
export function bindDefinitions(
  snap: Snapshot,
  env: Environment,
  reg: HostFunctions,
): HostFunctions {
  const operators = snap.operators.size > 0 ? bindOperators(snap, reg) : reg.operators;
  const aggregates = snap.aggregates.size > 0 ? bindAggregates(snap, env, reg) : reg.aggregates;
  let casts = reg.casts;
  let catalogCasts: readonly HostCastEntry[] = [];
  if (snap.casts.size > 0) ({ casts, catalogCasts } = bindCasts(snap, reg));
  return reg.withBoundDefinitions({ operators, aggregates, casts, catalogCasts });
}

// operatorIndex is the index in ops of the binary (or, with prefix, prefix) operator symbol over
// (left, right), or -1: a database's operator by its types' spellings, a preloaded one by signature
// types (which a database type, an array or a domain never matches).
export function operatorIndex(
  ops: readonly HostOperatorEntry[],
  symbol: string,
  left: DefType | null,
  right: DefType | null,
  prefix: boolean,
): number {
  const ls = left !== null ? defTypeSig(left) : null;
  const rs = right !== null ? defTypeSig(right) : null;
  for (let i = 0; i < ops.length; i++) {
    const o = ops[i]!;
    if (o.symbol !== symbol || (o.prefix === true) !== prefix) continue;
    if (o.def !== undefined) {
      if ((prefix || o.def.left === (left?.sp ?? "")) && o.def.right === (right?.sp ?? "")) {
        return i;
      }
      continue;
    }
    if (
      rs !== null &&
      (prefix || ls !== null) &&
      (prefix || sigEqual(o.left, ls!)) &&
      sigEqual(o.right, rs)
    ) {
      return i;
    }
  }
  return -1;
}

// bindOperators is the view's operators: the preloaded ones, then the database's, with each declared
// commutator and negator that exists linked both ways (PostgreSQL's link fill-in: a preloaded partner
// with no link of its own takes the database operator as its partner in this view).
function bindOperators(snap: Snapshot, reg: HostFunctions): HostOperatorEntry[] {
  const ops: HostOperatorEntry[] = [...reg.operators];
  const first = ops.length;
  const types: [DefType | null, DefType][] = [];
  for (const d of snap.operatorsSorted()) {
    const ts = defTypesOf(snap, operArgTypes(d));
    if (ts === null) continue;
    const fn = defFunction(reg, d.func, ts);
    if (fn === null) continue;
    const prefix = operPrefix(d);
    const right = ts[ts.length - 1]!;
    const left = prefix ? null : ts[0]!;
    if (operatorIndex(ops, d.name, left, right, prefix) >= 0) continue; // a preloaded one masks it (D1)
    ops.push({
      symbol: d.name,
      left: left !== null ? sigOrNone(left) : NO_SIG,
      right: sigOrNone(right),
      fn,
      commutator: "",
      negator: "",
      selectivity: d.restrict,
      prefix,
      def: d,
    });
    types.push([left, right]);
  }
  // Entries are shared with the base registry: a link is set on a copy.
  const link = (j: number, field: "commutator" | "negator", sym: string): void => {
    ops[j] = { ...ops[j]!, [field]: sym };
  };
  for (let i = first; i < ops.length; i++) {
    const d = ops[i]!.def!;
    const prefix = ops[i]!.prefix === true;
    const [left, right] = types[i - first]!;
    if (d.commutator !== "" && !prefix) {
      if (d.commutator === d.name && left!.sp === right.sp) {
        link(i, "commutator", d.name);
      } else {
        const j = operatorIndex(ops, d.commutator, right, left, false);
        if (j >= 0) {
          link(i, "commutator", d.commutator);
          if (ops[j]!.commutator === "") link(j, "commutator", d.name);
        }
      }
    }
    if (d.negator !== "") {
      const j = operatorIndex(ops, d.negator, left, right, prefix);
      if (j >= 0) {
        link(i, "negator", d.negator);
        if (ops[j]!.negator === "") link(j, "negator", d.name);
      }
    }
  }
  return ops;
}

// aggFunctionUsable is why function fn cannot be an aggregate's transition or final function, or
// "": the aggregate calls it per row outside a call node, so not with a prepare hook; strict
// (PostgreSQL's strict transition, the only fold a host aggregate has) and immutable (an
// aggregate's step reads no session input, extensibility.md §4.2.3).
export function aggFunctionUsable(fn: HostFuncEntry): string {
  if (fn.prepare !== null) return "it has a prepare hook";
  if (!fn.strict) return "it is not STRICT";
  if (fn.volatility !== "immutable") return "it is not IMMUTABLE";
  return "";
}

// aggFunctionCall calls function id of reg over one row's values for an aggregate's step or final,
// under the fold's meter, charged as a call of it in SQL is: a callback's declared cost (a final's
// here; a step's is the aggregate's cost, which the fold charges) and size-scaled cost, its kernel,
// and its result checked against its type (args and result: the types a definition over a database
// type binds); an engine kernel's built-in node over the values as columns, charging what the node
// charges. env is the environment whose casing table a casing kernel reads.
function aggFunctionCall(
  env: Environment,
  reg: HostFunctions,
  id: number,
  final: boolean,
  args: readonly ResolvedType[],
  result: ResolvedType,
): (m: Meter | null, vals: Value[]) => Value {
  const fn = reg.functionAt(id);
  if (fn.ekernel !== null) {
    const cols: RExpr[] = fn.argTypes.map((_, i) => ({ kind: "column", index: i }));
    const node = hostCallNode(reg, id, fn.name, cols, false).node;
    const ev = bareEvalEnv(env);
    return (m, vals) => evalExpr(node, vals, ev, m ?? new Meter());
  }
  const info = fn.generic() ? callInfoOf(args, result) : fn.staticInfo;
  return (m, vals) => {
    if (m !== null) {
      if (final) {
        m.charge(fn.cost);
        m.guard();
      }
      fn.chargeSize(m, vals);
    }
    const frame = fn.takeFrame(vals.length);
    for (let i = 0; i < vals.length; i++) frame.args[i] = vals[i]!;
    frame.ctx.bindFunc(fn, null, null, m, null, info, false);
    const out = fn.callFrame(frame, fn.argTypes);
    if (out.kind === "null") return out;
    if (fn.generic()) return checkGenericResult(fn, out, result);
    const checked = checkHostResult(fn.result, out);
    if (
      checked.kind === "int" &&
      typeof fn.result === "string" &&
      !inRange(fn.result, checked.int)
    ) {
      throw overflow(fn.result);
    }
    return checked;
  };
}

// bareEvalEnv evaluates a node that reads no row source, parameter, session or statement input
// (an immutable engine kernel's, a literal's): only the environment's casing table.
function bareEvalEnv(env: Environment | null): EvalEnv {
  return {
    params: [],
    outer: [],
    runSubquery: () => {
      throw new Error("jed: a definition's node runs no subquery");
    },
    environment: env as Environment,
    rng: null as unknown as StmtRng,
    ctes: EMPTY_CTE_CTX,
    exec: null as unknown as Engine,
  } as EvalEnv;
}

// aggFunctionCost is what the fold charges per step of transition function fn: a callback's declared
// cost; an engine kernel's node charges its own.
function aggFunctionCost(fn: HostFuncEntry): bigint {
  return fn.ekernel !== null ? 0n : fn.cost;
}

// bindAggregate is the registry entry of aggregate d over reg's functions; null when its types or
// functions are not all available.
function bindAggregate(
  snap: Snapshot,
  env: Environment,
  reg: HostFunctions,
  d: AggDef,
): HostAggEntry | null {
  const args = defTypesOf(snap, d.args);
  const state = defTypeOf(snap, d.stype);
  if (args === null || state === null) return null;
  const sf = defFunction(reg, d.sfunc, [state, ...args]);
  if (sf === null) return null;
  const sfn = reg.functionAt(sf);
  if (!resolvedTypeEqual(functionResult(snap, sfn), state.b.rt) || aggFunctionUsable(sfn) !== "") {
    return null;
  }
  const call = aggFunctionCall(env, reg, sf, false, functionArgTypes(snap, sfn), state.b.rt);
  let resultSig = sigOrNone(state);
  let resultRT = state.b.rt;
  let fcall: ((m: Meter | null, vals: Value[]) => Value) | null = null;
  if (d.finalFunc !== "") {
    const ff = defFunction(reg, d.finalFunc, [state]);
    if (ff === null) return null;
    const ffn = reg.functionAt(ff);
    if (aggFunctionUsable(ffn) !== "") return null;
    const rt = functionResult(snap, ffn);
    fcall = aggFunctionCall(env, reg, ff, true, functionArgTypes(snap, ffn), rt);
    const sig = sigOfResolved(rt);
    resultSig = sig !== null && !ffn.generic() ? sig : NO_SIG;
    resultRT = rt;
  }
  let initial: Value | null = null;
  if (d.initCond !== null) {
    try {
      initial = parseDefText(snap, state, d.initCond);
    } catch {
      return null;
    }
  }
  const e = new HostAggEntry(
    d.name,
    args.map(sigOrNone),
    sigOrNone(state),
    resultSig,
    initial,
    null,
    null,
    null,
    null,
    false,
    aggFunctionCost(sfn),
    null,
  );
  e.def = d;
  e.argRTs = defRTs(args);
  e.resultRT = resultRT;
  e.defStep = (m, st, a) => call(m, [st, ...a]);
  if (fcall !== null) {
    const f = fcall;
    e.defFinal = (m, st) => f(m, [st]);
  }
  return e;
}

// bindAggregates is the view's aggregates: the preloaded ones, then the database's (a preloaded one
// of the same name and argument types masks a database's, D1).
function bindAggregates(snap: Snapshot, env: Environment, reg: HostFunctions): HostAggEntry[] {
  const aggs: HostAggEntry[] = [...reg.aggregates];
  for (const d of snap.aggregatesSorted()) {
    const e = bindAggregate(snap, env, reg, d);
    if (e === null) continue;
    const masked = aggs.some(
      (a) => a.def === null && a.name === e.name && sameSig(a.argTypes, e.argTypes),
    );
    if (!masked) aggs.push(e);
  }
  return aggs;
}

// castFunctionUsable is why function fn cannot back a cast, or "" (registerCast's rules): a cast's
// value loops call it per value, so not an engine kernel; it is applied where no call is resolved, so
// no prepare hook.
export function castFunctionUsable(fn: HostFuncEntry): string {
  if (fn.ekernel !== null) return "it names an engine kernel, which cannot back a cast yet";
  if (fn.prepare !== null) return "it has a prepare hook, which cannot back a cast";
  return "";
}

// bindCasts is the view's casts: a cast between two signature types joins the registered casts (a
// pair the preloaded registry already has is left out, D1: the preloaded tier first), one over a
// catalog type the catalog casts. A cast to or from a domain is kept but never applied, as
// PostgreSQL ignores one ("cast will be ignored because the source data type is a domain").
function bindCasts(
  snap: Snapshot,
  reg: HostFunctions,
): { casts: HostCastEntry[]; catalogCasts: HostCastEntry[] } {
  const casts: HostCastEntry[] = [...reg.casts];
  const catalog: HostCastEntry[] = [];
  for (const d of snap.castsSorted()) {
    const src = defTypeOf(snap, d.source);
    const dst = defTypeOf(snap, d.target);
    if (src === null || dst === null || src.b.domain !== "" || dst.b.domain !== "") continue;
    const fn = defFunction(reg, d.func, [src]);
    if (fn === null || castFunctionUsable(reg.functionAt(fn)) !== "") continue;
    if (!resolvedTypeEqual(functionResult(snap, reg.functionAt(fn)), dst.b.rt)) continue;
    const ssig = defTypeSig(src);
    const dsig = defTypeSig(dst);
    if (ssig === null || dsig === null) {
      catalog.push({
        source: NO_SIG,
        target: NO_SIG,
        fn,
        context: d.context,
        srcRT: src.b.rt,
        dstRT: dst.b.rt,
      });
      continue;
    }
    if (reg.lookupCast(ssig, dsig) !== null) continue;
    casts.push({ source: ssig, target: dsig, fn, context: d.context });
  }
  return { casts, catalogCasts: catalog };
}

// utcInputZone reads an initial condition's zone-less timestamptz in UTC.
function utcInputZone(): InputZone {
  return new InputZone({ fixed: true, off: 0 });
}

// parseSigText reads text as a value of signature type t, as a string literal of the type is read
// (an aggregate's INITCOND): a host type's input, or a built-in type's literal input. A zone-less
// timestamptz text reads as UTC, so the state never depends on the session (PostgreSQL reads an
// INITCOND in the session's zone at execution).
function parseSigText(t: HostSig, text: string): Value {
  if (sigIsHost(t)) return parseHost(t, text);
  const { node } = coerceStringLiteral(text, t as ScalarType, null, null, null, utcInputZone());
  return evalExpr(node, [], bareEvalEnv(null), new Meter());
}

// parseDefText reads text as a value of definition type t (an aggregate's INITCOND): a signature
// type as parseSigText does, else by the type's input (enum_in, record_in, array_in, range_in), a
// domain by its base's, in UTC as parseSigText.
export function parseDefText(snap: Snapshot, t: DefType, text: string): Value {
  const sig = defTypeSig(t);
  if (sig !== null) return parseSigText(sig, text);
  if (t.b.domain !== "" && !t.b.domainArray) {
    const s = sigOfResolved(t.b.rt);
    if (s !== null) return parseSigText(s, text);
  }
  const iz = utcInputZone();
  const dt = t.b.dt!;
  if (dt.kind === "range") {
    const desc = dt.elem.kind === "scalar" ? rangeForElement(dt.elem.scalar) : undefined;
    if (desc === undefined) {
      throw engineError(
        "feature_not_supported",
        `an initial condition of type ${t.sp} is not supported`,
      );
    }
    return evalExpr(
      coerceStringToRangeExpr(text, desc, iz).node,
      [],
      bareEvalEnv(null),
      new Meter(),
    );
  }
  return coerceArrayElementText(text, snap.resolveColType(dt), iz);
}

// ---- dependencies -------------------------------------------------------------------------------

// DefSet is a set of operator, aggregate and cast definitions dropped together.
export type DefSet = { ops: OperDef[]; aggs: AggDef[]; casts: CastDef[] };

export function emptyDefSet(): DefSet {
  return { ops: [], aggs: [], casts: [] };
}

export function defSetEmpty(s: DefSet): boolean {
  return s.ops.length + s.aggs.length + s.casts.length === 0;
}

// dedupeDefSet removes repeated definitions, keeping first occurrences.
export function dedupeDefSet(s: DefSet): void {
  s.ops = [...new Set(s.ops)];
  s.aggs = [...new Set(s.aggs)];
  s.casts = [...new Set(s.casts)];
}

// definitionsNamingType are the operators, aggregates and casts whose own signature names type name
// (or an array of it): an operand, argument, state, source or target type (D12b).
export function definitionsNamingType(snap: Snapshot, name: string): DefSet {
  const names = (...ts: string[]): boolean => ts.some((t) => cutArraySuffix(t)[0] === name);
  return {
    ops: snap.operatorsSorted().filter((d) => names(d.left, d.right)),
    aggs: snap.aggregatesSorted().filter((d) => names(d.stype, ...d.args)),
    casts: snap.castsSorted().filter((d) => names(d.source, d.target)),
  };
}

// tableRowTypeDefinitions is definitionsNamingType for table name's row type, when no type or domain
// of the name shadows the table (tableRowTypeFunctions).
export function tableRowTypeDefinitions(snap: Snapshot, name: string): DefSet {
  if (snap.table(name) === undefined || snap.domains.has(name)) return emptyDefSet();
  if (snap.userType(name) !== null) return emptyDefSet();
  return definitionsNamingType(snap, name);
}

// defSetDependencyLines are the set's "… depends on type T" detail lines (PostgreSQL's).
export function defSetDependencyLines(s: DefSet, typeName: string): string[] {
  return [
    ...s.ops.map((d) => `operator ${operDisplay(d)} depends on type ${typeName}`),
    ...s.aggs.map((d) => `function ${aggDisplay(d)} depends on type ${typeName}`),
    ...s.casts.map((d) => `${castDisplay(d)} depends on type ${typeName}`),
  ];
}

// defSetFirstDesc names the set's first object as a dependency message does.
export function defSetFirstDesc(s: DefSet): string {
  if (s.ops.length > 0) return `operator ${operDisplay(s.ops[0]!)}`;
  if (s.aggs.length > 0) return `function ${aggDisplay(s.aggs[0]!)}`;
  if (s.casts.length > 0) return castDisplay(s.casts[0]!);
  return "";
}

export function defSetRemove(s: DefSet, w: Snapshot): void {
  for (const d of s.ops) w.removeOperator(operKey(d));
  for (const d of s.aggs) w.removeAggregate(aggKey(d));
  for (const d of s.casts) w.removeCast(castKey(d));
}

export function defSetRestore(s: DefSet, w: Snapshot): void {
  for (const d of s.ops) w.putOperator(d);
  for (const d of s.aggs) w.putAggregate(d);
  for (const d of s.casts) w.putCast(d);
}

// definitionsUsing is the operators, aggregates and casts whose function is definition f (by name
// and the signature each implies).
export function definitionsUsing(snap: Snapshot, f: FuncDef): DefSet {
  const types = f.params.map((p) => p.type);
  const names = (name: string, want: readonly string[]): boolean =>
    name === f.name && want.length === types.length && want.every((t, i) => t === types[i]);
  return {
    ops: snap.operatorsSorted().filter((d) => names(d.func, operArgTypes(d))),
    aggs: snap
      .aggregatesSorted()
      .filter(
        (d) =>
          names(d.sfunc, [d.stype, ...d.args]) ||
          (d.finalFunc !== "" && names(d.finalFunc, [d.stype])),
      ),
    casts: snap.castsSorted().filter((d) => names(d.func, [d.source])),
  };
}

// builtinCastType reports a type made only of built-in types (a built-in scalar, or an array or
// range of one), between two of which an implicit cast is refused as registerCast refuses it.
export function builtinCastType(t: DefType): boolean {
  const sig = defTypeSig(t);
  if (sig !== null) return isBuiltinCastSig(sig);
  if (t.b.domain !== "" || t.b.table !== "") return false;
  let rt = t.b.rt;
  while (rt.kind === "array") rt = rt.elem;
  if (rt.kind === "range") return true;
  const s = sigOfResolved(rt);
  return s !== null && isBuiltinCastSig(s);
}

// builtinOperatorAcceptsDef reports whether a built-in operator of symbol sym accepts operands of
// types l and r (CREATE OPERATOR's 42723): the built-in resolution's answer over signature types; an
// array's || (array concatenation); nothing else over a database type, an array or a range.
export function builtinOperatorAcceptsDef(
  sym: string,
  l: DefType | null,
  r: DefType | null,
): boolean {
  const ls = l !== null ? defTypeSig(l) : null;
  const rs = r !== null ? defTypeSig(r) : null;
  if (ls !== null && rs !== null) return builtinOperatorAccepts(sym, ls, rs);
  return sym === "||" && (l?.b.rt.kind === "array" || r?.b.rt.kind === "array");
}

// sigListName renders signature types for a message.
export function sigListName(sigs: readonly HostSig[]): string {
  return sigs.map(sigName).join(", ");
}
