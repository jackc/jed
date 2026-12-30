// Fixed-scale, nullable scratch slots for one row of an inline chain.
// Operation order is projection order. Aliases forward the same slot.
import { MEMORY_DECIMAL_GROUP } from "./costs.ts";
import { Decimal, safeIntegerGroups } from "./decimal.ts";
import { operatorCost } from "./eval.ts";
import type { RExpr } from "./executor.ts";
import {
  integerColumn,
  type IntegerInputs,
  type IntegerReader,
  NULL_INTEGER,
} from "./integer_pipeline.ts";
import { colAtNow, colNumSlot, type PNode, type Span, storedIndex, storedLeaf } from "./pmap.ts";
import type { Check } from "./pipeline_text.ts";
import type { BatchWork } from "./typed_chain.ts";
import { isDecimal } from "./types.ts";

// mulGroups caches the operand work for a known safe coefficient.
// Zero means compute it from the exact bigint when multiplication needs it.
export type DecimalSlot = { scale: number; value: bigint | null; mulGroups: number };
export type DecimalOp = (node: PNode, i: number) => boolean;
type Coefficient = bigint | null | undefined;

// Keep every speculative operation bounded, including repeated squaring
// through aliases. A wider result resumes in the ordinary evaluator.
const maxGroups = 19;
const maxScale = 4 * maxGroups;
// Scale alignment can double the bounded coefficient width. A running
// total grows by at most the digits in its safe integer count.
const groupLimits = Array.from({ length: 2 * maxGroups + 1 }, (_, i) => 10000n ** BigInt(i));
const limit = groupLimits[maxGroups]!;

function coefficient(d: Decimal): Coefficient {
  if (d.limbs.length > maxGroups) return undefined;
  const small = d.unscaledNumber();
  if (Number.isSafeInteger(small)) return BigInt(small);
  let n = 0n;
  // Combine twelve digits at a time, including interior zero limbs.
  for (let i = Math.floor((d.limbs.length - 1) / 3) * 3; i >= 0; i -= 3) {
    const chunk = (d.limbs[i + 2] ?? 0) * 100_000_000 + (d.limbs[i + 1] ?? 0) * 10000 + d.limbs[i]!;
    n = n * 1_000_000_000_000n + BigInt(chunk);
  }
  return d.neg ? -n : n;
}

function stored(
  slot: DecimalSlot,
  c: number,
  scale: number,
  width: number,
  shared?: IntegerReader,
) {
  const factor = 10n ** BigInt(Math.max(0, -scale));
  const bias = width ? 1n << BigInt(width * 8 - 1) : 0n;
  const empty = new Uint8Array(0);
  const span: Span = { buf: empty, start: 0, end: 0 };
  // Reuse views for packed slots without pinning a page after eviction.
  const views = new WeakMap<Uint8Array, DataView>();
  return (node: PNode, i: number): Coefficient => {
    const n = shared ? shared(node, i) : colNumSlot(node, i, c);
    if (Number.isSafeInteger(n)) {
      // A safe integer has at most 16 digits. Count work before
      // conversion, including the one group charged for zero.
      const m = Math.abs(n);
      slot.mulGroups = m < 1e8 ? (m < 1e4 ? 1 : 2) : m < 1e12 ? 3 : 4;
      return BigInt(n);
    }
    slot.mulGroups = 0;
    if (n === NULL_INTEGER) return null;
    const leaf = storedLeaf(node, i);
    if (leaf && width) {
      if (!leaf.span(storedIndex(node, i), c, span)) return null;
      const buf = span.buf;
      span.buf = empty;
      if (span.end - span.start !== width) return undefined;
      // Packed coefficients are big-endian with the top sign bit flipped.
      let view = views.get(buf);
      if (!view) {
        view = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
        if (buf === leaf.payload) views.set(buf, view);
      }
      const at = span.start;
      let raw: bigint;
      if (width === 16) raw = (view.getBigUint64(at) << 64n) | view.getBigUint64(at + 8);
      else if (width === 8) raw = view.getBigUint64(at);
      else raw = BigInt(width === 4 ? view.getUint32(at) : view.getUint16(at));
      const x = raw - bias;
      return scale < 0 ? x * factor : x;
    }
    const v = colAtNow(node, i, c);
    if (v?.kind === "null") return null;
    if (v?.kind === "int" || v?.kind === "host") return v.int;
    return v?.kind === "decimal" ? coefficient(v.dec) : undefined;
  };
}

