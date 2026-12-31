// Joins supply selected positions in probe order. Only a materialized
// relation copies columns into sealed blocks. Other readers
// gather the demanded slots for one aggregate window at a time.
import { SpillSet } from "./blocking.ts";
import { cancellationCheckpoint } from "./cancel.ts";
import { scalarColType, type ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_ENTRY, MEMORY_VALUE } from "./costs.ts";
import {
  encodeIntInto,
  encodeTerminatedInto,
  keyOrderPresentSlot,
  prefixSuccessor,
  terminatedWidth,
} from "./encoding.ts";
import { EngineError, engineError } from "./errors.ts";
import { operatorCost } from "./eval.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import {
  bindCoveredInteger,
  buildIndexBound,
  buildKeyBound,
  byteKey,
  type IndexEqCol,
  type PkEqCol,
  collectResultInputs,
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
import { bindCheckedSlot, checkedSlotType, ProjectedColumns } from "./integer_window.ts";
import { type IndexProbe, type JoinCounts, prefixPositions } from "./join_steps.ts";
import { bindJoinSource, type JoinProducer } from "./join_source.ts";
import { hashJoinWork } from "./key_meter.ts";
import { hostValueOf, intEntryValue } from "./host_type.ts";
import { intValue, nullValue, textValue, type Value } from "./value.ts";
import {
  colIsNull,
  compareBytes,
  keyChunker,
  storedLeaf,
  unboundedBound,
  type KeyBound,
  type PNode,
} from "./pmap.ts";
import {
  bodyReader,
  Budget,
  condition,
  hashPositions,
  Input,
  joinBodyColumn,
  joinBodyKey,
  joinFilter,
  joinValidity,
  read,
  selectedMatches,
  width,
} from "./resident.ts";
import { joinOn, postJoinFilter, pushedFilter, whereContradiction } from "./rewrite.ts";
import { callsHostKernel } from "./session.ts";
import type { Snapshot } from "./snapshot.ts";
import type { TableStore } from "./storage.ts";
import { TextSlot } from "./pipeline_text.ts";
import { ByteGroupSlot } from "./typed_group_keys.ts";
import { inRange, isInteger, isText, isVarbytesCarrier, widthBytes } from "./types.ts";

type Context = Pick<EvalEnv, "ctes" | "outer" | "params" | "existenceSets"> & { env?: EvalEnv };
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
  validity?: boolean[];
  payload: number;
  length: number;
  cost: bigint;
  open(): Steps<boolean>;
  release(retain?: number): void;
  gather(columns: (Float64Array | undefined)[], first: number, count: number): void;
};

// Bind the storage encoder once to the source slot. Primary probes use
// its bare body and secondary probes wrap it with the index slot order.
function indexKey(eq: IndexEqCol | PkEqCol, from: ColType) {
  if (eq.host || eq.coll) return null;
  if (isInteger(eq.colType) && integerColumn(from)) {
    const key = new Uint8Array(widthBytes(eq.colType));
    return (input: Input, c: number, i: number) => {
      const x = input.get(c, i);
      if (x === NULL_INTEGER) return null;
      const v = BigInt(x);
      if (!inRange(eq.colType, v)) return null;
      encodeIntInto(key, 0, eq.colType, v);
      return key;
    };
  }
  if ((isText(eq.colType) || isVarbytesCarrier(eq.colType)) && joinBodyKey(from)) {
    let key = new Uint8Array();
    return (input: Input, c: number, i: number) => {
      const body = input.bodies[c]?.[i];
      if (!body) return null;
      const size = terminatedWidth(body.bytes);
      if (key.length !== size) key = new Uint8Array(size);
      encodeTerminatedInto(key, 0, body.bytes);
      return key;
    };
  }
  return null;
}

