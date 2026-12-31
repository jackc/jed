// Immutable CTE blocks. Selection and aggregate state belong to each reader.
import { COSTS, MEMORY_ROW, MEMORY_VALUE } from "./costs.ts";
import type { Meter, QueryAccount } from "./cost.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import type { Acc, RExpr, SelectPlan } from "./executor.ts";
import { hostColType } from "./catalog.ts";
import { type HostTypeEntry, hostValueOf, intEntryValue } from "./host_type.ts";
import { ByteGroupSlot } from "./typed_group_keys.ts";
import { bindPredicate, TextSlot } from "./pipeline_text.ts";
import { decimalComparison, decimalPayload, fixedInput } from "./pipeline_decimal.ts";
import { rowBytesMasked } from "./memsize.ts";
import type { KeyBound } from "./pmap.ts";
import type { Row, TableStore } from "./storage.ts";
import { inRange, isText } from "./types.ts";
import { Decimal } from "./decimal.ts";
import {
  decimalValue,
  textValue,
  intValue,
  nullValue,
  float32Value,
  float64Value,
} from "./value.ts";
import { floatProjection } from "./pipeline_float.ts";
import { bindColumnWindow, type ColumnProjection, type FloatView } from "./integer_window.ts";
import {
  IntegerInputs,
  type IntegerReader,
  INTEGER_BATCH,
  NULL_INTEGER,
  integerColumn,
  integerPredicate,
  integerProjection,
  integerReader,
} from "./integer_pipeline.ts";

// Float64Array preserves both IEEE widths without widening their declared type.
// Store a separate validity map only for blocks that contain a NULL.
export type FloatLane = {
  kind: "float";
  width: "f32" | "f64";
  missing: (Uint8Array | undefined)[];
};
// One arena per sealed block. A present slot addresses (block, row)
// at stride INTEGER_BATCH even when a block ends early. Empty payloads
// have equal offsets. Only NULL_INTEGER represents a missing value.
export type ByteBody = { bytes: Uint8Array; points: number };
export type ByteLane = {
  kind: "bytes";
  host?: HostTypeEntry;
  // A joined view addresses immutable input bodies by match position.
  // Sealing an owned result replaces this view with packed blocks.
  at?: (ordinal: number) => ByteBody | undefined;
  blocks: { bytes: Uint8Array; offsets: Uint32Array; points?: Uint32Array }[];
  payload: number;
};
export type CoefficientLane = {
  kind: "decimal";
  scale: number;
  blocks: { values: bigint[]; offsets: Uint32Array }[];
  payload: number;
};
export type PayloadLane = ByteLane | CoefficientLane;
export type PayloadColumns = (PayloadLane | undefined)[];
type PayloadSource =
  | { kind: "bytes"; slot: ByteGroupSlot | TextSlot; lane: ByteLane; columns: number[] }
  | {
      kind: "decimal";
      slot: NonNullable<ReturnType<typeof fixedInput>>;
      lane: CoefficientLane;
      columns: number[];
    };

const decoder = new TextDecoder("utf-8", { ignoreBOM: true });
// During capture an ordinal holds the source offset. Publish the
// owned ordinal only after the complete logical payload is admitted.
export function sealBytes(
  lane: ByteLane,
  ordinals: Float64Array,
  offsets: Uint32Array,
  buffers: Uint8Array[],
  points?: Uint32Array,
) {
  const bytes = new Uint8Array(offsets[ordinals.length]!);
  const base = lane.blocks.length * INTEGER_BATCH;
  for (let j = 0; j < ordinals.length; j++) {
    const from = ordinals[j]!;
    if (from === NULL_INTEGER) continue;
    const dest = offsets[j]!;
    const length = offsets[j + 1]! - dest;
    bytes.set(buffers[j]!.subarray(from, from + length), dest);
    ordinals[j] = base + j;
  }
  lane.blocks.push({ bytes, offsets, points });
}

