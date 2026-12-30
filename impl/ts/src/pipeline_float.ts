// Typed floating-point projections and running group totals (float.md §§5,7).
import type { IntegerInputs } from "./integer_pipeline.ts";
import { COSTS } from "./costs.ts";
import { EngineError } from "./errors.ts";
import { checkedFloatArith, operatorCost } from "./eval.ts";
import { resolveFloatFold, type RExpr } from "./executor.ts";
import { colAtNow, type PackedLeaf, type PNode, storedIndex, storedLeaf } from "./pmap.ts";
import type { Word } from "./typed_chain.ts";
import { isFloat } from "./types.ts";
import { canonFloat, floatTotalCmp } from "./value.ts";

type Width = "f32" | "f64";
export type FloatRead = (i: number) => number | null;
// A binding only needs the resolved column view. The checked floating
// tree is shared by packed leaves, inline slots and sealed readers.
export type FloatBind = (p: Pick<PackedLeaf, "bindFloatSlot">) => FloatRead | undefined;
type FloatCalls = {
  bind: (call: Extract<RExpr, { kind: "hostFunc" }>) => FloatRead | undefined;
  charge: (units: number) => void;
};
// null is SQL NULL. undefined declines this attempt. All IEEE values,
// including both infinities and NaN, are ordinary input data.
type Projection = {
  width: Width;
  // A stage-local identity of the checked arithmetic tree, including
  // operand order, casts, individual rounding widths and signed zero.
  key: string;
  read: (node: PNode | null, i: number) => number | null | undefined;
  packed?: FloatBind;
  cost: bigint;
};

export type FloatColumn = Projection & { release: () => void };

