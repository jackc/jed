// A binary join supplies selected positions in probe order. Only a
// materialized relation copies columns into sealed blocks. Other readers
// gather the demanded slots for one aggregate window at a time.
import { SpillSet } from "./blocking.ts";
import type { ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_ENTRY, MEMORY_VALUE } from "./costs.ts";
import { engineError } from "./errors.ts";
import { operatorCost } from "./eval.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import {
  bindCoveredInteger,
  buildCompletePkPoint,
  buildIndexBound,
  gatherKey,
  integerCover,
  physicalRelOrdinal,
  type EvalEnv,
  type PlanRel,
  type SelectPlan,
} from "./executor.ts";
import type { IntegerBlocks } from "./integer_cte.ts";
import { INTEGER_BATCH, integerColumn, IntegerInputs, NULL_INTEGER } from "./integer_pipeline.ts";
import { hashJoinWork } from "./key_meter.ts";
import { keyChunker, unboundedBound, type PNode } from "./pmap.ts";
import { Budget, condition, hashPositions, Input, read, width } from "./resident.ts";
import { joinOn, postJoinFilter, pushedFilter, whereContradiction } from "./rewrite.ts";
import { callsHostKernel } from "./session.ts";
import type { Snapshot } from "./snapshot.ts";
import type { Row } from "./storage.ts";
import { intValue } from "./value.ts";

type Context = Pick<EvalEnv, "ctes" | "outer" | "params" | "existenceSets">;
type Lookup = (rel: PlanRel) => Snapshot;
type Positions = { n: number; get(i: number, c: number): number };
type Counts = Budget & {
  method: "join/hash" | "join/index" | "join/nested";
  access: string;
  probes: number;
  buildRows: number;
};

export type JoinedColumns = {
  plan: SelectPlan;
  stats: Counts;
  mask: boolean[];
  types: ColType[];
  length: number;
  cost: bigint;
  open(): Steps<boolean>;
  release(retain?: number): void;
  gather(columns: (Float64Array | undefined)[], first: number, count: number): void;
};