export function coefficientAt(lane: CoefficientLane, ordinal: number) {
  return lane.blocks[Math.floor(ordinal / INTEGER_BATCH)]!.values[ordinal % INTEGER_BATCH]!;
}
export function payloadValue(lane: PayloadLane, ordinal: number) {
  if (ordinal === NULL_INTEGER) return nullValue();
  if (lane.kind === "decimal")
    return decimalValue(Decimal.fromCoefficient(coefficientAt(lane, ordinal), lane.scale));
  if (lane.at) {
    const { bytes } = lane.at(ordinal)!;
    return lane.host ? hostValueOf(lane.host, bytes.slice()) : textValue(decoder.decode(bytes));
  }
  const { bytes, offsets } = lane.blocks[Math.floor(ordinal / INTEGER_BATCH)]!;
  const j = ordinal % INTEGER_BATCH;
  if (!lane.host) return textValue(decoder.decode(bytes.subarray(offsets[j], offsets[j + 1])));
  return hostValueOf(lane.host, bytes.slice(offsets[j], offsets[j + 1]));
}

export type IntegerBlocks = {
  floats?: (FloatLane | undefined)[];
  payloads?: PayloadColumns;
  // The block stores the primitive carrier. Ordinary consumers still
  // need its nominal SQL type when a value crosses the row boundary.
  hosts?: HostTypeEntry[];
  // First logical ordinal for each equivalent projected column.
  aliases?: number[];
  blocks: Float64Array[][];
  length: number;
  rowBytes: number;
};

export type CteBuffer = Row[] | IntegerBlocks;

// A projection window keeps the same scratch arrays until the end of
// the scan. Copy each distinct slot once, retaining every logical column
// (and its charge) in the sealed result. A tail can span several leaves.
export function integerBlockWriter(
  data: IntegerBlocks,
  columns: Float64Array[],
  floats?: (FloatView | undefined)[],
) {
  const inputs = [...new Set(columns)];
  const aliases = inputs.length === columns.length ? null : columns.map((c) => inputs.indexOf(c));
  if (aliases) {
    const first = inputs.map((c) => columns.indexOf(c));
    data.aliases = aliases.map((c) => first[c]!);
  }
  let block: Float64Array[] = [];
  let used = 0;
  // A floating-point column needs a separate NULL map. Copy selected
  // positions in the same order as the values, including across a seal.
  type Mask = { input: Uint8Array; blocks: FloatLane["missing"]; current?: Uint8Array };
  const masks = data.floats?.flatMap<Mask>((lane, c) =>
    lane?.kind === "float" ? [{ input: floats![c]!.missing!, blocks: lane.missing }] : [],
  );

  function seal() {
    if (!used) return;
    if (used < INTEGER_BATCH)
      for (let c = 0; c < block.length; c++) block[c] = block[c]!.subarray(0, used);
    data.blocks.push(aliases ? aliases.map((c) => block[c]!) : block);
    if (masks) {
      for (const mask of masks) {
        mask.blocks.push(mask.current);
        mask.current = undefined;
      }
    }
    used = 0;
  }
  function append(rows: Uint8Array, count: number) {
    let start = 0;
    while (start < count) {
      if (!used) {
        const storage = new Float64Array(inputs.length * INTEGER_BATCH);
        block = inputs.map((_, i) => storage.subarray(i * INTEGER_BATCH, (i + 1) * INTEGER_BATCH));
      }
      const n = Math.min(count - start, INTEGER_BATCH - used);
      const first = rows[start]!;
      const contiguous = rows[start + n - 1] === first + n - 1;
      for (let c = 0; c < inputs.length; c++) {
        const src = inputs[c]!,
          dest = block[c]!;
        if (contiguous) dest.set(n === src.length ? src : src.subarray(first, first + n), used);
        else for (let j = 0; j < n; j++) dest[used + j] = src[rows[start + j]!]!;
      }
      if (masks) {
        for (const mask of masks) {
          for (let j = 0; j < n; j++) {
            if (!mask.input[rows[start + j]!]) continue;
            mask.current ??= new Uint8Array(INTEGER_BATCH);
            mask.current[used + j] = 1;
          }
        }
      }
      used += n;
      start += n;
      if (used === INTEGER_BATCH) seal();
    }
    data.length += count;
  }
  return { append, seal };
}

