// Positions span block and arm boundaries. Only the surviving window
// crosses back to ordinary rows, with the original ordinal breaking ties.
import { chargeOrderInput } from "./key_meter.ts";
import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_ENTRY, MEMORY_VALUE } from "./costs.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import type { OrderSlot, SelectPlan } from "./executor.ts";
import { orderedPositions } from "./group_output.ts";
import type { IntegerBlocks } from "./integer_cte.ts";
import { NULL_INTEGER } from "./integer_pipeline.ts";
import type { Row } from "./storage.ts";
import { intValue, nullValue } from "./value.ts";

export function compareInteger(x: number, y: number, key: OrderSlot) {
  if (x === y) return 0;
  if (x === NULL_INTEGER || y === NULL_INTEGER)
    return (x === NULL_INTEGER) === key.nullsFirst ? -1 : 1;
  return key.descending ? y - x : x - y;
}

type Slice = { order: OrderSlot[]; limit: bigint | null; offset: bigint | null };

function* select(arms: IntegerBlocks[], plan: Slice) {
  const n = arms.reduce((m, d) => m + d.length, 0);
  const start = Math.min(n, Number(plan.offset ?? 0n));
  const end = Math.min(n, start + Number(plan.limit ?? BigInt(n)));
  const blocks: Float64Array[][] = [];
  const index = new Uint32Array(n),
    slot = new Uint32Array(n);
  let p = 0;
  for (const arm of arms)
    for (const block of arm.blocks) {
      cancellationCheckpoint();
      const size = block[0]!.length;
      if (shouldCooperate(size)) yield COOPERATE;
      index.fill(blocks.length, p, p + size);
      for (let j = 0; j < size; j++) slot[p++] = j;
      blocks.push(block);
    }
  const cmp = (a: number, b: number) => {
    const l = blocks[index[a]!]!,
      r = blocks[index[b]!]!;
    for (const k of plan.order) {
      const d = compareInteger(l[k.idx]![slot[a]!]!, r[k.idx]![slot[b]!]!, k);
      if (d) return d;
    }
    return a - b;
  };
  const order = plan.order.length && end > start ? yield* orderedPositions(n, end, cmp) : null;
  function row(i: number) {
    const p = order ? order[i]! : i,
      j = slot[p]!;
    return blocks[index[p]!]!.map((col) =>
      col[j] === NULL_INTEGER ? nullValue() : intValue(BigInt(col[j]!)),
    );
  }
  function get(i: number, c: number) {
    const p = order ? order[i]! : i;
    return blocks[index[p]!]![c]![slot[p]!]!;
  }
  return { start, end, n, row, get };
}

export function* unionPositions(arms: IntegerBlocks[], plan: Slice, meter: Meter): Steps<Row[]> {
  const { start, end, n, row } = yield* select(arms, plan);
  meter.releaseQuery((n - end + start) * arms[0]!.rowBytes);
  const rows: Row[] = [];
  for (let i = start; i < end; i++) {
    if (shouldCooperate()) yield COOPERATE;
    rows.push(row(i));
  }
  return rows;
}

export function* ownedWindow(data: IntegerBlocks, plan: SelectPlan, meter: Meter) {
  const partition = plan.windowSpecs[0]?.partition[0];
  if (
    (partition !== undefined && plan.order[0]?.idx !== partition) ||
    !plan.windowSpecs.length ||
    data.floats ||
    data.payloads ||
    plan.isAgg ||
    plan.distinct ||
    plan.distinctOn ||
    plan.windowKeys.length ||
    plan.filter ||
    !plan.order.length ||
    plan.orderExprs.length ||
    plan.order.some((k) => k.collation || k.idx >= plan.rels[0]!.colCount) ||
    plan.windowSpecs.some(
      (s) =>
        s.plan !== "rowNumber" ||
        s.partition.length > 1 ||
        s.partition[0] !== partition ||
        s.order.length + s.partition.length !== plan.order.length ||
        s.order.some((k, i) => {
          const o = plan.order[i + s.partition.length]!;
          return (
            k.idx !== o.idx ||
            k.descending !== o.descending ||
            k.nullsFirst !== o.nullsFirst ||
            k.collation
          );
        }),
    )
  )
    return null;
  const count = plan.windowSpecs.length,
    n = data.length;
  const cost = BigInt(n) * (COSTS.cteScanRow + BigInt(count) * COSTS.windowResult);
  const charge = meter.stateCharge(),
    size = data.rowBytes + count * MEMORY_VALUE;
  const mark = meter.mark();
  if (
    meter.pendingTrips(cost) ||
    !charge.tryReserveDirect(n * size + (n && partition === undefined ? MEMORY_ENTRY : 0))
  )
    return null;
  let transferred = false;
  try {
    if (partition !== undefined) {
      const seen = new Set<number>(),
        entry = MEMORY_ENTRY + MEMORY_VALUE;
      for (const block of data.blocks) {
        cancellationCheckpoint();
        if (shouldCooperate(block[0]!.length)) yield COOPERATE;
        for (const key of block[partition]!) {
          if (seen.has(key)) continue;
          if (!charge.tryReserveDirect(entry)) {
            charge.releaseAll();
            meter.rewind(mark);
            return null;
          }
          seen.add(key);
        }
      }
      charge.release(seen.size * entry);
    } else if (n) charge.release(MEMORY_ENTRY);
    if (plan.phys.topK !== null) charge.release(Math.max(0, n - Number(plan.phys.topK)) * size);
    chargeOrderInput(meter, plan, n);
    meter.charge(cost);
    const { start, end, row, get } = yield* select([data], plan);
    let i = start,
      rank = start;
    if (partition !== undefined && i < end) {
      rank = 0;
      const key = get(i, partition);
      while (rank < i && get(i - rank - 1, partition) === key) {
        if (shouldCooperate()) yield COOPERATE;
        rank++;
      }
    }
    const sorted = {
      next(): Row | null {
        if (i >= end) return null;
        if (partition !== undefined && i > start && get(i, partition) !== get(i - 1, partition))
          rank = 0;
        rank++;
        const result = row(i++);
        for (let j = 0; j < count; j++) result.push(intValue(BigInt(rank)));
        return result;
      },
      close: () => charge.releaseAll(),
    };
    transferred = true;
    return { rows: [], start: 0, end: end - start, mode: "sorted" as const, sorted };
  } finally {
    if (!transferred) charge.releaseAll();
  }
}
