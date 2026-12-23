// One typed fold for packed leaves and independent owned CTE readers.
import { cancellationCheckpoint } from "./cancel.ts";
import type { Meter } from "./cost.ts";
import { COSTS, MEMORY_ROW, MEMORY_VALUE } from "./costs.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import type { RExpr, SelectPlan } from "./executor.ts";
import {
  bindDecimal,
  decimalComparison,
  decimalPayload,
  DecimalBindings,
  DecimalTotals,
  type DecimalSlot,
  type DecimalOp,
} from "./pipeline_decimal.ts";
import type { CteBuffer } from "./integer_cte.ts";
import {
  IntegerInputs,
  integerComparison,
  integerProjection,
  INTEGER_BATCH,
  NULL_INTEGER,
  type IntegerReader,
} from "./integer_pipeline.ts";
import { rowBytesMasked } from "./memsize.ts";
import { type KeyBound, type PNode, unboundedBound } from "./pmap.ts";
import { postJoinFilter } from "./rewrite.ts";
import type { Row, TableStore } from "./storage.ts";
import { Decimal } from "./decimal.ts";
import { decimalValue, intValue, nullValue, textValue } from "./value.ts";
import { isDecimal, isText } from "./types.ts";
import { bindPredicate, chargeText, TextSlot } from "./pipeline_text.ts";
import { finalizeGroups, groupBytes, type GroupKeys, type GroupOutput } from "./group_output.ts";

export type BatchWork = { units: bigint; decimal: number };
type Owned = Exclude<CteBuffer, Row[]>;
export type ChainSource = { store: TableStore; bound?: KeyBound } | { data: Owned };
type Slots = (Float64Array | undefined)[];
type DecimalSlots = (DecimalSlot | undefined)[];
type TextSlots = (TextSlot | undefined)[];
// Aggregate columns are indexed by group creation order. Only the
// first use of a shared decimal slot owns its growth and transitions.
export type GroupFold =
  | {
      kind: "integer";
      op: "countStar" | "count" | "sumInt" | "min" | "max";
      c: number;
      lane?: TextSlot;
      slot?: DecimalSlot;
      values: Float64Array;
    }
  | {
      kind: "text";
      lane: TextSlot;
      min: boolean;
      bytes: (Uint8Array | undefined)[];
      points: Uint32Array;
      payload: number;
    }
  | {
      kind: "extremum";
      slot: DecimalSlot;
      min: boolean;
      values: (bigint | undefined)[];
      payload: number;
    }
  | { kind: "numeric"; slot: DecimalSlot; totals: DecimalTotals; first: boolean; avg: boolean };

function grow(folds: GroupFold[], capacity: number) {
  for (const fold of folds) {
    if (fold.kind === "numeric") {
      if (fold.first) fold.totals.grow(capacity);
    } else if (fold.kind === "extremum") {
      fold.values.length = capacity;
    } else if (fold.kind === "text") {
      const points = new Uint32Array(capacity);
      points.set(fold.points);
      fold.points = points;
      fold.bytes.length = capacity;
    } else {
      const values = new Float64Array(capacity);
      values.set(fold.values);
      if (fold.op !== "count" && fold.op !== "countStar")
        values.fill(NULL_INTEGER, fold.values.length);
      fold.values = values;
    }
  }
}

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
  inputs: IntegerInputs,
  slots: Slots | undefined,
  text: TextSlots,
  work: BatchWork,
  decimal: DecimalSlots,
) {
  if (!filter) return { pass: null, testCost: 0n };
  const fixed = integerTest(filter, inputs, slots);
  if (fixed) return fixed;
  const pass = bindPredicate(filter, text, work, (expr) => {
    const t = integerTest(expr, inputs, slots);
    if (!t) return decimalComparison(expr, inputs, slots, decimal, work);
    return (node, i) => {
      work.units += t.testCost;
      return t.pass(node, i);
    };
  });
  return pass ? { pass, testCost: 0n } : null;
}