// An indexed probe only needs a bound value. Keep the existing typed
// bound encoders and lookup costs, reading covered columns directly.
function indexReader(plan: SelectPlan, inner: number, lookup: Lookup, ctx: Context, stats: Counts) {
  const access = plan.phys.relINLBounds[inner];
  if (!access || pushedFilter(plan, inner).local) return null;
  const pk = access.kind === "pk" ? access.pk : null;
  const ib = access.kind === "index" ? access.index : null;
  const bound = pk ?? ib;
  if (
    !bound ||
    bound.range ||
    bound.eqCols.length !== 1 ||
    ib?.endpoint ||
    (pk && (pk.memberCount !== 1 || pk.eqCols[0]!.ranges.length))
  )
    return null;
  const eq = bound.eqCols[0]!;
  const src = eq.srcs[0];
  if (eq.host || eq.srcs.length !== 1 || src?.kind !== "column") return null;
  const probe = plan.rels[1 - inner]!;
  const from = src.index - probe.offset;
  if (from < 0 || from >= probe.colCount) return null;
  const rel = plan.rels[inner]!;
  const snap = lookup(rel);
  const store = snap.store(rel.tableName);
  const mask = plan.relMasks[inner]!;
  const cols = mask.flatMap((used, c) => (used ? [c] : []));
  const inputs = new IntegerInputs(store.columnTypes(), null, []);
  const index = ib && snap.indexStore(ib.nameKey);
  const cover = ib && integerCover(snap.table(rel.tableName)!, ib.nameKey, mask);
  const reads = cover && cols.map((c) => bindCoveredInteger(cover, { ...ib!, foldColumn: c }));
  const readers = cols.map((c) => inputs.column(c));
  const size = store.leafKeyLen();
  const fetch = index && !cover ? store.indexSlots() : undefined;
  const key = keyChunker(false);
  const left: Row = [];
  const m = stats.meter;
  const unit =
    COSTS.storageRowRead +
    (cover ? COSTS.indexCover : BigInt(store.height()) * COSTS.pageRead + COSTS.indexFetch);
  stats.access = pk ? "scan/point" : cover ? "scan/covering" : "scan/index";
  return function* probeHits(
    driver: Input,
    i: number,
    hits: Input,
    running: number,
    joined: number,
  ): Steps<boolean> {
    const x = driver.get(from, i);
    if (x === NULL_INTEGER) return true;
    left[src.index] = intValue(BigInt(x));
    const start = hits.n;
    function append(leaf: PNode, j: number) {
      if (!stats.phase(running, joined, (hits.n - start + 1) * width(rel.colCount))) return false;
      for (let k = 0; k < cols.length; k++) {
        const raw = reads ? reads[k]!(leaf, j) : readers[k]!(leaf, j);
        const v = raw === null ? NULL_INTEGER : Number(raw);
        if (v !== NULL_INTEGER && !Number.isSafeInteger(v)) return false;
        hits.cols[cols[k]!]![hits.n] = v;
      }
      hits.n++;
      return true;
    }
    if (pk) {
      const point = buildCompletePkPoint(pk, ctx.params, ctx.outer, left);
      if (point.kind === "empty") return true;
      if (point.kind !== "key") return false;
      const hit = yield* store.pointSlotSteps(point.key);
      m.charge(
        BigInt(hit.nodes) * COSTS.pageRead + BigInt(store.descentFetches()) * COSTS.indexFetch,
      );
      if (!hit.leaf) return true;
      m.guard();
      m.charge(COSTS.storageRowRead);
      return append(hit.leaf, hit.index);
    }
    const built = buildIndexBound(ib!, ctx.params, ctx.outer, left);
    if (!built) return true;
    m.charge(BigInt(index!.overlapNodeCount(built.bound)) * COSTS.pageRead);
    const minimum = built.prefixLen + ib!.suffix.length + size;
    const cursor = index!.scanRowsStepsIter(built.bound, false);
    try {
      for (;;) {
        const span = yield* cursor.nextLeafSteps();
        if (!span) return true;
        const { node, first, last } = span;
        for (let j = first; j <= last; j++) {
          if (shouldCooperate()) yield COOPERATE;
          m.guard();
          m.charge(unit);
          if (fetch) {
            const suffix =
              node.packed?.indexSuffix?.(j, size, minimum) ??
              gatherKey(key(node, j), built.prefixLen, ib!.suffix, size);
            if (!suffix) throw engineError("data_corrupted", "invalid index entry");
            const found = yield* fetch(suffix);
            if (!append(found.leaf, found.index)) return false;
          } else if (!append(node, j)) return false;
        }
      }
    } finally {
      yield* cursor.returnSteps();
    }
  };
}

