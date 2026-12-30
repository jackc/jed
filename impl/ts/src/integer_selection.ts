// Packed WHERE batches. Each input is decoded once, even when several
// tests share a column. Only active rows are charged for each operator.
import type { ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { operatorCost } from "./eval.ts";
import type { RExpr } from "./executor.ts";
import { dictionaryCodes, narrowSlot } from "./format.ts";
import {
  integerColumn,
  integerPredicate,
  INTEGER_BATCH,
  NULL_INTEGER,
} from "./integer_pipeline.ts";
import { classBodyWidth } from "./layout.ts";
import { bindTextTest, TextSlot } from "./pipeline_text.ts";
import type { PackedLeaf } from "./pmap.ts";
import { isText } from "./types.ts";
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
  meter: Meter,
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
    meter.paths?.record("decode/integer", end - first, 0);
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
  // The decoder above reads every word before patching the bitmap.
  meter.paths?.record("decode/integer", n, 0, n * bw);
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

// Keep the source window intact for another key or aggregate over the
// same column. A sparse selection only needs values at surviving positions.
export function selectedWindow(
  key: { col: number; values: Float64Array },
  packed: PackedLeaf,
  first: number,
  end: number,
  rows: Uint8Array,
  kept: number,
  meter: Meter,
) {
  const { col, values } = key;
  if (kept * 2 >= end - first && decodeWindow(packed, col, first, end, values, meter))
    return values;
  const region = packed.narrowRegion(col);
  for (let j = 0; j < kept; j++) {
    const r = rows[j]!;
    const x = region
      ? narrowSlot(region, packed.payload, first + r)
      : packed.numSlot(first + r, col);
    if (Number.isNaN(x)) return null;
    values[r] = x;
  }
  return values;
}

// Borrow spans once per column. Inspect every tag for scan charges, but
// validate UTF-8 only on the first reached test. The local dictionary
// cache is keyed by the one-byte code, with a fresh verdict per test.
class TextWindow {
  private readonly slot: TextSlot;
  private readonly starts = new Uint32Array(INTEGER_BATCH);
  private readonly ends = new Uint32Array(INTEGER_BATCH);
  private readonly points = new Int32Array(INTEGER_BATCH);
  private readonly cache = new Uint8Array(256);
  private codes = -1;

  constructor(c: number) {
    this.slot = new TextSlot(c);
  }

  read(p: PackedLeaf, first: number, end: number) {
    const { slot, starts, ends, points, cache } = this;
    const codes = dictionaryCodes(p, slot.col);
    this.codes = codes < 0 ? -1 : codes + first;
    if (codes >= 0) cache.fill(0);
    for (let i = first; i < end; i++) {
      const j = codes < 0 ? i - first : p.payload[codes + i]!;
      if (codes >= 0 && cache[j]) continue;
      if (!slot.borrow(p, i)) {
        slot.release();
        return false;
      }
      if (codes >= 0) cache[j] = 1;
      points[j] = slot.missing ? -1 : -2;
      starts[j] = slot.start;
      ends[j] = slot.end;
    }
    slot.release();
    return true;
  }

  apply(
    active: Uint8Array,
    n: number,
    bytes: Uint8Array,
    atom: NonNullable<ReturnType<typeof bindTextTest>>,
    result: Uint8Array,
  ) {
    const { slot, starts, ends, points, cache, codes } = this;
    if (codes >= 0) cache.fill(0);
    slot.buf = bytes;
    let extra = 0;
    for (let i = 0; i < n; i++) {
      if (!active[i]) continue;
      const j = codes < 0 ? i : bytes[codes + i]!;
      if (codes >= 0 && cache[j]) result[i] = cache[j]! - 1;
      else {
        slot.start = starts[j]!;
        slot.end = ends[j]!;
        slot.missing = points[j] === -1;
        if (points[j] === -2) {
          if (!slot.validate()) {
            slot.release();
            return -1;
          }
          points[j] = slot.points;
        }
        result[i] = atom.test(slot);
        if (codes >= 0) cache[j] = result[i]! + 1;
      }
      if (points[j]! > 1 && atom.width > 1) extra += Math.min(points[j]!, atom.width) - 1;
    }
    slot.release();
    return extra;
  }
}

// 0 = FALSE, 1 = TRUE, 2 = UNKNOWN. Inactive slots are ignored.
type Eval = (active: Uint8Array, n: number, count: number, bytes: Uint8Array) => Uint8Array | null;
export function bindSelection(expr: RExpr | null, types: ColType[], params: Value[]) {
  if (!expr) return null;
  const inputs = new Map<number, Float64Array>();
  const text = new Map<number, TextWindow>();
  let remaining = 16;
  let cost = 0n,
    maxUnit = 0n;
  function input(c: number) {
    if (!integerColumn(types[c])) return null;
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
      return (active, n, count, bytes) => {
        cost += unit * BigInt(count);
        const a = left(active, n, count, bytes);
        if (!a) return null;
        let reached = 0;
        for (let i = 0; i < n; i++) {
          const pass = filterAnd ? a[i] === 1 : and ? a[i] !== 0 : a[i] !== 1;
          next[i] = active[i]! & Number(pass);
          reached += next[i]!;
        }
        if (!reached) return a;
        const b = right(next, n, reached, bytes);
        if (!b) return null;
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
      return (active, n, count, bytes) => {
        cost += unit * BigInt(count);
        const a = operand(active, n, count, bytes);
        if (!a) return null;
        for (let i = 0; i < n; i++) result[i] = a[i] === 2 ? 2 : 1 - a[i]!;
        return result;
      };
    }
    const atom = bindTextTest(e, params);
    if (atom) {
      const t = types[atom.col];
      if (t?.kind === "scalar" && !t.host && isText(t.scalar)) {
        let window = text.get(atom.col);
        if (!window) {
          window = new TextWindow(atom.col);
          text.set(atom.col, window);
        }
        const { unit, width } = atom;
        maxUnit += unit + COSTS.varlenCompare * BigInt(Math.max(0, width - 1));
        return (active, n, count, bytes) => {
          const extra = window.apply(active, n, bytes, atom, result);
          if (extra < 0) return null;
          cost += unit * BigInt(count) + COSTS.varlenCompare * BigInt(extra);
          return result;
        };
      }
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
  const strings = Array.from(text.values());
  const active = new Uint8Array(INTEGER_BATCH).fill(1);
  const rows = new Uint8Array(INTEGER_BATCH);
  return {
    rows,
    inputs,
    text,
    cost: 0n,
    select(p: PackedLeaf, first: number, end: number, meter: Meter) {
      const n = end - first;
      if (meter.pendingTrips(maxUnit * BigInt(n))) return -1;
      for (let i = 0; i < columns.length; i++) {
        const col = columns[i]!;
        if (!decodeWindow(p, col[0], first, end, col[1], meter)) return -1;
      }
      for (let i = 0; i < strings.length; i++) if (!strings[i]!.read(p, first, end)) return -1;
      if (fused) {
        const kept = fused(n, rows);
        this.cost = cost;
        return kept;
      }
      cost = 0n;
      const t = root!(active, n, n, p.payload);
      if (!t) return -1;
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
