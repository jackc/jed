// The reserved component's operators registered through the public path (builtin-registration.md §7
// step 6c item 3): every catalog.toml operator row with a symbol is registered once per type tuple it
// runs at (RESERVED_OPERATOR_ROWS, generated from catalog.toml and kernels.toml) as a host registers
// an operator — a function naming the row's engine kernel and the operator naming that function
// (registerHostOperator) — under the reserved component, seeding. The comparison and pattern rows
// register closed (D8): their symbols take no host operator. Built once per process on first use and
// shared by every environment.
//
// Every built-in operator resolves through the operator matcher (matchBinaryOperator, PostgreSQL's
// oper_select_candidate over the registered operators) and binds the chosen operator's kernel at the
// types it runs at. Mirrors impl/go/reserved_operators.go.

import type { BinaryOp } from "./ast.ts";
import {
  bindOperator,
  ENGINE_KERNEL_BINDERS,
  type RowKernel,
  rowKernelAt,
} from "./engine_kernel.ts";
import { engineError } from "./errors.ts";
import {
  cheapestCoercion,
  slotMatches,
  matchPoly,
  type RExpr,
  type ResolvedType,
  resolvedToScalar,
  resolvedTypeEqual,
} from "./executor.ts";
import { type HostFuncEntry, newHostFunction } from "./extension.ts";
import { operandOfResolved, reservedOf, sigOfResolved, sigResolved } from "./host_resolve.ts";
import {
  type HostOperatorEntry,
  type HostRegistration,
  type HostOperand,
  namedFunction,
  registerHostOperator,
  sigEqual,
  sigNodeScalar,
  sigIsRegistered,
  rtIsTimestamptz,
} from "./host_type.ts";
import { RESERVED_OPERATOR_ROWS } from "./kernels_gen.ts";
import { isOperatorSymbol, operatorToken } from "./lexer.ts";
import { OVERLOADABLE_OPERATORS } from "./operators.ts";
import { prefixSymbol } from "./parser.ts";
import type { ReservedTier } from "./reserved_tier.ts";
import {
  binaryOpSymbol,
  castToFloat,
  isIntOrDecimalKind,
  noOperator,
  noSetOpOverload,
  operandOrSibling,
} from "./resolve.ts";
import { type ParamTypes, rtName, type Scope } from "./scope.ts";
import { type RangeElem, rangeElemOfResolved } from "./range.ts";
import type { ScalarType } from "./types.ts";
import { zonelessIntervalShift } from "./kernels.ts";

// registerReservedOperators registers jed's operators (RESERVED_OPERATOR_ROWS) through the public
// registrations a host makes — each row's function (the kernel's name at the row's types, once per
// distinct signature, newHostFunction seeding) and then its operator (registerHostOperator seeding) —
// and keeps their functions and entries in tier t, indexed by symbol, with each function's kernel
// binding: the process-wide registrations every environment shares.
function registerReservedOperators(t: ReservedTier): void {
  const fns: HostFuncEntry[] = [];
  const reg: HostRegistration = { types: [], casts: [], operators: [] };
  const lexing = {
    lexes: isOperatorSymbol,
    generic: (s: string) => operatorToken(s).kind === "op",
    prefix: prefixSymbol,
  };
  for (const o of RESERVED_OPERATOR_ROWS) {
    const prefix = o.left === "";
    const args = prefix ? [o.right] : [o.left, o.right];
    if (namedFunction(fns, o.kernel, args) < 0) {
      fns.push(
        newHostFunction(
          fns,
          [],
          { name: o.kernel, argTypes: args, result: o.result, engineKernel: o.kernel },
          [],
          t,
          true,
        ),
      );
    }
    registerHostOperator(
      reg,
      fns,
      OVERLOADABLE_OPERATORS,
      lexing,
      prefix
        ? { symbol: o.symbol, function: o.kernel, right: o.right, prefix: true }
        : { symbol: o.symbol, function: o.kernel, left: o.left, right: o.right },
      true,
    );
  }
  const bySymbol = new Map<string, number[]>();
  reg.operators.forEach((op, id) => {
    const ids = bySymbol.get(op.symbol);
    if (ids === undefined) bySymbol.set(op.symbol, [id]);
    else ids.push(id);
  });
  t.opFns = fns;
  t.opKernels = fns.map((f) => {
    const k = f.ekernel!;
    return { kernel: k, bind: ENGINE_KERNEL_BINDERS.get(k.name)!, types: null };
  });
  t.ops = reg.operators;
  t.opsBySymbol = bySymbol;
}

