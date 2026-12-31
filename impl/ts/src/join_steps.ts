// Consume physical join prefixes in plan order. A retained prefix owns
// columns indexed by the original logical slots. A streaming index chain
// instead borrows the selected position in each live probe.
import { cancellationCheckpoint } from "./cancel.ts";
import type { ColType } from "./catalog.ts";
import { COSTS } from "./costs.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import { collectTouched, physicalRelOrdinal, type EvalEnv, type SelectPlan } from "./executor.ts";
import { buildPositionHash } from "./join_keys.ts";
import {
  type Budget,
  columnCondition,
  Input,
  read,
  type ReadBody,
  selectedMatches,
  width,
} from "./resident.ts";
import { joinOn, pushdownSafe } from "./rewrite.ts";
import type { TableStore } from "./storage.ts";

export type IndexProbe = {
  from: number;
  variable: boolean;
  access: string;
  seek(
    input: Input,
    slot: number,
    pos: number,
    hits: Input,
    running: number,
    joined: number,
    prefix?: (c: number) => number,
  ): Steps<boolean>;
};

type Step = {
  method: "join/hash" | "join/index" | "join/nested";
  access: string;
  probes: number;
  rows: number;
  cost: bigint;
};

export type JoinCounts = Budget & {
  types: ColType[];
  access: string[];
  projections?: (() => void)[];
  scans: bigint[];
  steps: Step[];
  buildRows: number;
};

// The ordinary spool executor uses exactly this gate. In particular a
// LEFT edge keeps its own completion and NULL-extension boundary.
export function indexedChainEligible(plan: SelectPlan): boolean {
  const n = plan.rels.length;
  return (
    n >= 3 &&
    n <= 64 &&
    plan.phys.relationOrder.length === n &&
    plan.phys.joinSteps.length === n - 1 &&
    !plan.phys.joinPkOrdered &&
    plan.rels.every((r) => !r.lateral && !r.srf && !r.derived && r.cte === undefined) &&
    plan.joins.every(
      (j) => (j.kind === "inner" || j.kind === "cross") && (!j.on || pushdownSafe(j.on)),
    ) &&
    (!plan.filter || pushdownSafe(plan.filter)) &&
    plan.phys.relationOrder.every((r, i) => !i || plan.phys.relINLBounds[r] != null)
  );
}

type ReadColumn = (slot: number) => (left: number, right: number) => number;

// Each step owns every ON tree made ready at that depth, in the order
// chosen by the planner. A rejected candidate never reaches a later tree.
function bindOn(
  plan: SelectPlan,
  indices: number[],
  read: ReadColumn,
  body: ReadBody,
  stats: JoinCounts,
) {
  const tests: ((left: number, right: number) => boolean | null)[] = [];
  for (const i of indices) {
    const on = joinOn(plan, i);
    if (!on) continue;
    const test = columnCondition(on, stats.meter, read, body, stats.types);
    if (!test) return null;
    tests.push(test);
  }
  if (tests.length === 1) return tests[0]!;
  return (left: number, right: number) => {
    for (const test of tests) if (!test(left, right)) return false;
    return true;
  };
}

// One dynamic scan contributes its own work even when it has no hits.
// Both staged and depth-first probes use the same bound readers.
function* probeSteps(
  stats: JoinCounts,
  ordinal: number,
  probe: IndexProbe,
  input: Input,
  slot: number,
  pos: number,
  hits: Input,
  running: number,
  joined: number,
  prefix?: (c: number) => number,
) {
  const before = stats.meter.accrued;
  if (!(yield* probe.seek(input, slot, pos, hits, running, joined, prefix))) return false;
  stats.scans[ordinal]! += stats.meter.accrued - before;
  stats.emitted[ordinal]! += hits.n;
  return true;
}

