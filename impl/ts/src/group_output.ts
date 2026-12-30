// Resident synthetic rows stay in finalized columns until pulled. A spill
// or unsupported ordering reads these same slots in creation order.
import { chargeOrderInput } from "./key_meter.ts";
import { cancellationCheckpoint } from "./cancel.ts";
import { executionStopped, type Meter, type StateCharge } from "./cost.ts";
import { COSTS, MEMORY_DECIMAL_GROUP, MEMORY_ROW, MEMORY_VALUE } from "./costs.ts";
import { hostValueOf, intEntryValue, type HostTypeEntry } from "./host_type.ts";
import { Decimal } from "./decimal.ts";
import { decimalPayload } from "./pipeline_decimal.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import {
  type Acc,
  finalizeAcc,
  type Emitter,
  type OrderSlot,
  type SelectPlan,
  type EvalEnv,
  type RExpr,
  discardSafe,
  estimatorExpressionChildren,
} from "./executor.ts";
import { evalExprMaybeSteps, evalFilterMaybeSteps, isPendingEval } from "./eval.ts";
import { callsHostKernel } from "./session.ts";
import { NULL_INTEGER } from "./integer_pipeline.ts";
import { winnerText } from "./pipeline_text.ts";
import { compareBytes } from "./pmap.ts";
import type { Row } from "./storage.ts";
import type { GroupFold } from "./typed_chain.ts";
import { payloadBytes, utf8Length } from "./memsize.ts";
import {
  type Value,
  boolValue,
  float32Value,
  float64Value,
  floatTotalCmp,
  decimalValue,
  intValue,
  nullValue,
  textValue,
} from "./value.ts";

type Column = {
  payload: number;
} & (
  | { kind: "integer"; values: Float64Array; host?: HostTypeEntry }
  | { kind: "wide"; values: bigint[] }
  | { kind: "fixed"; values: (bigint | undefined)[]; scale: number }
  | { kind: "bool"; values: boolean[] }
  | { kind: "f32" | "f64"; values: number[] }
  | { kind: "other"; values: Value[] }
  | { kind: "string"; values: string[]; encoded: Uint8Array[] }
  | { kind: "bytes"; values: Uint8Array[]; host: HostTypeEntry }
  | { kind: "text"; values: (Uint8Array | undefined)[] }
  | { kind: "numeric"; values: (Decimal | null)[] }
);
export type GroupKey = Extract<
  Column,
  { kind: "integer" | "fixed" | "string" | "bytes" | "bool" | "f32" | "f64" }
>;
type NumericColumn = Extract<Column, { kind: "numeric" }>;
export type GroupOutput = { columns: Column[]; length: number };

// Transfer owned columns directly. Running totals need a per-group
// finalization pass, in original group and aggregate order.
export function* finalizeGroups(
  length: number,
  keys: GroupKey[],
  folds: GroupFold[],
): Steps<GroupOutput> {
  const columns: Column[] = keys;
  const pending: (
    | { kind: "numeric"; fold: Extract<GroupFold, { kind: "numeric" }>; col: NumericColumn }
    | {
        kind: "float";
        fold: Extract<GroupFold, { kind: "float" }>;
        col: Extract<Column, { kind: "f32" | "f64" }>;
      }
  )[] = [];
  for (const fold of folds) {
    if (fold.kind === "word") {
      if (fold.word.kind === "bool")
        columns.push({ kind: "bool", values: fold.values.map(Boolean), payload: 0 });
      else columns.push({ kind: fold.word.kind, values: fold.values, payload: 0 });
    } else if (fold.kind === "integer")
      columns.push({ kind: "integer", values: fold.values, payload: 0, host: fold.host });
    else if (fold.kind === "extremum")
      columns.push({
        kind: "fixed",
        values: fold.values,
        scale: fold.slot.scale,
        payload: fold.payload,
      });
    else if (fold.kind === "text")
      columns.push({ kind: "text", values: fold.bytes, payload: fold.payload });
    else if (fold.kind === "float") {
      const { totals, op } = fold;
      if (op === "count") columns.push({ kind: "integer", values: totals.counts!, payload: 0 });
      else if (op === "min" || op === "max")
        columns.push({ kind: totals.width, values: totals[op]!, payload: 0 });
      else {
        const col: Column = { kind: totals.width, values: new Array(length), payload: 0 };
        columns.push(col);
        pending.push({ kind: "float", fold, col });
      }
    } else {
      const col: NumericColumn = { kind: "numeric", values: new Array(length), payload: 0 };
      columns.push(col);
      pending.push({ kind: "numeric", fold, col });
    }
  }
  if (pending.length) {
    for (let i = 0; i < length; i++) {
      if (shouldCooperate()) yield COOPERATE;
      if ((i & 255) === 0) cancellationCheckpoint();
      for (let j = 0; j < pending.length; j++) {
        const f = pending[j]!;
        if (f.kind === "float") {
          const v = f.fold.totals.finish(i, f.fold.op === "avgFloat");
          if (v !== undefined) f.col.values[i] = v;
          continue;
        }
        const { fold, col } = f;
        const d = fold.totals.finish(i, fold.avg);
        col.values[i] = d;
        col.payload += (d?.limbs.length ?? 0) * MEMORY_DECIMAL_GROUP;
      }
    }
  }
  return { columns, length };
}