function integerTest(filter: RExpr, inputs: IntegerInputs, slots: Slots | undefined) {
  const cmp = integerComparison(filter);
  if (!cmp) return null;
  const lhs = integerProjection(cmp.lhs, inputs, slots);
  if (!lhs) return null;
  const pass = (node: PNode | null, i: number) => {
    const x = lhs.read(node, i);
    return Number.isNaN(x) ? null : cmp.test(x);
  };
  return { pass, testCost: cmp.cost + lhs.cost };
}

// When present, the key is first. A final operand projection can read
// either a leaf or the slots produced by the last inline stage.
type Field = { expr: RExpr; exact: boolean };

function decimalOperand(expr: RExpr, store: TableStore | null, prior: DecimalSlots) {
  if (expr.kind === "column") {
    if (!store) return !!prior[expr.index];
    const t = store.columnTypes()[expr.index];
    return t?.kind === "scalar" && !!t.fixedDec;
  }
  return expr.kind === "constDecimal" || (expr.kind === "arith" && isDecimal(expr.result));
}

export function hasDecimalExtrema(plan: SelectPlan, store: TableStore) {
  return plan.aggSpecs.some(
    (s) =>
      (s.plan === "min" || s.plan === "max") && s.operand && decimalOperand(s.operand, store, []),
  );
}

function aggregateFields(plan: SelectPlan, store: TableStore | null, prior: DecimalSlots) {
  const key = plan.groupKeys[0];
  const fields: Field[] = [];
  const columns = new Map<number, number>();
  const decimals = new Map<number, number>();
  if (key !== undefined) {
    const width = store?.columnTypes().length ?? plan.rels[0]!.colCount;
    const keyExpr: RExpr | undefined =
      key >= width ? plan.groupExprs[key - width] : { kind: "column", index: key };
    if (!keyExpr) return null;
    const exact = decimalOperand(keyExpr, store, prior);
    fields.push({ expr: keyExpr, exact });
    if (keyExpr.kind === "column") (exact ? decimals : columns).set(keyExpr.index, 0);
  }
  const operands = plan.aggSpecs.map((spec) => {
    const expr = spec.operand;
    if (!expr) return undefined;
    const exact =
      spec.plan === "sumDecimal" || spec.plan === "avg" || decimalOperand(expr, store, prior);
    const slots = exact ? decimals : columns;
    if (expr.kind === "column") {
      const prev = slots.get(expr.index);
      if (prev !== undefined) return prev;
      slots.set(expr.index, fields.length);
    }
    fields.push({ expr, exact });
    return fields.length - 1;
  });
  return { fields, operands };
}

