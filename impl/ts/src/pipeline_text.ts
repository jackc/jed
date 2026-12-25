// Text aliases point to one mutable view per source column. Only owned
// winners and decoded output strings may outlive the current leaf.
import { COSTS } from "./costs.ts";
import { operatorCost } from "./eval.ts";
import type { RExpr } from "./executor.ts";
import { TAG_INLINE_BARE } from "./leaf_compact.ts";
import { type PNode, storedLeaf, storedIndex, type Span } from "./pmap.ts";
import type { BatchWork } from "./typed_chain.ts";
import { utf8CodePoints } from "./span_filter.ts";

const encoder = new TextEncoder();
const decoder = new TextDecoder("utf-8", { ignoreBOM: true });
const empty = new Uint8Array(0);

export class TextSlot implements Span {
  buf: Uint8Array = empty;
  start = 0;
  end = 0;
  points = 0;
  missing = true;
  readonly col: number;

  constructor(col: number) {
    this.col = col;
  }

  release(): void {
    this.buf = empty;
  }

  read(node: PNode, i: number): boolean {
    const p = storedLeaf(node, i);
    if (p) {
      this.missing = !p.span(storedIndex(node, i), this.col, this);
      if (this.missing) return true;
      if (this.buf[this.start] !== TAG_INLINE_BARE) return false;
      this.start++;
    } else {
      const v = node.vals[i]![this.col]!;
      this.missing = v.kind === "null";
      if (this.missing) return true;
      if (v.kind !== "text") return false;
      this.buf = encoder.encode(v.text);
      this.start = 0;
      this.end = this.buf.length;
    }
    this.points = utf8CodePoints(this.buf, this.start, this.end);
    return this.points >= 0;
  }

  compare(other: Uint8Array, prefix = false): number {
    const n = this.end - this.start;
    const stop = Math.min(n, other.length);
    for (let i = 0; i < stop; i++) {
      const d = this.buf[this.start + i]! - other[i]!;
      if (d !== 0) return d;
    }
    return prefix && n >= other.length ? 0 : n - other.length;
  }

  decode(): string {
    return decoder.decode(this.buf.subarray(this.start, this.end));
  }

  copy(previous: Uint8Array | undefined): Uint8Array {
    const n = this.end - this.start;
    const bytes = previous?.length === n ? previous : new Uint8Array(n);
    // Short winners need no temporary subarray view.
    if (n <= 32) {
      for (let i = 0; i < n; i++) bytes[i] = this.buf[this.start + i]!;
    } else bytes.set(this.buf.subarray(this.start, this.end));
    return bytes;
  }
}

// Bind a positional substring once. Both limits are zero-based code
// point offsets. Clip before conversion to numbers so even enormous
// literal positions cannot lose precision in start + count.
export function bindSubstringKey(expr: RExpr, text: (TextSlot | undefined)[]) {
  if (expr.kind !== "scalarFunc" || expr.func !== "substr") return null;
  const [column, start, count] = expr.args;
  if (
    column?.kind !== "column" ||
    start?.kind !== "constInt" ||
    (count && (count.kind !== "constInt" || count.value < 0n))
  )
    return null;
  const source = text[column.index];
  if (!source) return null;
  const lo = Math.max(0, Number(start.value - 1n));
  const hi = count ? Math.max(lo, Number(start.value + count.value - 1n)) : Infinity;
  const slot = new TextSlot(source.col);
  const read = () => {
    slot.missing = source.missing;
    if (slot.missing) return true;
    const a = Math.min(source.points, lo),
      b = Math.min(source.points, hi);
    slot.buf = source.buf;
    slot.points = b - a;
    if (source.points === source.end - source.start) {
      slot.start = source.start + a;
      slot.end = source.start + b;
    } else {
      slot.start = advance(source.buf, source.start, source.end, a);
      slot.end = advance(source.buf, slot.start, source.end, b - a);
    }
    return true;
  };
  return { slot, read };
}

// TextSlot.read has already validated this UTF-8 span.
function advance(buf: Uint8Array, at: number, end: number, points: number) {
  for (let n = 0; n < points; n++) {
    at++;
    while (at < end && (buf[at]! & 0xc0) === 0x80) at++;
  }
  return at;
}

export function winnerText(bytes: Uint8Array): string {
  return decoder.decode(bytes);
}

export function chargeText(work: BatchWork, x: number, y: number) {
  const width = Math.min(x, y);
  if (width > 1) work.units += COSTS.varlenCompare * BigInt(width - 1);
}

export type Check = (node: PNode | null, i: number) => boolean | null;

// WHERE needs only TRUE versus not TRUE. Restrict AND to the top-level
// conjuncts, where UNKNOWN can skip its right side (cost.md §3).
export function bindPredicate(
  expr: RExpr,
  text: (TextSlot | undefined)[],
  work: BatchWork,
  numeric: (e: RExpr) => Check | null,
  qual = true,
  depth = 16,
): Check | null {
  if (depth === 0) return null;
  if (expr.kind === "and" || expr.kind === "or") {
    const and = expr.kind === "and";
    if (and && !qual) return null;
    const left = bindPredicate(expr.lhs, text, work, numeric, and, depth - 1);
    const right = bindPredicate(expr.rhs, text, work, numeric, and, depth - 1);
    if (!left || !right) return null;
    const unit = operatorCost(expr.kind);
    return (node, i) => {
      work.units += unit;
      const x = left(node, i);
      if (x === null || x !== and) return x;
      return right(node, i);
    };
  }
  if (expr.kind === "isNull" && expr.operand.kind === "column") {
    const lane = text[expr.operand.index];
    if (!lane) return null;
    return () => {
      work.units += COSTS.operatorEval;
      return lane.missing !== expr.negated;
    };
  }
  if (
    (expr.kind === "like" || expr.kind === "compare") &&
    expr.lhs.kind === "column" &&
    expr.rhs.kind === "constText"
  ) {
    const lane = text[expr.lhs.index];
    if (!lane) return null;
    const pattern = expr.rhs.value;
    if (expr.kind === "like") {
      if (expr.insensitive || !pattern.endsWith("%")) return null;
      const prefix = pattern.slice(0, -1);
      if (/[%_\\]/.test(prefix)) return null;
      const bytes = encoder.encode(prefix);
      return () => {
        work.units += COSTS.operatorEval;
        return !lane.missing && (lane.compare(bytes, true) === 0) !== expr.negated;
      };
    }
    if (expr.collation !== null) return null;
    const bytes = encoder.encode(pattern);
    const width = utf8CodePoints(bytes, 0, bytes.length);
    const op = expr.op;
    const unit = operatorCost(op);
    return () => {
      work.units += unit;
      if (lane.missing) return false;
      chargeText(work, lane.points, width);
      const d = lane.compare(bytes);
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
          throw new Error("unexpected text comparison");
      }
    };
  }
  return numeric(expr);
}
