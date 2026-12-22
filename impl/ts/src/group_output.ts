// Resident synthetic rows stay in finalized columns until pulled. A spill
// or unsupported ordering reads these same slots in creation order.
import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_DECIMAL_GROUP, MEMORY_ROW, MEMORY_VALUE } from "./costs.ts";
import type { Decimal } from "./decimal.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import type { Emitter, OrderSlot, SelectPlan } from "./executor.ts";
import { NULL_INTEGER } from "./integer_pipeline.ts";
import { type Winner, winnerText } from "./pipeline_text.ts";
import { compareBytes } from "./pmap.ts";
import type { Row } from "./storage.ts";
import type { GroupState } from "./typed_chain.ts";
import { decimalValue, intValue, nullValue, textValue } from "./value.ts";

type Column = {
  payload: number;
} & (
  | { kind: "integer"; values: Float64Array }
  | { kind: "text"; values: (Winner | undefined)[] }
  | { kind: "numeric"; values: (Decimal | null)[] }
);
export type GroupOutput = { columns: Column[]; length: number };

export function* finalizeGroups(
  plan: SelectPlan,
  groups: Map<number, GroupState>,
  text: boolean[],
): Steps<GroupOutput> {
  const length = groups.size;
  const width = plan.groupKeys.length;
  const keys = new Float64Array(width ? length : 0);
  const columns: Column[] = width ? [{ kind: "integer", values: keys, payload: 0 }] : [];
  for (const [a, spec] of plan.aggSpecs.entries()) {
    if (text[a]) columns.push({ kind: "text", values: [], payload: 0 });
    else if (spec.plan === "sumDecimal" || spec.plan === "avg")
      columns.push({ kind: "numeric", values: [], payload: 0 });
    else columns.push({ kind: "integer", values: new Float64Array(length), payload: 0 });
  }
  let i = 0;
  for (const [k, state] of groups) {
    if (shouldCooperate()) yield COOPERATE;
    if ((i & 255) === 0) cancellationCheckpoint();
    if (width) keys[i] = k;
    for (let a = 0; a < state.values.length; a++) {
      const col = columns[width + a]!;
      if (col.kind === "integer") col.values[i] = state.values[a]!;
      else if (col.kind === "text") {
        const w = state.winners![a];
        col.values.push(w);
        col.payload += w?.bytes.length ?? 0;
      } else {
        const d = state.totals![a]!.finish(plan.aggSpecs[a]!.plan === "avg");
        col.values.push(d);
        col.payload += (d?.limbs.length ?? 0) * MEMORY_DECIMAL_GROUP;
      }
    }
    i++;
  }
  return { columns, length };
}

export function groupRow(groups: GroupOutput, i: number): Row {
  return groups.columns.map((col) => {
    if (col.kind === "integer") {
      const n = col.values[i]!;
      return n === NULL_INTEGER ? nullValue() : intValue(BigInt(n));
    }
    if (col.kind === "text") {
      const w = col.values[i];
      return w ? textValue(winnerText(w)) : nullValue();
    }
    const d = col.values[i];
    return d ? decimalValue(d) : nullValue();
  });
}

function compare(col: Column, key: OrderSlot, i: number, j: number) {
  const a = col.values[i],
    b = col.values[j];
  const x = a == null || a === NULL_INTEGER,
    y = b == null || b === NULL_INTEGER;
  if (x || y) return x === y ? 0 : x === key.nullsFirst ? -1 : 1;
  let d: number;
  if (col.kind === "integer") d = col.values[i]! - col.values[j]!;
  else if (col.kind === "text") d = compareBytes(col.values[i]!.bytes, col.values[j]!.bytes);
  else d = col.values[i]!.cmpValue(col.values[j]!);
  return key.descending ? -d : d;
}

// Keep the worst retained position at the root. The ordinal tie breaker
// makes this prefix identical to the prefix of a stable full sort.
function* orderedPositions(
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

export function* groupWindow(
  plan: SelectPlan,
  groups: GroupOutput,
  work: number,
  meter: Meter,
): Steps<Emitter | null> {
  if (plan.having || plan.order.some((k) => k.collation !== null)) return null;
  const slots = groups.columns.slice();
  for (const expr of plan.orderExprs) {
    if (expr.kind !== "column") return null;
    slots.push(groups.columns[expr.index]!);
  }
  const n = groups.length;
  let bytes = n * (MEMORY_ROW + slots.length * MEMORY_VALUE);
  for (const col of slots) bytes += col.payload;
  let payload = 0;
  for (const key of plan.order) {
    const size = slots[key.idx]!.payload;
    payload += size;
    if (work) bytes += n * MEMORY_VALUE + size;
  }
  const cost = COSTS.sortKey * BigInt(payload);
  if ((work && bytes > work) || meter.pendingTrips(cost)) return null;
  // The resident sorter and output spool overlap until the final push.
  const overlap = work && plan.order.length ? bytes : 0;
  const charge = meter.stateCharge();
  if (!charge.tryReserveDirect(bytes + overlap)) return null;
  charge.release(overlap);
  let transferred = false;
  try {
    meter.charge(cost);
    const start = Math.min(n, Number(plan.offset ?? 0n));
    const end = start + Math.min(n - start, Number(plan.limit ?? n));
    const cmp = (a: number, b: number) => {
      for (const key of plan.order) {
        const d = compare(slots[key.idx]!, key, a, b);
        if (d !== 0) return d;
      }
      return a - b;
    };
    const positions =
      plan.order.length && end > start ? yield* orderedPositions(n, end, cmp) : null;
    cancellationCheckpoint();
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