// One secondary equality reader owns its endpoint buffers. The body
// uniquely determines both endpoints under the bound slot order. Keep a
// separate short copy for exact repeats, never a mutable scratch view.
function secondaryProbe(index: TableStore, eq: IndexEqCol) {
  const probe = index.leafProbe();
  const range: KeyBound = { lo: null, loInc: true, hi: null, hiInc: false };
  let saved: Uint8Array | undefined;
  let cached: ReturnType<typeof probe.window> | undefined;
  return {
    range,
    probe,
    pages: BigInt(index.height()) * COSTS.pageRead,
    route(body: Uint8Array) {
      if (cached && saved && compareBytes(body, saved) === 0) return true;
      cached = undefined;
      range.lo = keyOrderPresentSlot(eq.order, body, range.lo);
      range.hi = prefixSuccessor(range.lo, range.hi);
      if (!probe.route(range.lo, range.hi, false)) return false;
      if (body.length > 256) saved = undefined;
      else {
        if (saved?.length !== body.length) saved = new Uint8Array(body.length);
        saved.set(body);
      }
      return true;
    },
    span() {
      cached ??= probe.window(range);
      return cached;
    },
  };
}

function indexReader(
  plan: SelectPlan,
  inner: number,
  lookup: Lookup,
  stats: JoinCounts,
  ctx: Context,
  touched: boolean[],
): IndexProbe | null {
  const dynamic = plan.phys.relINLBounds[inner];
  const access = dynamic ?? plan.phys.relBounds[inner];
  if (!access) return null;
  const pk = access.kind === "pk" ? access.pk : null;
  const ib = access.kind === "index" ? access.index : null;
  const bound = pk ?? ib;
  if (
    !bound ||
    ib?.endpoint ||
    (dynamic &&
      (bound.range ||
        bound.eqCols.length !== 1 ||
        (pk && (pk.memberCount !== 1 || pk.eqCols[0]!.ranges.length))))
  )
    return null;
  const eq = bound.eqCols[0];
  const src = eq?.srcs[0];
  const from = src?.kind === "column" ? src.index : -1;
  const encode = dynamic && eq && from >= 0 ? indexKey(eq, stats.types[from]!) : null;
  if (dynamic && (!encode || !touched[from])) return null;
  const peers: number[] = [];
  if (dynamic && eq && eq.srcs.length > 1) {
    if (!integerColumn(stats.types[from])) return null;
    for (const other of eq.srcs.slice(1)) {
      if (
        other.kind !== "column" ||
        !touched[other.index] ||
        !integerColumn(stats.types[other.index])
      )
        return null;
      peers.push(other.index);
    }
  }
  const interval = !dynamic && ib && buildIndexBound(ib, ctx.params, ctx.outer, []);
  if (!dynamic && !interval) return null;
  const rel = plan.rels[inner]!;
  const snap = lookup(rel);
  const store = snap.store(rel.tableName);
  const mask = plan.relMasks[inner]!;
  const types = store.columnTypes();
  const cols = mask.flatMap((used, c) => (used && integerColumn(types[c]) ? [c] : []));
  const validity = mask.flatMap((used, c) => (used && joinValidity(types[c]!) ? [c] : []));
  const inputs = new IntegerInputs(types, null, []);
  const bodies = bodyReader(types, mask);
  const index = ib && snap.indexStore(ib.nameKey);
  const cover = ib && integerCover(snap.table(rel.tableName)!, ib.nameKey, mask);
  const readers = cover
    ? cols.map((c) => bindCoveredInteger(cover, { ...ib!, foldColumn: c }))
    : cols.map((c) => inputs.column(c));
  const filter = pushedFilter(plan, inner).local;
  const test =
    filter &&
    joinFilter(
      filter,
      bodies?.text ?? [],
      ctx.params,
      (c) => readers[cols.indexOf(c)],
      stats.meter,
    );
  if (filter && !test) return null;
  const size = store.leafKeyLen();
  const primary = pk ? store.leafProbe() : undefined;
  const secondary = dynamic && index ? secondaryProbe(index, ib!.eqCols[0]!) : undefined;
  const fetch = index && !cover ? store.leafProbe() : undefined;
  const key = keyChunker(false);
  const m = stats.meter;
  const row = width(rel.colCount);
  const descent = pk
    ? BigInt(store.height()) * COSTS.pageRead + BigInt(store.descentFetches()) * COSTS.indexFetch
    : 0n;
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
    size: number,
  ) {
    stats.examined[inner]!++;
    if (size < 0) return false;
    if (test) {
      const keep = test(leaf, j);
      if (!keep) return keep !== null;
    }
    const bytes = (hits.n + 1) * row - start + hits.payload + size;
    if (!stats.phase(running, joined, bytes)) return false;
    for (let k = 0; k < cols.length; k++) {
      const raw = readers[k]!(leaf, j);
      const v = raw === null ? NULL_INTEGER : Number(raw);
      if (v !== NULL_INTEGER && !Number.isSafeInteger(v)) return false;
      hits.cols[cols[k]!]![hits.n] = v;
    }
    for (const c of validity) hits.cols[c]![hits.n] = colIsNull(leaf, j, c) ? NULL_INTEGER : 1;
    bodies?.append(hits, size);
    hits.n++;
    return true;
  }
  function* fetched(
    hits: Input,
    leaf: PNode,
    j: number,
    running: number,
    joined: number,
    start: number,
  ): Steps<boolean> {
    let size = bodies!.read(leaf, j);
    if (size < 0 || !storedLeaf(leaf, j)) {
      const units = { pages: 0, decompress: 0 };
      store.laneScanUnits(leaf, j, mask, units);
      m.charge(
        COSTS.pageRead * BigInt(units.pages) + COSTS.valueDecompress * BigInt(units.decompress),
      );
      if (size < 0) size = yield* bodies!.resolve(leaf, j);
    }
    return append(hits, leaf, j, running, joined, start, size);
  }
  function* probeHits(
    input: Input,
    slot: number,
    pos: number,
    hits: Input,
    running: number,
    joined: number,
    readPrefix?: (c: number) => number,
  ): Steps<boolean> {
    // A cyclic join can constrain the same index slot from several
    // earlier inputs. Disagreement means an empty interval. Matching
    // compact integers share the same encoder and range check.
    if (peers.length) {
      const key = input.get(slot, pos);
      for (const c of peers) {
        if (key !== (readPrefix ? readPrefix(c) : input.get(c - from + slot, pos))) return true;
      }
    }
    const encoded = encode?.(input, slot, pos);
    if (!interval && !encoded) return true;
    // Only this probe's new candidates occupy its spool.
    const start = hits.bytes;
    if (primary) {
      if (!encoded) return false;
      if (!primary.route(encoded)) return true;
      if (!primary.leaf) yield* primary.loadSteps();
      const at = primary.slot(encoded);
      m.charge(descent);
      if (at < 0) return true;
      m.guard();
      m.charge(COSTS.storageRowRead);
      return bodies
        ? yield* fetched(hits, primary.leaf!, at, running, joined, start)
        : append(hits, primary.leaf!, at, running, joined, start, 0);
    }
    const single = secondary?.route(encoded!);
    const range = interval ? interval.bound : secondary!.range;
    const prefixLen = interval ? interval.prefixLen : range.lo!.length;
    m.charge(single ? secondary!.pages : BigInt(index!.overlapNodeCount(range)) * COSTS.pageRead);
    const minimum = prefixLen + ib!.suffix.length + size;
    const cursor = single ? null : index!.scanRowsStepsIter(range, false);
    if (!cursor && !secondary!.probe.leaf) yield* secondary!.probe.loadSteps();
    try {
      do {
        const span = cursor ? yield* cursor.nextLeafSteps() : secondary!.span();
        if (!span) return true;
        const { node, first, last } = span;
        if (!cursor && last >= first && shouldCooperate(last - first + 1)) yield COOPERATE;
        for (let j = first; j <= last; j++) {
          if (shouldCooperate()) yield COOPERATE;
          m.guard();
          m.charge(unit);
          if (fetch) {
            const suffix =
              node.packed?.indexSuffix?.(j, size, minimum) ??
              gatherKey(key(node, j), prefixLen, ib!.suffix, size);
            if (!suffix) throw engineError("data_corrupted", "invalid index entry");
            if (fetch.route(suffix) && !fetch.leaf) yield* fetch.loadSteps();
            const at = fetch.leaf ? fetch.slot(suffix) : -1;
            if (at < 0)
              throw engineError("data_corrupted", "an index entry references a stored row");
            if (bodies) {
              if (!(yield* fetched(hits, fetch.leaf!, at, running, joined, start))) return false;
            } else if (!append(hits, fetch.leaf!, at, running, joined, start, 0)) return false;
          } else if (!append(hits, node, j, running, joined, start, 0)) return false;
        }
      } while (cursor);
      return true;
    } finally {
      if (cursor) yield* cursor.returnSteps();
    }
  }
  return {
    from,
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
  survive: boolean[],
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
  // If only the outer side survives, reuse the candidate buffer after ON.
  // A residual still needs each candidate's logical size for admission.
  const discard =
    seek &&
    (!hitSizes || !postJoinFilter(plan)) &&
    !survive
      .slice(plan.rels[inner]!.offset, plan.rels[inner]!.offset + hits.cols.length)
      .some(Boolean);
  const probeSizes = probe.payload ? probe.sizes : undefined;
  const running = stats.work ? row * probe.n + probe.payload : probe.bytes;
  if (stats.work && !stats.phase(a.bytes, z.bytes, running)) return null;
  const expr = joinOn(plan, 0);
  const on = expr && condition(expr, a, z, split, m, stats.types);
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
      if (!(yield* seek.seek(probe, from, i, hits, running, joined))) return null;
      if (inner) stats.second += m.accrued - before;
      else stats.first += m.accrued - before;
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
      if (seek && !discard && kept !== j) hits.move(j, kept);
      const position = seek ? kept++ : j;
      left.push(driver ? position : i);
      right.push(driver ? i : position);
    }
    if (discard && hits.n) hits.resetProbe();
    else if (seek && kept !== hits.n) hits.truncate(kept, hits.payload - rejected);
    if (outer && start === left.length) {
      joined += matched;
      if (!stats.phase(running, candidates, joined)) return null;
      left.push(i);
      right.push(-1);
    }
  }
  return yield* selectedMatches(plan, stats, a, joined, stats.types, { other: z, left, right });
}