function* loopPositions(
  plan: SelectPlan,
  ctx: Context,
  lookup: Lookup,
  stats: Counts,
): Steps<Positions | null> {
  const driver = physicalRelOrdinal(plan, 0);
  const inner = 1 - driver;
  const dynamic = !!plan.phys.relINLBounds[inner];
  const seek = dynamic ? indexReader(plan, inner, lookup, ctx, stats) : null;
  if (dynamic && !seek) return null;
  const store = (i: number) => lookup(plan.rels[i]!).store(plan.rels[i]!.tableName);
  const m = stats.meter;
  const parts: Input[] = [];
  for (let i = 0; i < 2; i++) {
    if (seek && i === inner) {
      parts.push(new Input(plan.rels[i]!.colCount));
      continue;
    }
    const start = m.accrued;
    const data = yield* read(plan, i, ctx, store, stats, parts[0]?.bytes ?? 0, undefined, true);
    if (!data) return null;
    if (i) stats.second = m.accrued - start;
    else stats.first = m.accrued - start;
    parts.push(data);
  }
  const [a, z] = parts;
  const probe = parts[driver]!;
  const hits = parts[inner]!;
  const split = plan.rels[1]!.offset;
  const row = width(split + plan.rels[1]!.colCount);
  const running = stats.work ? row * probe.n : probe.bytes;
  if (stats.work && !stats.phase(a.bytes, z.bytes, running)) return null;
  const expr = joinOn(plan, 0);
  const on = expr && condition(expr, a, z, split, m);
  if (expr && !on) return null;
  const left: number[] = [],
    right: number[] = [];
  const outer = plan.joins[0]!.kind === "left";
  for (let i = 0; i < probe.n; i++) {
    if (shouldCooperate()) yield COOPERATE;
    const base = seek ? hits.n : 0;
    if (seek) {
      const before = m.accrued;
      if (!(yield* seek(probe, i, hits, running, row * left.length))) return null;
      if (inner) stats.second += m.accrued - before;
      else stats.first += m.accrued - before;
      stats.examined[inner] += hits.n - base;
      stats.emitted[inner] += hits.n - base;
    }
    const count = hits.n - base;
    const candidates = count * width(hits.cols.length);
    const start = left.length;
    // A probe's borrowed slots are overwritten on the next lookup.
    // Retain only the slots that have a surviving match.
    let kept = base;
    for (let j = base; j < hits.n; j++) {
      if (shouldCooperate()) yield COOPERATE;
      if (!seek) m.chargeGuard(COSTS.nestedPair);
      const l = driver ? j : i,
        r = driver ? i : j;
      if (on && !on(l, r)) continue;
      if (!stats.phase(running, candidates, (left.length + 1) * row)) return null;
      if (seek && kept !== j) for (const col of hits.cols) if (col.length) col[kept] = col[j]!;
      const position = seek ? kept++ : j;
      left.push(driver ? position : i);
      right.push(driver ? i : position);
    }
    if (seek) hits.n = kept;
    if (outer && start === left.length) {
      if (!stats.phase(running, candidates, (left.length + 1) * row)) return null;
      left.push(i);
      right.push(-1);
    }
  }
  stats.joined = m.accrued;
  stats.joinedRows = stats.filteredRows = left.length;
  if (stats.work && !stats.phase(left.length * row, left.length * row)) return null;
  return {
    n: left.length,
    get: (i, c) => (c < split ? a.get(c, left[i]!) : z.get(c - split, right[i]!)),
  };
}

