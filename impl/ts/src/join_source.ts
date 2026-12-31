// Derived tables, inlined CTEs and owned CTE scans supply one kind of
// immutable block to the resident join reader. Borrow the original byte
// spans. Each logical position still owns its masked payload charge.
import { hostColType, scalarColType, type ColType } from "./catalog.ts";
import { COSTS } from "./costs.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import type { EvalEnv, SelectPlan } from "./executor.ts";
import { type IntegerBlocks, payloadBytesOf } from "./integer_cte.ts";
import { INTEGER_BATCH, NULL_INTEGER } from "./integer_pipeline.ts";
import type { JoinCounts } from "./join_steps.ts";
import { Input } from "./resident.ts";
import { pushedFilter } from "./rewrite.ts";

export type JoinProducer = (
  plan: SelectPlan,
  outer: EvalEnv["outer"],
) => Steps<{
  data: IntegerBlocks;
  cost: bigint;
  record: () => void;
} | null>;

export function bindJoinSource(
  plan: SelectPlan,
  ri: number,
  ctx: Pick<EvalEnv, "ctes" | "outer">,
  produce: JoinProducer,
  stats: JoinCounts,
): ColType[] | null {
  const rel = plan.rels[ri]!;
  const ci = rel.cte;
  const binding = ci === undefined ? null : ctx.ctes.bindings[ci]!.source;
  const body = rel.derived ?? (binding?.kind === "query" ? binding.plan : null);
  if (
    !body ||
    plan.phys.relINLBounds[ri] ||
    plan.phys.relBounds[ri] ||
    pushedFilter(plan, ri).local
  )
    return null;
  const types: ColType[] = [];
  for (const col of body.columnTypes) {
    if (col.kind === "int") types.push(scalarColType(col.ty));
    else if (col.kind === "host") types.push(hostColType(col.t));
    else if (col.kind === "text") types.push(scalarColType("text"));
    else return null;
  }
  const owned = ci !== undefined && ctx.ctes.modes[ci] === "materialize";
  const outer = ci === undefined ? ctx.outer : ctx.ctes.outers[ci]!;
  const mask = plan.relMasks[ri]!;
  const m = stats.meter;
  stats.sources ??= [];
  stats.sources[ri] = function* (prior) {
    let data: IntegerBlocks;
    if (owned) {
      const buffer = ctx.ctes.buffers[ci]!;
      if (Array.isArray(buffer)) return null;
      data = buffer;
      m.charge(COSTS.cteScanRow * BigInt(data.length));
    } else {
      if (
        body.kind !== "select" ||
        body.rels.length !== 1 ||
        body.deferredBoundInits ||
        body.isAgg ||
        body.phys.existenceJoins
      )
        return null;
      const reader = yield* produce(body, outer);
      if (!reader) return null;
      data = reader.data;
      m.chargeNested(reader.cost);
      // Transfer the producer's reservation to this relation under the
      // caller's mask before the next join input is admitted.
      m.releaseQuery(data.rowBytes * data.length + payloadBytesOf(data.payloads));
      stats.projections ??= [];
      stats.projections[ri] = reader.record;
    }
    const bytes = data.rowBytes * data.length + payloadBytesOf(data.payloads, mask);
    if (!stats.phase(prior, bytes)) return null;
    const input = new Input(rel.colCount);
    if (data.payloads) input.sizes = new Array<number>(data.length).fill(0);
    for (const block of data.blocks) {
      m.guard();
      const n = block[0]!.length;
      if (shouldCooperate(n)) yield COOPERATE;
      for (const [c, col] of block.entries()) {
        if (!mask[c]) continue;
        const lane = data.payloads?.[c];
        if (!lane) {
          input.cols[c]!.push(...col);
          continue;
        }
        if (lane.kind !== "bytes") return null;
        input.bodies[c] ??= [];
        const bodies = input.bodies[c]!;
        for (let j = 0; j < n; j++) {
          const pos = col[j]!;
          if (pos === NULL_INTEGER) continue;
          const source = lane.blocks[Math.floor(pos / INTEGER_BATCH)]!;
          const index = pos % INTEGER_BATCH;
          const bytes = source.bytes.subarray(source.offsets[index], source.offsets[index + 1]);
          bodies[input.n + j] = { bytes, points: source.points?.[index] ?? 0 };
          input.sizes[input.n + j] = (input.sizes[input.n + j] ?? 0) + bytes.length;
          input.payload += bytes.length;
        }
      }
      input.n += n;
    }
    stats.examined[ri] = stats.emitted[ri] = input.n;
    return input;
  };
  return types;
}