// Build each existence key directly from its leaf and probe it from
// admitted columns. Frame the exact bytes by length for tuples. The set
// owes the original component payloads, independent of this framing.
function existenceKeys(
  components: { build: number; probe: number; fixed: number }[],
  types: ColType[],
  input: Input,
  stats: JoinCounts,
) {
  const columns = new IntegerInputs(types, null, []);
  const parts = components.map(({ build, probe, fixed }) => {
    const t = types[build]!;
    if (fixed && integerColumn(t) && integerColumn(stats.types[probe]))
      return { probe, column: columns.column(build), blocks: hashJoinWork(fixed) };
    if (!fixed && t.kind === "scalar" && joinBodyKey(t) && joinBodyKey(stats.types[probe]))
      return {
        probe,
        slot: t.host ? new ByteGroupSlot(build, t.host, t.hostWidth ?? 0) : new TextSlot(build),
      };
    return null;
  });
  if (parts.some((p) => !p)) return null;
  const m = stats.meter;
  return {
    bytes: 0,
    key(node: PNode | null, i: number) {
      const unit = node ? COSTS.hashBuild : COSTS.hashProbe;
      this.bytes = parts.length * MEMORY_VALUE;
      let result = "",
        present = true;
      for (const part of parts) {
        m.guard();
        const { probe, column, blocks, slot } = part!;
        let k: string;
        if (column) {
          const x = node ? column(node, i) : input.get(probe, i);
          if (Number.isNaN(x)) return undefined;
          if (x === NULL_INTEGER) {
            present = false;
            m.charge(unit);
            continue;
          }
          m.charge(unit * blocks);
          k = String(x);
        } else {
          let body: Uint8Array | undefined;
          if (node) {
            if (!slot.read(node, i)) return undefined;
            if (!slot.missing) body = slot.buf.subarray(slot.start, slot.end);
            slot.release();
          } else body = input.bodies[probe]?.[i]?.bytes;
          if (!body) {
            present = false;
            m.charge(unit);
            continue;
          }
          this.bytes += body.length;
          m.charge(unit * hashJoinWork(terminatedWidth(body)));
          k = byteKey(body);
        }
        if (parts.length === 1) return k;
        result += k.length + ":" + k;
      }
      return present ? result : null;
    },
  };
}

