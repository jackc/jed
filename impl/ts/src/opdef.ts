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
  resolvedToScalar,
  resolvedTypeEqual,
} from "./executor.ts";
import {
  checkHostResult,
  type HostFunctions,
  type HostFuncEntry,
  type Volatility,
} from "./extension.ts";
import { type ColType, hostColType, scalarColType } from "./catalog.ts";
import {
  boundSlot,
  cutArraySuffix,
  type FuncBoundType,
  type FuncDef,
  funcDefKey,
  funcType,
  funcTypeSpelling,
} from "./funcdef.ts";
import { engineAggregateKernel, engineAggregateResultName } from "./engine_aggregate.ts";
import {
  aggRuleName,
  type FuncKind,
  genericAggEntry,
  HostAggEntry,
  type HostAggregateStep,
  resolveKernelAggregate,
} from "./host_aggregate.ts";
import type { HostContext } from "./host_context.ts";
import { hostCallNode, sigOfResolved, sigResolved } from "./host_resolve.ts";
import {
  checkGenericResult,
  concreteScalar,
  type HostResultRule,
  type HostSlot,
  NO_SIG,
  parseHostResult,
  slotName,
} from "./host_signature.ts";
import {
  builtinOperatorAccepts,
  DEFAULT_COERCION_COST,
  type CastContext,
  type HostCastEntry,
  type HostOperatorEntry,
  type HostSig,
  type OperatorSelectivity,
  parseTypeInput,
  sameSig,
  sigEqual,
  sigIsHost,
  sigName,
} from "./host_type.ts";
import { callInfoOf } from "./host_typeinfo.ts";
import { coerceStringLiteral, coerceStringToRangeExpr } from "./kernels.ts";
import { rangeForElement } from "./range.ts";
import { rtName } from "./scope.ts";
import type { Snapshot } from "./snapshot.ts";
import type { StmtRng } from "./seam.ts";
import { coerceArrayElementText, overflow } from "./store.ts";
import { InputZone } from "./timezone.ts";
import { inRange, type ScalarType } from "./types.ts";
import { compareTextC, nullValue, type Value } from "./value.ts";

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
  // args are the argument types' spellings (none for an aggregate over *).
  args: string[];
  // sfunc names the transition function, taking (stype, args…) and returning stype.
  sfunc: string;
  stype: string;
  // finalFunc names the final function, taking (stype), or "" for none: the result is the state.
  finalFunc: string;
  // initCond is the initial state's text (null: none, a NULL initial state).
  initCond: string | null;
  // msfunc, minvfunc and mstype are the moving-aggregate implementation's transition, inverse
  // transition (each taking (mstype, args…) and returning mstype) and state type, all "" for none;
  // mfinalFunc its final function ("" for none) and minitCond its initial state's text.
  msfunc: string;
  minvfunc: string;
  mstype: string;
  mfinalFunc: string;
  minitCond: string | null;
  // combineFunc names the combine function, taking (stype, stype) and returning stype, "" for none:
  // recorded and checked, never called (jed combines no partial states).
  combineFunc: string;
  // orderedSet marks an ordered-set aggregate, name(direct ORDER BY aggregated): args' first
  // numDirect entries are its direct arguments, the rest its aggregated ones; sfunc takes (stype,
  // aggregated…) and finalFunc (stype, direct…). hypothetical marks a hypothetical-set one.
  orderedSet: boolean;
  numDirect: number;
  hypothetical: boolean;
  // finalExtra is FINALFUNC_EXTRA: finalFunc also takes the aggregated arguments (every argument of
  // a plain aggregate), passed as NULLs — (stype, args…).
  finalExtra: boolean;
  // kernel names the engine aggregate kernel computing the whole aggregate (CREATE AGGREGATE … (KERNEL
  // = 'k'), builtin-registration.md §8 item 12 (a)), "" for none; with it every function and state
  // part above is empty.
  kernel: string;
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
  return `${d.name}(${aggArgList(d)})`;
}

// aggKind is the aggregate's function kind (D10).
export function aggKind(d: AggDef): FuncKind {
  return d.orderedSet ? "orderedSet" : "aggregate";
}