// operatorRegistrations is tier t's reserved operators, registered on first use.
export function operatorRegistrations(t: ReservedTier): readonly HostOperatorEntry[] {
  if (t.ops === null) registerReservedOperators(t);
  return t.ops!;
}

// operatorFunctions is the functions tier t's reserved operators name (an operator's fn indexes it);
// no call by name reaches them (an operator's function is named by its kernel).
export function operatorFunctions(t: ReservedTier): readonly HostFuncEntry[] {
  if (t.ops === null) registerReservedOperators(t);
  return t.opFns!;
}

const NO_IDS: readonly number[] = [];

// operatorsSpelled is the ids (indexes into operatorRegistrations) of tier t's reserved operators of
// symbol, binary and prefix, in registration order.
export function operatorsSpelled(t: ReservedTier, symbol: string): readonly number[] {
  if (t.ops === null) registerReservedOperators(t);
  return t.opsBySymbol!.get(symbol) ?? NO_IDS;
}

// OperatorChoice is the operator matcher's choice: the reserved operator, its function (naming the
// kernel), the kernel's binding and the operand types the operator runs at — its operand types, a
// polymorphic operand's bound type (one type for a prefix operator).
export interface OperatorChoice {
  // id is op's index in operatorRegistrations.
  readonly id: number;
  // cost is the coercion pass's cost of the choice: 0 for an exact match.
  readonly cost: number;
  readonly op: HostOperatorEntry;
  readonly fn: HostFuncEntry;
  readonly rk: RowKernel;
  readonly at: readonly ResolvedType[];
}

// AMBIGUOUS_OPERATOR is the matcher's answer when several operators are equally good (42725);
// null is its answer when none applies.
export const AMBIGUOUS_OPERATOR = "ambiguous";

function choiceOf(
  t: ReservedTier,
  id: number,
  at: readonly ResolvedType[],
  cost = 0,
): OperatorChoice {
  const op = t.ops![id]!;
  return { id, cost, op, fn: t.opFns![op.fn]!, rk: t.opKernels![op.fn]!, at };
}

// matchBinaryOperator chooses tier t's reserved binary operator of symbol for operands of types lt
// and rt ("null" for an unknown-typed operand: a bare NULL, an untyped $N), as PostgreSQL's
// oper_select_candidate chooses among the operators of a name (builtin-registration.md §7 step 6c
// item 3): an operator taking exactly the operand types; with one unknown operand, one taking the
// other operand's type for both (PostgreSQL's binary_oper_exact); then the implicit-coercion pass
// over the operators whose operands the arguments reach through their implicit casts
// (arg-coercion.md §3), the cheapest winning and, among equally cheap ones, the one with the most
// operands taken as written. A polymorphic operator binds its pseudo-types (two ranges of one element
// type for anyrange × anyrange). null when no operator applies, AMBIGUOUS_OPERATOR when several are
// equally good.
export function matchBinaryOperator(
  t: ReservedTier,
  symbol: string,
  lt: ResolvedType,
  rt: ResolvedType,
): OperatorChoice | typeof AMBIGUOUS_OPERATOR | null {
  const l = memoSig(lt);
  const r = l === null ? null : memoSig(rt);
  if (r === null) return matchBinaryOperatorUncached(t, symbol, lt, rt);
  let byL = t.opMemo.get(symbol);
  if (byL === undefined) {
    byL = new Map();
    t.opMemo.set(symbol, byL);
  }
  let byR = byL.get(l!);
  if (byR === undefined) {
    byR = new Map();
    byL.set(l!, byR);
  }
  const seen = byR.get(r);
  if (seen !== undefined) return memoChoice(t, seen, lt, rt);
  const ch = matchBinaryOperatorUncached(t, symbol, lt, rt);
  let memo: OperatorMemo;
  if (ch === null) {
    memo = { match: "none", id: -1, cost: 0, asWritten: false };
  } else if (ch === AMBIGUOUS_OPERATOR) {
    memo = { match: "ambiguous", id: -1, cost: 0, asWritten: false };
  } else {
    const id = ch.id;
    const asWritten = resolvedTypeEqual(ch.at[0]!, lt) && resolvedTypeEqual(ch.at[1]!, rt);
    if (
      !asWritten &&
      (!resolvedTypeEqual(ch.at[0]!, declaredType(ch.fn, 0)) ||
        !resolvedTypeEqual(ch.at[1]!, declaredType(ch.fn, 1)))
    ) {
      return ch; // an answer the memo cannot restate: not memoized
    }
    memo = { match: "matched", id, cost: ch.cost, asWritten };
  }
  byR.set(r, memo);
  return ch;
}