function read(col: Column, i: number): Value {
  if (col.kind === "integer") {
    const n = col.values[i]!;
    if (n === NULL_INTEGER) return nullValue();
    return col.host ? intEntryValue(col.host, BigInt(n)) : intValue(BigInt(n));
  }
  if (col.kind === "text") {
    const w = col.values[i];
    return w ? textValue(winnerText(w)) : nullValue();
  }
  const x = col.values[i];
  if (x == null) return nullValue();
  switch (col.kind) {
    case "fixed":
      return decimalValue(Decimal.fromCoefficient(col.values[i]!, col.scale));
    case "numeric":
      return decimalValue(col.values[i]!);
    case "wide":
      return intValue(col.values[i]!);
    case "string":
      return textValue(col.values[i]!);
    case "bytes":
      return hostValueOf(col.host, col.values[i]!);
    case "bool":
      return boolValue(col.values[i]!);
    case "f32":
      return float32Value(col.values[i]!);
    case "f64":
      return float64Value(col.values[i]!);
    case "other":
      return col.values[i]!;
  }
}

export function groupRow(groups: GroupOutput, i: number): Row {
  return groups.columns.map((col) => read(col, i));
}

function compare(col: Column, key: OrderSlot, i: number, j: number) {
  const a = col.values[i],
    b = col.values[j];
  // Positive infinity is a NULL marker only in safe integer vectors.
  const x = a == null || (col.kind === "integer" && a === NULL_INTEGER),
    y = b == null || (col.kind === "integer" && b === NULL_INTEGER);
  if (x || y) return x === y ? 0 : x === key.nullsFirst ? -1 : 1;
  let d: number;
  switch (col.kind) {
    case "integer":
      d = col.values[i]! - col.values[j]!;
      break;
    case "text":
    case "bytes":
      d = compareBytes(col.values[i]!, col.values[j]!);
      break;
    case "string":
      // A direct fold already owns strings. Encode a value only when
      // comparison reaches this key, then reuse its bytes across ties.
      col.encoded[i] ??= encoder.encode(col.values[i]!);
      col.encoded[j] ??= encoder.encode(col.values[j]!);
      d = compareBytes(col.encoded[i]!, col.encoded[j]!);
      break;
    case "fixed":
    case "wide":
      d = col.values[i]! < col.values[j]! ? -1 : col.values[i]! > col.values[j]! ? 1 : 0;
      break;
    case "numeric":
      d = col.values[i]!.cmpValue(col.values[j]!);
      break;
    case "bool":
      d = Number(col.values[i]) - Number(col.values[j]);
      break;
    case "f32":
    case "f64":
      d = floatTotalCmp(col.values[i]!, col.values[j]!);
      break;
    case "other":
      throw new Error("ordinary group ordering required");
  }
  return key.descending ? -d : d;
}

