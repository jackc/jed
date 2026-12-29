// Whole-table reductions. Only a bounded prefix of one leaf is borrowed.
// The caller handles checkpoints, reservations and logical row charges.
import type { ColType } from "./catalog.ts";
import { bindSelection, wordRange, decodeWindow } from "./integer_selection.ts";
import { characterCost, type Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import type { Steps } from "./execution.ts";
import {
  type Acc,
  foldSmallCoefficient,
  type RExpr,
  type SelectPlan,
  type SmallSum,
} from "./executor.ts";
import { fixedValueWidth, narrowSlot, textCharactersSteps } from "./format.ts";
import { intEntryValue, type HostTypeEntry } from "./host_type.ts";
import {
  INTEGER_BATCH,
  integerColumn,
  integerPredicate,
  NULL_INTEGER,
} from "./integer_pipeline.ts";
import { classBodyWidth } from "./layout.ts";
import { colIsNull, type PackedLeaf, type PNode, storedIndex, storedLeaf } from "./pmap.ts";
import { arrayElementCodec, type ElemCodec, inlineArrayLength } from "./span_filter.ts";
import { maxOf, minOf } from "./types.ts";
import { bufferedPayloadLen, intValue, nullValue, type Unfetched, type Value } from "./value.ts";

type Test = NonNullable<ReturnType<typeof integerPredicate>>;

// For sparse inputs gather non-NULL positions in scan order directly
// from the MSB-first bitmap. Ignore bits outside this batch.
function presentRows(
  bytes: Uint8Array,
  bitmap: number,
  first: number,
  end: number,
  rows: Uint8Array,
) {
  let count = 0;
  const stop = Math.ceil(end / 8);
  for (let j = first >> 3; j < stop; j++) {
    let bits = ~bytes[bitmap + j]! & 255;
    while (bits) {
      const bit = Math.clz32(bits) - 24;
      const i = j * 8 + bit;
      if (i >= first && i < end) rows[count++] = i - first;
      bits ^= 128 >> bit;
    }
  }
  return count;
}

// One binding per column. If a filter or another operand prevents a batch,
// the record reader can still reuse the length across surviving consumers.
class Cardinality {
  readonly index: number;
  readonly elem: ElemCodec;
  private row = -1;
  private value?: Value;

  constructor(index: number, elem: ElemCodec) {
    this.index = index;
    this.elem = elem;
  }

  read(n: PNode, i: number, row: number, meter: Meter): Value | undefined {
    if (this.row !== row) {
      const p = storedLeaf(n, i);
      if (!p) return undefined;
      const at = storedIndex(n, i);
      const counts = p.arrayCounts(this.index);
      if (counts !== undefined) {
        const length = p.payload[counts + at]!;
        this.value = length === 255 ? nullValue() : intValue(BigInt(length));
      } else {
        const length = inlineArrayLength(p, at, this.index, this.elem);
        if (length === null) return undefined;
        this.value = length < 0 ? nullValue() : intValue(BigInt(length));
      }
      this.row = row;
    }
    meter.guard();
    meter.charge(COSTS.operatorEval);
    meter.guard();
    return this.value;
  }
}

// Both whole-table aggregates and indexed projections can use this
// reader. An absent binding or an unsupported slot uses ordinary SQL.
export function bindCardinality(e: RExpr, types: ColType[], mask: boolean[]) {
  if (e.kind !== "arrayFunc" || e.func !== "cardinality" || e.args[0]?.kind !== "column")
    return undefined;
  const c = e.args[0].index;
  if (!mask[c]) return undefined;
  const elem = arrayElementCodec(types[c]!);
  return elem ? new Cardinality(c, elem) : undefined;
}

export function bindCardinalities(plan: SelectPlan, types: ColType[]) {
  const bindings: (Cardinality | undefined)[] = [];
  for (const [s, spec] of plan.aggSpecs.entries()) {
    if (!spec.operand || !["count", "sumInt", "min", "max"].includes(spec.plan)) continue;
    const reader = bindCardinality(spec.operand, types, plan.relMasks[0]!);
    if (reader) bindings[s] = bindings.find((b) => b?.index === reader.index) ?? reader;
  }
  return bindings;
}

// Direct length(text) aggregate operands can share a validated count for
// this record only. Keep every scalar and column guard and charge the
// character work on each use (large-values.md §21).
export class TextLength {
  readonly index: number;
  private row = -1;
  private value = nullValue();
  private work = 0n;

  constructor(index: number) {
    this.index = index;
  }

  read(values: Value[], row: number, meter: Meter): Steps<Value> | undefined {
    const v = values[this.index]!;
    return v.kind === "unfetched" ? this.count(v.ref, row, meter) : undefined;
  }

  private *count(ref: Unfetched, row: number, meter: Meter): Steps<Value> {
    meter.guard();
    meter.charge(COSTS.operatorEval);
    meter.guard();
    if (this.row !== row) {
      const count = yield* textCharactersSteps(ref);
      this.value = intValue(BigInt(count));
      this.work = characterCost(bufferedPayloadLen(ref), count);
      this.row = row;
    }
    meter.charge(this.work);
    return this.value;
  }
}

class Column {
  private readonly present = new Uint8Array(INTEGER_BATCH);
  readonly index: number;
  host?: HostTypeEntry;
  values = false;
  needSum = false;
  count = 0;
  sum = 0;
  lo = 0;
  hi = 0;

  constructor(index: number) {
    this.index = index;
  }

  reduce(
    n: PNode,
    first: number,
    end: number,
    test: Test | null,
    offsets: Uint8Array | null,
    selected: number,
    decoded: Float64Array,
    meter: Meter,
  ): boolean {
    const c = this.index;
    const packed = n.packed;
    if (!this.values) {
      if (offsets) {
        this.count = 0;
        for (let j = 0; j < selected; j++) if (!colIsNull(n, first + offsets[j]!, c)) this.count++;
      } else if (packed) this.count = end - first - packed.fixedNullCount(c, first, end);
      else {
        this.count = 0;
        for (let i = first; i < end; i++) if (!colIsNull(n, i, c)) this.count++;
      }
      return true;
    }
    if (!packed) return false;
    // With no selection or NULLs, fold the plain words in place. The
    // common sign bias preserves ordering and can be removed at the end.
    if (!test && !offsets) {
      const at = denseBody(packed, c, first, end);
      if (at >= 0) {
        const size = end - first;
        const view = new DataView(packed.payload.buffer, packed.payload.byteOffset + at, size * 4);
        let lo = 0xffffffff,
          hi = 0,
          sum = 0;
        for (let j = 0; j < size * 4; j += 4) {
          const x = view.getUint32(j);
          sum += x;
          lo = Math.min(lo, x);
          hi = Math.max(hi, x);
        }
        meter.paths?.record("decode/integer", size, 0, size * 4);
        this.count = size;
        this.sum = sum - 0x80000000 * size;
        this.lo = lo - 0x80000000;
        this.hi = hi - 0x80000000;
        return true;
      }
    }
    const region = packed.narrowRegion(c);
    // The first bitmap byte is a hint only. With at most one present
    // slot in the sample, gather present slots instead of decoding a run.
    let rows = offsets && !test ? offsets : null;
    let length = rows ? selected : end - first;
    const sample = region ? ~packed.payload[region.bitmap + (first >> 3)]! & 255 : 0;
    if (region && !rows && (sample & (sample - 1)) === 0) {
      rows = this.present;
      length = presentRows(packed.payload, region.bitmap, first, end, rows);
    }
    const batch = region && sample === 255 && length * 2 >= end - first;
    if (batch && !decodeWindow(packed, c, first, end, decoded, meter)) return false;
    let count = 0;
    let sum = 0;
    let lo = Infinity;
    let hi = -Infinity;
    // Only signed 16/32-bit inputs can request a sum. A window fits exactly.
    for (let j = 0; j < length; j++) {
      const i = first + (rows ? rows[j]! : j);
      const x = batch
        ? decoded[i - first]!
        : region
          ? narrowSlot(region, packed.payload, i)
          : packed.numSlot(i, c);
      if (Number.isNaN(x)) return false;
      if (x === NULL_INTEGER || (test && !test.test(x))) continue;
      if (offsets && test) offsets[count] = i - first;
      count++;
      if (this.needSum) sum += x;
      lo = Math.min(lo, x);
      hi = Math.max(hi, x);
    }
    if (!batch && length) meter.paths?.record("decode/integer", length, 0);
    this.count = count;
    this.sum = sum;
    this.lo = lo;
    this.hi = hi;
    return true;
  }
}

function denseBody(p: PackedLeaf, c: number, first: number, end: number) {
  const r = p.narrowRegion(c);
  if (r?.width !== 4 || r.lazy !== 0) return -1;
  // Boundary bytes may include another window. An adjacent NULL merely
  // sends this window through the ordinary selected-slot reader.
  const stop = r.bitmap + Math.ceil(end / 8);
  for (let j = r.bitmap + (first >> 3); j < stop; j++) {
    if (p.payload[j] !== 0) return -1;
  }
  return r.body + 4 * first;
}

// Read signed words from the borrowed page. Once both columns are known
// to be present, a single mask selects both totals and both extrema.
function reducePair(
  p: PackedLeaf,
  first: number,
  end: number,
  left: Column,
  right: Column,
  range: ReturnType<typeof wordRange>,
): boolean {
  const xAt = denseBody(p, left.index, first, end);
  const yAt = denseBody(p, right.index, first, end);
  if (xAt < 0 || yAt < 0) return false;
  const { start, span } = range;
  const { buffer, byteOffset, byteLength } = p.payload;
  const view = new DataView(buffer, byteOffset, byteLength);
  let loX = 0x7fffffff,
    loY = 0x7fffffff;
  let hiX = -0x80000000,
    hiY = -0x80000000;
  let sumX = 0,
    sumY = 0,
    count = 0;
  for (let j = 0; j < 4 * (end - first); j += 4) {
    const x = view.getInt32(xAt + j) ^ -0x80000000;
    const y = view.getInt32(yAt + j) ^ -0x80000000;
    const mask = -Number((x - start) >>> 0 <= span);
    count -= mask;
    const a = x & mask,
      b = y & mask;
    sumX += a;
    sumY += b;
    const low = ~mask & 0x7fffffff;
    const high = ~mask & -0x80000000;
    loX = Math.min(loX, a | low);
    loY = Math.min(loY, b | low);
    hiX = Math.max(hiX, a | high);
    hiY = Math.max(hiY, b | high);
  }
  left.count = right.count = count;
  left.sum = sumX;
  right.sum = sumY;
  left.lo = loX;
  left.hi = hiX;
  right.lo = loY;
  right.hi = hiY;
  return true;
}

// Reduce one lane at a time only when every intermediate sum fits, even
// if later inputs would cancel an overflow. These inputs are at most i32.
export function safeLaneSums(accs: Acc[], size: number): boolean {
  for (const a of accs) {
    if (a.plan !== "sumInt") continue;
    const margin = BigInt(size) << 31n;
    if (a.sumInt < minOf("i64") + margin || a.sumInt > maxOf("i64") - margin) return false;
  }
  return true;
}

class WholeFold {
  readonly columns: Column[] = [];
  readonly slots: (Column | null)[] = [];
  readonly test: Test | null;
  readonly decoded = new Float64Array(INTEGER_BATCH);
  cost: bigint;
  lengths?: Column;
  filterCost = 0n;
  decimalWork = 0;
  readonly exact: { indices: number[]; col: number; count: number; next?: SmallSum }[] = [];
  selection: ReturnType<typeof bindSelection> = null;
  pair: ReturnType<typeof wordRange> | null = null;
  hasSum = false;
  offsets: Uint8Array | null = null;

  constructor(test: Test | null) {
    this.test = test;
    this.cost = test?.cost ?? 0n;
    if (test) this.column(test.lhs.index).values = true;
  }

  column(c: number): Column {
    const existing = this.columns.find((col) => col.index === c);
    if (existing) return existing;
    const col = new Column(c);
    this.columns.push(col);
    return col;
  }

  // Return -1 to resume with the record reader before committing any
  // changes. Check every possible prefix for SUM overflow.
  reduce(n: PNode, first: number, end: number, accs: Acc[], meter: Meter): number {
    const size = end - first;
    let cost = this.cost === 0n ? 0n : this.cost * BigInt(size);
    if (cost && meter.pendingTrips(cost)) return -1;
    if (this.hasSum && !safeLaneSums(accs, size)) return -1;
    // The predicate column comes first. Other columns gather only the
    // selected offsets, preserving each operand's independent NULLs.
    let kept = size;
    if (this.lengths) {
      const col = this.lengths;
      const p = n.packed;
      const counts = p?.arrayCounts(col.index);
      if (!p || counts === undefined) return -1;
      let count = 0,
        sum = 0,
        lo = 255,
        hi = 0;
      for (let i = first; i < end; i++) {
        const length = p.payload[counts + i]!;
        if (length === 255) continue;
        count++;
        sum += length;
        lo = Math.min(lo, length);
        hi = Math.max(hi, length);
      }
      col.count = count;
      col.sum = sum;
      col.lo = lo;
      col.hi = hi;
    } else if (this.selection) {
      if (!n.packed) return -1;
      kept = this.selection.select(n.packed, first, end, meter);
      if (kept < 0) return -1;
      const { inputs, rows } = this.selection;
      cost = this.selection.cost;
      for (const col of this.columns) {
        const xs = inputs.get(col.index);
        if (!xs) {
          if (!col.reduce(n, first, end, null, rows, kept, this.decoded, meter)) return -1;
          continue;
        }
        let count = 0,
          sum = 0,
          lo = Infinity,
          hi = -Infinity;
        for (let i = 0; i < kept; i++) {
          const x = xs[rows[i]!]!;
          if (x === NULL_INTEGER) continue;
          count++;
          if (col.needSum) sum += x;
          lo = Math.min(lo, x);
          hi = Math.max(hi, x);
        }
        col.count = count;
        col.sum = sum;
        col.lo = lo;
        col.hi = hi;
      }
    } else if (
      this.pair &&
      n.packed &&
      reducePair(n.packed, first, end, this.columns[0]!, this.columns[1]!, this.pair)
    ) {
      meter.paths?.record("decode/integer", size, 0, size * 8);
      kept = this.columns[0]!.count;
    } else {
      for (let j = 0; j < this.columns.length; j++) {
        const col = this.columns[j]!;
        const test = j === 0 ? this.test : null;
        if (!col.reduce(n, first, end, test, this.offsets, kept, this.decoded, meter)) return -1;
        if (test) kept = col.count;
      }
    }
    this.decimalWork = 0;
    if (this.exact.length) {
      if (!n.packed) return -1;
      // SUM(bigint) and AVG use decimal transitions. Keep every prefix
      // in the same order as the scalar fold, and publish the private
      // totals only once all operands have been admitted.
      const rows = this.selection?.rows;
      for (const item of this.exact) {
        const { sumDec, sumN, sumNS, sumHigh } = accs[item.indices[0]!]!;
        const next = { sumDec, sumN, sumNS, sumHigh };
        const xs =
          this.selection?.inputs.get(item.col) ??
          (kept * 2 >= size && decodeWindow(n.packed, item.col, first, end, this.decoded, meter)
            ? this.decoded
            : undefined);
        const read = xs ? undefined : n.packed.bindNumSlot(item.col);
        let count = 0;
        let units = 0;
        for (let i = 0; i < kept; i++) {
          const offset = rows ? rows[i]! : i;
          const at = first + offset;
          const x = xs ? xs[offset]! : read ? read(at) : n.packed.numSlot(at, item.col);
          if (x === NULL_INTEGER) continue;
          if (Number.isNaN(x)) return -1;
          const work = foldSmallCoefficient(next, x, 0);
          if (work < 0) return -1;
          units += work;
          count++;
        }
        this.decimalWork += units * item.indices.length;
        item.count = count;
        item.next = next;
      }
    }
    this.filterCost = this.lengths ? 0n : cost;
    if (cost) meter.charge(cost);
    for (let i = 0; i < accs.length; i++) {
      const a = accs[i]!;
      const col = this.slots[i];
      if (!col) {
        if (a.plan === "countStar") a.count += BigInt(kept);
      } else if (col.count !== 0) {
        if (a.plan === "count") a.count += BigInt(col.count);
        else if (a.plan === "sumInt") {
          a.sumInt += BigInt(col.sum);
          a.seen = true;
        } else {
          const min = a.plan === "min";
          const x = min ? col.lo : col.hi;
          const value = BigInt(x);
          if (
            a.cur === null ||
            ((a.cur.kind === "int" || a.cur.kind === "host") &&
              (min ? value < a.cur.int! : value > a.cur.int!))
          )
            a.cur = col.host ? intEntryValue(col.host, value) : intValue(value);
        }
      }
    }
    for (const item of this.exact) {
      if (!item.count) continue;
      const next = item.next!;
      for (const index of item.indices) {
        const a = accs[index]!;
        a.sumN = next.sumN;
        a.sumNS = next.sumNS;
        a.sumHigh = next.sumHigh;
        if (a.plan === "avg") a.count += BigInt(item.count);
        else a.seen = true;
      }
    }
    return kept;
  }
}

export function bindWholeFold(
  plan: SelectPlan,
  types: ColType[],
  params: Value[],
  cardinalities: (Cardinality | undefined)[],
): WholeFold | null {
  const integer = (c: number, wide = false) => {
    const t = types[c];
    return t?.kind === "scalar" && integerColumn(t) && (wide || classBodyWidth(t.scalar) <= 4);
  };
  let filter = plan.filter;
  if (cardinalities.length) {
    // Only an unfiltered scan of a single packed array can skip per-row
    // spill accounting. The record reader handles all other lengths.
    if (filter) return null;
    const fold = new WholeFold(null);
    for (const [s, spec] of plan.aggSpecs.entries()) {
      if (spec.plan === "countStar") {
        fold.slots.push(null);
        continue;
      }
      const input = cardinalities[s];
      if (!input || (fold.lengths && input.index !== fold.lengths.index)) return null;
      fold.lengths ??= fold.column(input.index);
      fold.slots.push(fold.lengths);
      fold.cost += COSTS.operatorEval;
      if (spec.plan === "sumInt") fold.hasSum = true;
    }
    return fold;
  }
  let test: Test | null = null;
  if (
    filter?.kind === "compare" &&
    !plan.aggSpecs.some((s) => s.plan === "sumDecimal" || s.plan === "avg")
  ) {
    if (filter.rhs.kind === "param") {
      const p = params[filter.rhs.index];
      if (p?.kind === "int") filter = { ...filter, rhs: { kind: "constInt", value: p.int } };
    }
    test = integerPredicate(filter);
    if (test && !integer(test.lhs.index)) test = null;
  }
  const fold = new WholeFold(test);
  if (filter && !test) {
    fold.selection = bindSelection(filter, types, params);
    if (!fold.selection) return null;
  }
  // Successful text windows have examined every touched variable slot
  // and accepted only inline bodies. All other forms need laneScanUnits.
  const mask = plan.relMasks[0]!;
  for (let c = 0; c < mask.length; c++)
    if (mask[c] && fixedValueWidth(types[c]!) === null && !fold.selection?.text.has(c)) return null;
  for (const spec of plan.aggSpecs) {
    if (spec.plan === "countStar") {
      fold.slots.push(null);
      continue;
    }
    if (spec.operand?.kind !== "column") return null;
    const c = spec.operand.index;
    if (spec.plan === "sumDecimal" || spec.plan === "avg") {
      if (!integer(c, true)) return null;
      const prior = fold.exact.find((item) => item.col === c);
      if (prior) prior.indices.push(fold.slots.length);
      else fold.exact.push({ indices: [fold.slots.length], col: c, count: 0 });
      fold.slots.push(null);
      continue;
    }
    const col = fold.column(c);
    if (spec.plan === "count") {
      if (fixedValueWidth(types[c]!) === null && !fold.selection?.text.has(c)) return null;
    } else if (spec.plan === "sumInt" || spec.plan === "min" || spec.plan === "max") {
      if (!integer(c, spec.plan !== "sumInt")) return null;
      col.values = true;
      if (spec.plan === "sumInt") {
        col.needSum = true;
        fold.hasSum = true;
      } else col.host = spec.integerResult;
    } else return null;
    fold.slots.push(col);
  }
  if (test && fold.columns.length > 1) fold.offsets = new Uint8Array(256);
  if (test && fold.columns.length === 2 && fold.columns[1]!.values) fold.pair = wordRange(test);
  return fold;
}