// OperatorMemo is a memoized operator-matcher answer (ReservedTier.opMemo): the operator's index in
// operatorRegistrations (-1 for none), its coercion cost, and whether it runs the operands as written
// or at its own operand types.
export interface OperatorMemo {
  readonly match: "matched" | "none" | "ambiguous";
  readonly id: number;
  readonly cost: number;
  readonly asWritten: boolean;
}

// memoSig is the memo key of an operand of type ty when it is a built-in type (a typed operand of a
// scalar or preloaded type, a typmod aside, which an operator's choice never reads: the answer runs
// the operands as written or at the operator's own types) — its scalar, or the entry's name for a
// built-in with no scalar member (uuid, bytea, json, jsonpath: builtin-registration.md §3.6 item 5), which no
// scalar's name is — else null: an unknown operand, a host-registered type, an enum, an array, a
// range or a composite (whose answer reads more than its scalar) is not memoized. The reserved
// operators are process-wide and immutable, so the answer is a pure function of the key; a host
// operator of the symbol is ranked after them, outside the memo.
function memoSig(ty: ResolvedType): string | null {
  if (ty.kind === "null") return null;
  const s = sigOfResolved(ty);
  if (s === null) return null;
  if (typeof s === "string") return s;
  return s.preloaded() ? s.name : null;
}

// The function's declared slots carry the concrete operand types.
function declaredType(fn: HostFuncEntry, i: number): ResolvedType {
  return fn.slots?.[i]?.ctype ?? sigResolved(fn.argTypes[i]!);
}

function declaredOperands(fn: HostFuncEntry): ResolvedType[] {
  return [declaredType(fn, 0), declaredType(fn, 1)];
}

// memoChoice restates memoized answer m over the operands lt and rt.
function memoChoice(
  t: ReservedTier,
  m: OperatorMemo,
  lt: ResolvedType,
  rt: ResolvedType,
): OperatorChoice | typeof AMBIGUOUS_OPERATOR | null {
  if (m.match === "none") return null;
  if (m.match === "ambiguous") return AMBIGUOUS_OPERATOR;
  const o = t.ops![m.id]!;
  const at = m.asWritten ? [lt, rt] : declaredOperands(t.opFns![o.fn]!);
  return choiceOf(t, m.id, at, m.cost);
}