// Supply just the correlation slots to the ordinary first-match probe.
// Reuse this binding for all candidates and never materialize the
// selected outer rows, their aggregate operands or the joined pairs.
function correlationFrame(types: ColType[], input: Input, inner: SelectPlan) {
  const mask = types.map(() => false);
  collectTouched(inner.filter!, 1, mask);
  const slots: Value[] = [];
  const decode = new TextDecoder("utf-8", { ignoreBOM: true });
  const readers: ((position: number) => void)[] = [];
  for (const [c, t] of types.entries()) {
    if (!mask[c]) continue;
    if (t.kind !== "scalar") return null;
    if (integerColumn(t))
      readers.push((i) => {
        const v = input.get(c, i);
        slots[c] =
          v === NULL_INTEGER
            ? nullValue()
            : t.host
              ? intEntryValue(t.host, BigInt(v))
              : intValue(BigInt(v));
      });
    else if (joinBodyColumn(t))
      readers.push((i) => {
        const v = input.bodies[c]?.[i];
        slots[c] = !v
          ? nullValue()
          : t.host
            ? hostValueOf(t.host, v.bytes.slice())
            : textValue(decode.decode(v.bytes));
      });
    else return null;
  }
  return (i: number) => {
    for (const read of readers) read(i);
    return slots;
  };
}