// Keep the worst retained position at the root. The ordinal tie breaker
// makes this prefix identical to the prefix of a stable full sort.
export function* orderedPositions(
  n: number,
  end: number,
  cmp: (a: number, b: number) => number,
): Steps<number[]> {
  const prefix = end <= n / 2 ? end : n;
  const positions = Array.from({ length: prefix }, (_, i) => i);
  if (prefix < n) {
    function down(i: number) {
      const x = positions[i]!;
      for (let c = i * 2 + 1; c < prefix; c = i * 2 + 1) {
        if (c + 1 < prefix && cmp(positions[c]!, positions[c + 1]!) < 0) c++;
        if (cmp(x, positions[c]!) >= 0) break;
        positions[i] = positions[c]!;
        i = c;
      }
      positions[i] = x;
    }
    for (let i = Math.floor(prefix / 2) - 1; i >= 0; i--) down(i);
    for (let i = prefix; i < n; i++) {
      if (shouldCooperate()) yield COOPERATE;
      if ((i & 255) === 0) cancellationCheckpoint();
      if (cmp(i, positions[0]!) < 0) {
        positions[0] = i;
        down(0);
      }
    }
  }
  positions.sort(cmp);
  return positions;
}

// Only bind referenced slots. A nested execution can observe the query
// account or populate an init slot which a meter rewind cannot undo.
function inputs(exprs: RExpr[]): number[] | null {
  const used = new Set<number>();
  function visit(e: RExpr): boolean {
    if (e.kind === "initPlan" || e.kind === "subquery" || e.kind === "inValues") return false;
    if (e.kind === "column") used.add(e.index);
    return estimatorExpressionChildren(e).every(visit);
  }
  for (const e of exprs) if (!discardSafe(e) || callsHostKernel(e) || !visit(e)) return null;
  return Array.from(used);
}

function payloadAt(col: Column, i: number) {
  if (col.kind === "string") return utf8Length(col.values[i] ?? "");
  if (col.kind === "bytes") return col.host.cls === "bytes" ? 0 : (col.values[i]?.length ?? 0);
  if (col.kind === "text") return col.values[i]?.length ?? 0;
  if (col.kind === "fixed") return decimalPayload(col.values[i]);
  if (col.kind === "numeric") return (col.values[i]?.limbs.length ?? 0) * MEMORY_DECIMAL_GROUP;
  return 0;
}

const encoder = new TextEncoder();

// The first non-NULL value chooses storage. Absent positions are NULL.
function appendValue(
  cols: (Column | undefined)[],
  index: number,
  i: number,
  v: Value,
): number | null {
  if (v.kind === "null") return 0;
  if (v.kind === "int") {
    cols[index] ??= { kind: "wide", values: [], payload: 0 };
    const col = cols[index];
    if (col.kind !== "wide") return null;
    col.values[i] = v.int;
    return 0;
  }
  if (v.kind === "decimal") {
    cols[index] ??= { kind: "numeric", values: [], payload: 0 };
    const col = cols[index];
    if (col.kind !== "numeric") return null;
    col.values[i] = v.dec;
    return v.dec.limbs.length * MEMORY_DECIMAL_GROUP;
  }
  if (v.kind === "text") {
    cols[index] ??= { kind: "text", values: [], payload: 0 };
    const col = cols[index];
    if (col.kind !== "text") return null;
    const bytes = encoder.encode(v.text);
    col.values[i] = bytes;
    return bytes.length;
  }
  if (v.kind === "bool") {
    cols[index] ??= { kind: "bool", values: [], payload: 0 };
    const col = cols[index];
    if (col.kind !== "bool") return null;
    col.values[i] = v.value;
    return 0;
  }
  if (v.kind === "f32" || v.kind === "f64") {
    cols[index] ??= { kind: v.kind, values: [], payload: 0 };
    const col = cols[index];
    if (col.kind !== v.kind) return null;
    col.values[i] = v.value;
    return 0;
  }
  return null;
}