// matchBinaryOperatorUncached is matchBinaryOperator without the memo.
export function matchBinaryOperatorUncached(
  t: ReservedTier,
  symbol: string,
  lt: ResolvedType,
  rt: ResolvedType,
): OperatorChoice | typeof AMBIGUOUS_OPERATOR | null {
  const ids = operatorsSpelled(t, symbol);
  const ops = t.ops!;
  const exact = (a: ResolvedType, b: ResolvedType): OperatorChoice | null => {
    for (const id of ids) {
      const o = ops[id]!;
      if (o.prefix === true) continue;
      const at = operandsExactly(o, a, b);
      if (at !== null) return choiceOf(t, id, at);
    }
    return null;
  };
  const lNull = lt.kind === "null";
  const rNull = rt.kind === "null";
  let ch: OperatorChoice | null = null;
  if (!lNull && !rNull) ch = exact(lt, rt);
  else if (lNull && !rNull) ch = exact(rt, rt);
  else if (rNull && !lNull) ch = exact(lt, lt);
  if (ch !== null) return ch;
  // The coercion pass.
  let best = 0;
  let bestExact = 0;
  let found = -1;
  let tied = false;
  for (const id of ids) {
    const o = ops[id]!;
    if (o.prefix === true || o.slots !== undefined) continue;
    const l = operandCoercion(lt, o.left);
    if (l < 0) continue;
    const r = operandCoercion(rt, o.right);
    if (r < 0) continue;
    // Each operand's score is its cost doubled, plus one when it is taken as written.
    const cost = (l >> 1) + (r >> 1);
    const exactCount = (l & 1) + (r & 1);
    if (found < 0 || cost < best || (cost === best && exactCount > bestExact)) {
      best = cost;
      bestExact = exactCount;
      found = id;
      tied = false;
    } else if (cost === best && exactCount === bestExact) {
      tied = true;
    }
  }
  if (found < 0) return null;
  if (tied) return AMBIGUOUS_OPERATOR;
  const o = ops[found]!;
  return choiceOf(t, found, declaredOperands(t.opFns![o.fn]!), best);
}

// operandsExactly is the types operator o runs operands of types a and b at when it takes them as
// they are — its concrete operand types, or a polymorphic operator's bound ones — or null.
function operandsExactly(
  o: HostOperatorEntry,
  a: ResolvedType,
  b: ResolvedType,
): ResolvedType[] | null {
  if (o.slots === undefined) {
    const as = operandOfResolved(a);
    if (as === null || !sigEqual(as, o.left)) return null;
    const bs = operandOfResolved(b);
    if (bs === null || !sigEqual(bs, o.right)) return null;
    return [a, b];
  }
  if (
    o.slots[0] === "anyrange" &&
    o.slots[1] === "anyrange" &&
    a.kind === "range" &&
    resolvedTypeEqual(a, b)
  ) {
    return [a, b];
  }
  return null;
}

// operandCoercion scores bringing an operand of type ty to an operator's operand type to through an
// implicit cast (arg-coercion.md §3): the cost doubled, plus one when the operand is taken as
// written; an unknown operand ("null") reaches any type at no cost. -1 when no implicit cast reaches
// it.
function operandCoercion(ty: ResolvedType, to: HostOperand): number {
  if (ty.kind === "null") return 0;
  const own = operandOfResolved(ty);
  if (own === null) return -1;
  if (sigEqual(own, to)) return 1;
  if (sigIsRegistered(own) || sigIsRegistered(to)) return -1;
  const c = cheapestCoercion({ kind: "typed", ty: resolvedToScalar(ty), rt: ty }, (s) => s === to);
  return c === null ? -1 : c.cost * 2;
}

// prefixOperatorFor is tier t's reserved prefix operator of symbol taking an operand of type ty
// exactly; null when none does.
export function prefixOperatorFor(
  t: ReservedTier,
  symbol: string,
  ty: ResolvedType,
): OperatorChoice | null {
  const own = operandOfResolved(ty);
  if (own === null) return null;
  for (const id of operatorsSpelled(t, symbol)) {
    const o = t.ops![id]!;
    if (o.prefix === true && sigEqual(own, o.right)) return choiceOf(t, id, [ty]);
  }
  return null;
}

