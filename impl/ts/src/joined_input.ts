// Joins supply selected positions in probe order. Only a materialized
// relation copies columns into sealed blocks. Other readers
// gather the demanded slots for one aggregate window at a time.
import { SpillSet } from "./blocking.ts";
import { cancellationCheckpoint } from "./cancel.ts";
import type { ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_ENTRY, MEMORY_VALUE } from "./costs.ts";
import { encodeInt, keyOrderPresentSlot, prefixSuccessor } from "./encoding.ts";
import { engineError } from "./errors.ts";
import { operatorCost } from "./eval.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import {
  bindCoveredInteger,
  buildIndexBound,
  collectTouched,
  gatherKey,
  integerCover,
  physicalRelOrdinal,
  type EvalEnv,
  type PlanRel,
  type SelectPlan,
} from "./executor.ts";
import {
  type ByteBody,
  type ByteLane,
  type IntegerBlocks,
  payloadBytesOf,
  sealBytes,
} from "./integer_cte.ts";
import { INTEGER_BATCH, integerColumn, IntegerInputs, NULL_INTEGER } from "./integer_pipeline.ts";
import { type IndexProbe, type JoinCounts, prefixPositions } from "./join_steps.ts";
import { hashJoinWork } from "./key_meter.ts";
import { keyChunker, storedLeaf, unboundedBound, type PNode } from "./pmap.ts";
import {
  bodyReader,
  Budget,
  condition,
  hashPositions,
  Input,
  joinBodyColumn,
  read,
  width,
} from "./resident.ts";
import { joinOn, postJoinFilter, pushedFilter, whereContradiction } from "./rewrite.ts";
import { callsHostKernel } from "./session.ts";
import type { Snapshot } from "./snapshot.ts";
import type { Row } from "./storage.ts";
import { inRange, isInteger } from "./types.ts";
import { intValue } from "./value.ts";

type Context = Pick<EvalEnv, "ctes" | "outer" | "params" | "existenceSets">;
type Lookup = (rel: PlanRel) => Snapshot;
type Positions = {
  n: number;
  filtered: number;
  get(i: number, c: number): number;
  body(i: number, c: number): ByteBody | undefined;
};
export type JoinedColumns = {
  plan: SelectPlan;
  stats: JoinCounts;
  mask: boolean[];
  types: ColType[];
  payloads?: (ByteLane | undefined)[];
  length: number;
  cost: bigint;
  open(): Steps<boolean>;
  release(retain?: number): void;
  gather(columns: (Float64Array | undefined)[], first: number, count: number): void;
};