// Folded inputs supply full-width values. Projected readers already own
// finalized key columns. Keep the ordinary finalizer for each accumulator,
// including its scale, overflow and error ordering.
export function* finalizeLaneGroups(
  groups: { keys?: Row; accs: Acc[] }[],
  width: number,
  meter: Meter | null,
  keyColumns?: GroupKey[],
): Steps<GroupOutput> {
  const columns: (Column | undefined)[] = new Array(width);
  if (keyColumns) for (const [c, col] of keyColumns.entries()) columns[c] = col;
  function append(c: number, i: number, v: Value) {
    if (v.kind === "text") {
      columns[c] ??= { kind: "string", values: [], encoded: [], payload: 0 };
      const col = columns[c];
      if (col.kind === "string") {
        col.values[i] = v.text;
        col.payload += utf8Length(v.text);
        return;
      }
    }
    const bytes = appendValue(columns, c, i, v);
    if (bytes !== null) {
      if (bytes) columns[c]!.payload += bytes;
      return;
    }
    // Preserve unsupported layouts for ordinary emission.
    const old = columns[c];
    if (old?.kind !== "other") {
      const values = old ? Array.from({ length: i }, (_, j) => read(old, j)) : [];
      columns[c] = { kind: "other", values, payload: old?.payload ?? 0 };
    }
    const col = columns[c]!;
    if (col.kind === "other") {
      col.values[i] = v;
      col.payload += payloadBytes(v);
    }
  }
  for (let i = 0; i < groups.length; i++) {
    if (shouldCooperate()) yield COOPERATE;
    if ((i & 255) === 0) cancellationCheckpoint();
    const { keys, accs } = groups[i]!;
    let c = keyColumns?.length ?? 0;
    if (keys) for (const key of keys) append(c++, i, key);
    for (const a of accs) append(c++, i, finalizeAcc(a, meter));
  }
  // An all-NULL column needs no backing entries.
  const result: Column[] = [];
  for (const col of columns) result.push(col ?? { kind: "wide", values: [], payload: 0 });
  return { columns: result, length: groups.length };
}

export function groupBytes(groups: GroupOutput) {
  return (
    (MEMORY_ROW + groups.columns.length * MEMORY_VALUE) * groups.length +
    groups.columns.reduce((size, c) => size + c.payload, 0)
  );
}

function compact(groups: GroupOutput, kept: number[]) {
  for (const col of groups.columns) {
    const v = col.values;
    for (let i = 0; i < kept.length; i++) v[i] = v[kept[i]!]!;
    if (Array.isArray(v)) v.length = kept.length;
  }
  groups.length = kept.length;
}

type PreparedKeys = { aggregate: bigint; slots: (Column | undefined)[]; kept: number[] | null };

export function* groupWindow(
  plan: SelectPlan,
  groups: GroupOutput,
  work: number,
  env: EvalEnv,
  meter: Meter,
  record: (aggregate: bigint, kept: number) => void,
): Steps<Emitter | null> {
  if (
    plan.order.some((k) => k.collation !== null) ||
    groups.columns.some((c) => c.kind === "other")
  )
    return null;
  const mark = meter.mark();
  const charge = meter.stateCharge();
  let transferred = false;
  try {
    let prepared: PreparedKeys | null = null;
    try {
      prepared = yield* prepareKeys(plan, groups, work, env, meter, charge);
    } catch (error) {
      if (executionStopped(error)) throw error;
    }
    if (!prepared) {
      charge.releaseAll();
      meter.rewind(mark);
      return null;
    }
    record(prepared.aggregate, prepared.kept?.length ?? groups.length);
    const { slots, kept } = prepared;
    if (kept && kept.length < groups.length) compact(groups, kept);
    const n = groups.length;
    const start = Math.min(n, Number(plan.offset ?? 0n));
    const end = start + Math.min(n - start, Number(plan.limit ?? n));
    const cmp = (a: number, b: number) => {
      for (const key of plan.order) {
        const col = slots[key.idx];
        if (!col) continue;
        const d = compare(col, key, a, b);
        if (d !== 0) return d;
      }
      return a - b;
    };
    const positions =
      plan.order.length && end > start ? yield* orderedPositions(n, end, cmp) : null;
    cancellationCheckpoint();
    // The cursor only needs the selected positions and original values.
    for (const col of groups.columns) if (col.kind === "string") col.encoded.length = 0;
    let i = start;
    const sorted = {
      next: (): Row | null => {
        if (i >= end) return null;
        const pos = positions ? positions[i]! : i;
        i++;
        return groupRow(groups, pos);
      },
      close: () => charge.releaseAll(),
    };
    transferred = true;
    return { rows: [], start: 0, end: end - start, mode: "sorted", sorted };
  } finally {
    if (!transferred) charge.releaseAll();
  }
}

