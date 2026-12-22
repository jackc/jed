// One typed fold for packed leaves and independent owned CTE readers.
import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_ROW, MEMORY_VALUE } from "./costs.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import type { RExpr, SelectPlan } from "./executor.ts";
import { bindDecimal, DecimalTotal, type DecimalSlot, type DecimalOp } from "./pipeline_decimal.ts";
import type { CteBuffer } from "./integer_cte.ts";
import {
  integerComparison,
  integerProjection,
  INTEGER_BATCH,
  NULL_INTEGER,
  type IntegerReader,
} from "./integer_pipeline.ts";
import { type PNode, unboundedBound } from "./pmap.ts";
import { postJoinFilter } from "./rewrite.ts";
import type { Row, TableStore } from "./storage.ts";
import { isText } from "./types.ts";
import { bindPredicate, chargeText, TextSlot, type Winner, winnerText } from "./pipeline_text.ts";
import { intValue, nullValue, textValue } from "./value.ts";

export type BatchWork = { units: bigint };
type Owned = Exclude<CteBuffer, Row[]>;
export type ChainSource = { store: TableStore } | { data: Owned };
type Slots = (Float64Array | undefined)[];
type DecimalSlots = (DecimalSlot | undefined)[];
type TextSlots = (TextSlot | undefined)[];
type State = {
  totals: DecimalTotal[] | null;
  values: number[];
  winners: (Winner | undefined)[] | null;
};

type Stage = {
  pass: ((node: PNode | null, i: number) => boolean | null) | null;
  testCost: bigint;
  emitCost: bigint;
  tested: number;
  matches: number;
  emitted: number;
  previous: number;
  skip: number;
  left: number;
  cols: (IntegerReader | null)[];
  aliases: TextSlots;
  decimal: DecimalSlots;
  ops: DecimalOp[];
  output: Slots;
};

function bindTest(
  filter: RExpr | null,
  source: ChainSource,
  slots: Slots | undefined,
  text: TextSlots,
  work: BatchWork,
) {
  if (!filter) return { pass: null, testCost: 0n };
  const fixed = integerTest(filter, source, slots);
  if (fixed) return fixed;
  const pass = bindPredicate(filter, text, work, (expr) => {
    const t = integerTest(expr, source, slots);
    if (!t) return null;
    return (node, i) => {
      work.units += t.testCost;
      return t.pass(node, i);
    };
  });
  return pass ? { pass, testCost: 0n } : null;
}

function integerTest(filter: RExpr, source: ChainSource, slots: Slots | undefined) {
  const cmp = integerComparison(filter);
  if (!cmp) return null;
  const lhs = integerProjection(
    cmp.lhs,
    "store" in source ? source.store.columnTypes() : [],
    slots,
  );
  if (!lhs) return null;
  const pass = (node: PNode | null, i: number) => {
    const x = lhs.read(node, i);
    return Number.isNaN(x) ? null : cmp.test(x);
  };
  return { pass, testCost: cmp.cost + lhs.cost };
}