// polymorphicOperator is tier t's reserved operator of symbol whose operands are the pseudo-types f0
// and f1 (a containment or positional operator over arrays or ranges, the operand pair's binding
// already checked by its resolver), bound at the operand types a and b.
export function polymorphicOperator(
  t: ReservedTier,
  symbol: string,
  f0: string,
  f1: string,
  a: ResolvedType,
  b: ResolvedType,
): OperatorChoice {
  for (const id of operatorsSpelled(t, symbol)) {
    const o = t.ops![id]!;
    if (o.prefix !== true && o.slots !== undefined && o.slots[0] === f0 && o.slots[1] === f1) {
      return choiceOf(t, id, [a, b]);
    }
  }
  throw new Error(`BUG: no reserved operator ${symbol}(${f0}, ${f1})`);
}

// concatOperator is tier t's first polymorphic reserved `||` operator, in registration order, whose
// pseudo-types bind the operand types tys (matchPoly), with the element type it binds; null when none
// does (the array concatenations; array-functions.md §8.1).
export function concatOperator(
  t: ReservedTier,
  tys: ResolvedType[],
): { ch: OperatorChoice; elem: ResolvedType | null } | null {
  for (const id of operatorsSpelled(t, "||")) {
    const o = t.ops![id]!;
    if (o.prefix === true || o.slots === undefined) continue;
    const m = matchPoly(o.slots, tys);
    if (m.matched) return { ch: choiceOf(t, id, tys), elem: m.elem };
  }
  return null;
}

// bindReservedOperator binds the chosen reserved operator's kernel over its operands (rr null for a
// prefix operator) — the function the operator names, at the types it runs at — as a registration
// naming the kernel is bound, and gives its result type: the function's, or a polymorphic result's
// binding (a range set operation's range type).
export function bindReservedOperator(
  ch: OperatorChoice,
  rl: RExpr,
  rr: RExpr | null,
): { node: RExpr; type: ResolvedType } {
  const fn = ch.fn;
  let result: ScalarType | null = null;
  let type = ch.at[0]!;
  let elem: RangeElem | null = null;
  for (const a of ch.at) {
    if (a.kind === "range") {
      elem = rangeElemOfResolved(a.elem) ?? null;
      type = a;
      break;
    }
  }
  if (!fn.generic()) {
    // A scalarless built-in result (bytea, builtin-registration.md §3.6 item 5) has no scalar: the
    // node's type is its entry, an interval's computing at its class's carrier.
    result = sigNodeScalar(fn.result);
    type = sigResolved(fn.result);
  } else if (fn.rule !== null && fn.rule.kind === "fixed") {
    type = fn.rule.fixed.ctype ?? sigResolved(fn.rule.fixed.sig);
  }
  return { node: bindOperator(ch.rk, rl, rr, result, elem, null, null), type };
}

// resolveArithmeticOperator chooses and binds an arithmetic operator (`+ - * / %`, a range set
// operation) over resolved operands through the operator matcher: no operator is 42883 (a range
// operand under `+ - *` the set operation's), several equally good 42725.
export function resolveArithmeticOperator(
  scope: Scope,
  op: BinaryOp,
  rl: RExpr,
  lt: ResolvedType,
  rr: RExpr,
  rt: ResolvedType,
  params: ParamTypes,
): { node: RExpr; type: ResolvedType } {
  const sym = binaryOpSymbol(op);
  const ch = matchBinaryOperator(reservedOf(scope), sym, lt, rt);
  params.operatorCost = ch === null || ch === AMBIGUOUS_OPERATOR ? 0 : ch.cost;
  if (ch === null) {
    if (
      (op === "add" || op === "sub" || op === "mul") &&
      (lt.kind === "range" || rt.kind === "range")
    ) {
      throw noSetOpOverload();
    }
    throw noOperator(sym, lt, rt);
  }
  if (ch === AMBIGUOUS_OPERATOR) {
    throw engineError(
      "ambiguous_function",
      `operator is not unique: ${rtName(lt)} ${sym} ${rtName(rt)}`,
    );
  }
  // An integer or decimal operand of a float operator takes its implicit cast to the operator's float
  // type (builtin-registration.md §8 item 19).
  const l = floatSlotOperand(rl, lt, ch.at[0]!);
  const r = floatSlotOperand(rr, rt, ch.at[1]!);
  const bound = bindReservedOperator(ch, l, r);
  // timestamptz ± interval shifts in the session zone (interval.md §5), so it depends on the session
  // zone — nonimmutable (42P17 in an index expression) — unless the interval is a constant pure
  // time-of-day span (index-dependencies.md).
  if (rtIsTimestamptz(bound.type) && !zonelessIntervalShift(l, r)) {
    params.nonimmutable = true;
  }
  return bound;
}