// Bind a single sibling equality by its global slot. The source may
// be anywhere in the physical prefix. Pass just that value to the
// integer key encoder, without assembling a logical row.
function indexReader(
  plan: SelectPlan,
  inner: number,
  lookup: Lookup,
  stats: JoinCounts,
): IndexProbe | null {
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
  if (eq.host || !isInteger(eq.colType) || eq.srcs.length !== 1 || src?.kind !== "column")
    return null;
  const rel = plan.rels[inner]!;
  const snap = lookup(rel);
  const store = snap.store(rel.tableName);
  const mask = plan.relMasks[inner]!;
  const types = store.columnTypes();
  const cols = mask.flatMap((used, c) => (used && integerColumn(types[c]) ? [c] : []));
  const inputs = new IntegerInputs(types, null, []);
  const bodies = bodyReader(types, mask);
  const index = ib && snap.indexStore(ib.nameKey);
  const cover = ib && integerCover(snap.table(rel.tableName)!, ib.nameKey, mask);
  const readers = cover
    ? cols.map((c) => bindCoveredInteger(cover, { ...ib!, foldColumn: c }))
    : cols.map((c) => inputs.column(c));
  const size = store.leafKeyLen();
  const fetch = index && !cover ? store.indexSlots() : undefined;
  const key = keyChunker(false);
  const m = stats.meter;
  const row = width(rel.colCount);
  const descent = pk ? BigInt(store.descentFetches()) * COSTS.indexFetch : 0n;
  const unit =
    COSTS.storageRowRead +
    (cover ? COSTS.indexCover : BigInt(store.height()) * COSTS.pageRead + COSTS.indexFetch);
  function append(
    hits: Input,
    leaf: PNode,
    j: number,
    running: number,
    joined: number,
    start: number,
  ) {
    let bytes = (hits.n + 1) * row - start;
    let size = 0;
    if (bodies) {
      // Packed spans expose their storage tags to the readers below.
      // A decoded body can still owe overflow or compression work under
      // the file encoding rules, even in a memory-only database.
      if (!storedLeaf(leaf, j)) {
        const units = { pages: 0, decompress: 0 };
        store.laneScanUnits(leaf, j, mask, units);
        if (units.pages || units.decompress) return false;
      }
      size = bodies.read(leaf, j);
      if (size < 0) return false;
      bytes += hits.payload + size;
    }
    if (!stats.phase(running, joined, bytes)) return false;
    for (let k = 0; k < cols.length; k++) {
      const raw = readers[k]!(leaf, j);
      const v = raw === null ? NULL_INTEGER : Number(raw);
      if (v !== NULL_INTEGER && !Number.isSafeInteger(v)) return false;
      hits.cols[cols[k]!]![hits.n] = v;
    }
    bodies?.append(hits, size);
    hits.n++;
    return true;
  }
  function* probeHits(x: number, hits: Input, running: number, joined: number): Steps<boolean> {
    if (x === NULL_INTEGER) return true;
    const value = BigInt(x);
    if (!inRange(eq.colType, value)) return true;
    const encoded = encodeInt(eq.colType, value);
    // Only this probe's new candidates occupy its spool.
    const start = hits.bytes;
    if (pk) {
      const hit = yield* store.pointSlotSteps(encoded);
      m.charge(BigInt(hit.nodes) * COSTS.pageRead + descent);
      if (!hit.leaf) return true;
      m.guard();
      m.charge(COSTS.storageRowRead);
      return append(hits, hit.leaf, hit.index, running, joined, start);
    }
    const prefix = keyOrderPresentSlot(ib!.eqCols[0]!.order, encoded);
    const range = { lo: prefix, loInc: true, hi: prefixSuccessor(prefix), hiInc: false };
    m.charge(BigInt(index!.overlapNodeCount(range)) * COSTS.pageRead);
    const minimum = prefix.length + ib!.suffix.length + size;
    const cursor = index!.scanRowsStepsIter(range, false);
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
              gatherKey(key(node, j), prefix.length, ib!.suffix, size);
            if (!suffix) throw engineError("data_corrupted", "invalid index entry");
            const found = yield* fetch(suffix);
            if (!append(hits, found.leaf, found.index, running, joined, start)) return false;
          } else if (!append(hits, node, j, running, joined, start)) return false;
        }
      }
    } finally {
      yield* cursor.returnSteps();
    }
  }
  return {
    from: src.index,
    variable: !!bodies,
    access: pk ? "scan/point" : cover ? "scan/covering" : "scan/index",
    seek: probeHits,
  };
}

function* loopPositions(
  plan: SelectPlan,
  ctx: Context,
  lookup: Lookup,
  stats: JoinCounts,
  seek: IndexProbe | null,
): Steps<Positions | null> {
  const driver = physicalRelOrdinal(plan, 0);
  const inner = 1 - driver;
  const from = seek ? seek.from - plan.rels[driver]!.offset : 0;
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
  const hitRow = width(hits.cols.length);
  const hitSizes = (seek ? seek.variable : hits.payload) ? hits.sizes : undefined;
  const probeSizes = probe.payload ? probe.sizes : undefined;
  const running = stats.work ? row * probe.n + probe.payload : probe.bytes;
  if (stats.work && !stats.phase(a.bytes, z.bytes, running)) return null;
  const expr = joinOn(plan, 0);
  const on = expr && condition(expr, a, z, split, m);
  if (expr && !on) return null;
  const left: number[] = [],
    right: number[] = [];
  const outer = plan.joins[0]!.kind === "left";
  let joined = 0;
  for (let i = 0; i < probe.n; i++) {
    if (shouldCooperate()) yield COOPERATE;
    const base = seek ? hits.n : 0;
    const prior = seek && hitSizes ? hits.payload : 0;
    if (seek) {
      const before = m.accrued;
      if (!(yield* seek.seek(probe.get(from, i), hits, running, joined))) return null;
      if (inner) stats.second += m.accrued - before;
      else stats.first += m.accrued - before;
      stats.examined[inner] += hits.n - base;
      stats.emitted[inner] += hits.n - base;
    }
    const count = hits.n - base;
    const candidates = count * hitRow + (hitSizes ? hits.payload - prior : 0);
    const matched = probeSizes ? row + probeSizes[i]! : row;
    const start = left.length;
    // A probe's borrowed slots are overwritten on the next lookup.
    // Retain only the slots that have a surviving match.
    let kept = base;
    let rejected = 0;
    for (let j = base; j < hits.n; j++) {
      if (shouldCooperate()) yield COOPERATE;
      if (!seek) m.chargeGuard(COSTS.nestedPair);
      const l = driver ? j : i,
        r = driver ? i : j;
      if (on && !on(l, r)) {
        if (seek && hitSizes) rejected += hitSizes[j]!;
        continue;
      }
      joined += hitSizes ? matched + hitSizes[j]! : matched;
      if (!stats.phase(running, candidates, joined)) return null;
      if (seek && kept !== j) hits.move(j, kept);
      const position = seek ? kept++ : j;
      left.push(driver ? position : i);
      right.push(driver ? i : position);
    }
    if (seek && kept !== hits.n) hits.truncate(kept, hits.payload - rejected);
    if (outer && start === left.length) {
      joined += matched;
      if (!stats.phase(running, candidates, joined)) return null;
      left.push(i);
      right.push(-1);
    }
  }
  stats.joined = m.accrued;
  stats.joinedRows = stats.filteredRows = left.length;
  if (stats.work && !stats.phase(joined, joined)) return null;
  return {
    n: left.length,
    filtered: joined,
    get: (i, c) => (c < split ? a.get(c, left[i]!) : z.get(c - split, right[i]!)),
    body: (i, c) => (c < split ? a.bodies[c]?.[left[i]!] : z.bodies[c - split]?.[right[i]!]),
  };
}

