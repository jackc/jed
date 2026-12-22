// The single-producer integer aggregate path in go-typed-execution.md.
import type { ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { operatorCost } from "./eval.ts";
import type { Acc, RExpr, SelectPlan } from "./executor.ts";
import { colAtNow, colNumSlot, type PNode } from "./pmap.ts";
import { inRange, isInteger, maxOf, minOf } from "./types.ts";

export const INTEGER_BATCH = 256;
export const NULL_INTEGER = Number.POSITIVE_INFINITY;
export type IntegerReader = (node: PNode | null, i: number) => number;

// Match numSlot's convention. NaN declines a batch before any state changes.
// A decoded or elided column can still be read without constructing a row.
export function integerReader(
  expr: RExpr,
  types: ColType[],
  slots?: (Float64Array | undefined)[],
): IntegerReader | null {
  if (expr.kind === "constInt") {
    const n = Number(expr.value);
    return Number.isSafeInteger(n) ? () => n : null;
  }
  if (expr.kind !== "column") return null;
  const c = expr.index;
  if (slots) {
    const col = slots[c];
    return col ? (_, i) => slots[c]![i]! : null;
  }
  const t = types[c];
  if (t?.kind !== "scalar" || t.host || t.fixedDec || !isInteger(t.scalar)) return null;
  return (node, i) => {
    const slot = colNumSlot(node!, i, c);
    if (!Number.isNaN(slot))
      return slot === NULL_INTEGER || Number.isSafeInteger(slot) ? slot : Number.NaN;
    const v = colAtNow(node!, i, c);
    if (v?.kind === "null") return NULL_INTEGER;
    if (v?.kind !== "int") return Number.NaN;
    const n = Number(v.int);
    return Number.isSafeInteger(n) ? n : Number.NaN;
  };
}

export function integerPredicate(expr: RExpr) {
  const cmp = integerComparison(expr);
  return cmp?.lhs.kind === "column" ? { ...cmp, lhs: cmp.lhs } : null;
}

export function integerComparison(expr: RExpr) {
  if (expr.kind !== "compare" || expr.collation !== null || expr.rhs.kind !== "constInt")
    return null;
  const k = Number(expr.rhs.value);
  if (!Number.isSafeInteger(k)) return null;
  const op = expr.op;
  const test = (x: number) => {
    if (x === NULL_INTEGER) return false;
    switch (op) {
      case "eq":
        return x === k;
      case "ne":
        return x !== k;
      case "lt":
        return x < k;
      case "le":
        return x <= k;
      case "gt":
        return x > k;
      case "ge":
        return x >= k;
      default:
        throw new Error("unexpected comparison");
    }
  };
  return { lhs: expr.lhs, cost: operatorCost(op), test };
}

export function integerProjection(
  expr: RExpr,
  types: ColType[],
  slots?: (Float64Array | undefined)[],
) {
  const arith = expr.kind === "arith" ? expr : null;
  const op = arith?.op;
  if (
    arith &&
    (arith.kreg ||
      !isInteger(arith.result) ||
      (op !== "mul" &&
        op !== "add" &&
        op !== "sub" &&
        !(op === "mod" && arith.rhs.kind === "constInt" && arith.rhs.value > 0n)))
  )
    return null;
  const left = integerReader(arith?.lhs ?? expr, types, slots);
  const right = arith && integerReader(arith.rhs, types, slots);
  if (!left || (arith && !right)) return null;
  const min = arith ? Number(minOf(arith.result)) : 0;
  const max = arith ? Number(maxOf(arith.result)) : 0;
  if (!right) return { read: left, cost: 0n };
  const read = (node: PNode | null, i: number) => {
    const x = left(node, i);
    if (x === NULL_INTEGER) return NULL_INTEGER;
    const y = right(node, i);
    if (y === NULL_INTEGER) return NULL_INTEGER;
    const v = op === "mul" ? x * y : op === "add" ? x + y : op === "mod" ? x % y : x - y;
    return Number.isSafeInteger(v) && v >= min && v <= max ? v : Number.NaN;
  };
  return { read, cost: operatorCost(arith!.op) };
}

// Bind the single inline producer once. A declined range resumes through
// streamRowsSteps with its original meter, accumulators and cursor position.
export function bindIntegerFold(
  body: SelectPlan,
  plan: SelectPlan,
  filter: RExpr | null,
  types: ColType[],
  accs: Acc[],
  meter: Meter,
  record: (scan: bigint, test: bigint, producer: bigint, residual: bigint) => void,
) {
  if (
    body.projections.length !== 1 ||
    body.limit !== null ||
    body.offset !== null ||
    body.phys.pkReverse
  )
    return null;
  let sum: Acc | undefined;
  for (const [i, a] of accs.entries()) {
    if (a.plan === "countStar") continue;
    const e = plan.aggSpecs[i]!.operand;
    if (e?.kind !== "column" || e.index !== 0) return null;
    if (a.plan === "sumInt") sum = a;
    else if (a.plan !== "count") return null;
  }

  const source = body.filter && integerPredicate(body.filter);
  const read = source && integerReader(source.lhs, types);
  const residual = filter && integerPredicate(filter);
  if ((body.filter && !read) || (filter && residual?.lhs.index !== 0)) return null;
  const projection = integerProjection(body.projections[0]!, types);
  if (!projection) return null;
  const projectUnit = COSTS.rowProduced + projection.cost;
  const foldUnit = COSTS.aggregateAccumulate * BigInt(accs.length);
  const values = new Float64Array(INTEGER_BATCH);
  return (node: PNode, first: number, end: number): boolean => {
    meter.guard();
    let projected = 0;
    let rows = 0;
    for (let i = first; i < end; i++) {
      if (source && read) {
        const x = read(node, i);
        if (Number.isNaN(x)) return false;
        if (!source.test(x)) continue;
      }
      projected++;
      const v = projection.read(node, i);
      if (Number.isNaN(v)) return false;
      if (!residual || residual.test(v)) values[rows++] = v;
    }
    const scanned = BigInt(end - first);
    const scan = scanned * COSTS.storageRowRead;
    const test = scanned * (source?.cost ?? 0n);
    const producer = scan + test + BigInt(projected) * projectUnit;
    const consumer = BigInt(projected) * (residual?.cost ?? 0n);
    const total = producer + consumer + BigInt(rows) * foldUnit;
    if (meter.pendingTrips(total)) return false;

    // SUM(i16/i32) has at most 256 signed 32-bit terms per partial.
    // Check both prefix extrema against the exact running i64 total.
    let count = 0;
    let partial = 0;
    let low = 0;
    let high = 0;
    for (let i = 0; i < rows; i++) {
      const x = values[i]!;
      if (x === NULL_INTEGER) continue;
      count++;
      if (sum) {
        partial += x;
        low = Math.min(low, partial);
        high = Math.max(high, partial);
      }
    }
    if (
      sum &&
      (!inRange("i64", sum.sumInt + BigInt(low)) || !inRange("i64", sum.sumInt + BigInt(high)))
    )
      return false;
    meter.charge(total);
    record(scan, test, producer, consumer);
    for (const a of accs) {
      if (a.plan === "countStar") a.count += BigInt(rows);
      else if (a.plan === "count") a.count += BigInt(count);
      else if (count > 0) {
        a.sumInt += BigInt(partial);
        a.seen = true;
      }
    }
    return true;
  };
}
