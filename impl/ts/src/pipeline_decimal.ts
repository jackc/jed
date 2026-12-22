// Fixed-scale, nullable scratch slots for one row of an inline chain.
// Operation order is projection order. Aliases forward the same slot.
import type { ColType } from "./catalog.ts";
import { COSTS, MEMORY_DECIMAL_GROUP } from "./costs.ts";
import { Decimal } from "./decimal.ts";
import { operatorCost } from "./eval.ts";
import type { RExpr } from "./executor.ts";
import { NULL_INTEGER } from "./integer_pipeline.ts";
import { colAtNow, colNumSlot, type PNode, type Span, storedIndex, storedLeaf } from "./pmap.ts";
import type { BatchWork } from "./typed_chain.ts";
import { isDecimal, isInteger } from "./types.ts";

export type DecimalSlot = { scale: number; value: bigint | null };
export type DecimalOp = (node: PNode, i: number) => boolean;
type Coefficient = bigint | null | undefined;

// Keep every speculative operation bounded, including repeated squaring
// through aliases. A wider result resumes in the ordinary evaluator.
const limit = 10n ** 76n;
function coefficient(d: Decimal): Coefficient {
  if (d.limbs.length > 19) return undefined;
  let n = 0n;
  for (let i = d.limbs.length - 1; i >= 0; i--) n = n * 10000n + BigInt(d.limbs[i]!);
  return d.neg ? -n : n;
}

function stored(c: number, scale: number, width: number) {
  const factor = 10n ** BigInt(Math.max(0, -scale));
  const bias = width ? 1n << BigInt(width * 8 - 1) : 0n;
  const empty = new Uint8Array(0);
  const span: Span = { buf: empty, start: 0, end: 0 };
  return (node: PNode, i: number): Coefficient => {
    const n = colNumSlot(node, i, c);
    if (n === NULL_INTEGER) return null;
    if (Number.isSafeInteger(n)) return BigInt(n);
    const leaf = storedLeaf(node, i);
    if (leaf && width) {
      if (!leaf.span(storedIndex(node, i), c, span)) return null;
      let x = 0n;
      for (let j = span.start; j < span.end; j++) x = (x << 8n) | BigInt(span.buf[j]!);
      span.buf = empty;
      return (x - bias) * factor;
    }
    const v = colAtNow(node, i, c);
    if (v?.kind === "null") return null;
    if (v?.kind === "int") return v.int;
    return v?.kind === "decimal" ? coefficient(v.dec) : undefined;
  };
}

function digits(x: bigint) {
  return x === 0n ? 0 : (x < 0n ? -x : x).toString().length;
}
function groups(d: number) {
  return Math.max(1, (d + 3) >> 2);
}

function column(
  c: number,
  types: ColType[],
  ints: (Float64Array | undefined)[] | undefined,
  prior: (DecimalSlot | undefined)[],
  ops: DecimalOp[],
): DecimalSlot | null {
  if (ints) {
    if (prior[c]) return prior[c];
    const col = ints[c];
    if (!col) return null;
    const slot: DecimalSlot = { scale: 0, value: null };
    ops.push((_, i) => {
      const v = col[i]!;
      slot.value = v === NULL_INTEGER ? null : BigInt(v);
      return true;
    });
    return slot;
  }
  const t = types[c];
  if (t?.kind !== "scalar" || t.host || (!t.fixedDec && !isInteger(t.scalar))) return null;
  const scale = t.fixedDec?.scale ?? 0;
  if (scale < -38 || scale > 76) return null;
  const read = stored(c, scale, t.fixedDec?.width ?? 0);
  const slot: DecimalSlot = { scale: Math.max(0, scale), value: null };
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
type Binding = { id: number; slot: DecimalSlot; unit: bigint };
export class DecimalBindings {
  slots = new Map<string, Binding>();
  base = 0n;

  intern(key: string, slot: DecimalSlot): Binding {
    const binding = { id: this.slots.size, slot, unit: COSTS.decimalWork };
    this.slots.set(key, binding);
    return binding;
  }
}

export function bindDecimal(
  expr: RExpr,
  types: ColType[],
  ints: (Float64Array | undefined)[] | undefined,
  prior: (DecimalSlot | undefined)[],
  ops: DecimalOp[],
  work: BatchWork,
  stage: DecimalBindings,
): Binding | null {
  if (expr.kind === "constInt" || expr.kind === "constDecimal") {
    const scale = expr.kind === "constInt" ? 0 : expr.value.scale;
    const value = expr.kind === "constInt" ? expr.value : coefficient(expr.value);
    if (value === undefined || scale > 76) return null;
    const key = `${expr.kind}:${scale}:${value}`;
    return stage.slots.get(key) ?? stage.intern(key, { scale, value });
  }
  if (expr.kind === "column") {
    const key = `column:${expr.index}`;
    const prev = stage.slots.get(key);
    if (prev) return prev;
    const slot = column(expr.index, types, ints, prior, ops);
    return slot && stage.intern(key, slot);
  }
  if (expr.kind !== "arith" || expr.kreg || !isDecimal(expr.result)) return null;
  const op = expr.op;
  if (op !== "add" && op !== "sub" && op !== "mul") return null;
  const left = bindDecimal(expr.lhs, types, ints, prior, ops, work, stage);
  const right = bindDecimal(expr.rhs, types, ints, prior, ops, work, stage);
  if (!left || !right) return null;
  stage.base += operatorCost(op);
  const key = `${op}:${left.id}:${right.id}`;
  const prev = stage.slots.get(key);
  if (prev) {
    prev.unit += COSTS.decimalWork;
    return prev;
  }
  const a = left.slot,
    b = right.slot;
  const scale = op === "mul" ? a.scale + b.scale : Math.max(a.scale, b.scale);
  if (scale > 76) return null;
  const slot: DecimalSlot = { scale, value: null };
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
    const w =
      op === "mul"
        ? groups(digits(x)) * groups(digits(y))
        : groups(Math.max(digits(x) + da, digits(y) + db));
    work.units += BigInt(w - 1) * binding.unit;
    const v = op === "mul" ? x * y : op === "add" ? x * fx + y * fy : x * fx - y * fy;
    if (v <= -limit || v >= limit) return false;
    slot.value = v;
    return true;
  });
  return binding;
}

// Reuse the transition for every logical SUM/AVG on the same slot.
export class DecimalTotal {
  sum = 0n;
  count = 0n;
  size = 0;
  change = 0;
  charge = 0n;
  readonly scale: number;
  constructor(scale: number) {
    this.scale = scale;
  }

  add(x: bigint) {
    const before = this.count === 0n ? groups(this.scale) : this.size;
    this.charge = BigInt(Math.max(before, groups(digits(x))) - 1) * COSTS.decimalWork;
    this.sum += x;
    this.count++;
    const size = (digits(this.sum) + 3) >> 2;
    this.change = (size - this.size) * MEMORY_DECIMAL_GROUP;
    this.size = size;
  }

  finish(avg: boolean): Decimal | null {
    if (this.count === 0n) return null;
    const d = Decimal.fromBigInt(this.sum);
    const total = Decimal.fromParts(d.neg, this.scale, d.limbs);
    return avg ? total.div(Decimal.fromBigInt(this.count)) : total.checkCap();
  }
}