// A single, key-only existence join is a selection, never a list of
// pairs. Open the build only when the first outer position reaches it.
function* existencePositions(
  plan: SelectPlan,
  ctx: Context,
  lookup: Lookup,
  stats: JoinCounts,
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
  if (!integerColumn(lookup(base).store(base.tableName).columnTypes()[col])) return null;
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
  let filtered = 0;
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
    filtered += row + input.extra(i);
    if (stats.work && !stats.phase(input.bytes, filtered)) return null;
    left.push(i);
  }
  stats.filtered = m.accrued;
  stats.filteredRows = left.length;
  return {
    n: left.length,
    filtered,
    get: (i, c) => input.get(c, left[i]!),
    body: (i, c) => input.bodies[c]?.[left[i]!],
  };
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
  const n = plan.rels.length;
  const exists = plan.phys.existenceJoins;
  if (n !== plan.joins.length + 1 || (n === 1 && exists?.length !== 1)) return null;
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
  if (
    n > 1 &&
    (plan.joins.some(
      (edge) =>
        (edge.kind !== "left" && edge.kind !== "inner" && edge.kind !== "cross") ||
        (edge.on && callsHostKernel(edge.on)),
    ) ||
      postJoinFilter(plan) ||
      (plan.filter && callsHostKernel(plan.filter)))
  )
    return null;
  const store = (i: number) => lookup(plan.rels[i]!).store(plan.rels[i]!.tableName);
  const columns = plan.rels.flatMap((_, i) => store(i).columnTypes());
  const touched = plan.relMasks.flat();
  if (touched.filter(Boolean).length > 32) return null;
  // Conditions and physical lookups still use integer slots. A body
  // carried for a later consumer must never be compared as an ordinal.
  const keys = new Array<boolean>(columns.length).fill(false);
  for (const [i] of plan.joins.entries()) {
    const on = joinOn(plan, i);
    if (on) collectTouched(on, 0, keys);
  }
  for (const [c, used] of touched.entries())
    if (used && !integerColumn(columns[c]) && (keys[c] || !joinBodyColumn(columns[c]!)))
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
  const stats: JoinCounts = Object.assign(new Budget(work, m, n), {
    scans: new Array<bigint>(n).fill(0n),
    steps: [],
    buildRows: 0,
  });
  const probes: (IndexProbe | null)[] = new Array(n).fill(null);
  for (let i = 0; i < n; i++) {
    if (!plan.phys.relINLBounds[i]) continue;
    probes[i] = indexReader(plan, i, lookup, stats);
    if (i === driver || !probes[i] || !integerColumn(columns[probes[i]!.from])) return null;
  }
  let positions: Positions;
  const types = plan.isAgg ? columns : slots.map((c) => columns[c]!);
  const mask = plan.isAgg ? touched : slots.map(() => true);
  const bodies = new Map<number, ByteLane>();
  const payloads = types.map((t, c) => {
    if (!mask[c] || t.kind !== "scalar" || !joinBodyColumn(t)) return undefined;
    const src = slots[c] ?? c;
    if (!bodies.has(src))
      bodies.set(src, {
        kind: "bytes",
        host: t.host,
        payload: 0,
        blocks: [],
        at: (i) => positions.body(i, src),
      });
    return bodies.get(src);
  });
  return {
    plan,
    stats,
    types,
    mask,
    payloads: bodies.size ? payloads : undefined,
    length: 0,
    cost: 0n,
    *open() {
      const probe = probes[1 - driver];
      const matches =
        n > 2
          ? yield* prefixPositions(plan, ctx, store, stats, probes)
          : n === 1
            ? yield* existencePositions(plan, ctx, lookup, stats)
            : plan.phys.hashJoin
              ? yield* hashPositions(plan, ctx, store, stats, true)
              : yield* loopPositions(plan, ctx, lookup, stats, probe);
      if (!matches) return false;
      positions = matches;
      // Use admitted positions to price each logical projection and
      // bound grouping before a callback can observe its first window.
      for (const lane of bodies.values()) {
        for (let first = 0; first < matches.n; first += INTEGER_BATCH) {
          cancellationCheckpoint();
          const end = Math.min(first + INTEGER_BATCH, matches.n);
          if (shouldCooperate(end - first)) yield COOPERATE;
          for (let i = first; i < end; i++) lane.payload += lane.at!(i)?.bytes.length ?? 0;
        }
      }
      if (!plan.isAgg) {
        const result = width(slots.length) * matches.n + payloadBytesOf(this.payloads);
        if (!stats.phase(matches.filtered, result)) return false;
        m.charge(BigInt(matches.n) * COSTS.rowProduced);
      }
      if (n <= 2) {
        stats.scans[0] = stats.first;
        if (n === 2) stats.scans[1] = stats.second;
        const hash = !!plan.phys.hashJoin || exists?.[0]?.kind === "hash";
        const indexed = !!probe || exists?.[0]?.kind === "index";
        stats.steps.push({
          method: hash ? "join/hash" : indexed ? "join/index" : "join/nested",
          access: probe?.access ?? "scan/column",
          probes: stats.emitted[driver]!,
          rows: matches.n,
          cost: m.accrued,
        });
      }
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
        const at = this.payloads?.[c]?.at;
        if (at)
          for (let i = 0; i < count; i++) values[i] = at(first + i) ? first + i : NULL_INTEGER;
        else for (let i = 0; i < count; i++) values[i] = positions.get(first + i, source);
      }
    },
  };
}