// A single, key-only existence join is a selection, never a list of
// pairs. Open the build only when the first outer position reaches it.
function* existencePositions(
  plan: SelectPlan,
  ctx: Context,
  lookup: Lookup,
  stats: Counts,
): Steps<Positions | null> {
  const filter = postJoinFilter(plan);
  const term = filter?.kind === "not" ? filter.operand : filter;
  if (term?.kind !== "subquery" || !term.existence) return null;
  const join = term.existence;
  if (
    join.filter ||
    join.inner.rels.length !== 1 ||
    (join.kind === "hash"
      ? join.components.length !== 1
      : !join.only || !!join.index.eqCols[0]?.host)
  )
    return null;
  const rel = join.inner.rels[0]!;
  if (rel.cte !== undefined || rel.srf || rel.lateral || rel.derived) return null;
  const m = stats.meter;
  const base = plan.rels[0]!;
  const input = yield* read(
    plan,
    0,
    ctx,
    () => lookup(base).store(base.tableName),
    stats,
    0,
    undefined,
    true,
  );
  if (!input) return null;
  stats.first = m.accrued;
  const col = join.kind === "hash" ? join.components[0]!.probe : join.outerKey;
  const anti = term.negated !== (filter?.kind === "not");
  const left: number[] = [];
  const row = width(base.colCount);
  const seen = join.kind === "hash" ? new SpillSet(0, null, m.stateCharge()) : null;
  const hashKey = join.kind === "hash" ? join.components[0]! : undefined;
  const tree = join.kind === "index" ? lookup(rel).indexStore(join.index.nameKey) : null;
  const outer: Row = [];
  if (seen && join.kind === "hash") {
    if (!ctx.existenceSets || ctx.existenceSets[join.slot]) return null;
    ctx.existenceSets[join.slot] = seen;
  }
  const not = filter?.kind === "not" ? operatorCost("not") : 0n;
  const hashUnit = hashKey ? hashJoinWork(hashKey.fixed) : 0n;
  for (let i = 0; i < input.n; i++) {
    if (shouldCooperate()) yield COOPERATE;
    m.guard();
    if (not) m.chargeGuard(not);
    m.charge(COSTS.operatorEval);
    const x = input.get(col, i);
    let found = false;
    if (join.kind === "index") {
      if (x !== NULL_INTEGER) {
        outer[col] = intValue(BigInt(x));
        const built = buildIndexBound(join.index, ctx.params, [outer], []);
        if (built) {
          m.charge(BigInt(tree!.height()) * COSTS.pageRead);
          const cursor = tree!.scanRowsStepsIter(built.bound, false);
          try {
            if (yield* cursor.nextLeafSteps()) {
              m.guard();
              m.charge(COSTS.storageRowRead);
              stats.buildRows++;
              found = true;
            }
          } finally {
            yield* cursor.returnSteps();
          }
        }
      }
    } else {
      if (!i) {
        const store = lookup(rel).store(rel.tableName);
        const types = store.columnTypes();
        const mask = join.inner.relMasks[0]!;
        const key = hashKey!.build;
        if (!hashKey!.fixed || !integerColumn(types[key]) || mask.some((v, c) => v && c !== key))
          return null;
        const bound = unboundedBound();
        const u = yield* store.overlapScanUnitsSteps(bound, mask);
        m.charge(COSTS.pageRead * BigInt(u.pages) + COSTS.valueDecompress * BigInt(u.slabs));
        const column = new IntegerInputs(types, null, []).column(key);
        let distinct = 0,
          complete = true;
        yield* store
          .scanRowsStepsIter(bound, false)
          .foldPrefixSteps(INTEGER_BATCH, (node, first, end) => {
            for (let j = first; j < end; j++) {
              m.guard();
              m.chargeGuard(COSTS.storageRowRead);
              stats.buildRows++;
              const v = column(node, j);
              if (Number.isNaN(v)) {
                complete = false;
                return false;
              }
              m.charge(v === NULL_INTEGER ? COSTS.hashBuild : COSTS.hashBuild * hashUnit);
              if (v === NULL_INTEGER) continue;
              const k = String(v);
              if (seen!.has(k)) continue;
              const bytes = MEMORY_ENTRY + MEMORY_VALUE;
              if (
                (stats.work && ++distinct * bytes > stats.work) ||
                (m.query.active() && bytes > m.query.limit - m.query.used)
              ) {
                complete = false;
                return false;
              }
              seen!.insert(k, [], MEMORY_VALUE);
            }
            return true;
          });
        if (!complete) return null;
      }
      m.guard();
      m.charge(x === NULL_INTEGER ? COSTS.hashProbe : COSTS.hashProbe * hashUnit);
      found = x !== NULL_INTEGER && seen!.has(String(x));
    }
    if (found === anti) continue;
    if (stats.work && !stats.phase(input.bytes, (left.length + 1) * row)) return null;
    left.push(i);
  }
  stats.filtered = m.accrued;
  stats.filteredRows = left.length;
  return { n: left.length, get: (i, c) => input.get(c, left[i]!) };
}