function* indexedPositions(
  plan: SelectPlan,
  stats: JoinCounts,
  inputs: Input[],
  probes: (IndexProbe | null)[],
  survive: boolean[],
): Steps<Input | null> {
  const m = stats.meter;
  const order = plan.phys.relationOrder;
  const driver = order[0]!;
  const last = order.length - 1;
  const variable = order.filter((r) => inputs[r]!.payload || probes[r]?.variable);
  const at = plan.rels.map(() => -1);
  const slots = plan.relMasks.flatMap((mask, r) =>
    mask.map((used, c) => (used ? { r, c } : undefined)),
  );
  const output = new Input(slots.length);
  const prefix = (slot: number) => {
    const { r, c } = slots[slot]!;
    return inputs[r]!.get(c, at[r]!);
  };
  const columns = slots.flatMap((s, target) => (s && survive[target] ? [{ ...s, target }] : []));
  const tests = [];
  for (const edge of plan.phys.joinSteps) {
    const on = bindOn(
      plan,
      edge.onIndices,
      (slot) => {
        const { r, c } = slots[slot]!;
        return () => inputs[r]!.get(c, at[r]!);
      },
      (slot) => {
        const { r, c } = slots[slot]!;
        return () => inputs[r]!.bodies[c]?.[at[r]!];
      },
      stats,
    );
    if (!on) return null;
    tests.push(on);
  }
  const row = width(slots.length);
  let depth = 0;
  let visited = 0;
  while (depth >= 0) {
    if ((visited++ & 255) === 0) cancellationCheckpoint();
    if (shouldCooperate()) yield COOPERATE;
    const r = order[depth]!;
    const active = inputs[r]!;
    at[r]!++;
    if (at[r]! >= active.n) {
      stats.prior -= active.bytes;
      at[r] = -1;
      active.truncate();
      depth--;
      continue;
    }
    if (depth) {
      const step = stats.steps[depth - 1]!;
      const start = m.accrued;
      const pass = tests[depth - 1]!(0, 0);
      step.cost += m.accrued - start;
      if (!pass) continue;
      step.rows++;
    }
    if (depth === last) {
      let size = 0;
      for (const r of variable) size += inputs[r]!.sizes[at[r]!]!;
      if (!stats.phase(output.bytes + row + size)) return null;
      for (const { r, c, target } of columns) copySlot(output, target, inputs[r]!, c, at[r]!);
      if (size) output.sizes[output.n] = size;
      output.payload += size;
      output.n++;
      continue;
    }
    stats.steps[depth]!.probes++;
    const inner = order[++depth]!;
    const probe = probes[inner]!;
    const src = slots[probe.from]!;
    const hits = inputs[inner]!;
    if (
      !(yield* probeSteps(
        stats,
        inner,
        probe,
        inputs[src.r]!,
        src.c,
        at[src.r]!,
        hits,
        0,
        output.bytes,
        prefix,
      ))
    )
      return null;
    stats.prior += hits.bytes;
  }
  let through = stats.scans[driver]!;
  for (const [i, step] of stats.steps.entries()) {
    through += step.cost + stats.scans[order[i + 1]!]!;
    step.cost = through;
  }
  return output;
}

// A position copies only its carrier or the reference to its immutable
// body. A missing position never inherits an earlier probe's bytes.
function copySlot(out: Input, target: number, src: Input, c: number, row: number) {
  const col = src.bodies[c];
  if (col) {
    const body = col[row];
    if (body) out.appendBody(target, body);
  } else out.cols[target]![out.n] = src.get(c, row);
}