function bindProject(
  plan: SelectPlan,
  source: ChainSource,
  slots: Slots | undefined,
  text: TextSlots,
  work: BatchWork,
  prior: DecimalSlots,
): Stage | null {
  // A downstream WHERE may already have moved into an earlier producer.
  const test = bindTest(slots ? postJoinFilter(plan) : plan.filter, source, slots, text, work);
  if (!test) return null;
  const cols: (IntegerReader | null)[] = [];
  const aliases: TextSlots = [];
  const decimal: DecimalSlots = [];
  const ops: DecimalOp[] = [];
  let emitCost = COSTS.rowProduced;
  for (const [c, expr] of plan.projections.entries()) {
    if (plan.columnTypes[c]?.kind === "decimal") {
      if (!("store" in source)) return null;
      const d = bindDecimal(expr, source.store.columnTypes(), slots, prior, ops, work);
      if (!d) return null;
      decimal[c] = d;
      aliases.push(undefined);
      cols.push(null);
      continue;
    }
    const slot = expr.kind === "column" ? text[expr.index] : undefined;
    aliases.push(slot);
    if (slot) {
      cols.push(null);
      continue;
    }
    const p = integerProjection(expr, "store" in source ? source.store.columnTypes() : [], slots);
    if (!p) return null;
    cols.push(p.read);
    emitCost += p.cost;
  }
  const skip = Number(plan.offset ?? 0n);
  const left = Number(plan.limit ?? Number.POSITIVE_INFINITY);
  if (!Number.isSafeInteger(skip) || (plan.limit !== null && !Number.isSafeInteger(left)))
    return null;
  return {
    ...test,
    emitCost,
    tested: 0,
    matches: 0,
    emitted: 0,
    previous: 0,
    skip,
    left,
    cols,
    aliases,
    decimal,
    ops,
    output: cols.map((read) => (read ? new Float64Array(1) : undefined)),
  };
}