export function cteBytes(acct: QueryAccount, buf: CteBuffer): number {
  return Array.isArray(buf)
    ? acct.measureRows(buf)
    : buf.rowBytes * buf.length + payloadBytesOf(buf.payloads);
}

export function payloadBytesOf(columns?: PayloadColumns, mask?: boolean[]): number {
  return columns?.reduce((n, col, i) => n + (col && mask?.[i] !== false ? col.payload : 0), 0) ?? 0;
}

// Fold a single projected integer column into the ordered point list.
// The subquery keeps the original result reservation.
export function* integerListSteps(data: IntegerBlocks) {
  const out: Row = [];
  for (const block of data.blocks) {
    if (shouldCooperate(block[0]!.length)) yield COOPERATE;
    for (const x of block[0]!) out.push(x === NULL_INTEGER ? nullValue() : intValue(BigInt(x)));
  }
  return out;
}

// Called only for a reference that needs rows, after charging its full scan.
export function* integerRowsSteps(
  data: IntegerBlocks,
  meter: Meter,
  mask: boolean[],
): Steps<Row[]> {
  const rows: Row[] = [];
  for (const [b, block] of data.blocks.entries()) {
    if (shouldCooperate(block[0]!.length)) yield COOPERATE;
    for (let i = 0; i < block[0]!.length; i++) {
      if (data.floats || data.hosts || data.payloads) {
        const row = block.map((col, c) => {
          const body = data.payloads?.[c];
          if (body) return mask[c] === false ? nullValue() : payloadValue(body, col[i]!);
          const lane = data.floats?.[c];
          if (lane?.kind === "float") {
            if (lane.missing[b]?.[i]) return nullValue();
            return lane.width === "f32" ? float32Value(col[i]!) : float64Value(col[i]!);
          }
          if (col[i] === NULL_INTEGER) return nullValue();
          const host = data.hosts?.[c];
          return host ? intEntryValue(host, BigInt(col[i]!)) : intValue(BigInt(col[i]!));
        });
        meter.admitRowMasked(row, mask);
        rows.push(row);
        continue;
      }
      meter.reserveQuery(data.rowBytes);
      rows.push(
        block.map((col) => (col[i] === NULL_INTEGER ? nullValue() : intValue(BigInt(col[i]!)))),
      );
    }
  }
  return rows;
}

