// Text aliases point to one mutable view per source column. Only owned
// winners and decoded output strings may outlive the current leaf.
import { COSTS } from "./costs.ts";
import { operatorCost } from "./eval.ts";
import type { RExpr } from "./executor.ts";
import { TAG_INLINE_BARE } from "./leaf_compact.ts";
import { type PackedLeaf, type PNode, storedLeaf, storedIndex, type Span } from "./pmap.ts";
import type { BatchWork } from "./typed_chain.ts";
import { utf8CodePoints } from "./span_filter.ts";
import type { Value } from "./value.ts";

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
    if (p) return this.borrow(p, storedIndex(node, i)) && (this.missing || this.validate());
    const v = node.vals[i]![this.col]!;
    this.missing = v.kind === "null";
    if (this.missing) return true;
    if (v.kind !== "text") return false;
    this.buf = encoder.encode(v.text);
    this.start = 0;
    this.end = this.buf.length;
    return this.validate();
  }

  borrow(p: PackedLeaf, i: number): boolean {
    this.missing = !p.span(i, this.col, this);
    if (this.missing) return true;
    if (this.start >= this.end || this.buf[this.start] !== TAG_INLINE_BARE) return false;
    this.start++;
    return true;
  }

  validate(): boolean {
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

// The resolver has normalized ESCAPE. Only unescaped trailing percent
// signs are wildcards here. Leave all other patterns to the matcher.
function likePrefix(pattern: string): string | null {
  let prefix = "";
  let escaped = false;
  let suffix = false;
  for (const ch of pattern) {
    if (escaped) escaped = false;
    else if (ch === "%") {
      suffix = true;
      continue;
    } else if (suffix || ch === "_") return null;
    else if (ch === "\\") {
      escaped = true;
      continue;
    }
    prefix += ch;
  }
  return suffix ? prefix : null;
}

// Compare validated UTF-8 in place. Width is the character count used for
// varlen_compare, zero for operations with only a flat operator charge.
export function bindTextTest(e: RExpr, params: Value[]) {
  if (e.kind === "isNull" && e.operand.kind === "column") {
    return {
      col: e.operand.index,
      unit: COSTS.operatorEval,
      width: 0,
      test: (x: TextSlot) => Number(x.missing !== e.negated),
    };
  }
  if (e.kind !== "compare" && e.kind !== "like") return null;
  if (e.kind === "compare" && e.collation !== null) return null;
  const flip = e.kind === "compare" && e.rhs.kind === "column";
  const col = flip ? e.rhs : e.lhs;
  if (col.kind !== "column") return null;
  const k = flip ? e.lhs : e.rhs;
  const arg = k.kind === "param" ? params[k.index] : undefined;
  const unit = e.kind === "like" ? COSTS.operatorEval : operatorCost(e.op);
  if (k.kind === "constNull" || arg?.kind === "null")
    return { col: col.index, unit, width: 0, test: () => 2 };
  const pattern = k.kind === "constText" ? k.value : arg?.kind === "text" ? arg.text : undefined;
  // Bound the scratch space for converting a host parameter to UTF-8.
  if (pattern === undefined || pattern.length > 0xffff) return null;
  if (e.kind === "like") {
    if (e.insensitive) return null;
    const prefix = likePrefix(pattern);
    if (prefix === null) return null;
    const bytes = encoder.encode(prefix);
    return {
      col: col.index,
      unit,
      width: 0,
      test: (x: TextSlot) => (x.missing ? 2 : Number((x.compare(bytes, true) === 0) !== e.negated)),
    };
  }
  const bytes = encoder.encode(pattern);
  const width = utf8CodePoints(bytes, 0, bytes.length);
  const op = e.op;
  const test = (x: TextSlot) => {
    if (x.missing) return 2;
    const d = flip ? -x.compare(bytes) : x.compare(bytes);
    switch (op) {
      case "eq":
        return Number(d === 0);
      case "ne":
        return Number(d !== 0);
      case "lt":
        return Number(d < 0);
      case "le":
        return Number(d <= 0);
      case "gt":
        return Number(d > 0);
      case "ge":
        return Number(d >= 0);
      default:
        throw new Error("unexpected text comparison");
    }
  };
  return { col: col.index, unit, width, test };
}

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
  const cmp = bindTextTest(expr, []);
  const lane = cmp && text[cmp.col];
  if (cmp && lane) {
    return () => {
      work.units += cmp.unit;
      if (!lane.missing) chargeText(work, lane.points, cmp.width);
      return cmp.test(lane) === 1;
    };
  }
  return numeric(expr);
}
