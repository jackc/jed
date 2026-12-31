// Text aliases point to one mutable view per source column. Only owned
// winners and decoded output strings may outlive the current leaf.
import { foldCase, type PropertyTable } from "./collation.ts";
import { COSTS } from "./costs.ts";
import { operatorCost } from "./eval.ts";
import { rexprIsConstant, type RExpr } from "./executor.ts";
import { bindIntegerSeries } from "./integer_groups.ts";
import { type IntegerInputs, NULL_INTEGER } from "./integer_pipeline.ts";
import { TAG_INLINE_BARE } from "./leaf_compact.ts";
import { utf8Length } from "./memsize.ts";
import { floatProjection } from "./pipeline_float.ts";
import {
  colAtNow,
  type PackedLeaf,
  type PNode,
  storedLeaf,
  storedIndex,
  type Span,
} from "./pmap.ts";
import type { BatchWork, Word } from "./typed_chain.ts";
import { utf8CodePoints } from "./utf8_text.ts";
import { isBool, isText } from "./types.ts";
import { renderFloatPg, type Value } from "./value.ts";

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

// Keep the immutable string for the grouping map. Its UTF-8 width, not
// its JS length, determines growth, hash work and payload reservations.
export type RenderedText = { value: string | null; bytes: number };
const textScratchLimit = 64 << 10;

// Bind one varying operand with any combination of fixed affixes and
// case conversions. This keeps operator charges constant even on NULL:
// the only argument strict evaluation can skip is a literal.
export function bindRenderedKey(
  expr: RExpr,
  inputs: IntegerInputs,
  slots: (Float64Array | undefined)[] | undefined,
  words: (Word | undefined)[],
  text: (TextSlot | undefined)[],
  work: BatchWork,
  property: PropertyTable | undefined,
) {
  type Read = (node: PNode | null, i: number) => boolean;
  const slot: RenderedText = { value: null, bytes: 0 };
  let cost = 0n;
  function put(value: string | null, bytes = value?.length ?? 0) {
    work.textBytes += bytes;
    slot.value = value;
    slot.bytes = bytes;
    return work.textBytes <= textScratchLimit;
  }
  function bind(e: RExpr, depth: number): Read | null {
    if (!depth) return null;
    if (e.kind === "column") {
      const t = text[e.index];
      if (!t) return null;
      return () => {
        if (t.missing) return put(null);
        const n = t.end - t.start;
        return n <= textScratchLimit - work.textBytes && put(t.decode(), n);
      };
    }
    cost += COSTS.operatorEval;
    if (e.kind === "casing" && !e.kreg?.usesHostTypes) {
      const input = bind(e.arg, depth - 1);
      if (!input) return null;
      return (node, i) => {
        if (!input(node, i)) return false;
        if (slot.value === null) return true;
        const result = foldCase(slot.value, e.upper, property);
        return put(result, utf8Length(result));
      };
    }
    if (e.kind === "scalarFunc" && e.func === "text_concat" && !e.kreg?.usesHostTypes) {
      const [a, b] = e.args;
      const prefix = a!.kind === "constText";
      const literal = prefix ? a! : b!;
      if (literal.kind !== "constText" || literal.value.length > textScratchLimit) return null;
      const input = bind(prefix ? b! : a!, depth - 1);
      if (!input) return null;
      const bytes = utf8Length(literal.value);
      const growth = !e.args.every(rexprIsConstant);
      return (node, i) => {
        if (!input(node, i)) return false;
        if (slot.value === null) return true;
        const n = bytes + slot.bytes;
        if (n > textScratchLimit - work.textBytes) return false;
        if (growth) work.units += BigInt(n) * COSTS.scalarByte;
        return put(prefix ? literal.value + slot.value : slot.value + literal.value, n);
      };
    }
    if (e.kind !== "cast" || !isText(e.target) || e.varcharLen !== null || e.to || e.kreg)
      return null;
    const source = e.operand;
    const integer = bindIntegerSeries(source, inputs, slots);
    if (integer) {
      cost += integer.cost;
      return (node, i) => {
        const x = integer.read(node, i);
        return !Number.isNaN(x) && put(x === NULL_INTEGER ? null : String(x));
      };
    }
    const float = floatProjection(source, inputs, slots ? words : undefined);
    if (float) {
      cost += float.cost;
      return (node, i) => {
        const x = float.read(node, i);
        return x !== undefined && put(x === null ? null : renderFloatPg(x, float.width === "f32"));
      };
    }
    if (!slots && source.kind === "column") {
      const t = inputs.types[source.index];
      if (t?.kind === "scalar" && !t.host && isBool(t.scalar)) {
        return (node, i) => {
          const v = colAtNow(node!, i, source.index);
          return v?.kind === "null" ? put(null) : v?.kind === "bool" && put(String(v.value));
        };
      }
    }
    return null;
  }
  const read = bind(expr, 8);
  return read && { read, slot, cost };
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
    // A validated UTF-8 span contains this literal iff its encoding
    // occurs byte-for-byte. Bound the needle to cap the work per byte.
    if (pattern.startsWith("%") && pattern.endsWith("%") && pattern.length > 2) {
      const literal = pattern.slice(1, -1);
      if (!/[%_\\]/.test(literal)) {
        const bytes = encoder.encode(literal);
        if (bytes.length > 64) return null;
        return {
          col: col.index,
          unit,
          width: 0,
          test(x: TextSlot) {
            if (x.missing) return 2;
            const last = x.end - bytes.length;
            for (let i = x.start; i <= last; i++) {
              if (x.buf[i] !== bytes[0]) continue;
              let j = 1;
              while (j < bytes.length && x.buf[i + j] === bytes[j]) j++;
              if (j === bytes.length) return Number(!e.negated);
            }
            return Number(e.negated);
          },
        };
      }
    }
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
  if (expr.kind === "inList") {
    // IN owns a left-deep OR. Charge the spine first and stop at
    // the first TRUE. Keep the ordered window's predicate work bounded.
    if (expr.operands.length > 16) return null;
    const terms: Check[] = [];
    for (const e of expr.operands) {
      const test = bindPredicate(e, text, work, numeric, false, depth - 1);
      if (!test) return null;
      terms.push(test);
    }
    const unit = BigInt(terms.length - 1) * operatorCost("or");
    return (node, i) => {
      work.units += unit;
      for (const term of terms) {
        const pass = term(node, i);
        if (pass !== false) return pass;
      }
      return false;
    };
  }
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
