import { arrayTraversal } from "./eval_ops.ts";
import { runSync, type Steps } from "./execution.ts";
// Encoded-span predicates for the columnar lanes (spec/design/packed-leaf.md §11 Track A4).
//
// A columnar lane (aggColumnar / projectColumnar) evaluates its WHERE per stored record while it walks
// the tree. compileSpanPred turns the predicate into a tree that mirrors evalFilter exactly — each AND
// node keeps its guard + `and` charge on entry and its left-then-right short-circuit — whose leaves are
// either a span atom, evaluated on the leaf page's stored bytes without building a value, or a generic
// predicate evaluated by the ordinary evaluator over a reusable scratch row. An atom charges exactly
// what the evaluator charges for its subtree, and whenever its column's bytes are not available in
// place (a Decoded leaf, an out-of-line or compressed value, a body that is not exactly well-formed) it
// evaluates through the ordinary evaluator instead — so results, charges, and errors are the
// evaluator's by construction. Mirrors impl/rust/src/executor/span_filter.rs.

import type { ColType } from "./catalog.ts";
import { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import {
  type EvalResult,
  evalExpr,
  evalExprMaybeSteps,
  evalExprSteps,
  evalFilterMaybeSteps,
  evalFilterSteps,
  isPendingEval,
  operatorCost,
  storedLength,
  synchronousEvalEnv,
} from "./eval.ts";
import { kregOf } from "./engine_kernel.ts";
import {
  INTEGER_BATCH,
  IntegerInputs,
  integerColumn,
  integerComparison,
  integerConstant,
  integerPairTest,
  integerTest,
  NULL_INTEGER,
} from "./integer_pipeline.ts";
import { decimalComparison, type DecimalSlot } from "./pipeline_decimal.ts";
import { decodeWindow } from "./integer_selection.ts";
import type { ProjectedColumns } from "./integer_window.ts";
import { flipCompare } from "./operator_facts.ts";
import {
  type AggSpec,
  collectTouched,
  type EvalEnv,
  hasCorrelatedSubquery,
  type RExpr,
  simpleIntegerOperand,
} from "./executor.ts";
import {
  encodeValue,
  fixedValueWidth,
  resolveUnfetchedSelfSteps,
  varbytesEnd,
  varbytesStart,
} from "./format.ts";
import {
  type ArrayOpKind,
  colAt,
  colAtNow,
  type PackedLeaf,
  type PNode,
  type Span,
  storedIndex,
  storedLeaf,
} from "./pmap.ts";
import type { Row } from "./storage.ts";
import { utf8CodePoints } from "./utf8_text.ts";
import { classBodyWidth, classInteger, isClass, usesClassEquality } from "./layout.ts";
import { inRange, isVarbytesCarrier, isInteger, isText } from "./types.ts";
import { isByteaValue } from "./host_type.ts";
import { intValue, isTrue, nullValue, type Value } from "./value.ts";
import { Decimal, safeDigitCount } from "./decimal.ts";

const UTF8 = new TextEncoder();

// ScratchRow is the row a lane feeds the ordinary evaluator: column c holds record i's value
// or deferred reference after ensure; a predicate is evaluated only after every column it
// reads was filled. A stamp per column makes a fill happen at most once per record however many
// predicates read the column.
export class ScratchRow {
  readonly vals: Row;
  private readonly stamp: number[];
  readonly metadata?: boolean[];
  private generation = 1;
  // A read straight from storage needs no scratch tuple. Execution
  // diagnostics count only records that actually fill a scratch slot.
  filled = false;

  constructor(width: number, metadata?: boolean[]) {
    this.metadata = metadata;
    this.vals = new Array(width).fill(nullValue());
    this.vals.resolveInPlace = true;
    this.stamp = new Array(width).fill(0);
  }

  // nextRecord starts a new record: every column's fill becomes stale.
  nextRecord(): void {
    this.generation++;
    this.filled = false;
  }

  // fill reads every column in cols into the scratch row for the current record. An inline value is
  // decoded straight from its page (packed-leaf.md §11 Track A5); an out-of-line or compressed one
  // stays deferred — the evaluator resolves it on touch.
  fill(n: PNode, i: number, cols: number[]): void {
    if (cols.length) this.filled = true;
    for (const c of cols) {
      this.vals[c] = this.metadata?.[c] ? colAt(n, i, c) : (colAtNow(n, i, c) ?? colAt(n, i, c));
      this.stamp[c] = this.generation;
    }
  }

  // Keep metadata-only inputs deferred, including inline string spans.
  // A subsequent body read still goes through readSteps or evalExprSteps.
  ensure(n: PNode, i: number, c: number): void {
    return runSync(this.ensureSteps(n, i, c));
  }

  *ensureSteps(n: PNode, i: number, c: number): Steps<void> {
    if (this.stamp[c] === this.generation) return;
    this.vals[c] = this.metadata?.[c]
      ? colAt(n, i, c)
      : (colAtNow(n, i, c) ?? (yield* readLeafColumnSteps(n, i, c)));
    this.filled = true;
    this.stamp[c] = this.generation;
  }

  // ensureNow is ensure when it needs no stepping: false for an out-of-line or compressed value,
  // which the caller resolves through ensureSteps.
  ensureNow(n: PNode, i: number, c: number): boolean {
    if (this.stamp[c] === this.generation) return true;
    const v = this.metadata?.[c] ? colAt(n, i, c) : colAtNow(n, i, c);
    if (v === undefined) return false;
    this.vals[c] = v;
    this.filled = true;
    this.stamp[c] = this.generation;
    return true;
  }

  // A predicate can leave a deferred reference in a short-circuited
  // slot. Record the resolved value only after a successful read so
  // later keys and operands of the same record share the body.
  read(n: PNode, i: number, c: number): Value {
    return runSync(this.readSteps(n, i, c));
  }

  *readSteps(n: PNode, i: number, c: number): Steps<Value> {
    yield* this.ensureSteps(n, i, c);
    const v = this.vals[c]!;
    if (v.kind !== "unfetched") return v;
    const value = yield* resolveUnfetchedSelfSteps(v.ref);
    this.vals[c] = value;
    return value;
  }

  // readNow is read when it needs no stepping (undefined otherwise).
  readNow(n: PNode, i: number, c: number): Value | undefined {
    if (this.stamp[c] === this.generation) {
      const v = this.vals[c]!;
      return v.kind === "unfetched" ? undefined : v;
    }
    return colAtNow(n, i, c);
  }
}

// readLeafColumn returns record i's column c read straight from the leaf, a deferred value resolved.
export function* readLeafColumnSteps(n: PNode, i: number, c: number): Steps<Value> {
  const v = colAt(n, i, c);
  return v.kind === "unfetched" ? yield* resolveUnfetchedSelfSteps(v.ref) : v;
}

// laneReuse reports, per column, whether a lane should reuse the value its filter resolved (a
// variable-width column beside a filter) rather than read the leaf again (a fixed-width slot decodes
// cheaper than the reuse costs). A fixed-width decimal slot is the exception among the slots: reading
// it builds a decimal, so the value the filter already built is reused. Either read yields the same
// value, so the choice changes no result and no cost.
export function laneReuse(colTypes: ColType[], filtered: boolean): boolean[] {
  return colTypes.map(
    (ty) =>
      filtered &&
      (fixedValueWidth(ty) === null || (ty.kind === "scalar" && ty.fixedDec !== undefined)),
  );
}

// LaneFilter is a lane's compiled WHERE: the span evaluator when the predicate has at least one span
// atom, else the original lane filter — every touched column read into the scratch row (a deferred
// value resolves when the evaluator touches it), then evalFilter — which is cheaper for a predicate
// the span compiler cannot help with. A plain filter's `resolve`: it holds a correlated subquery,
// which reads the scratch row as its outer row — and an outer row's values reach consumers that
// bypass the evaluator's resolve-on-touch backstop (a correlated key/index bound encodes the outer
// value directly). So the fill resolves deferred values, as the row path's resolveColumns does for
// the same touched set (an unmetered fetch, so cost is unchanged).
export type LaneFilter =
  | { kind: "span"; pred: SpanPred }
  | { kind: "plain"; expr: RExpr; cols: number[]; resolve: boolean };

// A fold can share a bounded truth set with its callback gathers when
// the test has fixed per-row cost and no fallible or deferred inputs.
// The scan still settles the test in row order, including rejected rows.
export type FoldSelection = {
  first: number;
  keep: Uint8Array;
  // Reuse a decoded key when WHERE and GROUP BY read the same column.
  column?: number;
  keys?: Float64Array;
  cost: bigint;
  projected?(input: ProjectedColumns, j: number): boolean;
  prices?: Float64Array;
  select(p: PackedLeaf, first: number, end: number, meter: Meter): boolean;
};

export function bindFoldSelection(
  expr: RExpr,
  types: ColType[],
  params: Value[],
): FoldSelection | null {
  if (expr.kind === "constBool" || expr.kind === "constNull") {
    const bit = Number(expr.kind === "constBool" && expr.value);
    return {
      first: 0,
      keep: new Uint8Array(INTEGER_BATCH),
      cost: 0n,
      projected: () => !!bit,
      select(_p, first, end) {
        this.first = first;
        this.keep.fill(bit, 0, end - first);
        return true;
      },
    };
  }
  if (expr.kind === "column") {
    const c = expr.index;
    const t = types[c];
    if (t?.kind !== "scalar" || t.host || !isClass(t.scalar, "bool")) return null;
    return {
      first: 0,
      keep: new Uint8Array(INTEGER_BATCH),
      cost: 0n,
      select(p, first, end) {
        this.first = first;
        for (let i = first; i < end; i++) {
          const bit = p.span(i, c, SPAN) ? SPAN.buf[SPAN.start]! : 0;
          if (bit > 1) return false;
          this.keep[i - first] = bit;
        }
        return true;
      },
    };
  }
  if (expr.kind !== "compare" || kregOf(expr)) return null;
  if (expr.rhs.kind === "param") {
    const arg = params[expr.rhs.index];
    if (arg?.kind !== "int") return null;
    expr = { ...expr, rhs: { kind: "constInt", value: arg.int } };
  }
  const cmp = integerComparison(expr);
  if (!cmp) return null;
  let lhs = cmp.lhs;
  let cost = cmp.cost;
  let test = cmp.test;
  let divisor: bigint | undefined;
  // Remainder by a positive constant cannot trap or enlarge its input.
  // Wide values still decline to ordered expression evaluation below.
  if (lhs.kind === "arith" && lhs.op === "mod" && isInteger(lhs.result) && !kregOf(lhs)) {
    const d = integerConstant(lhs.rhs);
    if (d === null || d <= 0) return null;
    divisor = BigInt(d);
    lhs = lhs.lhs;
    cost += operatorCost("mod");
    test = (x) => x !== NULL_INTEGER && cmp.test(x % d);
  }
  if (lhs.kind !== "column" || !integerColumn(types[lhs.index])) return null;
  const c = lhs.index;
  return {
    first: 0,
    keep: new Uint8Array(INTEGER_BATCH),
    column: c,
    cost,
    projected(input, j) {
      const x = input.read(c, j);
      if (x === null) return false;
      if (typeof x === "number") return test(x);
      return cmp.test(Number(divisor ? x % divisor : x));
    },
    select(p, first, end, meter) {
      this.first = first;
      const keys = this.keys;
      if (keys) {
        if (!decodeWindow(p, c, first, end, keys, meter)) return false;
        for (let j = 0; j < end - first; j++) this.keep[j] = Number(test(keys[j]!));
        return true;
      }
      const read = p.bindNumSlot(c);
      for (let i = first; i < end; i++) {
        const x = read ? read(i) : p.numSlot(i, c);
        if (Number.isNaN(x)) return false;
        this.keep[i - first] = Number(test(x));
      }
      return true;
    },
  };
}

// Fixed scale comparisons share the same coefficient reader for WHERE
// and FILTER. Charge only the groups actually compared, including NULLs.
export function bindProjectedTest(
  e: RExpr,
  types: ColType[],
  params: Value[],
  input: ProjectedColumns,
): FoldSelection | null {
  const simple = bindFoldSelection(e, types, params);
  if (simple?.projected) return simple;
  if (
    e.kind === "compare" &&
    !e.collation &&
    !kregOf(e) &&
    e.lhs.kind === "column" &&
    e.rhs.kind === "column" &&
    integerColumn(types[e.lhs.index]) &&
    integerColumn(types[e.rhs.index])
  ) {
    const left = e.lhs.index;
    const right = e.rhs.index;
    const test = integerPairTest(e.op);
    return {
      first: 0,
      keep: new Uint8Array(INTEGER_BATCH),
      cost: operatorCost(e.op),
      projected: (slots, j) => test(slots.read(left, j), slots.read(right, j)),
      select: () => false,
    };
  }
  if (
    e.kind !== "compare" ||
    e.lhs.kind !== "column" ||
    (e.rhs.kind !== "constInt" && e.rhs.kind !== "constDecimal") ||
    kregOf(e)
  )
    return null;
  const c = e.lhs.index;
  const read = input.decimals[c];
  if (!read) return null;
  const prior: DecimalSlot[] = [];
  const slot: DecimalSlot = { value: null, scale: read.scale, mulGroups: 0 };
  prior[c] = slot;
  const work = { units: 0n, decimal: 0, textBytes: 0 };
  const compare = decimalComparison(e, new IntegerInputs(types, null, []), [], prior, work);
  if (!compare) return null;
  const prices = new Float64Array(INTEGER_BATCH);
  return {
    first: 0,
    keep: new Uint8Array(INTEGER_BATCH),
    prices,
    cost: operatorCost(e.op) + 38n * COSTS.decimalWork,
    projected(_, j) {
      slot.value = read(j);
      work.units = 0n;
      work.decimal = 0;
      const hit = compare(null, j);
      prices[j] = Number(work.units) + work.decimal * Number(COSTS.decimalWork);
      return hit === true;
    },
    select: () => false,
  };
}

// FILTER is a Boolean value expression. Its AND must evaluate the right
// side after a NULL left side, unlike a WHERE qualifier. Precompute only
// fixed, non-throwing tests. An unbound condition uses the value evaluator.
export class AggregateFilters {
  readonly masks: (FoldSelection | null | undefined)[];
  private readonly columns: number[][];
  readonly cost: bigint;
  // Start of a complete set of masks. An individual bound mask can
  // also supply its own callback when a sibling needs the evaluator.
  first = -1;
  rejected = 0;

  constructor(specs: AggSpec[], types: ColType[], params: Value[], input?: ProjectedColumns) {
    this.masks = specs.map((s) =>
      s.filter
        ? input
          ? bindProjectedTest(s.filter, types, params, input)
          : bindFoldSelection(s.filter, types, params)
        : undefined,
    );
    this.cost = this.masks.reduce((n, mask) => n + (mask?.cost ?? 0n), 0n);
    this.columns = specs.map((s) => {
      const cols: number[] = [];
      if (s.filter) {
        const reads = new Array<boolean>(types.length).fill(false);
        collectTouched(s.filter, 0, reads);
        for (let i = 0; i < reads.length; i++) if (reads[i]) cols.push(i);
      }
      return cols;
    });
  }

  // Every position in this view has already passed the producer's
  // predicates. A mask belongs to one aggregate and its own callbacks.
  selectProjected(input: ProjectedColumns, count: number) {
    this.first = 0;
    this.rejected = 0;
    for (const mask of this.masks) {
      if (!mask) continue;
      mask.first = 0;
      for (let j = 0; j < count; j++) mask.keep[j] = Number(mask.projected!(input, j));
    }
  }

  select(
    p: PackedLeaf | undefined,
    first: number,
    end: number,
    where: FoldSelection | null,
    meter: Meter,
  ) {
    this.first = first;
    for (const mask of this.masks) {
      if (mask === undefined) continue;
      if (!p || !mask?.select(p, first, end, meter)) {
        if (mask) mask.first = -1;
        this.first = -1;
        continue;
      }
      if (where) {
        for (let i = first; i < end; i++) {
          if (!where.keep[i - where.first]) mask.keep[i - first] = 0;
        }
      }
    }
  }

  // The ordinary reader also handles a partial fill or the unconsumed
  // suffix after a spill. Charge in order, once the group exists.
  *accepts(
    s: number,
    expr: RExpr,
    n: PNode,
    i: number,
    scratch: ScratchRow,
    env: EvalEnv,
    m: Meter,
  ): Steps<boolean> {
    const mask = this.masks[s];
    if (mask && mask.first >= 0) {
      m.chargeGuard(mask.cost);
      if (mask.keep[i - mask.first]) return true;
    } else {
      scratch.fill(n, i, this.columns[s]!);
      if (isTrue(yield* evalExprSteps(expr, scratch.vals, env, m))) return true;
    }
    this.rejected++;
    return false;
  }
}

export function compileLaneFilter(
  filter: RExpr,
  colTypes: ColType[],
  mask: boolean[],
  env: EvalEnv,
): LaneFilter {
  const pred = compileSpanPred(filter, colTypes, mask, env);
  if (hasAtom(pred)) return { kind: "span", pred };
  // The predicate's own reads (a correlated subquery's outer references included): a touched
  // column only an aggregate or a projection reads is left to that reader, for survivors alone.
  const reads: boolean[] = new Array(mask.length).fill(false);
  collectTouched(filter, 0, reads);
  const cols: number[] = [];
  for (let c = 0; c < mask.length; c++) if (reads[c] && mask[c]) cols.push(c);
  return { kind: "plain", expr: filter, cols, resolve: hasCorrelatedSubquery(filter) };
}

// laneKeep reports whether record i of n passes, starting a new scratch record.
export function* laneKeepSteps(
  f: LaneFilter,
  n: PNode,
  i: number,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): Steps<boolean> {
  const keep = laneKeepMaybe(f, n, i, scratch, env, m);
  return isPendingEval(keep) ? yield* keep : keep;
}

// laneKeepMaybe is laneKeep in the evaluator's immediate-or-pending form (eval.ts EvalResult): the
// answer itself when nothing needed a page read or a suspended operand — the common case, with no
// continuation built — else the continuation that finishes this record. Charges, order, and errors
// are laneKeepSteps's.
export function laneKeepMaybe(
  f: LaneFilter,
  n: PNode,
  i: number,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): EvalResult<boolean> {
  scratch.nextRecord();
  if (f.kind === "span") return spanEvalFilterMaybe(f.pred, n, i, scratch, env, m);
  scratch.fill(n, i, f.cols);
  if (f.resolve) {
    for (const c of f.cols) {
      if (scratch.vals[c]!.kind === "unfetched") return plainResolveSteps(f, scratch, env, m);
    }
  }
  return evalFilterMaybeSteps(f.expr, scratch.vals, env, m);
}

function* plainResolveSteps(
  f: Extract<LaneFilter, { kind: "plain" }>,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): Steps<boolean> {
  for (const c of f.cols) {
    const v = scratch.vals[c]!;
    if (v.kind === "unfetched") scratch.vals[c] = yield* resolveUnfetchedSelfSteps(v.ref);
  }
  return yield* evalFilterSteps(f.expr, scratch.vals, env, m);
}

function hasAtom(p: SpanPred): boolean {
  if (p.kind === "and") return hasAtom(p.lhs) || hasAtom(p.rhs);
  return p.kind === "atom";
}

// Direct byte/bit aggregate operands use the same header as a length
// predicate. A dirty row or unsupported span uses ordinary evaluation,
// with no charge taken here and no change to a shared scratch slot.
export function bindStringLength(e: RExpr | null, types: ColType[], mask: boolean[]) {
  if (e?.kind !== "scalarFunc" || e.args[0]?.kind !== "column") return undefined;
  const col = e.args[0].index;
  if (!mask[col] || !storedLength(e, types[col])) return undefined;
  const bits = e.func === "bit_length";
  return (n: PNode, i: number, m: Meter): Value | undefined => {
    const leaf = storedLeaf(n, i);
    if (!leaf) return undefined;
    const bytes = leaf.stringOctets(storedIndex(n, i), col);
    if (Number.isNaN(bytes)) return undefined;
    m.guard();
    m.charge(COSTS.operatorEval);
    m.guard();
    return bytes < 0 ? nullValue() : intValue(BigInt(bits ? bytes * 8 : bytes));
  };
}

// A conjunction of length comparisons on one column only needs one
// header read per input. Every survivor is present, so COUNT(*) and
// COUNT(that column) share the same result.
export function bindLengthCount(filter: LaneFilter, mask: boolean[], specs: AggSpec[]) {
  if (filter.kind !== "span") return null;
  const col = mask.indexOf(true);
  if (col < 0 || mask.indexOf(true, col + 1) !== -1) return null;
  for (const s of specs) {
    if (s.distinct || s.order || s.filter) return null;
    if (s.plan === "countStar") continue;
    if (s.plan !== "count" || s.operand?.kind !== "column" || s.operand.index !== col) return null;
  }
  const tests: { test: (bytes: number) => boolean; cost: number }[] = [];
  let maxCost = 0n;
  // The first comparison of each left subtree pays for entering its AND.
  // A short-circuited subtree then contributes no cost.
  function append(p: SpanPred, entry: bigint): boolean {
    if (p.kind === "and") return append(p.lhs, entry + operatorCost("and")) && append(p.rhs, 0n);
    if (p.kind !== "atom" || p.atom.kind !== "length" || p.atom.col !== col || tests.length >= 8)
      return false;
    const cost = p.atom.base + entry;
    maxCost += cost;
    tests.push({ test: p.atom.test, cost: Number(cost) });
    return true;
  }
  if (!append(filter.pred, 0n) || !Number.isSafeInteger(Number(maxCost) * 256)) return null;
  return {
    kept: 0,
    cost: 0n,
    // Return the first unconsumed record. Malformed slots contribute
    // neither scan units nor filter work until the ordinary reader runs.
    reduce(
      leaf: PackedLeaf,
      first: number,
      end: number,
      units: { pages: number; decompress: number },
      meter: Meter,
    ): number {
      if (meter.pendingTrips(maxCost * BigInt(end - first))) return first;
      let kept = 0,
        cost = 0,
        i = first;
      rows: for (; i < end; i++) {
        const bytes = leaf.stringOctets(i, col, units);
        if (Number.isNaN(bytes)) break;
        for (const t of tests) {
          cost += t.cost;
          if (!t.test(bytes)) continue rows;
        }
        kept++;
      }
      this.kept = kept;
      this.cost = BigInt(cost);
      meter.charge(this.cost);
      return i;
    },
  };
}

// SpanPred is a compiled lane predicate (the file comment). A generic predicate carries the touched
// columns it reads (its collectTouched set — the same analysis that built the lane's mask).
export type SpanPred =
  | { kind: "and"; lhs: SpanPred; rhs: SpanPred }
  | { kind: "atom"; atom: SpanAtom }
  | { kind: "generic"; expr: RExpr; cols: number[] };

// An array element body's delimiting — the element types whose value equality is byte equality of
// their stored bodies (strict element equality over text/bytea is byte order; an integer layout class
// is a fixed-width bijective int-be-signflip codec). width === 0 is a varbytes body.
export type ElemCodec = { width: number; text: boolean };

// These layouts admit both direct cardinality and byte-identity comparison.
// Leave constrained values (e.g. time of day) to the validating decoder.
export function arrayElementCodec(t: ColType): ElemCodec | null {
  if (t.kind !== "array" || t.elem.kind !== "scalar") return null;
  const { scalar, host } = t.elem;
  if (host && (host.storedValid !== null || host.customKey)) return null;
  if (classInteger(scalar)) return { width: classBodyWidth(scalar), text: false };
  if (isClass(scalar, "varbytes") && usesClassEquality(scalar) && !host?.stringInput)
    return { width: 0, text: isText(scalar) };
  return null;
}

// SpanAtom is a predicate leaf evaluated on its column's stored bytes. expr is the original leaf,
// evaluated by the ordinary evaluator when the bytes are not available in place. base is the operator
// charge plus the constant operand's replayed charge.
type SpanAtom = { expr: RExpr; col: number } & (
  | { kind: "nullTest"; negated: boolean }
  | { kind: "length"; test: (bytes: number) => boolean; base: bigint }
  | {
      kind: "bytesEq";
      negated: boolean;
      text: boolean;
      k: Uint8Array;
      kWidth: number;
      base: bigint;
    }
  | {
      kind: "arrayOp";
      op: ArrayOpKind;
      elem: ElemCodec;
      kCount: bigint;
      kElems: Uint8Array[];
      kHasNull: boolean;
      base: bigint;
      spans: number[];
    }
  | {
      // col OP k over a fixed-width numeric(p,s) column (format.md v51) and a constant k at a scale
      // ks <= the column's: the slot's unscaled integer u (scale s) against kN = k·10^(s−ks), both
      // safe integers. The work is the aligned comparison's (decimalCmpWork): the column's digits
      // against kDigits, k's precision aligned to scale s.
      kind: "decCmp";
      op: "eq" | "ne" | "lt" | "gt" | "le" | "ge";
      kN: number;
      kDigits: number;
      base: bigint;
    }
);

// The reusable span scratch (single-threaded).
const SPAN: Span = { buf: new Uint8Array(0), start: 0, end: 0 };

// -1 for a SQL NULL array, null to request full decoding. Packed integer
// arrays instead supply a validated count byte directly from the region.
export function inlineArrayLength(
  p: PackedLeaf,
  i: number,
  c: number,
  elem: ElemCodec,
): number | null {
  if (!p.span(i, c, SPAN)) return -1;
  const { buf, start, end } = SPAN;
  if (start >= end || buf[start] !== 0) return null;
  return arrayElementSpans(buf, start + 1, end, elem);
}

// compileSpanPred compiles filter for a lane over a single base relation whose column types are
// colTypes and whose touched set is mask. Never fails: a leaf the span evaluator does not recognize
// stays a generic predicate.
export function compileSpanPred(
  filter: RExpr,
  colTypes: ColType[],
  mask: boolean[],
  env: EvalEnv,
): SpanPred {
  if (filter.kind === "and") {
    return {
      kind: "and",
      lhs: compileSpanPred(filter.lhs, colTypes, mask, env),
      rhs: compileSpanPred(filter.rhs, colTypes, mask, env),
    };
  }
  const atom = compileSpanAtom(filter, colTypes, mask, env);
  if (atom !== null) return { kind: "atom", atom };
  const reads: boolean[] = new Array(mask.length).fill(false);
  collectTouched(filter, 0, reads);
  const cols: number[] = [];
  for (let c = 0; c < mask.length; c++) if (reads[c] && mask[c]) cols.push(c);
  return { kind: "generic", expr: filter, cols };
}

// spanEvalFilter reports whether record i of n passes — evalFilter over the record's row, with
// identical charges.
export function* spanEvalFilterSteps(
  p: SpanPred,
  n: PNode,
  i: number,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): Steps<boolean> {
  const keep = spanEvalFilterMaybe(p, n, i, scratch, env, m);
  return isPendingEval(keep) ? yield* keep : keep;
}

// spanEvalFilterMaybe is spanEvalFilter in the immediate-or-pending form (see laneKeepMaybe).
function spanEvalFilterMaybe(
  p: SpanPred,
  n: PNode,
  i: number,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): EvalResult<boolean> {
  switch (p.kind) {
    case "and": {
      m.guard();
      m.charge(operatorCost("and"));
      const left = spanEvalFilterMaybe(p.lhs, n, i, scratch, env, m);
      if (isPendingEval(left)) return resumeSpanAnd(left, p.rhs, n, i, scratch, env, m);
      return left && spanEvalFilterMaybe(p.rhs, n, i, scratch, env, m);
    }
    case "atom": {
      const keep = evalSpan(p.atom, n, i, m);
      if (keep !== null) return keep;
      if (!scratch.ensureNow(n, i, p.atom.col)) return spanLeafSteps(p, n, i, scratch, env, m);
      const v = evalExprMaybeSteps(p.atom.expr, scratch.vals, env, m);
      return isPendingEval(v) ? resumeTrue(v) : isTrue(v);
    }
    default: {
      for (const c of p.cols) {
        if (!scratch.ensureNow(n, i, c)) return spanLeafSteps(p, n, i, scratch, env, m);
      }
      const v = evalExprMaybeSteps(p.expr, scratch.vals, env, m);
      return isPendingEval(v) ? resumeTrue(v) : isTrue(v);
    }
  }
}

function* resumeTrue(value: Steps<Value>): Steps<boolean> {
  return isTrue(yield* value);
}

function* resumeSpanAnd(
  left: Steps<boolean>,
  rhs: SpanPred,
  n: PNode,
  i: number,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): Steps<boolean> {
  if (!(yield* left)) return false;
  const right = spanEvalFilterMaybe(rhs, n, i, scratch, env, m);
  return isPendingEval(right) ? yield* right : right;
}

// spanLeafSteps finishes an atom or generic leaf whose column needs a stepping resolve (an
// out-of-line or compressed value): the ensure, then the evaluator. An atom reaches here only after
// evalSpan declined, charging nothing.
function* spanLeafSteps(
  p: Exclude<SpanPred, { kind: "and" }>,
  n: PNode,
  i: number,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): Steps<boolean> {
  if (p.kind === "atom") {
    yield* scratch.ensureSteps(n, i, p.atom.col);
    return isTrue(yield* evalExprSteps(p.atom.expr, scratch.vals, env, m));
  }
  for (const c of p.cols) yield* scratch.ensureSteps(n, i, c);
  return isTrue(yield* evalExprSteps(p.expr, scratch.vals, env, m));
}

// evalSpan evaluates an atom on the stored bytes, charging exactly what the evaluator charges for the
// leaf; null (charging nothing) when the bytes are not available in place, so the caller evaluates the
// leaf through the evaluator.
function evalSpan(a: SpanAtom, n: PNode, i: number, m: Meter): boolean | null {
  // A lazy leaf's untouched row is read from its base page, at its index there.
  const p = storedLeaf(n, i);
  if (a.kind === "length") {
    if (!p) return null;
    const bytes = p.stringOctets(storedIndex(n, i), a.col);
    if (Number.isNaN(bytes)) return null;
    m.guard();
    m.charge(a.base);
    m.guard();
    return a.test(bytes);
  }
  if (a.kind === "decCmp") {
    if (p === undefined) return null;
    const u = p.numSlot(storedIndex(n, i), a.col);
    if (Number.isNaN(u)) return null;
    m.guard();
    m.charge(a.base);
    // A NULL operand: the comparison is NULL (not TRUE) and charges no decimal work.
    if (u === Number.POSITIVE_INFINITY) return false;
    const d = safeDigitCount(u < 0 ? -u : u);
    const w = d > a.kDigits ? d : a.kDigits;
    if (w > 4) m.charge(COSTS.decimalWork * BigInt(((w + 3) >> 2) - 1));
    m.guard();
    const k = a.kN;
    switch (a.op) {
      case "eq":
        return u === k;
      case "ne":
        return u !== k;
      case "lt":
        return u < k;
      case "gt":
        return u > k;
      case "le":
        return u <= k;
      default:
        return u >= k;
    }
  }
  if (a.kind === "nullTest") {
    m.guard();
    m.charge(COSTS.operatorEval);
    const isNull =
      p === undefined ? n.vals[i]![a.col]!.kind === "null" : p.isNull(storedIndex(n, i), a.col);
    return isNull !== a.negated;
  }
  if (p === undefined) return null;
  const at = storedIndex(n, i);
  if (a.kind === "arrayOp" && a.elem.width) {
    const counts = p.arrayCounts(a.col);
    if (counts !== undefined) {
      const count = p.payload[counts + at]!;
      if (count !== 255) {
        m.guard();
        m.charge(a.base + arrayTraversal(BigInt(count), a.kCount));
        m.guard();
        // Packed arrays have no NULL elements. Query NULLs never
        // match, so only @> must reject them explicitly.
        if (a.op === "colContainsK" && a.kHasNull) return false;
        return p.arrayMatches(at, a.col, a.op, a.kElems, a.spans);
      }
    }
  }
  if (!p.span(at, a.col, SPAN)) {
    // A NULL operand: the operator is NULL (not TRUE) and charges no length work.
    m.guard();
    m.charge(a.base);
    return false;
  }
  const buf = SPAN.buf;
  if (SPAN.start >= SPAN.end) return null;
  const start = SPAN.start + 1;
  const end = SPAN.end;
  if (a.kind === "bytesEq") {
    // An inline-plain text / bytea value in a leaf is the tag 0x05 and its content, the rest of the
    // span (format.md "Leaf node"); any other tag is out of line or compressed.
    if (buf[SPAN.start] !== 0x05) return null;
    let width = end - start;
    if (a.text) {
      width = utf8CodePoints(buf, start, end);
      if (width < 0) return null;
    }
    m.guard();
    m.charge(a.base);
    const w = Math.max(Math.min(width, a.kWidth), 1);
    m.charge(COSTS.varlenCompare * BigInt(w - 1));
    m.guard();
    return bytesEqual(buf, start, end, a.k) !== a.negated;
  }
  // An inline-plain array body follows a 0x00 presence tag.
  if (buf[SPAN.start] !== 0x00) return null;
  const cardinality = arrayElementSpans(buf, start, end, a.elem, a.spans);
  if (cardinality === null) return null;
  const colHasNull = cardinality !== a.spans.length / 2;
  m.guard();
  m.charge(a.base + arrayTraversal(BigInt(cardinality), a.kCount));
  m.guard();
  const spans = a.spans;
  const inCol = (kb: Uint8Array): boolean => {
    for (let s = 0; s < spans.length; s += 2) {
      if (bytesEqual(buf, spans[s]!, spans[s + 1]!, kb)) return true;
    }
    return false;
  };
  const inK = (s: number): boolean => {
    for (const kb of a.kElems) if (bytesEqual(buf, spans[s]!, spans[s + 1]!, kb)) return true;
    return false;
  };
  switch (a.op) {
    case "colContainsK":
      // Every k element (a NULL one matches nothing) equals some column element.
      return !a.kHasNull && a.kElems.every(inCol);
    case "kContainsCol":
      // Every column element (a NULL one matches nothing) equals some k element.
      if (colHasNull) return false;
      for (let s = 0; s < spans.length; s += 2) if (!inK(s)) return false;
      return true;
    default:
      for (let s = 0; s < spans.length; s += 2) if (inK(s)) return true;
      return false;
  }
}

function bytesEqual(buf: Uint8Array, start: number, end: number, k: Uint8Array): boolean {
  if (end - start !== k.length) return false;
  for (let j = 0; j < k.length; j++) if (buf[start + j] !== k[j]) return false;
  return true;
}

// Return the flattened cardinality, including NULLs (spec/design/array.md §4). A predicate also
// collects the non-NULL element bodies as [start, end) offset pairs into buf.
// Return null unless the body is exactly well-formed — the header the decoder accepts, every
// element in bounds, text elements valid UTF-8, and no trailing bytes — so a malformed body falls back
// to the decoder, which reports it.
export function arrayElementSpans(
  buf: Uint8Array,
  start: number,
  end: number,
  elem: ElemCodec,
  spans?: number[],
): number | null {
  if (spans) spans.length = 0;
  if (end - start < 2) return null;
  const ndim = buf[start]!;
  const flags = buf[start + 1]!;
  if ((flags & ~0x01) !== 0) return null;
  let pos = start + 2;
  if (ndim === 0) return pos === end ? 0 : null;
  if (ndim > 6) return null;
  let n = 1;
  for (let d = 0; d < ndim; d++) {
    if (pos + 8 > end) return null;
    const dim =
      ((buf[pos]! << 24) | (buf[pos + 1]! << 16) | (buf[pos + 2]! << 8) | buf[pos + 3]!) >>> 0;
    const lb = (buf[pos + 4]! << 24) | (buf[pos + 5]! << 16) | (buf[pos + 6]! << 8) | buf[pos + 7]!;
    const ub = lb + dim - 1;
    if (ub < -0x80000000 || ub > 0x7fffffff) return null;
    n *= dim;
    // More elements than the body has bits (each NULL takes a bitmap bit, each present element at
    // least a byte) is malformed; the bound also keeps n an exact integer.
    if (n > 0x7fffffff || n > (end - start) * 8) return null;
    pos += 8; // length + lower bound
  }
  const hasNulls = (flags & 0x01) !== 0;
  let bitmap = 0;
  if (hasNulls) {
    const nb = Math.ceil(n / 8);
    if (nb > end - pos) return null;
    bitmap = pos;
    pos += nb;
  }
  if (!spans && !hasNulls && elem.width !== 0) return pos + n * elem.width === end ? n : null;
  for (let e = 0; e < n; e++) {
    if (hasNulls && (buf[bitmap + (e >> 3)]! & (0x80 >> (e % 8))) !== 0) continue;
    let payload = pos;
    let elemEnd = pos + elem.width;
    if (elem.width === 0) {
      payload = varbytesStart(buf, pos, end);
      if (payload < 0) return null;
      elemEnd = varbytesEnd;
    }
    if (elemEnd > end) return null;
    if (elem.text && utf8CodePoints(buf, payload, elemEnd) < 0) return null;
    spans?.push(pos, elemEnd);
    pos = elemEnd;
  }
  return pos === end ? n : null;
}

// constantOperand evaluates a row-independent constant operand once: its value and the charge the
// evaluator accrues evaluating it (replayed per row). Only literal shapes qualify — a text / bytea /
// host / integer / NULL literal, a folded array constant, a bind parameter, or a flat ARRAY[...] of
// those and simple integer arithmetic. Replay the operand's full charge,
// including casts and growth. Never pre-evaluate a host or volatile call.
function constantOperand(e: RExpr, env: EvalEnv): { value: Value; charge: bigint } | null {
  const literal = (x: RExpr): boolean =>
    x.kind === "constText" ||
    x.kind === "constBpchar" ||
    x.kind === "constHost" ||
    x.kind === "constInt" ||
    x.kind === "constNull" ||
    x.kind === "constArray" ||
    x.kind === "param";
  if (e.kind === "array") {
    const element = (x: RExpr): boolean =>
      literal(x) ||
      simpleIntegerOperand(x, env.params) ||
      (x.kind === "arith" &&
        x.kreg === undefined &&
        isInteger(x.result) &&
        (x.op === "add" || x.op === "sub") &&
        simpleIntegerOperand(x.lhs, env.params) &&
        simpleIntegerOperand(x.rhs, env.params));
    if (e.nested || !e.elements.every(element)) return null;
  } else if (!literal(e)) {
    return null;
  }
  const m = new Meter();
  try {
    const value = evalExpr(e, [], env, m);
    return { value, charge: m.accrued };
  } catch {
    return null;
  }
}

// compileDecCmp compiles col OP k over a fixed-width numeric(p,s) column (the decCmp atom), or null.
// k is a literal, a parameter, or casts of one, evaluated once with its charge replayed per row, as
// the evaluator charges it each time it evaluates the operand.
function compileDecCmp(
  e: Extract<RExpr, { kind: "compare" }>,
  column: (x: RExpr) => number | null,
  colTypes: ColType[],
  env: EvalEnv,
): SpanAtom | null {
  const flip = { eq: "eq", ne: "ne", lt: "gt", gt: "lt", le: "ge", ge: "le" } as const;
  if (!Object.hasOwn(flip, e.op)) return null;
  const eop = e.op as keyof typeof flip;
  const lc = column(e.lhs);
  const rc = column(e.rhs);
  if ((lc === null) === (rc === null)) return null;
  const col = (lc ?? rc)!;
  const t = colTypes[col]!;
  // The 16-byte slot and a negative scale take the general comparison (their slot integer is not a
  // safe-integer coefficient at the value's own scale).
  // A decimal_io host column's slot (v89) compares host values: the general comparison.
  if (t.kind !== "scalar" || t.fixedDec === undefined || t.host !== undefined) return null;
  if (t.fixedDec.width === 16 || t.fixedDec.scale < 0) return null;
  const ke = lc !== null ? e.rhs : e.lhs;
  const constant = (x: RExpr): boolean =>
    x.kind === "constInt" ||
    x.kind === "constDecimal" ||
    x.kind === "param" ||
    (x.kind === "cast" && constant(x.operand));
  if (!constant(ke)) return null;
  const m = new Meter();
  let kv: Value;
  try {
    kv = evalExpr(ke, [], env, m);
  } catch {
    return null;
  }
  const kd = kv.kind === "int" ? Decimal.fromBigInt(kv.int) : kv.kind === "decimal" ? kv.dec : null;
  if (kd === null) return null;
  const s = t.fixedDec.scale;
  if (kd.scale > s) return null;
  const ku = kd.unscaledNumber();
  if (Number.isNaN(ku)) return null;
  const kN = ku * 10 ** (s - kd.scale);
  if (!Number.isSafeInteger(kN)) return null;
  // k on the right of the column, so the operator flips when k is written first.
  const op = lc !== null ? eop : flip[eop];
  return {
    expr: e,
    col,
    kind: "decCmp",
    op,
    kN,
    kDigits: kd.precision() + (s - kd.scale),
    base: operatorCost(e.op) + m.accrued,
  };
}

// Bind only a direct built-in call and a safe constant. In particular,
// character counts, conversions on the column and host calls stay generic.
function compileLength(
  e: Extract<RExpr, { kind: "compare" }>,
  types: ColType[],
  mask: boolean[],
  env: EvalEnv,
): SpanAtom | null {
  const reversed = e.rhs.kind === "scalarFunc";
  const call = reversed ? e.rhs : e.lhs;
  if (call.kind !== "scalarFunc" || call.args[0]?.kind !== "column") return null;
  const col = call.args[0].index;
  if (!mask[col] || !storedLength(call, types[col]) || e.collation !== null || kregOf(e))
    return null;
  const arg = reversed ? e.lhs : e.rhs;
  if (!simpleIntegerOperand(arg, env.params)) return null;
  const m = new Meter();
  let value: Value;
  try {
    value = evalExpr(arg, [], env, m);
  } catch {
    // A failing cast only raises its error if the predicate is reached.
    return null;
  }
  if (value.kind !== "int") return null;
  // Every stored length and even its bit count fit in 35 bits. Bounds
  // beyond the exact Number range stay strictly outside this domain.
  const compare = integerTest(reversed ? flipCompare(e.op) : e.op, Number(value.int));
  const scale = call.func === "bit_length" ? 8 : 1;
  return {
    expr: e,
    col,
    kind: "length",
    base: operatorCost(e.op) + COSTS.operatorEval + m.accrued,
    test: (bytes) => bytes >= 0 && compare(bytes * scale),
  };
}

function compileSpanAtom(
  e: RExpr,
  colTypes: ColType[],
  mask: boolean[],
  env: EvalEnv,
): SpanAtom | null {
  const column = (x: RExpr): number | null =>
    x.kind === "column" &&
    x.index >= 0 &&
    x.index < mask.length &&
    mask[x.index] === true &&
    x.index < colTypes.length
      ? x.index
      : null;
  switch (e.kind) {
    case "isNull": {
      const col = column(e.operand);
      // A composite's IS NULL is the all-fields rule (composite.md §5) — not nullness.
      if (col === null || colTypes[col]!.kind === "composite") return null;
      return { expr: e, col, kind: "nullTest", negated: e.negated };
    }
    case "compare": {
      const length = compileLength(e, colTypes, mask, env);
      if (length) return length;
      const dec = compileDecCmp(e, column, colTypes, env);
      if (dec !== null) return dec;
      if (e.op !== "eq" && e.op !== "ne") return null;
      const lc = column(e.lhs);
      const rc = column(e.rhs);
      if ((lc === null) === (rc === null)) return null;
      const col = (lc ?? rc)!;
      const t = colTypes[col]!;
      if (t.kind !== "scalar") return null;
      // A varbytes type using its class's equality — byte identity (layout-classes.md §3): text (not
      // bpchar, whose equality is custom; not json, which has none). Only such a column
      // or a varbytes host column has a byte-identity atom; any other returns before the constant
      // is evaluated or an atom built (this compiles per execution).
      const bytesEq =
        t.host === undefined && isClass(t.scalar, "varbytes") && usesClassEquality(t.scalar);
      // A custom-key host type's equality is its key's, not byte identity (host-types.md §2.3). A
      // host column's stored bytes are a varbytes body only when its use stores in varbytes, and its
      // comparison is metered as varbytes only when its type is of that class (layout-classes.md
      // §13.7 7i items 3, 4): a class rule may make the two differ, and then there is no atom.
      const hostVarbytes =
        t.host !== undefined &&
        t.scalar === "varbytes" &&
        t.host.cls === "varbytes" &&
        !t.host.customKey;
      if (!bytesEq && !hostVarbytes) return null;
      const k = constantOperand(lc !== null ? e.rhs : e.lhs, env);
      if (k === null) return null;
      const base = operatorCost(e.op) + k.charge;
      const negated = e.op === "ne";
      if (bytesEq && isText(t.scalar) && k.value.kind === "text") {
        const bytes = UTF8.encode(k.value.text);
        return {
          expr: e,
          col,
          kind: "bytesEq",
          negated,
          text: true,
          k: bytes,
          kWidth: utf8CodePoints(bytes, 0, bytes.length),
          base,
        };
      }
      if (
        hostVarbytes &&
        k.value.kind === "host" &&
        k.value.body !== undefined &&
        k.value.type === t.host!.name
      ) {
        // A varbytes host body (bytea's among them, the preloaded type) is stored as a bytea's and
        // its equality is byte identity
        // (packed-leaf.md Track A4): the atom compares the body with the constant's body.
        const bytes = k.value.body;
        return {
          expr: e,
          col,
          kind: "bytesEq",
          negated,
          text: false,
          k: bytes,
          kWidth: bytes.length,
          base,
        };
      }
      return null;
    }
    case "arrayFunc": {
      if (e.args.length !== 2) return null;
      const c0 = column(e.args[0]!);
      const c1 = column(e.args[1]!);
      if ((c0 === null) === (c1 === null)) return null;
      const colFirst = c0 !== null;
      const col = (c0 ?? c1)!;
      let op: ArrayOpKind;
      if ((e.func === "contains" && colFirst) || (e.func === "contained_by" && !colFirst))
        op = "colContainsK";
      else if ((e.func === "contains" && !colFirst) || (e.func === "contained_by" && colFirst))
        op = "kContainsCol";
      else if (e.func === "overlaps") op = "overlaps";
      else return null;
      const t = colTypes[col]!;
      if (t.kind !== "array" || t.elem.kind !== "scalar") return null;
      const es = t.elem.scalar;
      const elem = arrayElementCodec(t);
      if (!elem) return null;
      const k = constantOperand(colFirst ? e.args[1]! : e.args[0]!, env);
      if (k === null || k.value.kind !== "array") return null;
      const kElems: Uint8Array[] = [];
      let kHasNull = false;
      for (const v of k.value.elements) {
        if (v.kind === "null") {
          kHasNull = true;
          continue;
        }
        let fits: boolean;
        if ((isText(es) && v.kind === "text") || (isVarbytesCarrier(es) && isByteaValue(v)))
          fits = true;
        else if (isInteger(es) && v.kind === "int") fits = inRange(es, v.int);
        // A built-in's inline element of the column's own type (a date's, a timestamptz's,
        // builtin-registration.md §3.6 item 5): every value of it has a body.
        else if (
          t.elem.host !== undefined &&
          t.elem.host.valueKind !== null &&
          v.kind === t.elem.host.valueKind
        )
          fits = true;
        // An integer-class host element is its lane value, encoded as the integer of its class
        // (host-types.md §3).
        else if (
          isInteger(es) &&
          t.elem.host !== undefined &&
          v.kind === "host" &&
          v.int !== undefined
        )
          fits = inRange(es, v.int);
        else fits = false;
        if (!fits) return null;
        kElems.push(encodeValue(t.elem, v).subarray(1));
      }
      return {
        expr: e,
        col,
        kind: "arrayOp",
        op,
        elem,
        kCount: BigInt(k.value.elements.length),
        kElems,
        kHasNull,
        base: COSTS.operatorEval + k.charge,
        spans: [],
      };
    }
    default:
      return null;
  }
}

export function readLeafColumn(n: PNode, i: number, c: number): Value {
  return runSync(readLeafColumnSteps(n, i, c));
}

export function laneKeep(
  f: LaneFilter,
  n: PNode,
  i: number,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): boolean {
  return runSync(laneKeepSteps(f, n, i, scratch, synchronousEvalEnv(env), m));
}

export function spanEvalFilter(
  p: SpanPred,
  n: PNode,
  i: number,
  scratch: ScratchRow,
  env: EvalEnv,
  m: Meter,
): boolean {
  return runSync(spanEvalFilterSteps(p, n, i, scratch, synchronousEvalEnv(env), m));
}
