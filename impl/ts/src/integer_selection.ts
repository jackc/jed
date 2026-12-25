// Fixed-width WHERE batches. Each input is decoded once, even when several
// tests share a column. Only active rows are charged for each operator.
import type { ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { operatorCost } from "./eval.ts";
import type { RExpr } from "./executor.ts";
import { integerPredicate, INTEGER_BATCH, NULL_INTEGER } from "./integer_pipeline.ts";
import { classBodyWidth } from "./layout.ts";
import type { PackedLeaf } from "./pmap.ts";
import { isInteger } from "./types.ts";
import type { Value } from "./value.ts";

type Test = NonNullable<ReturnType<typeof integerPredicate>>;
// Every comparison is a single wrapping interval of 32-bit words.
// A negative span represents an empty interval.
export function wordRange(test: Test) {
  const k = test.k;
  if (k < -0x80000000 || k > 0x7fffffff) return { start: 0, span: test.test(0) ? 0xffffffff : -1 };
  switch (test.op) {
    case "eq":
      return { start: k, span: 0 };
    case "ne":
      return { start: k + 1, span: 0xfffffffe };
    case "lt":
      return { start: -0x80000000, span: k + 0x7fffffff };
    case "le":
      return { start: -0x80000000, span: k + 0x80000000 };
    case "gt":
      return { start: k + 1, span: 0x7ffffffe - k };
    case "ge":
      return { start: k, span: 0x7fffffff - k };
    default:
      throw new Error("unexpected comparison");
  }
}

// Plain and base-plus-offset runs share the same output. Dispatch once
// per window and patch NULL slots after the contiguous decode loop.
export function decodeWindow(
  p: PackedLeaf,
  c: number,
  first: number,
  end: number,
  out: Float64Array,
) {
  const r = p.narrowRegion(c);
  if (!r) {
    // A wide integer may exceed the exact range of a JS number. The
    // reader reports NaN before any selection or accumulator is committed.
    const read = p.bindNumSlot(c);
    for (let i = first; i < end; i++) {
      const x = read ? read(i) : p.numSlot(i, c);
      if (Number.isNaN(x)) return false;
      out[i - first] = x;
    }
    return true;
  }
  const bytes = p.payload;
  const n = end - first;
  const bw = r.lazy === 0 ? r.width : r.bw;
  const at = (r.lazy === 0 ? r.body : r.offs) + bw * first;
  const base = r.lazy === 0 ? 0 : r.baseLo;
  const bias = r.width === 4 ? 0x80000000 : 0x8000;
  const mask = r.width === 4 ? -1 : 0xffff;
  switch (bw) {
    case 0:
      out.fill(base - bias, 0, n);
      break;
    case 1:
      for (let i = 0; i < n; i++) out[i] = (((base + bytes[at + i]!) & mask) >>> 0) - bias;
      break;
    case 2:
      for (let i = 0; i < n; i++) {
        const j = at + 2 * i;
        out[i] = (((base + ((bytes[j]! << 8) | bytes[j + 1]!)) & mask) >>> 0) - bias;
      }
      break;
    case 4: {
      const v = new DataView(bytes.buffer, bytes.byteOffset + at, n * 4);
      for (let i = 0; i < n; i++) out[i] = ((base + v.getUint32(i * 4)) >>> 0) - bias;
      break;
    }
    default:
      return false;
  }
  for (let j = first >> 3; j < Math.ceil(end / 8); j++) {
    let bits = bytes[r.bitmap + j]!;
    while (bits) {
      const pos = 8 * j + Math.clz32(bits & -bits) - 24;
      if (pos >= first && pos < end) out[pos - first] = NULL_INTEGER;
      bits &= bits - 1;
    }
  }
  return true;
}

// 0 = FALSE, 1 = TRUE, 2 = UNKNOWN. Inactive slots are ignored.
type Eval = (active: Uint8Array, n: number, count: number) => Uint8Array;
export function bindSelection(expr: RExpr | null, types: ColType[], params: Value[]) {
  if (!expr) return null;
  const inputs = new Map<number, Float64Array>();
  let remaining = 16;
  let cost = 0n,
    maxUnit = 0n;
  function input(c: number) {
    const t = types[c];
    if (t?.kind !== "scalar" || t.host || t.fixedDec || !isInteger(t.scalar)) return null;
    let x = inputs.get(c);
    if (!x) {
      x = new Float64Array(INTEGER_BATCH);
      inputs.set(c, x);
    }
    return x;
  }
  function comparison(e: RExpr) {
    if (e.kind !== "compare") return null;
    if (e.rhs.kind === "param") {
      const arg = params[e.rhs.index];
      if (arg?.kind !== "int") return null;
      e = { ...e, rhs: { kind: "constInt", value: arg.int } };
    }
    const test = integerPredicate(e);
    if (!test) return null;
    const xs = input(test.lhs.index);
    if (!xs) return null;
    const t = types[test.lhs.index]!;
    return { xs, test, wide: t.kind === "scalar" && classBodyWidth(t.scalar) > 4 };
  }

  // Two comparisons at the root need only their WHERE truth set.
  // Fuse them so selective predicates don't write intermediate vectors.
  function pair(e: RExpr) {
    if (e.kind !== "and" && e.kind !== "or") return null;
    if (e.lhs.kind !== "compare" || e.rhs.kind !== "compare") return null;
    const a = comparison(e.lhs),
      b = comparison(e.rhs);
    if (!a || !b || a.wide || b.wide) return null;
    const and = e.kind === "and";
    const left = wordRange(a.test),
      right = wordRange(b.test);
    const unit = operatorCost(e.kind) + a.test.cost;
    maxUnit = unit + b.test.cost;
    return (n: number, rows: Uint8Array) => {
      let kept = 0,
        reached = 0;
      for (let i = 0; i < n; i++) {
        const x = a.xs[i]!;
        let pass = x !== NULL_INTEGER && (x - left.start) >>> 0 <= left.span;
        if (pass === and) {
          reached++;
          const y = b.xs[i]!;
          pass = y !== NULL_INTEGER && (y - right.start) >>> 0 <= right.span;
        }
        rows[kept] = i;
        kept += Number(pass);
      }
      cost = unit * BigInt(n) + b.test.cost * BigInt(reached);
      return kept;
    };
  }
  function compile(e: RExpr, qual: boolean): Eval | null {
    if (--remaining < 0) return null;
    const result = new Uint8Array(INTEGER_BATCH);
    if (e.kind === "and" || e.kind === "or") {
      const and = e.kind === "and";
      const filterAnd = qual && and;
      const left = compile(e.lhs, filterAnd),
        right = compile(e.rhs, filterAnd);
      if (!left || !right) return null;
      const next = new Uint8Array(INTEGER_BATCH);
      const unit = operatorCost(e.kind);
      maxUnit += unit;
      return (active, n, count) => {
        cost += unit * BigInt(count);
        const a = left(active, n, count);
        let reached = 0;
        for (let i = 0; i < n; i++) {
          const pass = filterAnd ? a[i] === 1 : and ? a[i] !== 0 : a[i] !== 1;
          next[i] = active[i]! & Number(pass);
          reached += next[i]!;
        }
        if (!reached) return a;
        const b = right(next, n, reached);
        for (let i = 0; i < n; i++) {
          const x = a[i]!,
            y = b[i]!;
          if (!next[i]) result[i] = x;
          else if (x !== 2) result[i] = y;
          else result[i] = y === Number(!and) ? y : 2;
        }
        return result;
      };
    }
    if (e.kind === "not") {
      const operand = compile(e.operand, false);
      if (!operand) return null;
      const unit = operatorCost("not");
      maxUnit += unit;
      return (active, n, count) => {
        cost += unit * BigInt(count);
        const a = operand(active, n, count);
        for (let i = 0; i < n; i++) result[i] = a[i] === 2 ? 2 : 1 - a[i]!;
        return result;
      };
    }
    if (e.kind === "isNull" && e.operand.kind === "column") {
      const xs = input(e.operand.index);
      if (!xs) return null;
      const neg = e.negated;
      maxUnit += COSTS.operatorEval;
      return (_, n, count) => {
        cost += COSTS.operatorEval * BigInt(count);
        for (let i = 0; i < n; i++) result[i] = Number((xs[i] === NULL_INTEGER) !== neg);
        return result;
      };
    }
    const cmp = comparison(e);
    if (!cmp) return null;
    const { xs, test } = cmp;
    maxUnit += test.cost;
    if (cmp.wide) {
      return (_, n, count) => {
        cost += test.cost * BigInt(count);
        for (let i = 0; i < n; i++) {
          const x = xs[i]!;
          result[i] = x === NULL_INTEGER ? 2 : Number(test.test(x));
        }
        return result;
      };
    }
    const { start, span } = wordRange(test);
    return (_, n, count) => {
      cost += test.cost * BigInt(count);
      for (let i = 0; i < n; i++) {
        const x = xs[i]!;
        result[i] = x === NULL_INTEGER ? 2 : Number((x - start) >>> 0 <= span);
      }
      return result;
    };
  }
  const fused = pair(expr);
  const root = fused ? null : compile(expr, true);
  if (!root && !fused) return null;
  const columns = Array.from(inputs);
  const active = new Uint8Array(INTEGER_BATCH).fill(1);
  const rows = new Uint8Array(INTEGER_BATCH);
  return {
    rows,
    inputs,
    cost: 0n,
    select(p: PackedLeaf, first: number, end: number, meter: Meter) {
      const n = end - first;
      if (meter.pendingTrips(maxUnit * BigInt(n))) return -1;
      for (let i = 0; i < columns.length; i++) {
        const col = columns[i]!;
        if (!decodeWindow(p, col[0], first, end, col[1])) return -1;
      }
      if (fused) {
        const kept = fused(n, rows);
        this.cost = cost;
        return kept;
      }
      cost = 0n;
      const t = root!(active, n, n);
      let kept = 0;
      for (let i = 0; i < n; i++) {
        rows[kept] = i;
        kept += Number(t[i] === 1);
      }
      this.cost = cost;
      return kept;
    },
  };
}