export function* sealJoinSteps(joined: JoinedColumns): Steps<IntegerBlocks> {
  const { types, length, stats } = joined;
  const data: IntegerBlocks = { blocks: [], length, rowBytes: width(types.length) };
  // Each distinct source body is sealed once. Aliases keep their own
  // logical payload charge and refer to the same immutable arena.
  const owned = new Map<ByteLane, { lane: ByteLane; column: number }>();
  if (joined.payloads)
    data.payloads = joined.payloads.map((src, column) => {
      if (!src) return undefined;
      if (!owned.has(src)) {
        const lane: ByteLane = { kind: "bytes", host: src.host, payload: src.payload, blocks: [] };
        owned.set(src, { lane, column });
      }
      return owned.get(src)!.lane;
    });
  for (const [c, t] of types.entries()) {
    if (t.kind === "scalar" && t.host && !data.payloads?.[c]) {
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
    for (const [src, { lane, column }] of owned) {
      const ordinals = block[column]!;
      const offsets = new Uint32Array(n + 1);
      const buffers: Uint8Array[] = [];
      const points = lane.host ? undefined : new Uint32Array(n);
      for (let i = 0; i < n; i++) {
        offsets[i + 1] = offsets[i]!;
        if (ordinals[i] === NULL_INTEGER) continue;
        const body = src.at!(first + i)!;
        buffers[i] = body.bytes;
        offsets[i + 1]! += body.bytes.length;
        if (points) points[i] = body.points;
        ordinals[i] = 0;
      }
      sealBytes(lane, ordinals, offsets, buffers, points);
    }
    data.blocks.push(block);
  }
  joined.release(data.rowBytes * length + payloadBytesOf(data.payloads));
  return data;
}