// Bind the logical slots first. A consumer can refuse an unsupported
// expression before opening either scan or spending any join work.
export function bindJoinedColumns(
  plan: SelectPlan,
  ctx: Context,
  lookup: Lookup,
  work: number,
  m: Meter,
): JoinedColumns | null {
  const two = plan.rels.length === 2 && plan.joins.length === 1;
  const exists = plan.phys.existenceJoins;
  if (!two && (plan.rels.length !== 1 || exists?.length !== 1)) return null;
  if (
    plan.phys.joinPkOrdered ||
    plan.phys.pkReverse ||
    plan.phys.nearest ||
    plan.phys.indexOrder ||
    whereContradiction(plan) ||
    plan.deferredBoundInits ||
    plan.hasWindow ||
    plan.distinct ||
    plan.distinctOn ||
    plan.rels.some(
      (r, i) => r.derived || r.srf || r.cte !== undefined || r.lateral || plan.phys.relBounds[i],
    )
  )
    return null;
  const edge = plan.joins[0];
  if (
    two &&
    (!edge ||
      (edge.kind !== "left" && edge.kind !== "inner") ||
      (edge.on && callsHostKernel(edge.on)) ||
      postJoinFilter(plan))
  )
    return null;
  const store = (i: number) => lookup(plan.rels[i]!).store(plan.rels[i]!.tableName);
  const columns = plan.rels.flatMap((_, i) => store(i).columnTypes());
  const touched = plan.relMasks.flat();
  if (
    touched.filter(Boolean).length > 32 ||
    touched.some((used, c) => used && !integerColumn(columns[c]))
  )
    return null;
  const slots: number[] = [];
  // A projected value refers to the immediate logical slot, independent
  // of the optimizer's choice of probe side.
  if (!plan.isAgg) {
    if (
      plan.order.length ||
      plan.limit !== null ||
      plan.offset !== null ||
      !plan.projections.length
    )
      return null;
    for (const expr of plan.projections) {
      if (expr.kind !== "column" || !touched[expr.index]) return null;
      slots.push(expr.index);
    }
  }
  const driver = physicalRelOrdinal(plan, 0);
  const hash = !!plan.phys.hashJoin || exists?.[0]?.kind === "hash";
  const index = !!plan.phys.relINLBounds[1 - driver] || exists?.[0]?.kind === "index";
  const stats: Counts = Object.assign(new Budget(work, m), {
    method: hash
      ? ("join/hash" as const)
      : index
        ? ("join/index" as const)
        : ("join/nested" as const),
    access: "scan/column",
    probes: 0,
    buildRows: 0,
  });
  let positions: Positions;
  const types = plan.isAgg ? columns : slots.map((c) => columns[c]!);
  const mask = plan.isAgg ? touched : slots.map(() => true);
  return {
    plan,
    stats,
    types,
    mask,
    length: 0,
    cost: 0n,
    *open() {
      const matches = !two
        ? yield* existencePositions(plan, ctx, lookup, stats)
        : hash
          ? yield* hashPositions(plan, ctx, store, stats, true)
          : yield* loopPositions(plan, ctx, lookup, stats);
      if (!matches) return false;
      if (!plan.isAgg) {
        const raw = width(columns.length) * matches.n;
        const result = width(slots.length) * matches.n;
        if (!stats.phase(raw, result)) return false;
        m.charge(BigInt(matches.n) * COSTS.rowProduced);
      }
      stats.probes = stats.emitted[driver]!;
      positions = matches;
      this.length = matches.n;
      this.cost = m.accrued;
      return true;
    },
    // Transfer the logical input charge to the consumer. A child
    // projection ends its own existence set's lifetime here.
    release(retain = 0) {
      m.releaseQuery(stats.held - retain);
      if (!plan.isAgg && ctx.existenceSets) {
        for (const set of ctx.existenceSets) set?.close();
        ctx.existenceSets.length = 0;
      }
    },
    gather(out, first, count) {
      for (let c = 0; c < types.length; c++) {
        const values = out[c];
        if (!mask[c] || !values) continue;
        const source = slots[c] ?? c;
        for (let i = 0; i < count; i++) values[i] = positions.get(first + i, source);
      }
    },
  };
}

export function* sealJoinSteps(joined: JoinedColumns): Steps<IntegerBlocks> {
  const { types, length, stats } = joined;
  const data: IntegerBlocks = { blocks: [], length, rowBytes: width(types.length) };
  for (const [c, t] of types.entries()) {
    if (t.kind === "scalar" && t.host) {
      data.hosts ??= [];
      data.hosts[c] = t.host;
    }
  }
  for (let first = 0; first < length; first += INTEGER_BATCH) {
    stats.meter.guard();
    const n = Math.min(length - first, INTEGER_BATCH);
    if (shouldCooperate(n)) yield COOPERATE;
    const storage = new Float64Array(n * types.length);
    const block = types.map((_, i) => storage.subarray(i * n, (i + 1) * n));
    joined.gather(block, first, n);
    data.blocks.push(block);
  }
  joined.release(data.rowBytes * length);
  return data;
}