// A sealed column stores the exact same normalized coefficient and
// display scale as a projected decimal, including negative typmod scales.
export function fixedInput(c: number, scale: number, width: number) {
  if (scale < -38 || scale > maxScale) return null;
  const slot: DecimalSlot = { scale: Math.max(0, scale), value: null, mulGroups: 0 };
  return { scale: slot.scale, read: stored(slot, c, scale, width) };
}

// Count base-10000 groups directly for common coefficients. Zero has
// no payload, but arithmetic always charges for at least one group.
export function decimalPayload(x: bigint | undefined): number {
  return x === undefined ? 0 : sizeOf(x) * MEMORY_DECIMAL_GROUP;
}

function sizeOf(x: bigint): number {
  if (x === 0n) return 0;
  const m = x < 0n ? -x : x;
  if (m < groupLimits[4]!) {
    if (m < groupLimits[2]!) return m < groupLimits[1]! ? 1 : 2;
    return m < groupLimits[3]! ? 3 : 4;
  }
  if (m < groupLimits[5]!) return 5;
  if (m < groupLimits[6]!) return 6;
  let lo = 7,
    hi = groupLimits.length;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (m < groupLimits[mid]!) hi = mid;
    else lo = mid + 1;
  }
  return lo;
}

// A zero still owes the alignment shift in the logical digit count.
function alignedWork(lhs: bigint, da: number, rhs: bigint, db: number): number {
  return Math.max(
    1,
    lhs === 0n ? (da + 3) >> 2 : sizeOf(lhs),
    rhs === 0n ? (db + 3) >> 2 : sizeOf(rhs),
  );
}

function column(
  c: number,
  inputs: IntegerInputs,
  ints: (Float64Array | undefined)[] | undefined,
  prior: (DecimalSlot | undefined)[],
  ops: DecimalOp[],
): DecimalSlot | null {
  if (ints) {
    if (prior[c]) return prior[c];
    const col = ints[c];
    if (!col) return null;
    const slot: DecimalSlot = { scale: 0, value: null, mulGroups: 0 };
    ops.push((_, i) => {
      const v = col[i]!;
      slot.value = v === NULL_INTEGER ? null : BigInt(v);
      return true;
    });
    return slot;
  }
  const t = inputs.types[c];
  if (t?.kind !== "scalar" || (t.fixedDec ? t.host : !integerColumn(t))) return null;
  const scale = t.fixedDec?.scale ?? 0;
  if (scale < -38 || scale > maxScale) return null;
  // Keep the exact value read for integers outside the safe range.
  const shared = !t.fixedDec && inputs.repeated(c) ? inputs.column(c) : undefined;
  const slot: DecimalSlot = { scale: Math.max(0, scale), value: null, mulGroups: 0 };
  const read = stored(slot, c, scale, t.fixedDec?.width ?? 0, shared);
  ops.push((node, i) => {
    const v = read(node, i);
    if (v === undefined) return false;
    slot.value = v;
    return true;
  });
  return slot;
}

// The IDs refer only to this stage. Children are bound on every visit so
// nested operators also retain the cost of each logical occurrence.
type Binding = { id: number; slot: DecimalSlot; uses: number };
export class DecimalBindings {
  slots = new Map<string, Binding>();
  base = 0n;

  intern(key: string, slot: DecimalSlot): Binding {
    const binding = { id: this.slots.size, slot, uses: 1 };
    this.slots.set(key, binding);
    return binding;
  }
}