function bindProject(
  plan: SelectPlan,
  source: ChainSource,
  inputs: IntegerInputs,
  slots: Slots | undefined,
  text: TextSlots,
  work: BatchWork,
  prior: DecimalSlots,
  direct?: Field[],
): Stage | null {
  // A downstream WHERE may already have moved into an earlier producer.
  const test = bindTest(
    slots ? postJoinFilter(plan) : plan.filter,
    inputs,
    slots,
    text,
    work,
    prior,
  );
  if (!test) return null;
  const cols: (IntegerReader | null)[] = [];
  const aliases: TextSlots = [];
  const decimal: DecimalSlots = [];
  const ops: DecimalOp[] = [];
  let bindings: DecimalBindings | undefined;
  let emitCost = direct ? 0n : COSTS.rowProduced;
  const width = direct?.length ?? plan.projections.length;
  for (let c = 0; c < width; c++) {
    const expr = direct ? direct[c]!.expr : plan.projections[c]!;
    const exact = direct ? direct[c]!.exact : plan.columnTypes[c]?.kind === "decimal";
    if (exact) {
      if (!("store" in source)) return null;
      bindings ??= new DecimalBindings();
      const d = bindDecimal(expr, inputs, slots, prior, ops, work, bindings);
      if (!d) return null;
      decimal[c] = d.slot;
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
    const p = integerProjection(expr, inputs, slots);
    if (!p) return null;
    cols.push(p.read);
    emitCost += p.cost;
  }
  const skip = direct ? 0 : Number(plan.offset ?? 0n);
  const left = direct ? Number.POSITIVE_INFINITY : Number(plan.limit ?? Number.POSITIVE_INFINITY);
  if (
    !Number.isSafeInteger(skip) ||
    (!direct && plan.limit !== null && !Number.isSafeInteger(left))
  )
    return null;
  return {
    ...test,
    emitCost: emitCost + (bindings?.base ?? 0n),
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

// Text and bare decimal aliases already refer to their source slots.
// Decimal operations bind only on store-backed chains.
function projectSlots(s: Stage, node: PNode | null, j: number): boolean {
  for (let c = 0; c < s.cols.length; c++) {
    const read = s.cols[c];
    if (!read) continue;
    const x = read(node, j);
    if (Number.isNaN(x)) return false;
    s.output[c]![0] = x;
  }
  for (let n = 0; n < s.ops.length; n++) if (!s.ops[n]!(node!, j)) return false;
  return true;
}

// Decimal work is nonnegative. A safe final count implies every
// intermediate count was exact. Otherwise retry in the ordinary evaluator.
function addDecimalWork(work: BatchWork): boolean {
  if (work.decimal === 0) return true;
  if (!Number.isSafeInteger(work.decimal)) return false;
  work.units += BigInt(work.decimal) * COSTS.decimalWork;
  return true;
}

// Read each touched text column once. Projected aliases point back
// to these slots even when earlier stages change column order.
function textInputs(store: TableStore | null, mask: boolean[]) {
  const reads: TextSlot[] = [];
  const text: TextSlots = [];
  if (store) {
    for (const [i, t] of store.columnTypes().entries()) {
      if (mask[i] && t.kind === "scalar" && !t.host && isText(t.scalar)) {
        const lane = new TextSlot(i);
        text[i] = lane;
        reads.push(lane);
      }
    }
  }
  return { reads, text };
}

// A terminal projection suspends after each output. Only the current
// source position can be declined, even if earlier rows were returned.
export function bindTerminal(plans: SelectPlan[], store: TableStore, meter: Meter) {
  const body = plans[0]!;
  const inputs = new IntegerInputs(store.columnTypes(), body.filter, body.projections);
  const work: BatchWork = { units: 0n, decimal: 0 };
  const stages: Stage[] = [];
  let slots: Slots | undefined;
  const { reads, text: sourceText } = textInputs(store, body.relMasks[0]!);
  let text = sourceText;
  let decimal: DecimalSlots = [];
  for (const plan of plans) {
    if (plan.columnTypes.some((t) => t.kind !== "int" && t.kind !== "text" && t.kind !== "decimal"))
      return null;
    const s = bindProject(plan, { store }, inputs, slots, text, work, decimal);
    if (!s) return null;
    stages.push(s);
    slots = s.output;
    text = s.aliases;
    decimal = s.decimal;
  }
  const output = stages[stages.length - 1]!.output;
  let done = stages.some((s) => s.left === 0);

  // A negative result requests ordered evaluation at the same position.
  // No counter moves until all reached operations fit and are safe.
  function project(node: PNode, i: number): number {
    work.units = COSTS.storageRowRead;
    work.decimal = 0;
    for (let c = 0; c < reads.length; c++) if (!reads[c]!.read(node, i)) return -1;
    let reached = 0;
    let skip = false;
    for (const s of stages) {
      if (s.pass) {
        work.units += s.testCost;
        const pass = s.pass(node, i);
        if (pass === null) return -1;
        if (!pass) break;
      }
      if (s.skip > 0) {
        skip = true;
        break;
      }
      work.units += s.emitCost;
      if (!projectSlots(s, node, i)) return -1;
      reached++;
      i = 0;
    }
    if (!addDecimalWork(work) || meter.pendingTrips(work.units)) return -1;
    meter.charge(work.units);
    for (let j = 0; j < reached; j++) {
      if (--stages[j]!.left === 0) done = true;
    }
    if (skip) stages[reached]!.skip--;
    return reached;
  }

  function* rows(bound: KeyBound) {
    const reverse = body.phys.pkReverse;
    const step = reverse ? -1 : 1;
    const cursor = store.scanRowsStepsIter(bound, reverse);
    let retry = false;
    try {
      while (!done) {
        const leaf = yield* cursor.nextLeafSteps();
        if (!leaf) break;
        inputs.reset(leaf.first);
        for (let i = leaf.first; i !== leaf.last + step && !done; i += step) {
          if (shouldCooperate()) yield COOPERATE;
          meter.guard();
          const reached = project(leaf.node, i);
          if (reached < 0) {
            cursor.resumeLeafAt(i);
            retry = true;
            return cursor;
          }
          if (reached === stages.length) {
            const value = output.map((slot, c) => {
              const lane = text[c];
              if (lane) return lane.missing ? nullValue() : textValue(lane.decode());
              const d = decimal[c];
              if (d)
                return d.value === null
                  ? nullValue()
                  : decimalValue(Decimal.fromCoefficient(d.value, d.scale));
              const n = slot![0]!;
              return n === NULL_INTEGER ? nullValue() : intValue(BigInt(n));
            });
            yield { kind: "item" as const, value };
          }
        }
        for (const lane of reads) lane.release();
      }
      return null;
    } finally {
      for (const lane of reads) lane.release();
      if (!retry) yield* cursor.returnSteps();
    }
  }
  return { rows, stages };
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
): Steps<GroupOutput | null> {
  const leaf = producers[0] ?? plan;
  const base = "store" in source && source.bound ? source : null;
  const direct = base ? aggregateFields(plan, base.store, []) : null;
  if (base && !direct) return null;
  const eager = base && !base.store.isFileBacked() && meter.queryMemoryActive();
  const mask = leaf.relMasks[0]!;
  const variable = base?.store.anySpillableTouched(mask);
  const dynamic: BatchWork = { units: 0n, decimal: 0 };
  const { reads, text: sourceText } = textInputs("store" in source ? source.store : null, mask);
  let text = sourceText;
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
  const inputs = new IntegerInputs(
    "store" in source ? source.store.columnTypes() : [],
    data ? null : leaf.filter,
    data ? [] : direct ? direct.fields.map((f) => f.expr) : leaf.projections,
  );
  let aggregate = direct;
  // Computed keys and operands need another stage above an inline chain.
  const project =
    base ||
    (!data &&
      (plan.groupExprs.length > 0 ||
        plan.aggSpecs.some(
          (s) => s.operand?.kind === "arith" || s.operand?.kind === "constDecimal",
        )));
  for (const p of project ? [...producers, plan] : producers) {
    if (p === plan) {
      aggregate ??= aggregateFields(plan, null, decimal);
      if (!aggregate) return null;
    } else if (p.deferredBoundInits || p.limit === 0n) return null;
    const stage = bindProject(p, source, inputs, slots, text, dynamic, decimal, aggregate?.fields);
    if (!stage) return null;
    stages.push(stage);
    slots = stage.output;
    text = stage.aliases;
    decimal = stage.decimal;
  }
  if (!slots) return null;
  const values = slots;
  const residual = bindTest(
    aggregate ? null : postJoinFilter(plan),
    inputs,
    values,
    text,
    dynamic,
    decimal,
  );
  if (!residual) return null;
  const { pass, testCost } = residual;
  const key = aggregate && plan.groupKeys.length ? 0 : plan.groupKeys[0];
  if (key !== undefined && text[key]) return null;
  const decimalKey = key === undefined ? undefined : decimal[key];
  const totals = new Map<DecimalSlot, DecimalTotals>();
  const folds: GroupFold[] = [];
  for (const [i, spec] of plan.aggSpecs.entries()) {
    const op = spec.plan;
    const c = aggregate
      ? aggregate.operands[i]
      : spec.operand?.kind === "column"
        ? spec.operand.index
        : undefined;
    if (op === "countStar") {
      folds.push({ kind: "integer", op, c: 0, values: new Float64Array(0) });
      continue;
    }
    if (c === undefined) return null;
    const slot = decimal[c];
    const lane = text[c];
    if (op === "count" || (!lane && !slot && (op === "sumInt" || op === "min" || op === "max"))) {
      folds.push({ kind: "integer", op, c, lane, slot, values: new Float64Array(0) });
    } else if (slot && !spec.collation && (op === "min" || op === "max")) {
      folds.push({ kind: "extremum", slot, min: op === "min", values: [], payload: 0 });
    } else if (slot && (op === "sumDecimal" || op === "avg")) {
      const prior = totals.get(slot);
      const state = prior ?? new DecimalTotals(slot.scale);
      if (!prior) totals.set(slot, state);
      folds.push({ kind: "numeric", slot, totals: state, first: !prior, avg: op === "avg" });
    } else if (lane && !spec.collation && (op === "min" || op === "max")) {
      folds.push({
        kind: "text",
        lane,
        min: op === "min",
        bytes: [],
        points: new Uint32Array(0),
        payload: 0,
      });
    } else return null;
  }
  const unit = COSTS.aggregateAccumulate * BigInt(folds.length);
  const groups = new Map<number | bigint | null, number>();
  const keys: GroupKeys | null =
    key === undefined
      ? null
      : decimalKey
        ? { kind: "fixed", values: [], scale: decimalKey.scale, payload: 0 }
        : { kind: "integer", values: new Float64Array(0), payload: 0 };
  let capacity = 0;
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
  function create(k: number | bigint | null, payload = 0) {
    const at = groups.size;
    const bytes = data || eager ? (at + 1) * entry + (keys?.payload ?? 0) : held + entry;
    if ((work && bytes + payload > work) || !admit(bytes + payload)) return -1;
    if (at === capacity) {
      capacity = key === undefined ? 1 : Math.max(8, at * 2);
      if (keys?.kind === "integer") {
        const next = new Float64Array(capacity);
        next.set(keys.values);
        keys.values = next;
      }
      grow(folds, capacity);
    }
    if (keys?.kind === "fixed") {
      keys.values.push((k as bigint | null) ?? undefined);
      keys.payload += payload;
    } else if (keys) keys.values[at] = k as number;
    groups.set(k, at);
    return at;
  }
  // With decoded leaves the ordinary path admits the masked input,
  // then retains only survivors through grouping and finalization.
  let eagerInput = 0;
  let survivors = 0;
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
    inputs.reset(first);
    let scanned = 0;
    let tested = 0;
    let folded = 0;
    let hashBytes = 0;
    for (const s of stages) {
      s.tested = 0;
      s.previous = s.emitted;
    }
    dynamic.units = 0n;
    dynamic.decimal = 0;
    const units = { pages: 0, decompress: 0 };
    const step = first <= end ? 1 : -1;
    next: for (let i = first; i !== end; i += step) {
      if (done && !data) break;
      scanned++;
      if (variable) base!.store.laneScanUnits(node!, i, mask, units);
      const size = eager ? rowBytesMasked(node!.vals[i]!, mask) : 0;
      eagerInput += size;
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
        if (!projectSlots(s, node, j)) return false;
        s.emitted++;
        j = 0;
      }
      tested++;
      if (pass) {
        const accepted = pass(node, j);
        if (accepted === null) return false;
        if (!accepted) continue;
      }
      const k = decimalKey ? decimalKey.value : key === undefined ? 0 : values[key]![j]!;
      const payload = decimalKey ? decimalPayload(decimalKey.value ?? undefined) : 0;
      hashBytes += payload;
      const at = groups.get(k) ?? create(k, payload);
      if (at < 0) return false;
      folded++;
      survivors += size;
      for (let a = 0; a < folds.length; a++) {
        const fold = folds[a]!;
        if (fold.kind === "numeric") {
          const x = fold.slot.value;
          if (x === null) continue;
          const t = fold.totals;
          if (fold.first && !t.add(at, x)) return false;
          dynamic.decimal += t.work;
          if (work && !replace(t.change)) return false;
          continue;
        }
        if (fold.kind === "extremum") {
          const x = fold.slot.value;
          if (x === null) continue;
          const winner = fold.values[at];
          if (winner !== undefined && (fold.min ? x >= winner : x <= winner)) continue;
          const change = decimalPayload(x) - decimalPayload(winner);
          if (work && !replace(change)) return false;
          fold.payload += change;
          fold.values[at] = x;
          continue;
        }
        if (fold.kind === "text") {
          const lane = fold.lane;
          if (lane.missing) continue;
          const winner = fold.bytes[at];
          if (winner) {
            chargeText(dynamic, lane.points, fold.points[at]!);
            const d = lane.compare(winner);
            if (fold.min ? d >= 0 : d <= 0) continue;
          }
          const change = lane.end - lane.start - (winner?.length ?? 0);
          if (work && !replace(change)) return false;
          fold.payload += change;
          fold.bytes[at] = lane.copy(winner);
          fold.points[at] = lane.points;
          continue;
        }
        const op = fold.op;
        const old = fold.values[at]!;
        if (op === "countStar") {
          fold.values[at] = old + 1;
          continue;
        }
        if (op === "count") {
          if (fold.slot) {
            if (fold.slot.value === null) continue;
          } else if (fold.lane) {
            if (fold.lane.missing) continue;
          } else if (values[fold.c]![j] === NULL_INTEGER) continue;
          fold.values[at] = old + 1;
          continue;
        }
        const x = values[fold.c]![j]!;
        if (x === NULL_INTEGER) continue;
        if (op === "sumInt") {
          // Leave wider prefixes to the exact bigint fold, even if later terms cancel.
          const sum = old === NULL_INTEGER ? x : old + x;
          if (!Number.isSafeInteger(sum)) return false;
          fold.values[at] = sum;
        } else if (old === NULL_INTEGER || (op === "min" ? x < old : x > old)) fold.values[at] = x;
      }
      if (work && !data && held > work) return false;
    }
    kept += folded;
    if (!addDecimalWork(dynamic)) return false;
    let pending = dynamic.units + BigInt(folded) * unit + BigInt(tested) * testCost;
    if (!data) pending += BigInt(scanned) * COSTS.storageRowRead;
    if (variable)
      pending +=
        BigInt(units.pages) * COSTS.pageRead + BigInt(units.decompress) * COSTS.valueDecompress;
    if (hashBytes) pending += BigInt(hashBytes) * COSTS.hashKey;
    if (
      eager &&
      !admit(Math.max(eagerInput, survivors + groups.size * entry + (keys?.payload ?? 0)))
    )
      return false;
    for (const s of stages) {
      pending += BigInt(s.tested) * s.testCost + BigInt(s.emitted - s.previous) * s.emitCost;
    }
    if (meter.pendingTrips(pending) || (data && !resident(data))) return false;
    meter.charge(pending);
    return true;
  }
  if ("store" in source) {
    const store = source.store;
    const bound = source.bound ?? unboundedBound();
    const units = direct
      ? { pages: store.overlapNodeCount(bound), slabs: 0 }
      : yield* store.overlapScanUnitsSteps(bound, mask);
    meter.charge(
      COSTS.pageRead * BigInt(units.pages) +
        COSTS.valueDecompress * BigInt(units.slabs) +
        COSTS.indexFetch * BigInt(store.pointFetches(bound)),
    );
    if (key === undefined && create(0) < 0) return null;
    const cursor = store.scanRowsStepsIter(bound, direct ? false : leaf.phys.pkReverse);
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
  cancellationCheckpoint();
  const result = yield* finalizeGroups(groups.size, keys, folds);
  meter.releaseQuery(held);
  if (eager) {
    const overlap = survivors + groupBytes(result);
    if (!meter.query.tryReserve(overlap)) return null;
    meter.releaseQuery(overlap);
  }
  return result;
}