export function floatProjection(
  expr: RExpr,
  inputs: Pick<IntegerInputs, "types" | "floats">,
  slots?: (Word | undefined)[],
  depth = 8,
  calls?: FloatCalls,
): Projection | null {
  if (!depth) return null;
  if (expr.kind === "hostFunc" && calls) {
    const cls = expr.fn.laneForms?.result.cls;
    if (cls !== "float32" && cls !== "float64") return null;
    if (expr.res !== undefined || typeof expr.fn.result !== "string" || !isFloat(expr.fn.result))
      return null;
    const width = cls === "float32" ? "f32" : "f64";
    const read = calls.bind(expr);
    if (!read) return null;
    // Each occurrence has its own compact results. A declined window
    // keeps those results for the ordinary visitor.
    return { width, key: "", cost: expr.fn.cost, read: () => undefined, packed: () => read };
  }
  if (expr.kind === "column") {
    const c = expr.index;
    if (slots) {
      const s = slots[c];
      if (!s || s.kind === "bool") return null;
      return { width: s.kind, key: `c${c}`, cost: 0n, read: () => s.value };
    }
    const t = inputs.types[c];
    if (t?.kind !== "scalar" || t.host || !isFloat(t.scalar)) return null;
    inputs.floats ??= new Map();
    const columns = inputs.floats;
    const prior = columns.get(c);
    if (prior) return prior;
    const width = t.scalar === "f32" ? "f32" : "f64";
    let page: PackedLeaf | undefined;
    let get: ReturnType<PackedLeaf["bindFloatSlot"]>;
    // WHERE can read the same slot as a projection. A position marks
    // the cache entry so NULL and every IEEE value remain usable.
    let at = -1;
    let last: number | null = null;
    const column: FloatColumn = {
      width,
      key: `c${c}`,
      cost: 0n,
      packed: (p) => p.bindFloatSlot(c, width),
      release() {
        page = undefined;
        get = undefined;
      },
      read(node, i) {
        const p = storedLeaf(node!, i);
        if (p) {
          if (page !== p) {
            get = p.bindFloatSlot(c, width);
            page = p;
            at = -1;
          }
          if (get) {
            const index = storedIndex(node!, i);
            if (at !== index) {
              last = get(index);
              at = index;
            }
            return last;
          }
        }
        const x = colAtNow(node!, i, c);
        return x?.kind === width ? x.value : x?.kind === "null" ? null : undefined;
      },
    };
    columns.set(c, column);
    return column;
  }
  if (expr.kind === "constFloat")
    return {
      width: expr.ty === "f32" ? "f32" : "f64",
      key: `${expr.ty}:${Object.is(expr.value, -0) ? "-0" : expr.value}`,
      cost: 0n,
      read: () => expr.value,
      packed: () => () => expr.value,
    };
  if (expr.kind === "cast" && expr.target === "f64" && !expr.to && !expr.kreg?.usesHostTypes) {
    const p = floatProjection(expr.operand, inputs, slots, depth - 1, calls);
    if (!p) return null;
    // Reading f32 already returns the widened binary64 value. The cast
    // adds work, with no second decode or rounding.
    let packed = p.packed;
    if (calls && packed) {
      const units = Number(COSTS.operatorEval);
      packed = (leaf) => {
        const read = p.packed!(leaf);
        return (
          read &&
          ((i) => {
            calls.charge(units);
            return read(i);
          })
        );
      };
    }
    return {
      width: "f64",
      key: `f64(${p.key})`,
      cost: p.cost + COSTS.operatorEval,
      read: p.read,
      packed,
    };
  }
  if (expr.kind !== "arith" || expr.kreg?.usesHostTypes || !isFloat(expr.result)) return null;
  const left = floatProjection(expr.lhs, inputs, slots, depth - 1, calls);
  const right = floatProjection(expr.rhs, inputs, slots, depth - 1, calls);
  if (!left || !right) return null;
  const { op, result } = expr;
  const same = !calls && left.key === right.key;
  const cost = operatorCost(op);
  const units = Number(cost);
  return {
    // A mixed-width expression promotes its operands after each child has rounded.
    width: result === "f32" ? "f32" : "f64",
    key: `${op}:${result}(${left.key},${right.key})`,
    cost: cost + left.cost + right.cost,
    // Borrow column readers once per packed window. The generic reader
    // below also handles modified leaves, spools and inline projections.
    packed:
      left.packed && right.packed
        ? (p) => {
            const a = left.packed!(p);
            const b = same ? a : right.packed!(p);
            if (!a || !b) return;
            return (i) => {
              calls?.charge(units);
              const x = a(i);
              const y = same ? x : b(i);
              return x === null || y === null ? null : checkedFloatArith(op, x, y, result);
            };
          }
        : undefined,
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

export function floatTest(expr: RExpr, inputs: IntegerInputs, slots?: (Word | undefined)[]) {
  if (expr.kind !== "compare" || expr.collation || expr.rhs.kind !== "constFloat") return null;
  const lhs = floatProjection(expr.lhs, inputs, slots);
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

export type FloatOp = "count" | "min" | "max" | "sumFloat" | "avgFloat";

// A slot supplies one non-NULL count, one running total and the requested
// extrema. Every logical fold still owns its reservation and operation charge.
export class FloatTotals {
  readonly width: Width;
  counts?: Float64Array;
  min?: number[];
  max?: number[];
  private totals?: Float64Array;
  private flags?: Uint8Array;

  constructor(width: Width) {
    this.width = width;
  }

  include(op: FloatOp) {
    if (op === "min") this.min ??= [];
    else if (op === "max") this.max ??= [];
    else {
      this.counts ??= new Float64Array(0);
      if (op !== "count") {
        this.totals ??= new Float64Array(0);
        this.flags ??= new Uint8Array(0);
      }
    }
  }

  grow(capacity: number) {
    if (this.min) this.min.length = capacity;
    if (this.max) this.max.length = capacity;
    if (!this.counts) return;
    const counts = new Float64Array(capacity);
    counts.set(this.counts);
    this.counts = counts;
    if (!this.totals) return;
    const totals = new Float64Array(capacity);
    const flags = new Uint8Array(capacity);
    totals.set(this.totals);
    flags.set(this.flags!);
    this.totals = totals;
    this.flags = flags;
  }

  add(i: number, x: number) {
    const { min, max } = this;
    if (min && (min[i] === undefined || floatTotalCmp(x, min[i]) < 0)) min[i] = x;
    if (max && (max[i] === undefined || floatTotalCmp(x, max[i]) > 0)) max[i] = x;
    if (this.counts) this.counts[i]++;
    if (!this.totals) return;
    if (!Number.isFinite(x)) {
      this.flags![i] |= Number.isNaN(x) ? 1 : x > 0 ? 2 : 4;
      return;
    }
    const total = this.totals[i] + canonFloat(x);
    this.totals[i] = this.width === "f32" ? Math.fround(total) : total;
  }

  finish(i: number, avg: boolean) {
    const count = this.counts![i];
    if (!count) return undefined;
    const flags = this.flags![i];
    const sum = resolveFloatFold({
      floatWidth: this.width,
      floatTotal: this.totals![i],
      floatNaN: !!(flags & 1),
      floatPosInf: !!(flags & 2),
      floatNegInf: !!(flags & 4),
    });
    if (!avg) return sum;
    const value = sum / count;
    return this.width === "f32" ? Math.fround(value) : value;
  }
}