export function* integerBlocksSteps(
  plan: SelectPlan,
  store: TableStore,
  bound: KeyBound,
  gather: boolean,
  meter: Meter,
  sink: { plan: SelectPlan; filter: RExpr | null } | null,
  costs?: import("./typed_chain.ts").ChainCosts,
): Steps<IntegerBlocks | null> {
  let hosts: HostTypeEntry[] | undefined;
  const types = store.columnTypes();
  const payloads: PayloadColumns = [];
  const sources = new Map<number, PayloadSource>();
  for (const [c, t] of (sink?.plan ?? plan).columnTypes.entries()) {
    const e = plan.projections[c];
    if (
      !sink &&
      e?.kind === "column" &&
      (t.kind === "text" ||
        t.kind === "decimal" ||
        (t.kind === "host" && t.t.cls === "varbytes" && !t.t.inline && !t.t.storedValid))
    ) {
      const source = types[e.index];
      if (source?.kind !== "scalar" || source.host !== (t.kind === "host" ? t.t : undefined))
        return null;
      let binding = sources.get(e.index);
      if (!binding) {
        if (t.kind === "decimal") {
          const d = source.fixedDec;
          const slot = d && fixedInput(e.index, d.scale, d.width);
          if (!slot) return null;
          binding = {
            kind: "decimal",
            slot,
            lane: { kind: "decimal", scale: slot.scale, blocks: [], payload: 0 },
            columns: [],
          };
        } else {
          if (t.kind === "text" && !isText(source.scalar)) return null;
          const host = source.host;
          binding = {
            kind: "bytes",
            slot: host
              ? new ByteGroupSlot(e.index, host, source.hostWidth ?? 0)
              : new TextSlot(e.index),
            lane: { kind: "bytes", host, blocks: [], payload: 0 },
            columns: [],
          };
        }
        sources.set(e.index, binding);
      }
      binding.columns.push(c);
      payloads[c] = binding.lane;
      continue;
    }
    if (t.kind !== "host") continue;
    if (!integerColumn(hostColType(t.t)) || t.t.valueKind) return null;
    hosts ??= [];
    hosts[c] = t.t;
  }
  // With no inline sink the filter and column writers visit a range
  // separately. Bound their shared scratch as for the inline stage.
  const width = Math.max(1, Math.min(INTEGER_BATCH, Math.floor(4096 / plan.projections.length)));
  const inputs = new IntegerInputs(types, plan.filter, plan.projections, sink ? 0 : width);
  const dynamic = { units: 0n, decimal: 0, textBytes: 0 };
  const predicate =
    plan.filter &&
    bindPredicate(plan.filter, [], dynamic, (e) => {
      const cmp = integerPredicate(e);
      const read = cmp && integerReader(cmp.lhs, inputs);
      if (!read || !cmp) return decimalComparison(e, inputs, undefined, [], dynamic);
      return (node, i) => {
        const x = read(node, i);
        dynamic.units += cmp.cost;
        return Number.isNaN(x) ? null : cmp.test(x);
      };
    });
  if (plan.filter && !predicate) return null;
  const cols: (IntegerReader | null)[] = [];
  const floats: ReturnType<typeof floatProjection>[] = [];
  const lanes: FloatLane[] = [];
  const touched = new Set<number>();
  let project = COSTS.rowProduced;
  for (const expr of plan.projections) {
    if (gather && expr.kind === "column") touched.add(expr.index);
    if (payloads[cols.length]) {
      cols.push(null);
      continue;
    }
    const p = integerProjection(expr, inputs);
    if (p) {
      project += p.cost;
      cols.push(p.read);
      continue;
    }
    const f = !sink && floatProjection(expr, inputs);
    if (!f) return null;
    lanes[cols.length] = { kind: "float", width: f.width, missing: [] };
    floats[cols.length] = f;
    project += f.cost;
    cols.push(null);
  }
  const slots = sink ? cols.map(() => new Float64Array(width)) : undefined;
  const test = sink?.filter && integerPredicate(sink.filter);
  if (sink?.filter && !test) return null;
  const output: IntegerReader[] = [];
  let emit = 0n;
  if (sink) {
    emit = COSTS.rowProduced;
    for (const e of sink.plan.projections) {
      const p = integerProjection(e, inputs, slots);
      if (!p) return null;
      output.push(p.read);
      emit += p.cost;
    }
  }
  const writers = sink ? output : cols;
  let skip = Number(plan.offset ?? 0n);
  let left = Number(plan.limit ?? Number.POSITIVE_INFINITY);
  let outerSkip = Number(sink?.plan.offset ?? 0n);
  let outerLeft = Number(sink?.plan.limit ?? Number.POSITIVE_INFINITY);
  if (
    [skip, left, outerSkip, outerLeft].some((n) => Number.isFinite(n) && !Number.isSafeInteger(n))
  )
    return null;
  const eager = gather && !store.isFileBacked() ? MEMORY_ROW + MEMORY_VALUE * types.length : 0;
  const gatherBytes = eager ? 0 : MEMORY_VALUE * touched.size;
  let held = 0;
  let inputBytes = 0;
  const rowBytes = MEMORY_ROW + MEMORY_VALUE * writers.length;
  const unit = COSTS.storageRowRead;
  const data: IntegerBlocks = { blocks: [], length: 0, rowBytes, hosts };
  if (payloads.length) data.payloads = payloads;
  if (lanes.length) data.floats = lanes;
  const mark = meter.mark();
  const units = yield* store.overlapScanUnitsSteps(bound, plan.relMasks[0]!);
  // Deferred reads must be handled by the ordinary scan, in its own order.
  if (data.payloads && (units.slabs || units.pages !== store.overlapNodeCount(bound))) return null;
  meter.charge(
    COSTS.pageRead * BigInt(units.pages) +
      COSTS.valueDecompress * BigInt(units.slabs) +
      COSTS.indexFetch * BigInt(store.pointFetches(bound)),
  );
  if (costs) costs.scan = meter.accrued;
  // A plain forward scan reads a contiguous source range. For reverse
  // scans the selection vector records positions in consumption order.
  const reverse = plan.phys.pkReverse;
  const step = reverse ? -1 : 1;
  const keep = predicate || slots || reverse ? new Uint32Array(width) : null;
  const projections: ColumnProjection[] = [
    { filter: plan.filter, expressions: plan.projections, filterWork: dynamic },
  ];
  if (sink) projections.push({ filter: sink.filter, expressions: sink.plan.projections });
  const window = !reverse && !data.payloads ? bindColumnWindow(types, projections, null) : null;
  const writer = window && integerBlockWriter(data, window.values!, window.floats);
  const cursor = store.scanRowsStepsIter(bound, reverse);
  let declined = false;
  let payload = 0;
  try {
    yield* cursor.foldPrefixSteps(width, (node, first, end) => {
      meter.guard();
      declined = true;
      let count = 0;
      dynamic.units = 0n;
      dynamic.decimal = 0;
      let projected = 0;
      const priorSkip = skip,
        outerPriorSkip = outerSkip;
      let i = first;
      let start = first;
      const selected =
        window &&
        node.packed &&
        !skip &&
        !outerSkip &&
        left >= end - first &&
        outerLeft >= end - first
          ? window.run(node.packed, undefined, first, end, meter, node)
          : -1;
      // Only the ordered loop needs the per-position column cache.
      if (selected < 0) inputs.reset(reverse ? end + 1 : first);
      if (selected >= 0) {
        count = selected;
        projected = window!.counts[1]!;
        left -= projected;
        outerLeft -= count;
        i = end;
      } else if (!keep) {
        const skipped = Math.min(skip, end - first);
        skip -= skipped;
        start += skipped;
        count = projected = Math.min(left, end - start);
        left -= count;
        i = start + count;
      } else {
        for (; i !== end && left > 0 && outerLeft > 0; i += step) {
          if (predicate) {
            const pass = predicate(node, i);
            if (pass === null) return false;
            if (!pass) continue;
          }
          if (skip > 0) {
            skip--;
            continue;
          }
          left--;
          projected++;
          if (slots) {
            // Every demanded inner expression runs, even when this output
            // position will be overwritten by a later surviving row.
            for (let c = 0; c < cols.length; c++) {
              const x = cols[c]!(node, i);
              if (Number.isNaN(x)) return false;
              slots[c]![count] = x;
            }
            if (test && !test.test(slots[test.lhs.index]![count]!)) continue;
            if (outerSkip > 0) {
              outerSkip--;
              continue;
            }
            outerLeft--;
            keep[count] = count;
          } else keep[count] = i;
          count++;
        }
      }
      const scanned = Math.abs(i - first);
      const filter = dynamic.units + BigInt(dynamic.decimal) * COSTS.decimalWork;
      const total =
        filter +
        unit * BigInt(scanned) +
        (project + (test?.cost ?? 0n)) * BigInt(projected) +
        emit * BigInt(count);
      // An eager scan owns every input, then only survivors overlap the result.
      if (eager && data.payloads) {
        for (let j = first; j !== i; j += step)
          inputBytes += rowBytesMasked(node.vals[j]!, plan.relMasks[0]!);
      } else inputBytes += eager * scanned;
      const fixed = (rowBytes + gatherBytes + eager) * (data.length + count);
      const peak = Math.max(inputBytes, fixed + payload);
      if (!meter.query.tryReserve(peak - held)) return false;
      held = peak;
      if (count > 0 && selected >= 0) {
        writer!.append(window!.rows, count);
      } else if (count > 0) {
        // A short final LIMIT or an unbound leaf can enter the ordered
        // writer between packed windows. Publish the preceding tail first.
        writer?.seal();
        const block: Float64Array[] = [];
        // The gathered input owns one copy per source column. The
        // materialized result owes its payload for every logical alias.
        const buffers: Uint8Array[] = [];
        for (const { kind, slot, lane, columns } of sources.values()) {
          const ordinals = new Float64Array(count);
          const offsets = new Uint32Array(count + 1);
          const base = lane.blocks.length * INTEGER_BATCH;
          const points = kind === "bytes" && !lane.host ? new Uint32Array(count) : undefined;
          const coefficients: bigint[] = [];
          let size = 0;
          if (kind === "decimal") {
            for (let j = 0; j < count; j++) {
              const x = slot.read(node, keep ? keep[j]! : start + j);
              if (x === undefined) return false;
              ordinals[j] = x === null ? NULL_INTEGER : base + j;
              if (x !== null) {
                coefficients[j] = x;
                size += decimalPayload(x);
              }
              offsets[j + 1] = size;
            }
          } else {
            for (let j = 0; j < count; j++) {
              if (!slot.read(node, keep ? keep[j]! : start + j)) return false;
              ordinals[j] = slot.missing ? NULL_INTEGER : slot.start;
              if (!slot.missing) {
                buffers[j] = slot.buf;
                size += slot.end - slot.start;
                if (points && "points" in slot) points[j] = slot.points;
                if (size > 0xffffffff) return false;
              }
              offsets[j + 1] = size;
            }
            slot.release();
          }
          payload += size * (columns.length + Number(gather));
          if (fixed + payload > held) {
            if (!meter.query.tryReserve(fixed + payload - held)) return false;
            held = fixed + payload;
          }
          if (kind === "decimal") lane.blocks.push({ values: coefficients, offsets });
          else {
            sealBytes(lane, ordinals, offsets, buffers, points);
          }
          lane.payload += size;
          for (const c of columns) block[c] = ordinals;
        }
        for (let c = 0; c < writers.length; c++) {
          if (payloads[c]) continue;
          const values = new Float64Array(count);
          const get = writers[c];
          if (!get) {
            const read = floats[c]!.read;
            let missing: Uint8Array | undefined;
            for (let j = 0; j < count; j++) {
              const x = read(node, keep ? keep[j]! : start + j);
              if (x === undefined) return false;
              if (x === null) {
                missing ??= new Uint8Array(count);
                missing[j] = 1;
              } else values[j] = x;
            }
            lanes[c]!.missing.push(missing);
            block[c] = values;
            continue;
          }
          for (let i = 0; i < count; i++) {
            const x = get(node, keep ? keep[i]! : start + i);
            if (Number.isNaN(x)) return false;
            values[i] = x;
          }
          block[c] = values;
        }
        data.blocks.push(block);
        data.length += count;
      }
      inputs.release();
      meter.charge(total);
      if (meter.paths) {
        meter.paths.record("scan/column", scanned, 0);
        if (predicate) meter.paths.record("filter/typed", scanned, 0);
        meter.paths.record("project/typed", scanned, 0);
      }
      if (costs) {
        costs.scan += COSTS.storageRowRead * BigInt(scanned);
        costs.stages[0]!.input += scanned;
        costs.stages[0]!.kept += projected + (priorSkip - skip);
        costs.stages[0]!.emitted += projected;
        if (sink) {
          costs.stages[1]!.input += projected;
          costs.stages[1]!.kept += count + (outerPriorSkip - outerSkip);
          costs.stages[1]!.emitted += count;
        }
        costs.stages[0]!.filter += filter;
        costs.stages[0]!.output += project * BigInt(projected);
        if (sink) costs.stages[1]!.filter += (test?.cost ?? 0n) * BigInt(projected);
      }
      declined = false;
      return left > 0 && outerLeft > 0;
    });
  } finally {
    yield* cursor.returnSteps();
  }
  if (declined) {
    meter.rewind(mark);
    return null;
  }
  writer?.seal();
  meter.releaseQuery(held - rowBytes * data.length - payloadBytesOf(data.payloads));
  return data;
}