// A single existence join is a selection, never a list of pairs.
// Open the build only when the first outer position reaches it.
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
  if (join.inner.rels.length !== 1 || (join.kind === "index" && join.index.endpoint)) return null;
  const rel = join.inner.rels[0]!;
  if (rel.cte !== undefined || rel.srf || rel.lateral || rel.derived) return null;
  const candidates = join.kind === "hash" ? !!(join.candidate || join.filter) : !join.only;
  // A non-trapping host predicate can move into the build or probe,
  // but a later projection or memory handover must never call it twice.
  if (candidates && (!ctx.env || callsHostKernel(join.inner.filter!))) return null;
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
  const frame = candidates && correlationFrame(stats.types, input, join.inner);
  if (candidates && !frame) return null;
  const local = ctx.env && { ...ctx.env, outer: ctx.outer, existenceSets: ctx.existenceSets };
  const store = lookup(rel).store(rel.tableName);
  const mask = join.inner.relMasks[0]!;
  const keys =
    !frame && join.kind === "hash"
      ? existenceKeys(join.components, store.columnTypes(), input, stats)
      : null;
  const encode =
    join.kind === "index" ? indexKey(join.index.eqCols[0]!, stats.types[join.outerKey]!) : null;
  if (!frame && join.kind === "hash") {
    if (!keys || mask.some((v, c) => v && !join.components.some((k) => k.build === c))) return null;
  } else if (!frame && !encode) return null;
  const anti = term.negated !== (filter?.kind === "not");
  const left: number[] = [];
  const row = width(base.colCount);
  const seen = !frame && join.kind === "hash" ? new SpillSet(0, null, m.stateCharge()) : null;
  const tree = join.kind === "index" ? lookup(rel).indexStore(join.index.nameKey) : null;
  const secondary =
    !frame && join.kind === "index" ? secondaryProbe(tree!, join.index.eqCols[0]!) : null;
  if (seen && join.kind === "hash") {
    if (!ctx.existenceSets || ctx.existenceSets[join.slot]) return null;
    ctx.existenceSets[join.slot] = seen;
  }
  const not = filter?.kind === "not" ? operatorCost("not") : 0n;
  let filtered = 0;
  for (let i = 0; i < input.n; i++) {
    if (shouldCooperate()) yield COOPERATE;
    m.guard();
    if (not) m.chargeGuard(not);
    m.charge(COSTS.operatorEval);
    let found = false;
    if (frame) {
      found = yield* local!.exec.probeExistenceSteps(join, frame(i), local!, m);
    } else if (join.kind === "index") {
      const body = encode!(input, join.outerKey, i);
      if (body) {
        m.charge(secondary!.pages);
        if (secondary!.route(body)) {
          if (!secondary!.probe.leaf) yield* secondary!.probe.loadSteps();
          const { first, last } = secondary!.span();
          found = last >= first;
          if (found && shouldCooperate(last - first + 1)) yield COOPERATE;
        } else {
          const cursor = tree!.scanRowsStepsIter(secondary!.range, false);
          try {
            found = !!(yield* cursor.nextLeafSteps());
          } finally {
            yield* cursor.returnSteps();
          }
        }
        if (found) {
          m.guard();
          m.charge(COSTS.storageRowRead);
          stats.buildRows++;
        }
      }
    } else {
      if (!i) {
        const bound = unboundedBound();
        const u = yield* store.overlapScanUnitsSteps(bound, mask);
        m.charge(COSTS.pageRead * BigInt(u.pages) + COSTS.valueDecompress * BigInt(u.slabs));
        if (
          join.components.some((k) => !k.fixed) &&
          (u.slabs || u.pages !== store.overlapNodeCount(bound))
        )
          return null;
        let distinct = 0,
          complete = true;
        yield* store
          .scanRowsStepsIter(bound, false)
          .foldPrefixSteps(INTEGER_BATCH, (node, first, end) => {
            for (let j = first; j < end; j++) {
              m.guard();
              m.chargeGuard(COSTS.storageRowRead);
              stats.buildRows++;
              const k = keys!.key(node, j);
              if (k === undefined) {
                complete = false;
                return false;
              }
              if (k === null || seen!.has(k)) continue;
              const bytes = MEMORY_ENTRY + keys!.bytes;
              distinct += bytes;
              if (
                (stats.work && distinct > stats.work) ||
                (m.query.active() && bytes > m.query.limit - m.query.used)
              ) {
                complete = false;
                return false;
              }
              seen!.insert(k, [], keys!.bytes);
            }
            return true;
          });
        if (!complete) return null;
      }
      const k = keys!.key(null, i);
      if (k === undefined) return null;
      found = k !== null && seen!.has(k);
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

// A blocking projection precedes the aggregate's first transition.
// Materialize its checked expressions once in projection order. Bare
// aliases continue borrowing match positions and require no value copy.
function joinProjection(
  plan: SelectPlan,
  columns: ColType[],
  touched: boolean[],
  required?: boolean[],
) {
  const input = new ProjectedColumns();
  const types: ColType[] = [];
  const slots: number[] = [];
  const results: (Float64Array | undefined)[] = [];
  const needs = columns.map(() => false);
  const tasks: { c: number; op: NonNullable<ReturnType<typeof bindCheckedSlot>> }[] = [];
  for (const [c, expr] of plan.projections.entries()) {
    if (expr.kind === "column") {
      if (!touched[expr.index]) return null;
      slots.push(expr.index);
      types.push(columns[expr.index]!);
    } else {
      const result = checkedSlotType(expr);
      const op = result && bindCheckedSlot(expr, columns, input);
      if (!op || !result) return null;
      collectTouched(expr, 0, needs);
      slots.push(-1);
      types.push(scalarColType(result));
      tasks.push({ c, op });
    }
  }
  const read = needs.flatMap((v, c) => (v ? [c] : []));
  if (read.some((c) => !touched[c])) return null;
  for (const c of read) input.columns[c] = new Float64Array(INTEGER_BATCH);
  // Dead bare aliases need no carrier. Retain all projected body sizes
  // for admission and all checked operands for error and cost ordering.
  for (const [c, slot] of slots.entries())
    if (slot >= 0 && (!required || required[c] || joinBodyColumn(types[c]!))) needs[slot] = true;
  function* compute(matches: Positions, meter: Meter): Steps<boolean> {
    if (!tasks.length) return true;
    input.rows = Uint8Array.from({ length: INTEGER_BATCH }, (_, i) => i);
    const unit = tasks.reduce((n, t) => n + t.op.cost, 0n);
    for (const { c } of tasks)
      if (!required || required[c]) results[c] = new Float64Array(matches.n);
    for (let first = 0; first < matches.n; first += INTEGER_BATCH) {
      const count = Math.min(matches.n - first, INTEGER_BATCH);
      if (shouldCooperate(count)) yield COOPERATE;
      meter.guard();
      for (const c of read) {
        const values = input.columns[c]!;
        for (let j = 0; j < count; j++) values[j] = matches.get(first + j, c);
      }
      for (let j = 0; j < count; j++) {
        for (const { c, op } of tasks) {
          let value: number | bigint | null;
          try {
            value = op.read(j);
          } catch (error) {
            if (!(error instanceof EngineError)) throw error;
            // No effectful operation has started. Leave traps and wide
            // output to the ordinary checked projection.
            return false;
          }
          if (value !== null && !Number.isSafeInteger(Number(value))) return false;
          if (results[c]) results[c][first + j] = value === null ? NULL_INTEGER : Number(value);
        }
      }
      meter.charge(unit * BigInt(count));
    }
    return true;
  }
  return { types, slots, needs, results, compute };
}

// Only direct COUNT(column) consumes a validity slot. A sibling
// expression, predicate or group key still requires the actual value.
function countedOnly(plan: SelectPlan, width: number) {
  const counted = new Array<boolean>(width).fill(false);
  const needed = counted.slice();
  if (plan.filter) collectTouched(plan.filter, 0, needed);
  for (const edge of plan.joins) if (edge.on) collectTouched(edge.on, 0, needed);
  for (const key of plan.groupKeys) needed[key] = true;
  for (const e of plan.groupExprs) collectTouched(e, 0, needed);
  for (const agg of plan.aggSpecs) {
    if (agg.filter) collectTouched(agg.filter, 0, needed);
    if (agg.plan === "count" && agg.operand?.kind === "column") counted[agg.operand.index] = true;
    else if (agg.operand) collectTouched(agg.operand, 0, needed);
  }
  return counted.map((v, c) => v && !needed[c]);
}

// Bind the logical slots first. A consumer can refuse an unsupported
// expression before opening either scan or spending any join work.
export function bindJoinedColumns(
  plan: SelectPlan,
  ctx: Context,
  lookup: Lookup,
  work: number,
  m: Meter,
  produce: JoinProducer,
  required?: boolean[],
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
    plan.rels.some((r) => r.srf || r.lateral)
  )
    return null;
  if (
    n > 1 &&
    (plan.joins.some(
      (edge) =>
        (edge.kind !== "left" && edge.kind !== "inner" && edge.kind !== "cross") ||
        (edge.on && callsHostKernel(edge.on)),
    ) ||
      (plan.filter && callsHostKernel(plan.filter)))
  )
    return null;
  const store = (i: number) => lookup(plan.rels[i]!).store(plan.rels[i]!.tableName);
  const columns: ColType[] = [];
  const stats: JoinCounts = Object.assign(new Budget(work, m, n), {
    types: columns,
    access: new Array<string>(n).fill("scan/column"),
    scans: new Array<bigint>(n).fill(0n),
    steps: [],
    buildRows: 0,
  });
  for (const [i, rel] of plan.rels.entries()) {
    const types =
      rel.derived || rel.cte !== undefined
        ? bindJoinSource(plan, i, ctx, produce, stats)
        : store(i).columnTypes();
    if (!types || types.length !== rel.colCount) return null;
    columns.push(...types);
  }
  const touched = plan.relMasks.flat();
  if (touched.filter(Boolean).length > 32) return null;
  // A payload may have a custom equality rule. Require a bytewise
  // key capability only where a comparison actually consumes the slot.
  const keys = new Array<boolean>(columns.length).fill(false);
  const residual = n > 1 && postJoinFilter(plan);
  if (residual) collectTouched(residual, 0, keys);
  for (const [i] of plan.joins.entries()) {
    const on = joinOn(plan, i);
    if (on) collectTouched(on, 0, keys);
  }
  for (const join of exists ?? []) {
    if (join.kind === "index") keys[join.outerKey] = true;
    else for (const key of join.components) keys[key.probe] = true;
  }
  let validity: boolean[] | undefined;
  for (const [c, t] of columns.entries()) {
    if (!touched[c]) {
      if (keys[c]) return null;
      continue;
    }
    if (!integerColumn(t) && !(keys[c] ? joinBodyKey(t) : joinBodyColumn(t))) {
      if (!plan.isAgg || !joinValidity(t) || keys[c]) return null;
      validity ??= countedOnly(plan, columns.length).map(
        (ok, i) => ok && joinValidity(columns[i]!),
      );
      if (!validity[c]) return null;
    }
  }
  const projection = !plan.isAgg && joinProjection(plan, columns, touched, required);
  // A projected value refers to the immediate logical slot, independent
  // of the optimizer's choice of probe side.
  if (!plan.isAgg) {
    if (
      plan.order.length ||
      plan.limit !== null ||
      plan.offset !== null ||
      !plan.projections.length ||
      (required && plan.projections.length > 32) ||
      !projection
    )
      return null;
  }
  const slots = projection ? projection.slots : [];
  const driver = physicalRelOrdinal(plan, 0);
  const probes: (IndexProbe | null)[] = new Array(n).fill(null);
  for (let i = 0; i < n; i++) {
    const bound = plan.phys.relBounds[i];
    if (plan.phys.relINLBounds[i]) {
      probes[i] = indexReader(plan, i, lookup, stats, ctx, touched);
      if (i === driver || !probes[i]) return null;
    } else if (bound?.kind === "pk") {
      const range = buildKeyBound(bound.pk, ctx.params, ctx.outer, []);
      if (!range) return null;
      stats.bounds ??= [];
      stats.bounds[i] = range;
    } else if (bound?.kind === "index") {
      const index = indexReader(plan, i, lookup, stats, ctx, touched);
      if (!index) return null;
      stats.access[i] = index.access;
      stats.sources ??= [];
      stats.sources[i] = function* (prior) {
        const source = new Input(plan.rels[i]!.colCount);
        if (!(yield* index.seek(source, 0, 0, source, prior, 0))) return null;
        stats.emitted[i] = source.n;
        return source;
      };
    } else if (bound) return null;
  }
  let positions: Positions;
  const types = projection ? projection.types : columns;
  const output = projection ? projection.needs : new Array<boolean>(columns.length).fill(false);
  if (!projection) collectResultInputs(plan, output);
  const survive = residual ? output.slice() : output;
  if (residual) collectTouched(residual, 0, survive);
  const mask = projection ? (required ?? slots.map(() => true)) : output;
  const bodies = new Map<number, ByteLane>();
  // Preserve eligibility for the existing payload reader even when the
  // only body was a join key. Only live bodies need a lane and a size pass.
  let hasBodies = false;
  const payloads = types.map((t, c) => {
    if ((!projection && !touched[c]) || t.kind !== "scalar" || !joinBodyColumn(t)) return undefined;
    hasBodies = true;
    if (!projection && !mask[c]) return undefined;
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
    payloads: hasBodies ? payloads : undefined,
    validity,
    payload: 0,
    length: 0,
    cost: 0n,
    *open() {
      const probe = probes[1 - driver];
      const matches =
        n > 2
          ? yield* prefixPositions(plan, ctx, store, stats, probes, survive)
          : n === 1
            ? yield* existencePositions(plan, ctx, lookup, stats)
            : plan.phys.hashJoin
              ? yield* hashPositions(plan, ctx, store, stats, columns)
              : yield* loopPositions(plan, ctx, lookup, stats, probe, survive);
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
      this.payload = projection
        ? payloadBytesOf(this.payloads)
        : matches.filtered - matches.n * width(types.length);
      if (projection) {
        const result = width(slots.length) * matches.n + payloadBytesOf(this.payloads);
        if (!stats.phase(matches.filtered, result)) return false;
        if (!(yield* projection.compute(matches, m))) return false;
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
          rows: n === 2 ? stats.joinedRows : matches.n,
          cost: n === 2 ? stats.joined : m.accrued,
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
        if (source < 0 && projection) {
          values.set(projection.results[c]!.subarray(first, first + count));
          continue;
        }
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