// Bind both operands together, but keep each predicate's operations
// local so a short-circuit or a skipped projection does no extra work.
export function decimalComparison(
  expr: RExpr,
  inputs: IntegerInputs,
  ints: (Float64Array | undefined)[] | undefined,
  prior: (DecimalSlot | undefined)[],
  work: BatchWork,
): Check | null {
  if (expr.kind !== "compare" || expr.collation !== null) return null;
  const decimal = (e: RExpr) => {
    if (e.kind === "column") {
      if (ints) return !!prior[e.index];
      const t = inputs.types[e.index];
      return t?.kind === "scalar" && !!t.fixedDec;
    }
    return e.kind === "constDecimal" || (e.kind === "arith" && isDecimal(e.result));
  };
  if (!decimal(expr.lhs) && !decimal(expr.rhs)) return null;
  const bindings = new DecimalBindings();
  const ops: DecimalOp[] = [];
  const a = bindDecimal(expr.lhs, inputs, ints, prior, ops, work, bindings)?.slot;
  const b = bindDecimal(expr.rhs, inputs, ints, prior, ops, work, bindings)?.slot;
  if (!a || !b) return null;
  const op = expr.op;
  const base = bindings.base + operatorCost(op);
  const scale = Math.max(a.scale, b.scale);
  const da = scale - a.scale,
    db = scale - b.scale;
  const fx = 10n ** BigInt(da),
    fy = 10n ** BigInt(db);
  return (node, i) => {
    work.units += base;
    for (let n = 0; n < ops.length; n++) if (!ops[n]!(node!, i)) return null;
    if (a.value === null || b.value === null) return false;
    const x = da ? a.value * fx : a.value;
    const y = db ? b.value * fy : b.value;
    work.decimal += alignedWork(x, da, y, db) - 1;
    switch (op) {
      case "eq":
        return x === y;
      case "ne":
        return x !== y;
      case "lt":
        return x < y;
      case "le":
        return x <= y;
      case "gt":
        return x > y;
      case "ge":
        return x >= y;
      default:
        throw new Error("unexpected decimal comparison");
    }
  };
}

export function bindDecimal(
  expr: RExpr,
  inputs: IntegerInputs,
  ints: (Float64Array | undefined)[] | undefined,
  prior: (DecimalSlot | undefined)[],
  ops: DecimalOp[],
  work: BatchWork,
  stage: DecimalBindings,
): Binding | null {
  if (expr.kind === "constInt" || expr.kind === "constDecimal") {
    const scale = expr.kind === "constInt" ? 0 : expr.value.scale;
    const value = expr.kind === "constInt" ? expr.value : coefficient(expr.value);
    if (value === undefined || scale > maxScale) return null;
    const key = `${expr.kind}:${scale}:${value}`;
    return stage.slots.get(key) ?? stage.intern(key, { scale, value, mulGroups: 0 });
  }
  if (expr.kind === "column") {
    const key = `column:${expr.index}`;
    const prev = stage.slots.get(key);
    if (prev) return prev;
    const slot = column(expr.index, inputs, ints, prior, ops);
    return slot && stage.intern(key, slot);
  }
  if (expr.kind !== "arith" || expr.kreg?.usesHostTypes || !isDecimal(expr.result)) return null;
  const op = expr.op;
  if (op !== "add" && op !== "sub" && op !== "mul") return null;
  const left = bindDecimal(expr.lhs, inputs, ints, prior, ops, work, stage);
  const right = bindDecimal(expr.rhs, inputs, ints, prior, ops, work, stage);
  if (!left || !right) return null;
  stage.base += operatorCost(op);
  const key = `${op}:${left.id}:${right.id}`;
  const prev = stage.slots.get(key);
  if (prev) {
    prev.uses++;
    return prev;
  }
  const a = left.slot,
    b = right.slot;
  const scale = op === "mul" ? a.scale + b.scale : Math.max(a.scale, b.scale);
  if (scale > maxScale) return null;
  const slot: DecimalSlot = { scale, value: null, mulGroups: 0 };
  const binding = stage.intern(key, slot);
  const da = scale - a.scale,
    db = scale - b.scale;
  const fx = op === "mul" ? 1n : 10n ** BigInt(da);
  const fy = op === "mul" ? 1n : 10n ** BigInt(db);
  ops.push(() => {
    const x = a.value,
      y = b.value;
    if (x === null || y === null) {
      slot.value = null;
      return true;
    }
    let w: number, v: bigint;
    if (op === "mul") {
      w = (a.mulGroups || Math.max(1, sizeOf(x))) * (b.mulGroups || Math.max(1, sizeOf(y)));
      v = x * y;
    } else {
      const lhs = da ? x * fx : x;
      const rhs = db ? y * fy : y;
      w = alignedWork(lhs, da, rhs, db);
      v = op === "add" ? lhs + rhs : lhs - rhs;
    }
    work.decimal += (w - 1) * binding.uses;
    // Aligned addition grows by at most one group. A product of
    // m and n groups needs at most m+n <= m*n+1 groups (m,n >= 1).
    // Either result fits without a bigint comparison if w+1 fits.
    if (w >= maxGroups && (v <= -limit || v >= limit)) return false;
    slot.value = v;
    return true;
  });
  return binding;
}