// On a decline the caller discards its private accumulators and rewinds
// just the reference. The already-materialized producer remains charged.
export function* foldIntegerBlocksSteps(
  data: IntegerBlocks,
  plan: SelectPlan,
  filter: RExpr | null,
  accs: Acc[],
  budget: number,
  entry: number,
  meter: Meter,
  record: (scan: bigint, filter: bigint, kept: number) => void,
): Steps<boolean> {
  if (data.floats || data.payloads) return false;
  const test = filter && integerPredicate(filter);
  if (filter && !test) return false;
  const columns: number[] = [];
  for (const [i, a] of accs.entries()) {
    if (a.plan === "countStar") {
      columns.push(-1);
      continue;
    }
    const e = plan.aggSpecs[i]!.operand;
    if ((a.plan !== "count" && a.plan !== "sumInt") || e?.kind !== "column") return false;
    columns.push(e.index);
  }
  const bounded = budget > 0;
  const bytes = data.length * data.rowBytes;
  if (bounded && (bytes > budget || entry > budget)) return false;
  const scan = COSTS.cteScanRow * BigInt(data.length);
  if (!meter.query.tryReserve(bytes)) return false;
  meter.charge(scan);
  const fold = COSTS.aggregateAccumulate * BigInt(accs.length);
  const selection = new Uint16Array(INTEGER_BATCH);
  let kept = 0;
  for (const block of data.blocks) {
    meter.guard();
    const n = block[0]!.length;
    if (shouldCooperate(n)) yield COOPERATE;
    let count = 0;
    for (let i = 0; i < n; i++) {
      if (!test || test.test(block[test.lhs.index]![i]!)) selection[count++] = i;
    }
    const pending = (test?.cost ?? 0n) * BigInt(n) + fold * BigInt(count);
    meter.charge(pending);
    kept += count;
    for (let j = 0; j < accs.length; j++) {
      const a = accs[j]!;
      if (a.plan === "countStar") {
        a.count += BigInt(count);
        continue;
      }
      const col = block[columns[j]!]!;
      let valid = 0;
      let partial = 0;
      let low = 0;
      let high = 0;
      for (let k = 0; k < count; k++) {
        const v = col[selection[k]!]!;
        if (v === NULL_INTEGER) continue;
        valid++;
        if (a.plan === "sumInt") {
          partial += v;
          low = Math.min(low, partial);
          high = Math.max(high, partial);
        }
      }
      if (a.plan === "count") a.count += BigInt(valid);
      else if (valid > 0) {
        if (!inRange("i64", a.sumInt + BigInt(low)) || !inRange("i64", a.sumInt + BigInt(high)))
          return false;
        a.sumInt += BigInt(partial);
        a.seen = true;
      }
    }
  }
  // In a bounded plan the input transfers to a spool, which overlaps
  // the filtered spool. Only the latter survives into grouping.
  const filtered = kept * data.rowBytes;
  if (bounded) {
    if (!meter.query.tryReserve(filtered)) return false;
    meter.releaseQuery(bytes);
  } else meter.releaseQuery(bytes - filtered);
  const state = entry + (bounded ? MEMORY_ROW : 0);
  if (!meter.query.tryReserve(state)) return false;
  if (!bounded) meter.releaseQuery(state);
  const output = MEMORY_ROW + MEMORY_VALUE * accs.length;
  if (!meter.query.tryReserve(output)) return false;
  if (bounded) meter.releaseQuery(output + state);
  meter.releaseQuery(filtered);
  record(scan, (test?.cost ?? 0n) * BigInt(data.length), kept);
  return true;
}