// Before commit every refusal discards the entire pure attempt. The caller
// restores the meter and runs the normal ordered or spill-capable executor.
export function* typedChainSteps(
  plan: SelectPlan,
  producers: SelectPlan[],
  source: ChainSource,
  entry: number,
  work: number,
  meter: Meter,
): Steps<Map<number, State> | null> {
  const dynamic: BatchWork = { units: 0n };
  const reads: TextSlot[] = [];
  let text: TextSlots = [];
  if ("store" in source) {
    const mask = producers[0]!.relMasks[0]!;
    for (const [i, t] of source.store.columnTypes().entries()) {
      if (mask[i] && t.kind === "scalar" && !t.host && isText(t.scalar)) {
        const lane = new TextSlot(i);
        text[i] = lane;
        reads.push(lane);
      }
    }
  }
  const data = "data" in source ? source.data : null;
  const input: Slots | undefined = data
    ? Array.from(
        { length: producers[0]?.rels[0]?.colCount ?? plan.rels[0]!.colCount },
        () => new Float64Array(0),
      )
    : undefined;
  let slots = input;
  let decimal: DecimalSlots = [];
  const stages: Stage[] = [];
  for (const p of producers) {
    if (p.deferredBoundInits || p.limit === 0n) return null;
    const stage = bindProject(p, source, slots, text, dynamic, decimal);
    if (!stage) return null;
    stages.push(stage);
    slots = stage.output;
    text = stage.aliases;
    decimal = stage.decimal;
  }
  if (!slots) return null;
  const values = slots;
  const residual = bindTest(postJoinFilter(plan), source, values, text, dynamic);
  if (!residual) return null;
  const { pass, testCost } = residual;
  const key = plan.groupKeys[0];
  if (key !== undefined && (text[key] || decimal[key])) return null;
  let extrema = false;
  const totals = new Map<DecimalSlot, number>();
  const folds: { op: string; c: number; lane?: TextSlot; slot?: DecimalSlot; first?: number }[] =
    [];
  for (const spec of plan.aggSpecs) {
    const op = spec.plan;
    if (op === "countStar") folds.push({ op, c: 0 });
    else if (spec.operand?.kind === "column" && decimal[spec.operand.index]) {
      const c = spec.operand.index;
      const slot = decimal[c]!;
      if (op === "count") folds.push({ op, c, slot });
      else if (op === "sumDecimal" || op === "avg") {
        const first = totals.get(slot) ?? folds.length;
        totals.set(slot, first);
        folds.push({ op, c, slot, first });
      } else return null;
    } else if (
      spec.operand?.kind === "column" &&
      (op === "count" || op === "sumInt" || op === "min" || op === "max")
    ) {
      const c = spec.operand.index;
      const lane = text[c];
      if (lane && op !== "count") {
        if (op === "sumInt" || spec.collation) return null;
        extrema = true;
      }
      folds.push({ op, c, lane });
    } else return null;
  }
  const unit = COSTS.aggregateAccumulate * BigInt(folds.length);
  const groups = new Map<number, State>();
  const original = data ? data.rowBytes * data.length : 0;
  const width = MEMORY_ROW + values.length * MEMORY_VALUE;
  const output = MEMORY_ROW + (plan.groupKeys.length + folds.length) * MEMORY_VALUE;
  let held = 0;
  function admit(bytes: number) {
    if (bytes <= held) return true;
    if (!meter.query.tryReserve(bytes - held)) return false;
    held = bytes;
    return true;
  }
  function replace(change: number) {
    if (change >= 0) return admit(held + change);
    held += change;
    meter.releaseQuery(-change);
    return true;
  }
  function create(k: number) {
    const bytes = data ? (groups.size + 1) * entry : held + entry;
    if ((work && bytes > work) || !admit(bytes)) return null;
    const state: State = {
      values: folds.map(({ op }) => (op === "countStar" || op === "count" ? 0 : NULL_INTEGER)),
      winners: extrema ? [] : null,
      totals: totals.size ? [] : null,
    };
    if (state.totals) {
      for (const [i, fold] of folds.entries()) {
        if (fold.first !== undefined)
          state.totals[i] =
            fold.first === i ? new DecimalTotal(fold.slot!.scale) : state.totals[fold.first]!;
      }
    }
    groups.set(k, state);
    return state;
  }
  let kept = 0;
  let done = false;
  let declined = false;
  // Owe only the largest overlapping phase (memory.md §§5–6). A bounded
  // aggregate holds the key spool and map through the last output push.
  function resident(reader: Owned) {
    const stage = stages[0];
    const bytes = stage ? stage.emitted * width : original;
    if (stage && !admit(stage.matches * reader.rowBytes + bytes)) return false;
    const filtered = width * kept;
    const state = groups.size * entry;
    const rows = groups.size * output;
    return work
      ? bytes <= work &&
          rows <= work &&
          admit(bytes + filtered) &&
          admit(filtered + state + groups.size * (MEMORY_ROW + MEMORY_VALUE) + rows)
      : admit(filtered + Math.max(state, rows));
  }

  function batch(node: PNode | null, first: number, end: number) {
    cancellationCheckpoint();
    let scanned = 0;
    let tested = 0;
    let folded = 0;
    for (const s of stages) {
      s.tested = 0;
      s.previous = s.emitted;
    }
    dynamic.units = 0n;
    const step = first <= end ? 1 : -1;
    next: for (let i = first; i !== end; i += step) {
      if (done && !data) break;
      scanned++;
      for (let c = 0; c < reads.length; c++) if (!reads[c]!.read(node!, i)) return false;
      let j = i;
      for (const s of stages) {
        s.tested++;
        if (s.pass) {
          const pass = s.pass(node, j);
          if (pass === null) return false;
          if (!pass) continue next;
        }
        s.matches++;
        if (s.skip > 0) {
          s.skip--;
          continue next;
        }
        if (s.left === 0) continue next;
        if (--s.left === 0) done = true;
        for (let c = 0; c < s.cols.length; c++) {
          const read = s.cols[c];
          if (!read) continue;
          const x = read(node, j);
          if (Number.isNaN(x)) return false;
          s.output[c]![0] = x;
        }
        for (let n = 0; n < s.ops.length; n++) if (!s.ops[n]!(node!, j)) return false;
        s.emitted++;
        j = 0;
      }
      tested++;
      if (pass) {
        const accepted = pass(node, j);
        if (accepted === null) return false;
        if (!accepted) continue;
      }
      const k = key === undefined ? 0 : values[key]![j]!;
      const state = groups.get(k) ?? create(k);
      if (!state) return false;
      const group = state.values;
      folded++;
      for (let a = 0; a < folds.length; a++) {
        const { op, c, lane, slot, first } = folds[a]!;
        const old = group[a]!;
        if (op === "countStar") {
          group[a] = old + 1;
          continue;
        }
        if (slot) {
          if (slot.value === null) continue;
          if (op === "count") group[a] = old + 1;
          else {
            const t = state.totals![a]!;
            if (first === a) t.add(slot.value);
            dynamic.units += t.charge;
            if (work && !replace(t.change)) return false;
          }
          continue;
        }
        if (lane) {
          if (lane.missing) continue;
          if (op === "count") {
            group[a] = old + 1;
            continue;
          }
          const winner = state.winners![a];
          if (winner) {
            chargeText(dynamic, lane.points, winner.points);
            const d = lane.compare(winner.bytes);
            if (op === "min" ? d >= 0 : d <= 0) continue;
          }
          if (work) {
            const change = lane.end - lane.start - (winner?.bytes.length ?? 0);
            if (!replace(change)) return false;
          }
          state.winners![a] = lane.copy();
          continue;
        }
        const x = values[c]![j]!;
        if (x === NULL_INTEGER) continue;
        if (op === "count") group[a] = old + 1;
        else if (op === "sumInt") {
          // Leave wider prefixes to the exact bigint fold, even if later terms cancel.
          const sum = old === NULL_INTEGER ? x : old + x;
          if (!Number.isSafeInteger(sum)) return false;
          group[a] = sum;
        } else if (old === NULL_INTEGER || (op === "min" ? x < old : x > old)) group[a] = x;
      }
      if (work && !data && held > work) return false;
    }
    kept += folded;
    let pending = dynamic.units + BigInt(folded) * unit + BigInt(tested) * testCost;
    if (!data) pending += BigInt(scanned) * COSTS.storageRowRead;
    for (const s of stages) {
      pending += BigInt(s.tested) * s.testCost + BigInt(s.emitted - s.previous) * s.emitCost;
    }
    if (meter.pendingTrips(pending) || (data && !resident(data))) return false;
    meter.charge(pending);
    return true;
  }
  if ("store" in source) {
    const store = source.store;
    const bound = unboundedBound();
    const units = yield* store.overlapScanUnitsSteps(bound, producers[0]!.relMasks[0]!);
    meter.charge(
      COSTS.pageRead * BigInt(units.pages) +
        COSTS.valueDecompress * BigInt(units.slabs) +
        COSTS.indexFetch * BigInt(store.pointFetches(bound)),
    );
    if (key === undefined && !create(0)) return null;
    const cursor = store.scanRowsStepsIter(bound, producers[0]!.phys.pkReverse);
    yield* cursor.foldPrefixSteps(INTEGER_BATCH, (node, first, end) => {
      declined = !batch(node, first, end);
      for (const lane of reads) lane.release();
      return !declined && !done;
    });
    if (declined) return null;
  } else if (data && input) {
    const scan = COSTS.cteScanRow * BigInt(data.length);
    if (meter.pendingTrips(scan) || !admit(original)) return null;
    meter.charge(scan);
    for (const block of data.blocks) {
      const n = block[0]!.length;
      if (shouldCooperate(n)) yield COOPERATE;
      for (let c = 0; c < block.length; c++) input[c] = block[c]!;
      if (!batch(null, 0, n)) return null;
    }
  }
  meter.releaseQuery(held);
  return groups;
}

export function typedGroupRow(plan: SelectPlan, k: number, state: State): Row {
  const box = (x: number) => (x === NULL_INTEGER ? nullValue() : intValue(BigInt(x)));
  const row: Row = plan.groupKeys.length ? [box(k)] : [];
  for (const [i, value] of state.values.entries()) {
    const total = state.totals?.[i];
    if (total) {
      row.push(total.finish(plan.aggSpecs[i]!.plan === "avg"));
      continue;
    }
    const w = state.winners?.[i];
    row.push(w ? textValue(winnerText(w)) : box(value));
  }
  return row;
}