// Last physical step that reads each logical slot. The terminal consumer
// includes any residual predicate. A lookup can have sibling constraints
// that aren't present in the remaining ON expression.
function lastUses(plan: SelectPlan, survive: boolean[]) {
  const last = survive.map((used) => (used ? plan.joins.length : -1));
  const needed = survive.slice();
  // The first step reads the scans directly. Only later dependencies
  // require carrying values across a prefix.
  for (let p = plan.joins.length - 1; p > 0; p--) {
    const step = plan.phys.joinSteps[p];
    for (const i of step?.onIndices ?? [p]) {
      const on = joinOn(plan, i);
      if (on) collectTouched(on, 0, needed);
    }
    for (const k of step?.hashJoin?.keys ?? []) needed[k.left] = needed[k.right] = true;
    const lookup = plan.phys.relINLBounds[physicalRelOrdinal(plan, p + 1)];
    const bound =
      lookup?.kind === "pk" ? lookup.pk : lookup?.kind === "index" ? lookup.index : null;
    if (bound) {
      for (const eq of bound.eqCols) {
        for (const src of eq.srcs) collectTouched(src, 0, needed);
        if ("ranges" in eq) for (const t of eq.ranges) collectTouched(t.src, 0, needed);
      }
      for (const t of bound.range?.terms ?? []) collectTouched(t.src, 0, needed);
    }
    for (let c = 0; c < needed.length; c++) if (needed[c] && last[c]! < 0) last[c] = p;
  }
  return last;
}

function* stagedPositions(
  plan: SelectPlan,
  stats: JoinCounts,
  inputs: Input[],
  probes: (IndexProbe | null)[],
  survive: boolean[],
): Steps<Input | null> {
  const m = stats.meter;
  const driver = physicalRelOrdinal(plan, 0);
  const base = inputs[driver]!;
  const n = plan.rels.length;
  const last = plan.rels[n - 1]!;
  const count = last.offset + last.colCount;
  const bound = !!stats.work;
  // Eager authored-order loops move the driver and grow a prefix one
  // relation at a time. Physical trees and bounded spools admit a new
  // full-width driver. Both representations can borrow its columns.
  const full = bound || plan.phys.joinSteps.length === n - 1;
  let current = new Input(count);
  current.n = base.n;
  current.payload = base.payload;
  current.sizes = base.sizes;
  const lastUse = lastUses(plan, survive);
  let prefix: number[] = [];
  const extend = (r: number) =>
    plan.relMasks[r]!.flatMap((used, c) => (used ? [plan.rels[r]!.offset + c] : []));
  for (const c of extend(driver)) {
    const slot = c - plan.rels[driver]!.offset;
    current.cols[c] = base.cols[slot]!;
    if (base.bodies[slot]) current.bodies[c] = base.bodies[slot];
    prefix.push(c);
  }
  let running = full ? current.bytes : base.bytes;
  if (full && !stats.phase(running)) return null;
  if (bound || !full) stats.prior -= base.bytes;
  // Drop the owner's references. The initial prefix now holds the
  // borrowed columns until the first step consumes them.
  base.cols = [];
  base.bodies = [];
  base.sizes = [];
  let through = stats.scans[driver]!;
  for (let p = 0; p < n - 1; p++) {
    const step = stats.steps[p]!;
    const ordinal = physicalRelOrdinal(plan, p + 1);
    const rel = plan.rels[ordinal]!;
    const inner = inputs[ordinal]!;
    const probe = probes[ordinal];
    const edge = plan.phys.joinSteps[p];
    const indices = edge?.onIndices ?? [p];
    const outer = indices.some((i) => plan.joins[i]!.kind === "left");
    const end = rel.offset + rel.colCount;
    const on = bindOn(
      plan,
      indices,
      (c) =>
        c >= rel.offset && c < end
          ? (_, j) => inner.get(c - rel.offset, j)
          : (i) => current.get(c, i),
      (c) =>
        c >= rel.offset && c < end
          ? (_, j) => inner.bodies[c - rel.offset]?.[j]
          : (i) => current.bodies[c]?.[i],
      stats,
    );
    if (!on) return null;
    const start = m.accrued;
    through += stats.scans[ordinal]!;
    const hash = edge?.hashJoin;
    const table =
      hash && (yield* buildPositionHash(hash, current, 0, inner, rel.offset, running, stats));
    if (hash && !table) return null;
    if (table && bound) stats.prior -= inner.bytes;
    // Retire the current keys after probing. Preserve logical widths and
    // payload sizes even when the next prefix only needs multiplicity.
    prefix = prefix.filter((c) => lastUse[c]! > p);
    const right = extend(ordinal).filter((c) => lastUse[c]! > p);
    const next = new Input(count);
    const row = width(full ? count : end);
    const buildRow = width(rel.colCount);
    const retained = table?.bytes ?? 0;
    function emit(i: number, j: number, candidates: number) {
      const size = current.extra(i) + inner.extra(j);
      if (!stats.phase(running, retained, candidates, (next.n + 1) * row + next.payload + size))
        return false;
      for (const c of prefix) copySlot(next, c, current, c, i);
      for (const c of right) copySlot(next, c, inner, c - rel.offset, j);
      if (size) next.sizes[next.n] = size;
      next.payload += size;
      next.n++;
      return true;
    }
    step.probes = current.n;
    for (let i = 0; i < current.n; i++) {
      if ((i & 255) === 0) cancellationCheckpoint();
      if (shouldCooperate()) yield COOPERATE;
      let candidates = 0;
      const before = next.n;
      const bucket = table?.probe(i);
      if (table) {
        if (bucket) {
          for (const j of bucket) {
            if (shouldCooperate()) yield COOPERATE;
            m.guard();
            m.charge(table.verify(j));
            if (bound && table.equal(i, j)) candidates += buildRow + inner.extra(j);
          }
          if (!stats.phase(running, retained, candidates, next.n * row + next.payload)) return null;
        }
      } else if (probe) {
        if (
          !(yield* probeSteps(
            stats,
            ordinal,
            probe,
            current,
            probe.from,
            i,
            inner,
            running,
            next.n * row + next.payload,
          ))
        )
          return null;
        candidates = inner.bytes;
      }
      const size = table ? (bucket?.length ?? 0) : inner.n;
      for (let k = 0; k < size; k++) {
        if (shouldCooperate()) yield COOPERATE;
        const j = bucket ? bucket[k]! : k;
        if (table) {
          if (!table.equal(i, j)) continue;
        } else if (!probe) {
          m.guard();
          m.charge(COSTS.nestedPair);
        }
        if (on(i, j) && !emit(i, j, candidates)) return null;
      }
      if (outer && next.n === before && !emit(i, -1, candidates)) return null;
      if (probe) inner.truncate();
    }
    if (bound && !table) stats.prior -= inner.bytes;
    inner.cols = [];
    inner.bodies = [];
    inner.sizes = [];
    prefix.push(...right);
    current = next;
    running = current.n * row + current.payload;
    through += m.accrued - start;
    step.cost = through;
    step.rows = current.n;
  }
  stats.prior = 0;
  return current;
}

