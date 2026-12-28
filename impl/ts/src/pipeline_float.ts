// Typed floating-point projections and running group totals (float.md §§5,7).
import type { ColType } from "./catalog.ts";
import { COSTS } from "./costs.ts";
import { EngineError } from "./errors.ts";
import { checkedFloatArith, operatorCost } from "./eval.ts";
import { resolveFloatFold, type RExpr } from "./executor.ts";
import { colAtNow, type PNode } from "./pmap.ts";
import type { Word } from "./typed_chain.ts";
import { isFloat } from "./types.ts";
import { canonFloat, floatTotalCmp } from "./value.ts";

type Width = "f32" | "f64";
// null is SQL NULL. undefined declines this attempt. All IEEE values,
// including both infinities and NaN, are ordinary input data.
type Projection = {
  width: Width;
  read: (node: PNode | null, i: number) => number | null | undefined;
  cost: bigint;
};

export function floatProjection(
  expr: RExpr,
  types: ColType[],
  slots?: (Word | undefined)[],
  depth = 8,
): Projection | null {
  if (!depth) return null;
  if (expr.kind === "column") {
    const c = expr.index;
    if (slots) {
      const s = slots[c];
      if (!s || s.kind === "bool") return null;
      return { width: s.kind, cost: 0n, read: () => s.value };
    }
    const t = types[c];
    if (t?.kind !== "scalar" || t.host || !isFloat(t.scalar)) return null;
    const width = t.scalar === "f32" ? "f32" : "f64";
    return {
      width,
      cost: 0n,
      read(node, i) {
        const x = colAtNow(node!, i, c);
        return x?.kind === width ? x.value : x?.kind === "null" ? null : undefined;
      },
    };
  }
  if (expr.kind === "constFloat")
    return { width: expr.ty === "f32" ? "f32" : "f64", cost: 0n, read: () => expr.value };
  if (expr.kind === "cast" && expr.target === "f64" && !expr.to && !expr.kreg) {
    const p = floatProjection(expr.operand, types, slots, depth - 1);
    return p && { width: "f64", cost: p.cost + COSTS.operatorEval, read: p.read };
  }
  if (expr.kind !== "arith" || expr.kreg || !isFloat(expr.result)) return null;
  const left = floatProjection(expr.lhs, types, slots, depth - 1);
  const right = floatProjection(expr.rhs, types, slots, depth - 1);
  if (!left || !right) return null;
  const { op, result } = expr;
  const same =
    expr.lhs.kind === "column" && expr.rhs.kind === "column" && expr.lhs.index === expr.rhs.index;
  return {
    // A mixed-width expression promotes its operands after each child has rounded.
    width: result === "f32" ? "f32" : "f64",
    cost: operatorCost(op) + left.cost + right.cost,
    read(node, i) {
      const x = left.read(node, i);
      const y = same ? x : right.read(node, i);
      if (x === undefined || y === undefined) return undefined;
      if (x === null || y === null) return null;
      try {
        return checkedFloatArith(op, x, y, result);
      } catch (e) {
        // Leave SQL traps and their order to the ordinary evaluator.
        if (e instanceof EngineError) return undefined;
        throw e;
      }
    },
  };
}

export function floatTest(expr: RExpr, types: ColType[], slots?: (Word | undefined)[]) {
  if (expr.kind !== "compare" || expr.collation || expr.rhs.kind !== "constFloat") return null;
  const lhs = floatProjection(expr.lhs, types, slots);
  if (!lhs) return null;
  const op = expr.op;
  const k = expr.rhs.value;
  return {
    testCost: operatorCost(op) + lhs.cost,
    pass(node: PNode | null, i: number) {
      const x = lhs.read(node, i);
      if (x === undefined) return null;
      if (x === null) return false;
      const d = floatTotalCmp(x, k);
      switch (op) {
        case "eq":
          return d === 0;
        case "ne":
          return d !== 0;
        case "lt":
          return d < 0;
        case "le":
          return d <= 0;
        case "gt":
          return d > 0;
        case "ge":
          return d >= 0;
        default:
          return null;
      }
    },
  };
}

// SUM and AVG on a shared input slot can use the same running state.
// Each logical fold still owns its full reservation and operation charge.
export class FloatTotals {
  readonly width: Width;
  private totals = new Float64Array(0);
  private counts = new Float64Array(0);
  private flags = new Uint8Array(0);

  constructor(width: Width) {
    this.width = width;
  }

  grow(capacity: number) {
    const totals = new Float64Array(capacity);
    const counts = new Float64Array(capacity);
    const flags = new Uint8Array(capacity);
    totals.set(this.totals);
    counts.set(this.counts);
    flags.set(this.flags);
    this.totals = totals;
    this.counts = counts;
    this.flags = flags;
  }

  add(i: number, x: number) {
    this.counts[i]++;
    if (!Number.isFinite(x)) {
      this.flags[i] |= Number.isNaN(x) ? 1 : x > 0 ? 2 : 4;
      return;
    }
    const total = this.totals[i] + canonFloat(x);
    this.totals[i] = this.width === "f32" ? Math.fround(total) : total;
  }

  finish(i: number, avg: boolean) {
    if (!this.counts[i]) return undefined;
    const flags = this.flags[i];
    const sum = resolveFloatFold({
      floatWidth: this.width,
      floatTotal: this.totals[i],
      floatNaN: !!(flags & 1),
      floatPosInf: !!(flags & 2),
      floatNegInf: !!(flags & 4),
    });
    if (!avg) return sum;
    const value = sum / this.counts[i];
    return this.width === "f32" ? Math.fround(value) : value;
  }
}