// Keep all original columns intact until both phases fit. Computed keys
// use compact survivor ordinals. Direct slots join them on success.
function* prepareKeys(
  plan: SelectPlan,
  groups: GroupOutput,
  work: number,
  env: EvalEnv,
  meter: Meter,
  charge: StateCharge,
): Steps<PreparedKeys | null> {
  const filter = inputs(plan.having ? [plan.having] : []);
  const computed = plan.orderExprs.filter((e) => e.kind !== "column");
  const order = inputs(computed);
  if (!filter || !order) return null;
  const cols = groups.columns;
  const scratch: Row = new Array(cols.length).fill(nullValue());
  const base = MEMORY_ROW + cols.length * MEMORY_VALUE;
  const payload = cols.map((c) => c.payload);
  const input = groupBytes(groups);
  if ((work && input > work) || !charge.tryReserveDirect(input)) return null;
  let bytes = input;
  const kept: number[] = [];
  if (plan.having) {
    payload.fill(0);
    bytes = 0;
    for (let i = 0; i < groups.length; i++) {
      if (shouldCooperate()) yield COOPERATE;
      if ((i & 255) === 0) cancellationCheckpoint();
      for (const c of filter) scratch[c] = read(cols[c]!, i);
      const test = evalFilterMaybeSteps(plan.having, scratch, env, meter);
      if (!(isPendingEval(test) ? yield* test : test)) continue;
      let size = base;
      for (let c = 0; c < cols.length; c++) {
        const b = payloadAt(cols[c]!, i);
        size += b;
        payload[c] = payload[c]! + b;
      }
      if (work && !charge.tryReserveDirect(size)) return null;
      bytes += size;
      kept.push(i);
    }
    charge.release(work ? input : input - bytes);
  }
  const aggregate = meter.accrued;
  const n = plan.having ? kept.length : groups.length;
  const original = bytes;
  const bounded = work !== 0 && plan.order.length > 0;
  const slots: (Column | undefined)[] = cols.slice();
  const appended: number[] = [];
  const sizes = payload.slice();
  for (const e of plan.orderExprs) {
    if (e.kind === "column") {
      slots.push(cols[e.index]!);
      sizes.push(payload[e.index]!);
      bytes += n * MEMORY_VALUE + payload[e.index]!;
    } else {
      appended.push(slots.length);
      slots.push(undefined);
      sizes.push(0);
    }
  }
  // A bounded sort decorates into a second spool while retaining the
  // survivors. Eager sorting only pays for the extra expressions.
  if (
    (work && bytes > work) ||
    !charge.tryReserveDirect(bytes - original + (bounded ? original : 0))
  )
    return null;
  if (computed.length) {
    for (let pos = 0; pos < n; pos++) {
      if (shouldCooperate()) yield COOPERATE;
      if ((pos & 255) === 0) cancellationCheckpoint();
      const i = plan.having ? kept[pos]! : pos;
      for (const c of order) scratch[c] = read(cols[c]!, i);
      for (let j = 0; j < computed.length; j++) {
        const key = evalExprMaybeSteps(computed[j]!, scratch, env, meter);
        const at = appended[j]!;
        const b = appendValue(slots, at, pos, isPendingEval(key) ? yield* key : key);
        if (b === null) return null;
        bytes += MEMORY_VALUE + b;
        if ((work && bytes > work) || !charge.tryReserveDirect(MEMORY_VALUE + b)) return null;
        sizes[at] = sizes[at]! + b;
      }
    }
  }
  let keyBytes = 0;
  for (const key of plan.order) keyBytes += sizes[key.idx]!;
  const cost = COSTS.sortKey * BigInt(keyBytes);
  if (bounded) {
    const sorted = bytes + n * plan.order.length * MEMORY_VALUE + keyBytes;
    if (sorted > work || !charge.tryReserveDirect(2 * sorted - bytes - original)) return null;
    charge.release(sorted);
  }
  meter.charge(cost);
  chargeOrderInput(meter, plan, n);
  if (n && plan.order.length) meter.guard();
  return { aggregate, slots, kept: plan.having ? kept : null };
}