// One set of columns per distinct SUM/AVG input. Only the current
// transition is needed by the other aggregates sharing this slot.
export class DecimalTotals {
  private sums: bigint[] = [];
  // Exact integer prefixes stay in native arrays until widening to
  // bigint. Row and batch execution may alternate between leaves.
  private small?: Float64Array;
  private counts = new Float64Array(0);
  private sizes = new Uint8Array(0);
  change = 0;
  work = 0;
  private last = -1;
  private finalized?: Decimal;
  readonly scale: number;
  constructor(scale: number) {
    this.scale = scale;
  }

  grow(capacity: number) {
    const counts = new Float64Array(capacity);
    const sizes = new Uint8Array(capacity);
    counts.set(this.counts);
    sizes.set(this.sizes);
    this.counts = counts;
    this.sizes = sizes;
    this.sums.length = capacity;
    if (this.small) {
      const small = new Float64Array(capacity);
      small.set(this.small);
      this.small = small;
    }
  }

  addInteger(i: number, x: number) {
    this.small ??= new Float64Array(this.counts.length);
    const small = this.small;
    const count = this.counts[i]!;
    if (this.sums[i] !== undefined) return this.add(i, BigInt(x));
    const sum = small[i]! + x;
    if (!Number.isSafeInteger(sum)) return this.add(i, BigInt(x));
    const old = this.sizes[i]!;
    const size = safeIntegerGroups(sum);
    this.work = Math.max(1, old, safeIntegerGroups(x)) - 1;
    this.change = (size - old) * MEMORY_DECIMAL_GROUP;
    this.counts[i] = count + 1;
    this.sizes[i] = size;
    small[i] = sum;
    return Number.isSafeInteger(count + 1);
  }

  add(i: number, x: bigint) {
    const count = this.counts[i]!;
    const old = this.sizes[i]!;
    const prev = this.sums[i] ?? BigInt(this.small?.[i] ?? 0);
    const sum = count === 0 ? x : prev + x;
    // With like signs and no carry, the old width covers the input
    // and the result. A zero total has no groups to reuse.
    let size: number;
    if (
      old &&
      (prev > 0n ? x >= 0n && sum < groupLimits[old]! : x <= 0n && sum > -groupLimits[old]!)
    ) {
      this.work = old - 1;
      size = old;
    } else {
      const before = count === 0 ? (this.scale + 3) >> 2 : old;
      const groups = sizeOf(x);
      this.work = Math.max(1, before, groups) - 1;
      size = count === 0 ? groups : sizeOf(sum);
    }
    this.change = (size - old) * MEMORY_DECIMAL_GROUP;
    this.sums[i] = sum;
    this.sizes[i] = size;
    this.counts[i] = count + 1;
    return Number.isSafeInteger(count + 1);
  }

  finish(i: number, avg: boolean): Decimal | null {
    const count = this.counts[i]!;
    if (count === 0) return null;
    if (this.last !== i) {
      this.finalized = Decimal.fromCoefficient(this.sums[i] ?? BigInt(this.small![i]!), this.scale);
      this.last = i;
    }
    return avg
      ? this.finalized!.div(Decimal.fromUnscaledNumber(count, 0))
      : this.finalized!.checkCap();
  }
}