// floatSlotOperand is operand node (of type ty) as an operator slot of type at takes it: an integer
// or decimal in a float slot wrapped in its implicit cast to that float type (float.md §6), an f32 in
// an f64 slot (interval * f64) widened, any other operand as it is.
function floatSlotOperand(node: RExpr, ty: ResolvedType, at: ResolvedType): RExpr {
  if (at.kind !== "float") return node;
  if (isIntOrDecimalKind(ty) || (ty.kind === "float" && ty.ty === "f32" && at.ty === "f64")) {
    return castToFloat(node, ty, at.ty);
  }
  return node;
}

// comparisonOperatorNode is the node of a comparison (`= <> < > <= >=`) over a comparable operand
// pair (classifyComparable): the reserved operator the matcher chooses, bound; a pair of one type no
// operator takes as written, or no operator at all, compares by its type's own order (D8: a
// comparison never converts a type to another to compare it with itself).
export function comparisonOperatorNode(
  scope: Scope,
  op: BinaryOp,
  rl: RExpr,
  lt: ResolvedType,
  rr: RExpr,
  rt: ResolvedType,
  params: ParamTypes,
): RExpr {
  const ch = matchBinaryOperator(reservedOf(scope), binaryOpSymbol(op), lt, rt);
  params.operatorCost = ch === null || ch === AMBIGUOUS_OPERATOR ? 0 : ch.cost;
  const a = operandOrSibling(lt, rt);
  const b = operandOrSibling(rt, lt);
  if (
    ch === null ||
    ch === AMBIGUOUS_OPERATOR ||
    (resolvedTypeEqual(a, b) && !resolvedTypeEqual(ch.at[0]!, a))
  ) {
    return { kind: "compare", op, lhs: rl, rhs: rr, collation: null };
  }
  return bindReservedOperator(ch, rl, rr).node;
}

// distinctOperatorNode is the node of `IS [NOT] DISTINCT FROM` (the row name, negated for the NOT
// form) over a comparable operand pair: PostgreSQL resolves it through the `=` operator, so the `=`
// operator the matcher chooses gives the types its row's kernel runs at; a pair a comparison compares
// by its type's own order (comparisonOperatorNode's D8 rule) does the same here.
export function distinctOperatorNode(
  scope: Scope,
  name: string,
  negated: boolean,
  rl: RExpr,
  lt: ResolvedType,
  rr: RExpr,
  rt: ResolvedType,
): RExpr {
  const t = reservedOf(scope);
  const ch = matchBinaryOperator(t, "=", lt, rt);
  const a = operandOrSibling(lt, rt);
  const b = operandOrSibling(rt, lt);
  if (
    ch !== null &&
    ch !== AMBIGUOUS_OPERATOR &&
    (!resolvedTypeEqual(a, b) || resolvedTypeEqual(ch.at[0]!, a))
  ) {
    for (const o of t.namedRows(name)) {
      if (o.kind === "function" || o.argFamilies.length !== 2) continue;
      if (!slotMatches(o.argFamilies[0]!, ch.at[0]!)) continue;
      if (!slotMatches(o.argFamilies[1]!, ch.at[1]!)) continue;
      const rk = rowKernelAt(t, o, ch.at);
      if (rk !== null) return bindOperator(rk, rl, rr, null, null, null, null);
    }
  }
  return { kind: "distinct", lhs: rl, rhs: rr, negated };
}