export function* prefixPositions(
  plan: SelectPlan,
  env: Pick<EvalEnv, "ctes" | "params">,
  storeAt: (i: number) => TableStore,
  stats: JoinCounts,
  probes: (IndexProbe | null)[],
  survive: boolean[],
) {
  const inputs: Input[] = [];
  for (let i = 0; i < plan.rels.length; i++) {
    const start = stats.meter.accrued;
    const data = probes[i]
      ? new Input(plan.rels[i]!.colCount)
      : yield* read(plan, i, env, storeAt, stats, 0, undefined, true);
    if (!data) return null;
    inputs.push(data);
    stats.scans[i] = stats.meter.accrued - start;
    stats.prior += data.bytes;
  }
  for (let p = 0; p < plan.joins.length; p++) {
    const inner = physicalRelOrdinal(plan, p + 1);
    const probe = probes[inner];
    stats.steps.push({
      method: probe ? "join/index" : plan.phys.joinSteps[p]?.hashJoin ? "join/hash" : "join/nested",
      access: probe?.access ?? "scan/column",
      probes: 0,
      rows: 0,
      cost: 0n,
    });
  }
  const out =
    stats.work && indexedChainEligible(plan)
      ? yield* indexedPositions(plan, stats, inputs, probes, survive)
      : yield* stagedPositions(plan, stats, inputs, probes, survive);
  if (!out) return null;
  return yield* selectedMatches(plan, stats, out, out.bytes, stats.types);
}