// aggFinalArgs is what the final function takes: the state, then the direct arguments of an
// ordered-set aggregate, or with FINALFUNC_EXTRA every argument.
export function aggFinalArgs<T>(d: AggDef, state: T, args: readonly T[]): T[] {
  if (d.finalExtra) return [state, ...args];
  if (d.orderedSet) return [state, ...args.slice(0, d.numDirect)];
  return [state];
}

// aggFinalExtras is how many NULLs follow the state and the direct arguments in a call of the final
// function (FINALFUNC_EXTRA's aggregated arguments).
export function aggFinalExtras(d: AggDef): number {
  return d.finalExtra ? d.args.length - d.numDirect : 0;
}

// aggArgList spells the argument types, "*" for an aggregate of none, and an ordered-set aggregate's
// as PostgreSQL does: "direct ORDER BY aggregated", or "ORDER BY aggregated" without direct ones.
export function aggArgList(d: AggDef): string {
  if (d.args.length === 0) return "*";
  if (d.orderedSet) {
    const agg = "ORDER BY " + d.args.slice(d.numDirect).join(", ");
    if (d.numDirect === 0) return agg;
    return d.args.slice(0, d.numDirect).join(", ") + " " + agg;
  }
  return d.args.join(", ");
}

// aggCreateStatement is a CREATE AGGREGATE statement that recreates the definition (jed_aggregates'
// definition column, introspection.md §5.8).
export function aggCreateStatement(d: AggDef): string {
  const quote = (t: string): string => `'${t.replaceAll("'", "''")}'`;
  if (d.kernel !== "") {
    return `CREATE AGGREGATE ${d.name}(${aggArgList(d)}) (KERNEL = ${quote(d.kernel)})`;
  }
  let s = `CREATE AGGREGATE ${d.name}(${aggArgList(d)}) (SFUNC = ${d.sfunc}, STYPE = ${d.stype}`;
  if (d.finalFunc !== "") s += `, FINALFUNC = ${d.finalFunc}`;
  if (d.finalExtra) s += ", FINALFUNC_EXTRA";
  if (d.combineFunc !== "") s += `, COMBINEFUNC = ${d.combineFunc}`;
  if (d.initCond !== null) s += `, INITCOND = ${quote(d.initCond)}`;
  if (d.msfunc !== "") {
    s += `, MSFUNC = ${d.msfunc}, MINVFUNC = ${d.minvfunc}, MSTYPE = ${d.mstype}`;
    if (d.mfinalFunc !== "") s += `, MFINALFUNC = ${d.mfinalFunc}`;
    if (d.minitCond !== null) s += `, MINITCOND = ${quote(d.minitCond)}`;
  }
  if (d.hypothetical) s += ", HYPOTHETICAL";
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

// aggTypeOf binds a stored aggregate type spelling: a definition type, or a polymorphic pseudo-type
// (anyelement, anyarray, anycompatible, …; not "any"), which an aggregate's arguments, state and
// result may be (builtin-registration.md §3.4 item 3). null when it does not resolve.
export function aggTypeOf(snap: Snapshot, text: string): DefType | null {
  let b: FuncBoundType;
  try {
    b = funcType(snap, text);
  } catch {
    return null;
  }
  if (b.pseudo && b.poly === "any") return null;
  return { sp: text, b };
}

// kernelAggTypeOf binds a stored type spelling of a kernel aggregate's argument: a definition type or
// any pseudo-type, "any" included (an aggregate kernel's slot may name it: any_count). null when it
// does not resolve.
export function kernelAggTypeOf(snap: Snapshot, text: string): DefType | null {
  try {
    return { sp: text, b: funcType(snap, text) };
  } catch {
    return null;
  }
}

// aggTypesOf is aggTypeOf over a list (null when one does not resolve).
export function aggTypesOf(snap: Snapshot, texts: readonly string[]): DefType[] | null {
  const out: DefType[] = [];
  for (const t of texts) {
    const d = aggTypeOf(snap, t);
    if (d === null) return null;
    out.push(d);
  }
  return out;
}

// defPoly reports a polymorphic pseudo-type.
export function defPoly(t: DefType): boolean {
  return t.b.pseudo;
}

// sameDefType reports two definition types the same type: a pseudo-type by its spelling, a concrete
// type by its value type.
export function sameDefType(a: DefType, b: DefType): boolean {
  if (defPoly(a) || defPoly(b)) return a.sp === b.sp;
  return resolvedTypeEqual(a.b.rt, b.b.rt);
}

// anyPoly reports a polymorphic type among ts.
export function anyPoly(ts: readonly DefType[]): boolean {
  return ts.some(defPoly);
}

// defSlots is ts as signature slots (a pseudo-type's polymorphic slot, a concrete type's exact one).
export function defSlots(ts: readonly DefType[]): HostSlot[] {
  return ts.map((t) => boundSlot(t.b));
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

// declaredAggType resolves a declared type of an aggregate (an argument or a state type): a
// definition type, or a polymorphic pseudo-type (builtin-registration.md §3.4 item 3); "any" is
// 0A000.
export function declaredAggType(snap: Snapshot, decl: FuncParamDecl): DefType {
  return atPosition(decl.typeLoc, () => {
    const sp = funcTypeSpelling(snap, decl.typeName, decl.array);
    const t = aggTypeOf(snap, sp);
    if (t === null) {
      throw engineError(
        "feature_not_supported",
        `an aggregate over pseudo-type ${sp} is not supported`,
      );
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
  return defFunctionWhere(reg, name, ts, (f) => f.scalar());
}

// defFunctionWhere is defFunction over the functions keep admits: the scalar ones, or another kind.
export function defFunctionWhere(
  reg: HostFunctions | null,
  name: string,
  ts: readonly DefType[],
  keep: (f: HostFuncEntry) => boolean,
): number | null {
  if (reg === null) return null;
  const sigs = ts.map(defTypeSig);
  const plain = sigs.every((s) => s !== null);
  const poly = anyPoly(ts);
  const fns = reg.entries();
  for (const i of reg.functionsNamed(name)) {
    const f = fns[i]!;
    if (!keep(f)) continue;
    if (f.def === null) {
      if (plain && !f.generic() && sameSig(f.argTypes, sigs as HostSig[])) return i;
      // A polymorphic signature names a preloaded generic function by its slots' spellings.
      if (
        poly &&
        f.generic() &&
        f.slots!.length === ts.length &&
        f.slots!.every((sl, j) => slotName(sl) === slotName(boundSlot(ts[j]!.b)))
      ) {
        return i;
      }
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

// functionResultNamed is functionResult with the type's spelling: a definition's stored one, a
// preloaded function's canonical name.
export function functionResultNamed(
  snap: Snapshot,
  fn: HostFuncEntry,
): { rt: ResolvedType; sp: string } {
  if (fn.def !== null) {
    const t = defTypeOf(snap, fn.def.result);
    if (t !== null) return { rt: t.b.rt, sp: t.sp };
  }
  return { rt: sigResolved(fn.result), sp: sigName(fn.result) };
}

// functionResultSpelling is function fn's declared result as a type spelling: a definition's stored
// one, a preloaded generic function's rule (a pseudo-type or a type), a preloaded function's type.
export function functionResultSpelling(fn: HostFuncEntry): string {
  if (fn.def !== null) return fn.def.result;
  if (fn.generic() && (fn.rule!.kind === "poly" || fn.rule!.kind === "fixed")) {
    return aggRuleName(fn.rule!);
  }
  return sigName(fn.result);
}

// functionReturns reports function fn returning type t: by spelling for a polymorphic t, else by
// value type.
export function functionReturns(snap: Snapshot, fn: HostFuncEntry, t: DefType): boolean {
  if (defPoly(t)) return functionResultSpelling(fn) === t.sp;
  return resolvedTypeEqual(functionResult(snap, fn), t.b.rt);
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

// aggFunctionUsable is why function fn cannot be one of an aggregate's functions (transition,
// final, moving, inverse), or "": the aggregate calls it per row outside a call node, so not with a
// prepare hook. Strictness and volatility are PostgreSQL's: a non-strict function sees NULLs, and a
// stable or volatile one reads its session inputs as in a call (builtin-registration.md §3.4 item 3).
export function aggFunctionUsable(fn: HostFuncEntry): string {
  if (fn.prepare !== null) return "it has a prepare hook";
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
): (ctx: HostContext, vals: Value[]) => Value {
  const fn = reg.functionAt(id);
  if (fn.ekernel !== null) {
    const cols: RExpr[] = fn.argTypes.map((_, i) => ({ kind: "column", index: i }));
    const node = hostCallNode(reg, id, fn.name, cols, false).node;
    const ev = bareEvalEnv(env);
    return (ctx, vals) => {
      const m = ctx.boundMeter() ?? new Meter();
      const exec = ctx.boundExec();
      if (exec !== null) {
        // The statement's session: a stable kernel reads its time zone and clock.
        const sev = { ...ev, exec, rng: ctx.boundRng() ?? ev.rng } as EvalEnv;
        return evalExpr(node, vals, sev, m);
      }
      return evalExpr(node, vals, ev, m);
    };
  }
  const info = fn.generic() ? callInfoOf(args, result) : fn.staticInfo;
  return (ctx, vals) => {
    const m = ctx.boundMeter();
    if (m !== null) {
      if (final) {
        m.charge(fn.cost);
        m.guard();
      }
      fn.chargeSize(m, vals);
    }
    const frame = fn.takeFrame(vals.length);
    for (let i = 0; i < vals.length; i++) frame.args[i] = vals[i]!;
    frame.ctx.bindFunc(fn, ctx.boundExec(), ctx.boundRng(), m, ctx.boundColl(), info, false);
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
  if (d.kernel !== "") return bindKernelAggregate(snap, reg, d);
  const args = aggTypesOf(snap, d.args);
  if (args === null) return null;
  const st = aggTypeOf(snap, d.stype);
  if (st === null) return null;
  if (anyPoly(args) || defPoly(st)) return bindGenericAggregate(snap, env, reg, d, args, st);
  const e = bindAggImpl(snap, env, reg, d, args, d.sfunc, "", d.stype, d.finalFunc, d.initCond);
  if (e === null) return null;
  if (d.msfunc !== "") {
    const m = bindAggImpl(
      snap,
      env,
      reg,
      d,
      args,
      d.msfunc,
      d.minvfunc,
      d.mstype,
      d.mfinalFunc,
      d.minitCond,
    );
    if (m === null || !resolvedTypeEqual(m.resultRT!, e.resultRT!)) return null;
    e.moving = m;
    e.volatility = mostVolatile(e.volatility, m.volatility);
  }
  e.combine = d.combineFunc;
  return e;
}

// bindKernelAggregate binds aggregate d, which names an engine aggregate kernel, as the registration
// registerAggregate({ name, args, result: the kernel's result, engineKernel }) binds: the kernel's
// accumulator and facts. null when an argument type no longer resolves to one the kernel's contract
// admits (a host type the environment lacks), or the kernel is gone.
export function bindKernelAggregate(
  snap: Snapshot,
  reg: HostFunctions,
  d: AggDef,
): HostAggEntry | null {
  for (const a of d.args) if (kernelAggTypeOf(snap, a) === null) return null;
  let e: HostAggEntry;
  try {
    const k = engineAggregateKernel(`aggregate ${d.name}`, d.kernel);
    e = resolveKernelAggregate(reg.types, {
      name: d.name,
      args: d.args,
      result: engineAggregateResultName(k),
      engineKernel: d.kernel,
    });
  } catch {
    return null;
  }
  e.def = d;
  return e;
}

// VOLATILITY_RANK orders volatilities, least volatile first.
const VOLATILITY_RANK: Record<Volatility, number> = { immutable: 0, stable: 1, volatile: 2 };

// mostVolatile is the more volatile of a and b.
function mostVolatile(a: Volatility, b: Volatility): Volatility {
  return VOLATILITY_RANK[b] > VOLATILITY_RANK[a] ? b : a;
}

// wrapAggStep is a transition call as a host aggregate step: the state, then the arguments.
function wrapAggStep(call: (ctx: HostContext, vals: Value[]) => Value): HostAggregateStep {
  return (ctx, st, a) => call(ctx, [st, ...a]);
}

// bindAggImpl binds one implementation of aggregate d: the plain one (sfunc, stype, final, init) or,
// with an inverse transition inv, the moving one. Its strictness is its functions' own, its
// volatility the most volatile of theirs.
function bindAggImpl(
  snap: Snapshot,
  env: Environment,
  reg: HostFunctions,
  d: AggDef,
  args: DefType[],
  sfunc: string,
  inv: string,
  stype: string,
  final: string,
  init: string | null,
): HostAggEntry | null {
  const state = defTypeOf(snap, stype);
  if (state === null) return null;
  const step = (
    name: string,
  ): { fn: HostFuncEntry; call: (ctx: HostContext, vals: Value[]) => Value } | null => {
    const f = defFunction(reg, name, [state, ...args.slice(d.numDirect)]);
    if (f === null) return null;
    const fn = reg.functionAt(f);
    if (!resolvedTypeEqual(functionResult(snap, fn), state.b.rt) || aggFunctionUsable(fn) !== "") {
      return null;
    }
    return {
      fn,
      call: aggFunctionCall(env, reg, f, false, functionArgTypes(snap, fn), state.b.rt),
    };
  };
  const sf = step(sfunc);
  if (sf === null) return null;
  const sfn = sf.fn;
  let resultSig = sigOrNone(state);
  let resultRT = state.b.rt;
  let fcall: ((ctx: HostContext, vals: Value[]) => Value) | null = null;
  let finalStrict = true;
  let volatility = sfn.volatility;
  let inverse: HostAggregateStep | null = null;
  let invStrict = true;
  if (inv !== "") {
    const i = step(inv);
    if (i === null || i.fn.strict !== sfn.strict) return null;
    inverse = wrapAggStep(i.call);
    invStrict = i.fn.strict;
    volatility = mostVolatile(volatility, i.fn.volatility);
  }
  if (final !== "") {
    // A moving final takes the state only.
    const ff = defFunction(reg, final, inv === "" ? aggFinalArgs(d, state, args) : [state]);
    if (ff === null) return null;
    const ffn = reg.functionAt(ff);
    if (aggFunctionUsable(ffn) !== "") return null;
    const rt = functionResult(snap, ffn);
    fcall = aggFunctionCall(env, reg, ff, true, functionArgTypes(snap, ffn), rt);
    const sig = sigOfResolved(rt);
    resultSig = sig !== null && !ffn.generic() ? sig : NO_SIG;
    resultRT = rt;
    finalStrict = ffn.strict;
    volatility = mostVolatile(volatility, ffn.volatility);
  }
  let initial: Value | null = null;
  if (init !== null) {
    try {
      initial = parseDefText(snap, state, init);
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
    wrapAggStep(sf.call),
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
  e.stateRT = state.b.rt;
  e.stepStrict = sfn.strict;
  e.finalStrict = finalStrict;
  e.volatility = volatility;
  e.keepsInputs = sfn.keepsInputs;
  e.orderedSet = d.orderedSet;
  e.numDirect = d.numDirect;
  e.hypothetical = d.hypothetical;
  if (inverse !== null) {
    e.inverse = inverse;
    e.invStrict = invStrict;
    e.isMoving = true;
  }
  if (fcall !== null) {
    sqlFinal(e, d.orderedSet, inv === "" ? aggFinalExtras(d) : 0, fcall);
  }
  return e;
}

// bindGenericAggregate binds a polymorphic aggregate d (builtin-registration.md §3.4 item 3): its
// argument slots and its state and result rules make the synthetic entries a call binds through, as
// a polymorphic host aggregate's do (bindCall), and sqlBind builds the call's step, final and
// initial state over the bound types. A polymorphic aggregate has no moving implementation.
function bindGenericAggregate(
  snap: Snapshot,
  env: Environment,
  reg: HostFunctions,
  d: AggDef,
  args: DefType[],
  state: DefType,
): HostAggEntry | null {
  if (d.msfunc !== "") return null;
  const slots = defSlots(args);
  const rule = (t: DefType): HostResultRule | null => {
    if (!defPoly(t)) return { kind: "fixed", fixed: boundSlot(t.b) };
    try {
      return parseHostResult(reg.types, d.name, t.sp, slots);
    } catch {
      return null;
    }
  };
  const stRule = rule(state);
  if (stRule === null) return null;
  const sf = defFunction(reg, d.sfunc, [state, ...args.slice(d.numDirect)]);
  if (sf === null) return null;
  const sfn = reg.functionAt(sf);
  if (!functionReturns(snap, sfn, state) || aggFunctionUsable(sfn) !== "") return null;
  let resRule = stRule;
  let ff = -1;
  let finalStrict = true;
  let vol = sfn.volatility;
  if (d.finalFunc !== "") {
    const f = defFunction(reg, d.finalFunc, aggFinalArgs(d, state, args));
    if (f === null) return null;
    ff = f;
    const ffn = reg.functionAt(ff);
    if (aggFunctionUsable(ffn) !== "") return null;
    const res = aggTypeOf(snap, functionResultSpelling(ffn));
    if (res === null) return null;
    const r = rule(res);
    if (r === null) return null;
    resRule = r;
    finalStrict = ffn.strict;
    vol = mostVolatile(vol, ffn.volatility);
  }
  const argTypes = slots.map((sl) => (concreteScalar(sl) ? sl.sig : NO_SIG));
  const e = new HostAggEntry(
    d.name,
    argTypes,
    NO_SIG,
    NO_SIG,
    null,
    null,
    null,
    null,
    null,
    false,
    aggFunctionCost(sfn),
    null,
  );
  e.def = d;
  e.stepStrict = sfn.strict;
  e.finalStrict = finalStrict;
  e.volatility = vol;
  e.keepsInputs = sfn.keepsInputs;
  e.hasInitial = d.initCond !== null;
  e.combine = d.combineFunc;
  e.orderedSet = d.orderedSet;
  e.numDirect = d.numDirect;
  e.hypothetical = d.hypothetical;
  e.gen = genericAggEntry(d.name, argTypes, slots, resRule);
  e.genState = genericAggEntry(d.name, argTypes, slots, stRule);
  e.sqlBind = (c, ctys, st, result) => {
    const call = aggFunctionCall(env, reg, sf, false, [st, ...ctys.slice(d.numDirect)], st);
    c.step = wrapAggStep(call);
    if (ff >= 0) {
      const fcall = aggFunctionCall(env, reg, ff, true, aggFinalArgs(d, st, ctys), result);
      sqlFinal(c, d.orderedSet, aggFinalExtras(d), fcall);
    }
    if (d.initCond !== null) {
      // PostgreSQL reads a polymorphic state's initial condition at run time, as the bound type.
      c.initial = parseResolvedText(st, d.initCond);
    }
  };
  return e;
}

// sqlFinal sets a definition's final function call as entry e's final: final(state) for a plain
// aggregate, or an ordered-set one's final(state, direct…); extras NULLs follow (FINALFUNC_EXTRA's
// aggregated arguments, PostgreSQL passes them as NULLs).
function sqlFinal(
  e: HostAggEntry,
  orderedSet: boolean,
  extras: number,
  fcall: (ctx: HostContext, vals: Value[]) => Value,
): void {
  const vals = (st: Value, direct: readonly Value[]): Value[] => {
    const out = [st, ...direct];
    for (let i = 0; i < extras; i++) out.push(nullValue());
    return out;
  };
  if (orderedSet) {
    e.final = null;
    e.osFinal = (ctx, st, direct) => fcall(ctx, vals(st, direct));
  } else {
    e.final = (ctx, st) => fcall(ctx, vals(st, []));
    e.osFinal = null;
  }
}

// parseResolvedText reads text as a value of type t (an initial condition read at a call): a scalar,
// host or enum type, or an array of one; 0A000 for another type.
function parseResolvedText(t: ResolvedType, text: string): Value {
  const sig = sigOfResolved(t);
  if (sig !== null) return parseSigText(sig, text);
  const ct = plainColType(t);
  if (ct !== null) return coerceArrayElementText(text, ct, utcInputZone());
  throw engineError(
    "feature_not_supported",
    `an initial condition of type ${rtName(t)} is not supported`,
  );
}

// plainColType is t as a column type when t is a scalar, host or enum type, or an array of one.
function plainColType(t: ResolvedType): ColType | null {
  if (t.kind === "array") {
    const e = plainColType(t.elem);
    if (e === null || e.kind === "array") return null;
    return { kind: "array", elem: e };
  }
  if (t.kind === "host") return hostColType(t.t);
  if (t.kind === "enum") return { kind: "enum", t: t.t };
  const st = resolvedToScalar(t);
  if (st !== null) return scalarColType(st);
  return null;
}

// bindAggregates is the view's aggregates: the preloaded ones, then the database's (a preloaded one
// of the same name and argument types masks a database's, D1).
function bindAggregates(snap: Snapshot, env: Environment, reg: HostFunctions): HostAggEntry[] {
  const aggs: HostAggEntry[] = [...reg.aggregates];
  for (const d of snap.aggregatesSorted()) {
    const e = bindAggregate(snap, env, reg, d);
    if (e === null) continue;
    const masked = aggs.some(
      (a) =>
        a.def === null && a.gen === null && a.name === e.name && sameSig(a.argTypes, e.argTypes),
    );
    if (!masked) aggs.push(e);
  }
  return aggs;
}

// castFunctionUsable is why function fn cannot back a cast, or "" (registerCast's rules): a cast is
// applied where no call is resolved, so no prepare hook. A function naming an engine kernel backs
// one (builtin-registration.md §3.5 item 3): its per-value calls run the kernel's node.
export function castFunctionUsable(fn: HostFuncEntry): string {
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
    if (builtinCastType(src) && builtinCastType(dst)) {
      // A cast between two of jed's types, which CREATE CAST refuses (cast ownership, D1, 42501), in
      // a file written before the rule: kept and never applied.
      continue;
    }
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
        cost: DEFAULT_COERCION_COST,
        srcRT: src.b.rt,
        dstRT: dst.b.rt,
      });
      continue;
    }
    if (reg.lookupCast(ssig, dsig) !== null) continue;
    casts.push({ source: ssig, target: dsig, fn, context: d.context, cost: DEFAULT_COERCION_COST });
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
  if (sigIsHost(t)) return parseTypeInput(t, text);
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
    aggs: snap
      .aggregatesSorted()
      .filter((d) => names(d.stype, ...d.args) || (d.mstype !== "" && names(d.mstype))),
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
    aggs: snap.aggregatesSorted().filter(
      (d) =>
        // An ordered-set step takes only the aggregated arguments; the final takes the direct
        // ones, or every one with FINALFUNC_EXTRA (the signatures the aggregate binds them with).
        names(d.sfunc, [d.stype, ...d.args.slice(d.numDirect)]) ||
        (d.finalFunc !== "" &&
          names(d.finalFunc, [
            d.stype,
            ...(d.finalExtra ? d.args : d.orderedSet ? d.args.slice(0, d.numDirect) : []),
          ])) ||
        (d.msfunc !== "" &&
          (names(d.msfunc, [d.mstype, ...d.args]) ||
            names(d.minvfunc, [d.mstype, ...d.args]) ||
            (d.mfinalFunc !== "" && names(d.mfinalFunc, [d.mstype])))) ||
        (d.combineFunc !== "" && names(d.combineFunc, [d.stype, d.stype])),
    ),
    casts: snap.castsSorted().filter((d) => names(d.func, [d.source])),
  };
}

// builtinCastType reports a type made only of built-in types (a built-in scalar, or an array or
// range of one): jed owns it, so no database registers a cast between two of them (D1, 42501).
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
