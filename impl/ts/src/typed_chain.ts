// One typed fold for packed leaves and independent owned CTE readers.
import { cancellationCheckpoint } from "./cancel.ts";
import { byteGroupColumn, hostColType } from "./catalog.ts";
import type { PropertyTable } from "./collation.ts";
import { executionStopped, type Meter } from "./cost.ts";
import { COSTS, MEMORY_DECIMAL_GROUP, MEMORY_ENTRY, MEMORY_ROW, MEMORY_VALUE } from "./costs.ts";
import { EngineError } from "./errors.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import { collectTouched, type EvalEnv, type RExpr, type SelectPlan } from "./executor.ts";
import type { HostTypeEntry } from "./host_type.ts";
import {
  bindDecimal,
  decimalComparison,
  decimalPayload,
  DecimalBindings,
  DecimalTotals,
  type DecimalSlot,
  type DecimalOp,
} from "./pipeline_decimal.ts";
import {
  payloadBytesOf,
  coefficientAt,
  type PayloadColumns,
  type PayloadLane,
  type CteBuffer,
  sealBytes,
  type FloatLane,
} from "./integer_cte.ts";
import {
  floatProjection,
  FloatTotals,
  floatTest,
  type FloatBind,
  type FloatOp,
} from "./pipeline_float.ts";
import {
  IntegerInputs,
  integerComparison,
  integerCase,
  integerProjection,
  INTEGER_BATCH,
  NULL_INTEGER,
  type IntegerReader,
} from "./integer_pipeline.ts";
import { rowBytesMasked } from "./memsize.ts";
import { colAtNow, type KeyBound, type PNode, unboundedBound } from "./pmap.ts";
import { postJoinFilter } from "./rewrite.ts";
import type { Row, TableStore } from "./storage.ts";
import { Decimal } from "./decimal.ts";
import { floatTotalCmp, decimalValue, intValue, nullValue, textValue } from "./value.ts";
import { isDecimal, isText, isBool, isFloat, isInteger, minOf, maxOf } from "./types.ts";
import {
  bindPredicate,
  bindRenderedKey,
  bindSubstringKey,
  chargeText,
  type RenderedText,
  TextSlot,
} from "./pipeline_text.ts";
import {
  bindIntegerGroups,
  bindIntegerProbe,
  bindIntegerSeries,
  bindNumericSlots,
} from "./integer_groups.ts";
import { bindColumnWindow, ProjectedColumns, type FloatView } from "./integer_window.ts";
import { bindAggregateInput } from "./aggregate_input.ts";
import type { JoinedColumns } from "./joined_input.ts";
import { bindProjectedFold } from "./projected_fold.ts";
import { fusedSpecEligible } from "./session.ts";
import { ByteGroupSlot, GroupIndex } from "./typed_group_keys.ts";
import {
  finalizeGroups,
  finalizeLaneGroups,
  groupBytes,
  type GroupOutput,
} from "./group_output.ts";

export type BatchWork = { units: bigint; decimal: number; textBytes: number };
type Owned = Exclude<CteBuffer, Row[]>;
export type IndexInput = {
  pageCost: bigint;
  unit: bigint;
  scan(input: ProjectedColumns, consume: (count: number, last: boolean) => boolean): Steps<boolean>;
};
export type ChainSource =
  | { store: TableStore; bound?: KeyBound; range?: IndexInput }
  | { joined: JoinedColumns }
  | { data: Owned };
type Slots = (Float64Array | undefined)[];
type DecimalSlots = (DecimalSlot | undefined)[];
export type Word = { kind: "bool" | "f32" | "f64"; value: number | null; packed?: FloatBind };
type TextSlots = (TextSlot | undefined)[];
// Aggregate columns are indexed by group creation order. Only the
// first use of a shared decimal or float slot owns its growth and transitions.
export type GroupFold =
  | { kind: "word"; word: Word; min: boolean; values: number[] }
  | {
      kind: "integer";
      op: "countStar" | "count" | "sumInt" | "min" | "max";
      host?: HostTypeEntry;
      c: number;
      lane?: TextSlot | ByteGroupSlot;
      slot?: DecimalSlot;
      word?: Word;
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
  | { kind: "float"; word: Word; totals: FloatTotals; first: boolean; op: FloatOp }
  | {
      kind: "numeric";
      input: DecimalSlot | number;
      totals: DecimalTotals;
      first: boolean;
      avg: boolean;
    };

function grow(folds: GroupFold[], capacity: number) {
  for (const fold of folds) {
    if (fold.kind === "numeric" || fold.kind === "float") {
      if (fold.first) fold.totals.grow(capacity);
    } else if (fold.kind === "extremum" || fold.kind === "word") {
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
  words: (Word | undefined)[];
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
  words: (Word | undefined)[],
) {
  if (!filter) return { pass: null, testCost: 0n };
  const comparison = (expr: RExpr) =>
    integerTest(expr, inputs, slots) ?? floatTest(expr, inputs, slots ? words : undefined);
  const fixed = comparison(filter);
  if (fixed) return fixed;
  const pass = bindPredicate(filter, text, work, (expr) => {
    const t = comparison(expr);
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

// Group keys occupy the leading slots. A final operand projection can read
// either a leaf or the slots produced by the last inline stage.
type Field = { expr: RExpr; exact: boolean; body?: ByteGroupSlot; rendered?: RenderedText };

function decimalOperand(expr: RExpr, store: TableStore | null, prior: DecimalSlots) {
  if (expr.kind === "column") {
    if (!store) return !!prior[expr.index];
    const t = store.columnTypes()[expr.index];
    return t?.kind === "scalar" && !!t.fixedDec;
  }
  return expr.kind === "constDecimal" || (expr.kind === "arith" && isDecimal(expr.result));
}

// Whole-table integer and bitmap-only counts already have packed kernels.
// Prefer the typed chain for floating reductions and exact decimal extrema.
export function hasTypedReduction(plan: SelectPlan, store: TableStore) {
  if (plan.filter?.kind === "compare" && plan.filter.lhs.kind === "arith") return true;
  return plan.aggSpecs.some(({ plan: op, operand }) => {
    if (op === "sumFloat" || op === "avgFloat") return true;
    if (!operand) return false;
    if (operand.kind === "arith" && isInteger(operand.result)) return true;
    if (op === "count" && operand.kind === "arith") return isFloat(operand.result);
    if (op !== "min" && op !== "max") return false;
    if (decimalOperand(operand, store, [])) return true;
    if (operand.kind === "arith") return isFloat(operand.result);
    if (operand.kind !== "column") return false;
    const t = store.columnTypes()[operand.index];
    return t?.kind === "scalar" && !t.host && isFloat(t.scalar);
  });
}

function aggregateFields(plan: SelectPlan, store: TableStore | null, prior: DecimalSlots) {
  const fields: Field[] = [];
  const columns = new Map<number, number>();
  const decimals = new Map<number, number>();
  for (const key of plan.groupKeys) {
    const width = store?.columnTypes().length ?? plan.rels[0]!.colCount;
    const keyExpr: RExpr | undefined =
      key >= width ? plan.groupExprs[key - width] : { kind: "column", index: key };
    if (!keyExpr) return null;
    const exact = decimalOperand(keyExpr, store, prior);
    const t = store?.columnTypes()[key];
    const body = byteGroupColumn(t) ? new ByteGroupSlot(key, t.host, t.hostWidth ?? 0) : undefined;
    fields.push({ expr: keyExpr, exact, body });
    if (keyExpr.kind === "column")
      (exact ? decimals : columns).set(keyExpr.index, fields.length - 1);
  }
  const operands = plan.aggSpecs.map((spec) => {
    const expr = spec.operand;
    if (!expr) return undefined;
    // Store readers can decode directly into a coefficient. An integer
    // from an earlier projection stays available in its original slot.
    const exact =
      (!!store && (spec.plan === "sumDecimal" || spec.plan === "avg")) ||
      decimalOperand(expr, store, prior);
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

function branch(expr: RExpr, inputs: IntegerInputs, slots: Slots | undefined, work: BatchWork) {
  if (expr.kind === "cast" && !expr.to && isInteger(expr.target)) {
    const p = integerProjection(expr.operand, inputs, slots);
    if (!p) return null;
    const lo = Number(minOf(expr.target)),
      hi = Number(maxOf(expr.target));
    return {
      cost: COSTS.operatorEval + p.cost,
      read(node: PNode | null, i: number) {
        const x = p.read(node, i);
        return x === NULL_INTEGER || (x >= lo && x <= hi) ? x : NaN;
      },
    };
  }
  if (expr.kind === "case") {
    const conditional = integerCase(expr, inputs, slots);
    if (!conditional) return null;
    const { test, read, yes, no } = conditional;
    return {
      cost: COSTS.operatorEval + test.cost,
      read: (node: PNode | null, i: number) => {
        const x = read(node, i);
        if (Number.isNaN(x)) return x;
        const p = test.test(x) ? yes : no;
        work.units += p.cost;
        return p.read(node, i);
      },
    };
  }
  if (expr.kind === "coalesce" && !expr.coerceDecimal) {
    const args = expr.args.map((a) => integerProjection(a, inputs, slots));
    if (args.some((p) => !p)) return null;
    return {
      cost: COSTS.operatorEval,
      read: (node: PNode | null, i: number) => {
        for (const p of args) {
          work.units += p!.cost;
          const x = p!.read(node, i);
          if (x !== NULL_INTEGER) return x;
        }
        return NULL_INTEGER;
      },
    };
  }
  return null;
}

function bindProject(
  plan: SelectPlan,
  source: ChainSource,
  inputs: IntegerInputs,
  slots: Slots | undefined,
  text: TextSlots,
  work: BatchWork,
  prior: DecimalSlots,
  priorWords: (Word | undefined)[],
  direct?: Field[],
  property?: PropertyTable,
  required?: boolean[],
): Stage | null {
  // A downstream WHERE may already have moved into an earlier producer.
  const test = bindTest(
    slots ? postJoinFilter(plan) : plan.filter,
    inputs,
    slots,
    text,
    work,
    prior,
    priorWords,
  );
  if (!test) return null;
  const cols: (IntegerReader | null)[] = [];
  const words: (Word | undefined)[] = [];
  const aliases: TextSlots = [];
  const decimal: DecimalSlots = [];
  const ops: DecimalOp[] = [];
  let bindings: DecimalBindings | undefined;
  let projections: Map<string, Word> | undefined;
  let emitCost = direct ? 0n : COSTS.rowProduced;
  const width = direct?.length ?? plan.projections.length;
  for (let c = 0; c < width; c++) {
    const expr = direct ? direct[c]!.expr : plan.projections[c]!;
    if (expr.kind === "column" && required && !required[c]) {
      aliases.push(undefined);
      cols.push(null);
      continue;
    }
    // Forward a sealed payload's ordinal through bare aliases. Its
    // aggregate reader binds the coefficient or bytes when needed.
    const sealed =
      expr.kind === "column" &&
      "data" in source &&
      source.data.payloads?.[expr.index] &&
      !prior[expr.index];
    const exact = direct ? direct[c]!.exact : !sealed && plan.columnTypes[c]?.kind === "decimal";
    if (exact) {
      if (!("store" in source)) {
        if (expr.kind !== "column" || !prior[expr.index]) return null;
        decimal[c] = prior[expr.index];
        aliases.push(undefined);
        cols.push(null);
        continue;
      }
      if (direct && !slots && expr.kind === "arith" && isInteger(expr.result)) {
        const program = bindIntegerSeries(expr, inputs);
        if (!program) return null;
        const slot: DecimalSlot = { value: null, mulGroups: 0, scale: 0 };
        decimal[c] = slot;
        ops.push((node, i) => {
          const x = program.read(node, i);
          if (Number.isNaN(x)) return false;
          slot.value = x === NULL_INTEGER ? null : BigInt(x);
          return true;
        });
        emitCost += program.cost;
        aliases.push(undefined);
        cols.push(null);
        continue;
      }
      bindings ??= new DecimalBindings();
      const d = bindDecimal(expr, inputs, slots, prior, ops, work, bindings);
      if (!d) return null;
      decimal[c] = d.slot;
      aliases.push(undefined);
      cols.push(null);
      continue;
    }
    if (
      direct &&
      c < plan.groupKeys.length &&
      expr.kind === "scalarFunc" &&
      expr.func === "substr"
    ) {
      const slice = bindSubstringKey(expr, text);
      if (!slice) return null;
      ops.push(slice.read);
      aliases.push(slice.slot);
      cols.push(null);
      emitCost += COSTS.operatorEval;
      continue;
    }
    if (
      direct &&
      c < plan.groupKeys.length &&
      (expr.kind === "casing" ||
        expr.kind === "scalarFunc" ||
        (expr.kind === "cast" && isText(expr.target)))
    ) {
      const key = bindRenderedKey(expr, inputs, slots, priorWords, text, work, property);
      if (!key) return null;
      direct[c]!.rendered = key.slot;
      ops.push(key.read);
      emitCost += key.cost;
      aliases.push(undefined);
      cols.push(null);
      continue;
    }
    const slot = expr.kind === "column" ? text[expr.index] : undefined;
    aliases.push(slot);
    if (slot || direct?.[c]?.body) {
      cols.push(null);
      continue;
    }
    if (expr.kind === "column" && slots && priorWords[expr.index]) {
      words[c] = priorWords[expr.index];
      cols.push(null);
      continue;
    }
    if (direct && !slots && expr.kind === "column") {
      const t = inputs.types[expr.index];
      if (t?.kind === "scalar" && !t.host && isBool(t.scalar)) {
        const word: Word = { kind: "bool", value: null };
        words[c] = word;
        ops.push((node, j) => {
          const v = colAtNow(node, j, expr.index);
          if (v?.kind === "null") word.value = null;
          else if (v?.kind === "bool") word.value = Number(v.value);
          else return false;
          return true;
        });
        cols.push(null);
        continue;
      }
    }
    const f = floatProjection(expr, inputs, slots ? priorWords : undefined);
    if (f) {
      // Identical pure projections share the checked result in this stage.
      // Every occurrence still pays for its operations, including on NULL.
      emitCost += f.cost;
      cols.push(null);
      projections ??= new Map();
      const prev = projections.get(f.key);
      if (prev) {
        words[c] = prev;
        continue;
      }
      const word: Word = { kind: f.width, value: null, packed: f.packed };
      words[c] = word;
      projections.set(f.key, word);
      ops.push((node, j) => {
        const x = f.read(node, j);
        if (x === undefined) return false;
        word.value = x;
        return true;
      });
      continue;
    }
    const p =
      expr.kind === "arith" && expr.lhs.kind === "arith"
        ? bindIntegerSeries(expr, inputs, slots)
        : (integerProjection(expr, inputs, slots) ?? branch(expr, inputs, slots, work));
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
    words,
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
export type ChainCosts = {
  scan: bigint;
  stages: { filter: bigint; output: bigint; input: number; kept: number; emitted: number }[];
};
export function chainCosts(n: number): ChainCosts {
  return {
    scan: 0n,
    stages: Array.from({ length: n }, () => ({
      filter: 0n,
      output: 0n,
      input: 0,
      kept: 0,
      emitted: 0,
    })),
  };
}
function dynamicUnits(work: BatchWork) {
  return work.units + BigInt(work.decimal) * COSTS.decimalWork;
}

export function bindTerminal(
  plans: SelectPlan[],
  store: TableStore,
  meter: Meter,
  costs?: ChainCosts,
) {
  const trial = costs && chainCosts(plans.length);
  const body = plans[0]!;
  const inputs = new IntegerInputs(store.columnTypes(), body.filter, body.projections);
  const work: BatchWork = { units: 0n, decimal: 0, textBytes: 0 };
  const stages: Stage[] = [];
  let slots: Slots | undefined;
  const { reads, text: sourceText } = textInputs(store, body.relMasks[0]!);
  let text = sourceText;
  let decimal: DecimalSlots = [];
  for (const plan of plans) {
    if (plan.columnTypes.some((t) => t.kind !== "int" && t.kind !== "text" && t.kind !== "decimal"))
      return null;
    const s = bindProject(plan, { store }, inputs, slots, text, work, decimal, []);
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
      const charge = trial?.stages[reached];
      if (charge) charge.filter = 0n;
      if (s.pass) {
        const start = charge ? dynamicUnits(work) : 0n;
        work.units += s.testCost;
        const pass = s.pass(node, i);
        if (charge) charge.filter = dynamicUnits(work) - start;
        if (pass === null) return -1;
        if (!pass) break;
      }
      if (s.skip > 0) {
        skip = true;
        break;
      }
      const start = charge ? dynamicUnits(work) : 0n;
      work.units += s.emitCost;
      if (!projectSlots(s, node, i)) return -1;
      if (charge) charge.output = dynamicUnits(work) - start;
      reached++;
      i = 0;
    }
    if (!addDecimalWork(work)) return -1;
    meter.charge(work.units);
    if (costs && trial) {
      costs.scan += COSTS.storageRowRead;
      for (let j = 0; j <= reached && j < stages.length; j++) {
        costs.stages[j]!.input++;
        if (j < reached || skip) costs.stages[j]!.kept++;
        if (j < reached) costs.stages[j]!.emitted++;
        costs.stages[j]!.filter += trial.stages[j]!.filter;
        if (j < reached) costs.stages[j]!.output += trial.stages[j]!.output;
      }
    }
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
        let i = leaf.first;
        for (; i !== leaf.last + step && !done; i += step) {
          if (shouldCooperate()) yield COOPERATE;
          meter.guard();
          const reached = project(leaf.node, i);
          if (reached < 0) {
            meter.paths?.record("project/typed", Math.abs(i - leaf.first));
            meter.paths?.record("fallback/project");
            cursor.resumeLeafAt(i);
            retry = true;
            return cursor;
          }
          if (reached === stages.length) {
            meter.guard();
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
        meter.paths?.record("project/typed", Math.abs(i - leaf.first));
        inputs.release();
        for (const lane of reads) lane.release();
      }
      return null;
    } finally {
      inputs.release();
      for (const lane of reads) lane.release();
      if (!retry) yield* cursor.returnSteps();
    }
  }
  // Computed projections are streaming producers. Capture their
  // admitted values in the same blocks used by bare projected columns.
  function* materialize(bound: KeyBound): Steps<Owned | null> {
    const lanes = output.map((_, c): PayloadLane | undefined =>
      text[c]
        ? { kind: "bytes", blocks: [], payload: 0 }
        : decimal[c]
          ? { kind: "decimal", scale: decimal[c]!.scale, blocks: [], payload: 0 }
          : undefined,
    );
    const rowBytes = MEMORY_ROW + output.length * MEMORY_VALUE;
    const data: Owned = { blocks: [], length: 0, rowBytes, payloads: lanes };
    const mark = meter.mark();
    const u = yield* store.overlapScanUnitsSteps(bound, body.relMasks[0]!);
    meter.charge(
      COSTS.pageRead * BigInt(u.pages) +
        COSTS.valueDecompress * BigInt(u.slabs) +
        COSTS.indexFetch * BigInt(store.pointFetches(bound)),
    );
    if (costs) costs.scan = meter.accrued;
    let failed = false;
    yield* store
      .scanRowsStepsIter(bound, false)
      .foldPrefixSteps(INTEGER_BATCH, (node, first, end) => {
        meter.guard();
        inputs.reset(first);
        const block: Float64Array[] = [];
        const pending = lanes.map(
          (lane) =>
            lane && {
              offsets: new Uint32Array(end - first + 1),
              points: lane.kind === "bytes" ? new Uint32Array(end - first) : undefined,
              values: [] as bigint[],
              buffers: [] as Uint8Array[],
            },
        );
        let n = 0;
        let i = first;
        for (; i < end && !done; i++) {
          const reached = project(node, i);
          if (reached < 0) {
            failed = true;
            return false;
          }
          if (!reached) continue;
          let payload = 0;
          for (let c = 0; c < output.length; c++) {
            const lane = text[c];
            if (lane && !lane.missing) payload += lane.end - lane.start;
            const x = decimal[c]?.value;
            if (x != null) payload += decimalPayload(x);
          }
          if (!meter.query.tryReserve(rowBytes + payload)) {
            failed = true;
            return false;
          }
          for (let c = 0; c < output.length; c++) {
            block[c] ??= new Float64Array(end - first);
            const col = block[c];
            const lane = lanes[c];
            if (!lane) {
              col[n] = output[c]![0]!;
              continue;
            }
            const p = pending[c]!;
            let bytes = 0;
            col[n] = NULL_INTEGER;
            if (lane.kind === "decimal") {
              const x = decimal[c]!.value;
              if (x !== null) {
                p.values[n] = x;
                bytes = decimalPayload(x);
                col[n] = lane.blocks.length * INTEGER_BATCH + n;
              }
            } else {
              const s = text[c]!;
              if (!s.missing) {
                p.buffers[n] = s.buf;
                p.points![n] = s.points;
                bytes = s.end - s.start;
                col[n] = s.start;
              }
            }
            lane.payload += bytes;
            p.offsets[n + 1] = p.offsets[n]! + bytes;
          }
          n++;
        }
        meter.paths?.record("project/typed", i - first, 0);
        if (n) {
          for (const [c, lane] of lanes.entries()) {
            if (!lane) continue;
            const p = pending[c]!;
            if (lane.kind === "decimal") lane.blocks.push({ values: p.values, offsets: p.offsets });
            else sealBytes(lane, block[c]!.subarray(0, n), p.offsets, p.buffers, p.points);
          }
          data.blocks.push(block.map((col) => (n === col.length ? col : col.slice(0, n))));
          data.length += n;
        }
        inputs.release();
        for (const lane of reads) lane.release();
        return !done;
      });
    if (failed) {
      meter.rewind(mark);
      return null;
    }
    return data;
  }
  return { rows, stages, materialize };
}

// Follow the consumer's input ordinals back through aliases. Every filter
// and every computed expression still runs, even for a discarded result.
// Only dead bare forwards lose their physical reader. The scan cost mask,
// logical projection width and charge at each stage stay unchanged.
function projectionDemand(plan: SelectPlan, producers: SelectPlan[]) {
  let source = plan.relMasks[0]!;
  const stages: (boolean[] | undefined)[] = [];
  for (let i = producers.length - 1; i >= 0; i--) {
    const p = producers[i]!;
    const touched = p.relMasks[0]!;
    if (!source.includes(false)) {
      source = touched;
      continue;
    }
    stages[i] = source;
    const earlier = new Array<boolean>(touched.length).fill(false);
    if (p.filter) collectTouched(p.filter, 0, earlier);
    for (const [c, e] of p.projections.entries()) {
      if (source[c] || e.kind !== "column") collectTouched(e, 0, earlier);
    }
    source = earlier;
  }
  return { source, stages };
}

// Bind a reference to the sealed column ordinals. The same physical
// body may be counted several times in a projection, or never read.
// Keep validity in the compact slots, and only follow the ordinal to
// the actual bytes for grouping, size accounting or a row consumer.
function bindOwnedPayloads(
  source: PayloadColumns,
  plan: SelectPlan,
  producers: SelectPlan[],
  views: boolean,
) {
  const producer = producers[0];
  const mask = (producer ?? plan).relMasks[0]!;
  const unused = (e: RExpr | null | undefined, columns: PayloadColumns) => {
    if (!e) return true;
    const touched = new Array<boolean>(columns.length).fill(false);
    collectTouched(e, 0, touched);
    return !columns.some((lane, c) => lane && touched[c]);
  };
  if (
    producer &&
    (!unused(producer.filter, source) ||
      producer.projections.some((e) => e.kind !== "column" && !unused(e, source)))
  )
    return null;
  const columns = producer
    ? producer.projections.map((e) => (e.kind === "column" ? source[e.index] : undefined))
    : source;
  // An ordinal is never a numeric operand. COUNT needs only validity.
  // A fixed SUM or AVG must explicitly bind the exact coefficient.
  const extrema = new Set<number>();
  const sums = new Set<number>();
  let exactSums = 0;
  if (
    (!views && (plan.groupExprs.length || !unused(plan.filter, columns))) ||
    plan.aggSpecs.some((s) => {
      if (!views && !unused(s.filter, columns)) return true;
      if (s.operand?.kind !== "column") return !unused(s.operand, columns);
      const lane = columns[s.operand.index];
      if (!lane || s.plan === "count") return false;
      if (s.plan === "min" || s.plan === "max") {
        if (s.collation || (lane.kind === "bytes" && lane.host)) return true;
        extrema.add(s.operand.index);
        return false;
      }
      if (lane.kind !== "decimal" || (s.plan !== "sumDecimal" && s.plan !== "avg")) return true;
      sums.add(s.operand.index);
      exactSums++;
      return false;
    })
  )
    return null;
  const fields: { body: ByteGroupSlot }[] = [];
  const loads: ((values: Slots, row: number) => void)[] = [];
  const text: TextSlots = [];
  const decimal: DecimalSlots = [];
  // The same source slot supplies both the key and the extrema. When
  // extrema also need a sum, the general transition consumes that exact
  // slot too. COUNT needs no reader beyond the ordinal's validity.
  const needed = new Set(plan.groupKeys);
  if (extrema.size) {
    for (const c of extrema) needed.add(c);
    for (const c of sums) needed.add(c);
  }
  for (const c of needed) {
    const lane = columns[c];
    if (!lane) continue;
    if (lane.kind === "decimal") {
      const slot: DecimalSlot = { scale: lane.scale, value: null, mulGroups: 0 };
      decimal[c] = slot;
      loads.push((values, row) => {
        const ordinal = values[c]![row]!;
        slot.value = ordinal === NULL_INTEGER ? null : coefficientAt(lane, ordinal);
      });
      continue;
    }
    if (lane.host && !byteGroupColumn(hostColType(lane.host))) return null;
    const slot = lane.host ? new ByteGroupSlot(c, lane.host, 0) : new TextSlot(c);
    if (slot instanceof TextSlot) text[c] = slot;
    else fields[c] = { body: slot };
    loads.push((values, row) => {
      const ordinal = values[c]![row]!;
      slot.missing = ordinal === NULL_INTEGER;
      if (slot.missing) return;
      if (lane.at) {
        const body = lane.at(ordinal)!;
        slot.buf = body.bytes;
        slot.start = 0;
        slot.end = body.bytes.length;
        if (slot instanceof TextSlot) slot.points = body.points;
        return;
      }
      const { bytes, offsets, points } = lane.blocks[Math.floor(ordinal / INTEGER_BATCH)]!;
      const j = ordinal % INTEGER_BATCH;
      slot.buf = bytes;
      slot.start = offsets[j]!;
      slot.end = offsets[j + 1]!;
      if (slot instanceof TextSlot) slot.points = points![j]!;
    });
  }
  function loadSlots(values: Slots, row: number) {
    for (const load of loads) load(values, row);
  }
  function measure(lanes: PayloadColumns, mask?: boolean[], projected?: number[]) {
    const bindings = lanes.flatMap((lane, c) =>
      lane && mask?.[c] !== false ? [{ lane, c: projected?.[c] ?? c }] : [],
    );
    return (block: Slots, rows: Uint8Array, count: number) => {
      let size = 0;
      for (const { lane, c } of bindings) {
        const ordinals = block[c]!;
        for (let j = 0; j < count; j++) {
          const ordinal = ordinals[rows[j]!]!;
          if (ordinal === NULL_INTEGER) continue;
          if (lane.kind === "bytes" && lane.at) {
            size += lane.at(ordinal)!.bytes.length;
            continue;
          }
          const { offsets } = lane.blocks[Math.floor(ordinal / INTEGER_BATCH)]!;
          const i = ordinal % INTEGER_BATCH;
          size += offsets[i + 1]! - offsets[i]!;
        }
      }
      return size;
    };
  }
  const matched = measure(source, mask);
  const projected = producer?.projections.map((e) => (e.kind === "column" ? e.index : -1));
  const admitted = measure(columns, plan.relMasks[0]!, projected);
  const unusedPayload = measure(
    columns,
    plan.relMasks[0]!.map((used) => !used),
    projected,
  );
  const filtered = measure(columns, plan.relMasks[0]!);
  const bytes = { matched: 0, admitted: 0, unused: 0, filtered: 0 };
  function selected(step: number, block: Slots, rows: Uint8Array, count: number) {
    if (step || !projected) return;
    bytes.matched += matched(block, rows, count);
    bytes.admitted += admitted(block, rows, count);
    bytes.unused += unusedPayload(block, rows, count);
  }
  return {
    columns,
    text,
    decimal,
    exactSums,
    fields,
    extrema: extrema.size !== 0,
    loadSlots: loads.length ? loadSlots : undefined,
    get keyBytes() {
      // A joined input learns its multiplicities only when opened.
      return plan.groupKeys.reduce((size, c) => size + (columns[c]?.payload ?? 0), 0);
    },
    selected,
    filtered,
    bytes,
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
  env: EvalEnv,
  costs?: ChainCosts,
  views = false,
): Steps<GroupOutput | null> {
  const property = env.exec.session.environment.property();
  const leaf = producers[0] ?? plan;
  const base = "store" in source && source.bound ? source : null;
  const direct = base && !views ? aggregateFields(plan, base.store, []) : null;
  if (base && !direct && !views) return null;
  const eager = base && !base.store.isFileBacked() && meter.queryMemoryActive();
  const joined = "joined" in source ? source.joined : undefined;
  const mask = joined?.mask ?? leaf.relMasks[0]!;
  const demand = producers.length ? projectionDemand(plan, producers) : undefined;
  if (demand && "store" in source) {
    const types = source.store.columnTypes();
    for (let i = 0; i < mask.length; i++) {
      if (!mask[i] || demand.source[i]) continue;
      const t = types[i]!;
      if (t.kind !== "scalar" || t.host?.storedValid) return null;
    }
  }
  const variable = base?.store.anySpillableTouched(mask);
  const dynamic: BatchWork = { units: 0n, decimal: 0, textBytes: 0 };
  const { reads: textReads, text: sourceText } = textInputs(
    "store" in source ? source.store : null,
    demand?.source ?? mask,
  );
  const reads: (TextSlot | ByteGroupSlot)[] = textReads;
  if (direct) {
    for (const { body } of direct.fields) if (body) reads.push(body);
  }
  // Span readers validate touched columns before the filter and
  // decline non-bare spans. Only other variable inputs can add units
  // on a packed leaf. Decoded rows still use the full mask.
  let checkUnits = false;
  if (variable) {
    const other = mask.slice();
    for (const r of reads) other[r.col] = false;
    checkUnits = base!.store.anySpillableTouched(other);
  }
  let text = sourceText;
  const data = "data" in source ? source.data : null;
  const range = "store" in source ? source.range : undefined;
  const blocking = !!(data || range || joined);
  const scanUnit = data || joined ? 0n : (range?.unit ?? COSTS.storageRowRead);
  let visits = 0;
  const sourcePayloads = data?.payloads ?? joined?.payloads;
  const payloads = sourcePayloads && bindOwnedPayloads(sourcePayloads, plan, producers, views);
  if (sourcePayloads && !payloads) return null;
  const input: Slots | undefined = data
    ? Array.from(
        { length: producers[0]?.rels[0]?.colCount ?? plan.rels[0]!.colCount },
        () => new Float64Array(0),
      )
    : undefined;
  let slots = input;
  let decimal: DecimalSlots = [];
  // Owned float lanes keep the fixed-width spool rules. Each reader has
  // its own slots and validity views over the immutable block.
  const ownedWords: (Word | undefined)[] = [];
  const sealedFloats: (FloatView | undefined)[] = [];
  const floats: {
    c: number;
    word: Word;
    lane: FloatLane;
    values: Float64Array;
    missing?: Uint8Array;
  }[] = [];
  for (const [c, lane] of data?.floats?.entries() ?? []) {
    if (lane?.kind !== "float") continue;
    const word: Word = { kind: lane.width, value: null };
    ownedWords[c] = word;
    const slot = { c, word, lane, values: input![c]!, width: lane.width };
    floats.push(slot);
    sealedFloats[c] = slot;
    input![c] = undefined;
  }
  let words = ownedWords;
  const stages: Stage[] = [];
  const inputs = new IntegerInputs(
    "store" in source ? source.store.columnTypes() : [],
    data ? null : leaf.filter,
    data ? [] : direct ? direct.fields.map((f) => f.expr) : leaf.projections,
  );
  let aggregate = direct;
  const producer = producers.at(-1);
  function bindWindow(fields?: Field[], projected?: ProjectedColumns) {
    return bindColumnWindow(
      data ? null : inputs.types,
      (fields ? [...producers, plan] : producers).map((p, i) => ({
        filter: i || data ? postJoinFilter(p) : p.filter,
        expressions: p === plan ? fields!.map((f) => f.expr) : p.projections,
        required: demand?.stages[i],
      })),
      fields ? null : postJoinFilter(plan),
      data?.aliases,
      projected,
      sealedFloats,
      payloads?.selected,
    );
  }
  // FILTER and callbacks require the original slots. For mixed numeric
  // blocks the same window can also evaluate ordinary SQL operands
  // directly. Keep the fused column reductions when there is no
  // terminal expression to evaluate.
  const required = !base && !plan.aggSpecs.every(fusedSpecEligible);
  const expressions = plan.aggSpecs.some((s) => s.operand && s.operand.kind !== "column");
  const view = views
    ? bindAggregateInput(
        plan,
        producers,
        "store" in source ? source.store.columnTypes() : joined?.types,
        data,
        blocking,
        demand?.source ?? mask,
        env,
        payloads?.selected,
        // The join has already applied its predicates, including those
        // pushed through an alias. Derived parents with a remaining
        // filter are excluded by joinedAggregateSteps.
        !!joined,
        joined?.payloads,
        joined?.validity,
      )
    : null;
  if (views && !view) return null;
  const candidate =
    view?.input ??
    (!base &&
    !payloads?.extrema &&
    !reads.length &&
    (required ||
      (expressions && floats.length > 0) ||
      (payloads && (expressions || floats.length || payloads.exactSums)))
      ? new ProjectedColumns()
      : undefined);
  const operandWindow = view ?? (candidate && bindWindow(undefined, candidate));
  const ordered =
    candidate &&
    operandWindow &&
    bindProjectedFold(
      plan,
      producer,
      candidate,
      env,
      meter,
      !data && !joined,
      work ? replace : undefined,
      payloads?.columns,
      view?.types,
    );
  if ((views || required || (payloads?.exactSums && !payloads.extrema)) && !ordered) return null;
  const project = !ordered && (base || plan.groupExprs.length > 0 || expressions);
  if (payloads && project) return null;
  if (view) {
    // Only counters and prices are shared with the scalar handover.
    // The bound window owns projection and filter evaluation.
    slots = view.values;
    for (const s of view.stages.slice(0, -1)) {
      stages.push({
        pass: null,
        testCost: 0n,
        emitCost: s.emitCost,
        tested: 0,
        matches: 0,
        emitted: 0,
        previous: 0,
        skip: 0,
        left: Infinity,
        cols: [],
        words: [],
        aliases: [],
        decimal: [],
        ops: [],
        output: slots,
      });
    }
  } else
    for (const p of project ? [...producers, plan] : producers) {
      if (p === plan) {
        aggregate ??= aggregateFields(plan, null, decimal);
        if (!aggregate) return null;
      } else if (p.deferredBoundInits || p.limit === 0n) return null;
      const stage = bindProject(
        p,
        source,
        inputs,
        slots,
        text,
        dynamic,
        decimal,
        words,
        aggregate?.fields,
        property,
        demand?.stages[stages.length],
      );
      if (!stage) return null;
      stages.push(stage);
      slots = stage.output;
      text = stage.aliases;
      decimal = stage.decimal;
      words = stage.words;
    }
  if (!slots) return null;
  const values = slots;
  const residual = bindTest(
    aggregate || view ? null : postJoinFilter(plan),
    inputs,
    values,
    text,
    dynamic,
    decimal,
    words,
  );
  if (!residual) return null;
  const { pass, testCost } = residual;
  const keys = aggregate ? plan.groupKeys.map((_, i) => i) : plan.groupKeys;
  const groups = new GroupIndex(
    keys,
    values,
    payloads?.decimal ?? decimal,
    payloads?.text ?? text,
    words,
    aggregate?.fields ?? payloads?.fields,
  );
  // Grouping compares carriers. Tag each output once so projection,
  // HAVING and ordered reads all materialize the declared value.
  for (const [i, key] of groups.columns().entries()) {
    if (key.kind !== "integer") continue;
    const c = plan.groupKeys[i]!;
    const column = joined?.types[c] ?? base?.store.columnTypes()[c];
    if (column?.kind === "scalar") key.host = column.host;
    else if (!producer && data?.hosts?.[c]) key.host = data.hosts[c];
    else {
      const type = producer?.columnTypes[c] ?? plan.groupExprTypes[c - plan.rels[0]!.colCount];
      if (type?.kind === "host") key.host = type.t;
    }
  }
  // Both the checked row loop and this bounded window use the same stage
  // counters, groups and reductions. The reader may switch between them
  // at a leaf boundary or when a stage approaches its LIMIT.
  const window = ordered
    ? operandWindow
    : !base &&
        !reads.length &&
        !floats.length &&
        stages.every(
          (s, i) =>
            !s.ops.length && s.cols.every((read, c) => read || demand?.stages[i]?.[c] === false),
        )
      ? bindWindow(aggregate?.fields)
      : null;
  const totals = new Map<DecimalSlot | number, DecimalTotals>();
  const floatTotals = new Map<Word, FloatTotals>();
  const folds: GroupFold[] = [];
  for (const [i, spec] of (ordered ? [] : plan.aggSpecs).entries()) {
    const op = spec.plan;
    const ordinal = aggregate
      ? aggregate.operands[i]
      : spec.operand?.kind === "column"
        ? spec.operand.index
        : undefined;
    if (op === "countStar") {
      folds.push({ kind: "integer", op, c: 0, values: new Float64Array(0) });
      continue;
    }
    if (ordinal === undefined) return null;
    // Every physical transition can share an aliased operand. The
    // accumulator and reservation charges still count logical uses.
    const c = window?.aliases?.[ordinal] ?? ordinal;
    const slot = decimal[c] ?? (op === "count" ? undefined : payloads?.decimal[ordinal]);
    const lane = text[c] ?? (op === "count" ? undefined : payloads?.text[ordinal]);
    const body = direct?.fields[c]?.body;
    if (body && op !== "count") return null;
    const word = words[c];
    if (
      word &&
      word.kind !== "bool" &&
      (op === "sumFloat" || op === "avgFloat" || op === "count" || op === "min" || op === "max")
    ) {
      const prior = floatTotals.get(word);
      const state = prior ?? new FloatTotals(word.kind);
      if (!prior) floatTotals.set(word, state);
      state.include(op);
      folds.push({ kind: "float", word, totals: state, first: !prior, op });
    } else if (word && (op === "min" || op === "max")) {
      folds.push({ kind: "word", word, min: op === "min", values: [] });
    } else if (
      op === "count" ||
      (!word && !lane && !slot && (op === "sumInt" || op === "min" || op === "max"))
    ) {
      folds.push({
        kind: "integer",
        op,
        c,
        host: spec.integerResult,
        lane: lane ?? body,
        slot,
        word,
        values: new Float64Array(0),
      });
    } else if (slot && !spec.collation && (op === "min" || op === "max")) {
      folds.push({ kind: "extremum", slot, min: op === "min", values: [], payload: 0 });
    } else if ((slot || (values[c] && !lane && !word)) && (op === "sumDecimal" || op === "avg")) {
      // Bind the ordinal, not a specific array. A materialized reader
      // advances its slots to the next sealed block between batches.
      const input = slot ?? c;
      const prior = totals.get(input);
      const state = prior ?? new DecimalTotals(slot?.scale ?? 0);
      if (!prior) totals.set(input, state);
      folds.push({ kind: "numeric", input, totals: state, first: !prior, avg: op === "avg" });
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
  const numericSlots = bindNumericSlots(folds, dynamic, work ? replace : undefined);
  const unit = COSTS.aggregateAccumulate * BigInt(plan.aggSpecs.length);
  let capacity = 0;
  let original = data ? data.rowBytes * data.length + payloadBytesOf(data.payloads, mask) : 0;
  // The logical input row still owns all its slots, even if several
  // aggregates use the same projected operand or omit a source column.
  const width = MEMORY_ROW + (joined?.types.length ?? plan.rels[0]!.colCount) * MEMORY_VALUE;
  const output = MEMORY_ROW + (plan.groupKeys.length + plan.aggSpecs.length) * MEMORY_VALUE;
  // A spillable DISTINCT map owns the group and aggregate ordinals
  // along with the key. Eager groups own separate scalar-key sets.
  const membership = MEMORY_ENTRY + (work ? 3 : 1) * MEMORY_VALUE;
  let held = 0;
  function admit(bytes: number) {
    if (bytes <= held) return true;
    if (!meter.query.tryReserve(bytes - held)) return false;
    held = bytes;
    return true;
  }
  let variableBytes = 0;
  const trackVariable = !!(work && blocking && (totals.size || ordered || payloads?.extrema));
  let stateChanged = false;
  function replace(change: number) {
    if (blocking) {
      variableBytes += change;
      if (change) stateChanged = trackVariable;
      return true;
    }
    if (change >= 0) return admit(held + change);
    held += change;
    meter.releaseQuery(-change);
    return true;
  }
  function create() {
    const bytes =
      (blocking || eager ? (groups.size + 1) * entry + groups.retained : held + entry) +
      groups.payload;
    if ((work && bytes > work) || !admit(bytes)) return -1;
    if (groups.size === capacity) {
      capacity = keys.length ? Math.max(8, capacity * 2) : 1;
      grow(folds, capacity);
    }
    stateChanged = trackVariable;
    if (ordered && work && blocking) {
      // The key spool receives a new key before the first transition.
      // The map receives its state only after that row succeeds. A
      // whole-table fold already owns the state of its empty group.
      const n = groups.size + 1;
      const keyBytes =
        n * (MEMORY_ROW + keys.length * MEMORY_VALUE) + groups.retained + groups.payload;
      const prior = (keys.length ? groups.size : 1) * entry + variableBytes + groups.retained;
      statePeak = Math.max(statePeak, prior + keyBytes);
    }
    ordered?.create();
    return groups.insert(capacity);
  }
  // With decoded leaves the ordinary path admits the masked input,
  // then retains only survivors through grouping and finalization.
  let eagerInput = 0;
  let survivors = 0;
  let decoratedPayload = 0;
  let kept = 0;
  let done = false;
  let declined = false;
  // Owe only the largest overlapping phase (memory.md §§5–6). A bounded
  // aggregate holds the key spool and map through the last output push.
  let statePeak = 0;
  // Only a new group or a change in payload can increase the peak.
  // Check after all transitions on that row, before any later shrink.
  function trackState() {
    stateChanged = false;
    const state = groups.size * entry + groups.retained + variableBytes;
    if (state > work) return false;
    const keyBytes = groups.size * (MEMORY_ROW + keys.length * MEMORY_VALUE) + groups.retained;
    statePeak = Math.max(statePeak, state + keyBytes);
    return true;
  }
  function resident(reader: Owned | null, finalized?: number) {
    const stage = producers.length ? stages[0] : undefined;
    // Projection owns every emitted alias while its input is live. The
    // next relation spool keeps only the payloads its own mask touches.
    const bytes = stage ? stage.emitted * width + (payloads?.bytes.admitted ?? 0) : original;
    if (
      stage &&
      !admit(
        stage.matches * reader!.rowBytes +
          (payloads?.bytes.matched ?? 0) +
          bytes +
          (payloads?.bytes.unused ?? 0),
      )
    )
      return false;
    const filtered = width * kept + (joined ? joined.payload : (payloads?.bytes.filtered ?? 0));
    const extended = filtered + kept * plan.groupExprs.length * MEMORY_VALUE + decoratedPayload;
    const state = groups.size * entry + groups.retained + variableBytes;
    // A consumer can fail before the first output is finalized. Until
    // then only committed map entries and the key spool overlap the input.
    const rows = finalized ?? (ordered ? 0 : groups.size * output + groups.retained);
    const keyBytes = groups.size * (MEMORY_ROW + keys.length * MEMORY_VALUE) + groups.retained;
    const seen = (ordered?.memberships ?? 0) * membership;
    if (!work) return admit(extended + Math.max(state + seen, rows));
    // The ordinary blocking path copies survivors, then appends key
    // expressions into a separate spool. Only the latter reaches grouping.
    return (
      bytes <= work &&
      extended <= work &&
      state <= work &&
      seen <= work &&
      keyBytes <= work &&
      rows <= work &&
      admit(bytes + filtered) &&
      (!plan.groupExprs.length || admit(filtered + extended)) &&
      admit(
        extended +
          seen +
          (ordered && finalized === undefined
            ? statePeak
            : Math.max(statePeak, state + keyBytes + rows)),
      )
    );
  }

  const integers =
    base && !view && !eager && !variable && reads.length === 0
      ? bindIntegerGroups(plan, inputs.types, groups, folds, values, create)
      : null;
  const loadSlots = payloads?.loadSlots;
  const transition = numericSlots ?? (payloads?.extrema ? foldSlots : null);
  const ordinal =
    window &&
    transition &&
    (loadSlots
      ? (columns: Slots, row: number) => {
          loadSlots(columns, row);
          return groups.probe(row, columns) ?? create();
        }
      : bindIntegerProbe(groups, keys, create));
  if ((ordered || payloads) && !ordinal) return null;
  // A callback answer cannot be discarded on a later refusal. For these
  // readers prove the complete fold can stay resident before dispatching
  // its first window. Otherwise the ordinary spill-capable reader starts
  // at the first input, with no host work or reservations to recover.
  function canDispatch(n: number) {
    if (!ordered) return true;
    if (
      !Number.isSafeInteger(n) ||
      n < 0 ||
      (!data && leaf.phys.pkReverse) ||
      stages.some((s) => s.skip || s.left < n) ||
      (!view && producers.some((p) => p.projections.some((e) => e.kind === "arith")))
    )
      return false;
    const maxGroups = keys.length ? n : 1;
    // An i64 sum over at most 2^63 rows uses at most ten base-10000
    // groups. Allow sixteen for the finalized average including scale.
    const decimals = plan.aggSpecs.filter(
      (s) => s.plan === "sumDecimal" || s.plan === "avg",
    ).length;
    const payload = payloads?.keyBytes ?? 0;
    // A fixed coefficient may carry 38 digits plus 38 trailing zeros
    // from a negative scale. Allow another 19 digits for summation.
    let exact = payloads?.exactSums ?? 0;
    let winners = 0;
    for (const spec of plan.aggSpecs) {
      if (spec.operand?.kind !== "column") continue;
      const c = spec.operand.index;
      if (!data && candidate?.decimals[c] && (spec.plan === "sumDecimal" || spec.plan === "avg"))
        exact++;
      if (!candidate?.payload[c] || (spec.plan !== "min" && spec.plan !== "max")) continue;
      // Each resident winner is also a value in the source arena. For
      // page-backed scans the admission above excludes overflow bodies.
      const lane = payloads?.columns[c];
      if (lane) winners += lane.payload;
      else if (candidate.decimals[c]) winners += 19 * MEMORY_DECIMAL_GROUP * maxGroups;
      else if ("store" in source) winners += source.store.nodeCount() * env.exec.pageSize;
    }
    const state =
      maxGroups * (entry + (decimals * 10 + exact * 14) * MEMORY_DECIMAL_GROUP) + payload + winners;
    const rows =
      maxGroups * (output + (decimals * 16 + exact * 16) * MEMORY_DECIMAL_GROUP) +
      payload +
      winners;
    const groupKeys = maxGroups * (MEMORY_ROW + keys.length * MEMORY_VALUE) + payload;
    const inputBytes = blocking
      ? Math.max(original, n * width + (producer ? payloadBytesOf(payloads?.columns) : 0))
      : 0;
    // A DISTINCT reader can retain one key per position per aggregate.
    // Check that separate map before the first window, even for a sealed
    // reader that admits its actual group sizes at each window boundary.
    const seen = ordered.distinct * n * membership;
    const preflight = !data || ordered.callbacks;
    if (
      work &&
      (seen > work ||
        inputBytes > work ||
        (blocking && preflight && inputBytes + n * plan.groupExprs.length * MEMORY_VALUE > work))
    )
      return false;
    if (preflight && work && (state > work || (blocking && Math.max(groupKeys, rows) > work)))
      return false;
    const peak = blocking
      ? 2 * inputBytes + state + groupKeys + rows + n * plan.groupExprs.length * MEMORY_VALUE
      : state;
    const required = seen + (preflight ? peak : 0);
    if (required && meter.query.active() && required > meter.query.limit - meter.query.used)
      return false;
    const unitCost =
      stages.reduce((c, s) => c + s.testCost + s.emitCost, unit + testCost) +
      scanUnit +
      (view
        ? view.stages.reduce((n, s) => n + (s.filter?.bound ?? 0n), view.stages.at(-1)!.emitCost)
        : 0n);
    // The fixed fold bound includes one possible group insertion per
    // row for callback programs. Ordinary operands have no key reader.
    const groupUnit = keys.length && !ordered.callbacks ? COSTS.stateEntry : 0n;
    return !meter.pendingTrips(
      BigInt(n) *
        (unitCost + groupUnit + ordered.maxInputCost + BigInt(14 * exact) * COSTS.decimalWork) +
        BigInt(payload) * COSTS.hashKey +
        BigInt(winners) * COSTS.varlenCompare,
    );
  }
  function selected(node: PNode | null, first: number, end: number, block?: Float64Array[]) {
    if (!window || !ordinal || (!node?.packed && !data && !ordered) || first >= end) return -1;
    for (const stage of stages) if (stage.skip || stage.left < end - first) return -1;
    return window.run(node?.packed, block, first, end, meter, node);
  }

  function inputCost(counts: Uint16Array) {
    let units = BigInt(counts[stages.length]!) * testCost;
    units += BigInt(counts[0]!) * scanUnit;
    if (view) {
      for (const [i, stage] of view.stages.entries()) units += BigInt(stage.cost[counts[i]!]!);
      units += view.stages.at(-1)!.emitCost * BigInt(counts.at(-1)!);
    }
    for (let i = 0; i < stages.length; i++) {
      const s = stages[i]!;
      units += BigInt(counts[i]!) * s.testCost + BigInt(counts[i + 1]!) * s.emitCost;
    }
    return units;
  }

  function foldWindow(count: number, columns: Slots) {
    const { rows, counts } = window!;
    if (payloads && plan !== joined?.plan)
      payloads.bytes.filtered += payloads.filtered(columns, rows, count);
    for (let i = 0; i < stages.length; i++) {
      const s = stages[i]!;
      const n = counts[i + 1]!;
      s.tested = counts[i]!;
      s.matches += n;
      s.emitted += n;
      s.left -= n;
      if (s.left === 0) done = true;
      if (costs) costs.stages[i]!.kept += n;
    }
    ordered?.start(columns, count);
    let j = 0;
    let hashUnits = 0;
    try {
      for (; j < count; j++) {
        const r = rows[j]!;
        const at = ordinal!(columns, r);
        if (loadSlots) hashUnits += groups.hashUnits;
        if (at < 0 || !(ordered ? ordered.apply(at, j) : transition!(columns, r, at))) return false;
        if (work && (blocking ? stateChanged && !trackState() : held > work)) return false;
      }
    } catch (error) {
      if (ordered && !executionStopped(error)) {
        // A streamed producer has only pulled through this position.
        // A sealed reference owes its entire input and all reached
        // group entries. The caller finishes the remaining input below.
        let units = ordered.settle(j) + inputCost(data || joined ? counts : window!.prefix(j));
        if ((data || joined) && keys.length) units += BigInt(groups.size) * COSTS.stateEntry;
        if (joined) units += BigInt(joined.length - visits) * view!.stages[0]!.emitCost;
        if (hashUnits) units += BigInt(hashUnits) * COSTS.hashKey;
        meter.charge(units);
      }
      throw error;
    }
    if (ordered) dynamic.units += ordered.settle();
    if (hashUnits) dynamic.units += BigInt(hashUnits) * COSTS.hashKey;
    return true;
  }
  function replaceExact(delta: number) {
    return !work || (replace(delta) && held <= work);
  }
  // Both checked rows and selected block positions share these
  // transitions, including winner replacement and text comparison charges.
  function foldSlots(values: Slots, j: number, at: number) {
    for (let a = 0; a < folds.length; a++) {
      const fold = folds[a]!;
      if (fold.kind === "float") {
        const x = fold.word.value;
        if (fold.first && x !== null) fold.totals.add(at, x);
        continue;
      }
      if (fold.kind === "numeric") {
        const t = fold.totals;
        if (typeof fold.input === "number") {
          const x = values[fold.input]![j]!;
          if (x === NULL_INTEGER) continue;
          if (fold.first && !t.addInteger(at, x)) return false;
        } else {
          const x = fold.input.value;
          if (x === null) continue;
          if (fold.first && !t.add(at, x)) return false;
        }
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
      if (fold.kind === "word") {
        const x = fold.word.value;
        if (x !== null) {
          const old = fold.values[at];
          if (
            old === undefined ||
            (fold.min ? floatTotalCmp(x, old) < 0 : floatTotalCmp(x, old) > 0)
          )
            fold.values[at] = x;
        }
        continue;
      }
      const op = fold.op;
      const old = fold.values[at]!;
      if (op === "countStar") {
        fold.values[at] = old + 1;
        continue;
      }
      if (op === "count") {
        if (fold.word) {
          if (fold.word.value === null) continue;
        } else if (fold.slot) {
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
    return true;
  }
  function batch(node: PNode | null, first: number, end: number, block?: Float64Array[]) {
    meter.guard();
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
    dynamic.textBytes = 0;
    if (integers && node?.packed && first < end) {
      const stage = stages[0]!;
      const n = integers.batch(node, node.packed, first, end, stage.pass, meter, replaceExact);
      if (n < 0 || !addDecimalWork(dynamic)) return false;
      meter.paths?.record(keys.length ? "group/packed" : "aggregate/typed", end - first, 0);
      const scan = BigInt(end - first) * COSTS.storageRowRead;
      const filter = integers.filterCost ?? dynamic.units + BigInt(end - first) * stage.testCost;
      kept += n;
      const output = BigInt(n) * stage.emitCost + (integers.cases?.cost ?? 0n);
      meter.charge(
        scan +
          filter +
          output +
          BigInt(n) * unit +
          BigInt(integers.decimalWork) * COSTS.decimalWork,
      );
      if (costs) {
        costs.scan += scan;
        costs.stages[0]!.input += end - first;
        costs.stages[0]!.kept += n;
        costs.stages[0]!.emitted += n;
        costs.stages[0]!.filter += filter;
        costs.stages[0]!.output += output;
      }
      return true;
    }
    const units = { pages: 0, decompress: 0 };
    const step = first <= end ? 1 : -1;
    const count = selected(node, first, end, block);
    if (count >= 0) {
      // A bare reader can use the sealed block directly. Bind the
      // per-column row readers only if the ordered loop is needed.
      if (!foldWindow(count, window!.values ?? block!)) return false;
      if (view) {
        if (view.fault.error) {
          meter.charge(
            inputCost(view.counts) + BigInt(count) * unit + dynamic.units + view.fault.units,
          );
          throw view.fault.error;
        }
        for (const [i, stage] of view.stages.entries()) {
          const filter = BigInt(stage.cost[view.counts[i]!]!);
          dynamic.units += filter;
          if (costs) costs.stages[i]!.filter += filter;
        }
        dynamic.units += view.stages.at(-1)!.emitCost * BigInt(count);
        view.release();
      }
      scanned = end - first;
      tested = window!.counts[stages.length]!;
      folded = count;
      first = end;
    } else if (ordered || payloads) return false;
    else if (block && input) {
      for (let c = 0; c < block.length; c++) if (input[c]) input[c] = block[c]!;
    }
    next: for (let i = first; i !== end; i += step) {
      if (done && !data) break;
      scanned++;
      if (variable && (checkUnits || !node!.packed))
        base!.store.laneScanUnits(node!, i, mask, units);
      const size = eager ? rowBytesMasked(node!.vals[i]!, mask) : 0;
      eagerInput += size;
      for (let c = 0; c < reads.length; c++) if (!reads[c]!.read(node!, i)) return false;
      for (let c = 0; c < floats.length; c++) {
        const f = floats[c]!;
        f.word.value = f.missing?.[i] ? null : f.values[i]!;
      }
      let j = i;
      let index = 0;
      for (const s of stages) {
        const charge = costs?.stages[index++];
        s.tested++;
        if (s.pass) {
          const start = charge ? dynamicUnits(dynamic) : 0n;
          const pass = s.pass(node, j);
          if (charge) charge.filter += dynamicUnits(dynamic) - start;
          if (pass === null) return false;
          if (!pass) continue next;
        }
        s.matches++;
        if (charge) charge.kept++;
        if (s.skip > 0) {
          s.skip--;
          continue next;
        }
        if (s.left === 0) continue next;
        if (--s.left === 0) done = true;
        const start = charge ? dynamicUnits(dynamic) : 0n;
        if (!projectSlots(s, node, j)) return false;
        if (charge) charge.output += dynamicUnits(dynamic) - start;
        s.emitted++;
        j = 0;
      }
      tested++;
      if (pass) {
        const start = costs ? dynamicUnits(dynamic) : 0n;
        const accepted = pass(node, j);
        if (costs) costs.stages[producers.length]!.filter += dynamicUnits(dynamic) - start;
        if (accepted === null) return false;
        if (!accepted) continue;
      }
      const at = groups.probe(j) ?? create();
      hashBytes += groups.hashUnits;
      // On a fixed-width owned reader the only variable payloads are
      // computed keys. Decoration holds every survivor, including duplicates.
      if (data) decoratedPayload += groups.payload;
      if (at < 0) return false;
      folded++;
      survivors += size;
      if (!(numericSlots ?? foldSlots)(values, j, at)) return false;
      if (stateChanged && !trackState()) return false;
      if (work && !data && held > work) return false;
    }
    kept += folded;
    meter.paths?.record(
      keys.length ? "group/typed" : "aggregate/typed",
      range ? folded : scanned,
      0,
    );
    if (!addDecimalWork(dynamic)) return false;
    let pending = dynamic.units + BigInt(folded) * unit + BigInt(tested) * testCost;
    pending += BigInt(scanned) * scanUnit;
    if (variable)
      pending +=
        BigInt(units.pages) * COSTS.pageRead + BigInt(units.decompress) * COSTS.valueDecompress;
    if (hashBytes) pending += BigInt(hashBytes) * COSTS.hashKey;
    if (eager && !admit(Math.max(eagerInput, survivors + groups.size * entry + groups.retained)))
      return false;
    for (const s of stages) {
      pending += BigInt(s.tested) * s.testCost + BigInt(s.emitted - s.previous) * s.emitCost;
    }
    if (data && !resident(data)) return false;
    meter.charge(pending);
    if (costs) {
      costs.scan += BigInt(scanned) * scanUnit;
      if (variable)
        costs.scan +=
          BigInt(units.pages) * COSTS.pageRead + BigInt(units.decompress) * COSTS.valueDecompress;
      for (const [i, s] of stages.entries()) {
        costs.stages[i]!.input += s.tested;
        costs.stages[i]!.emitted += s.emitted - s.previous;
        costs.stages[i]!.filter += BigInt(s.tested) * s.testCost;
        costs.stages[i]!.output += BigInt(s.emitted - s.previous) * s.emitCost;
      }
      if (!aggregate) {
        costs.stages[producers.length]!.input += tested;
        costs.stages[producers.length]!.kept += folded;
        costs.stages[producers.length]!.emitted += folded;
      }
      costs.stages[producers.length]!.filter += BigInt(tested) * testCost;
    }
    return true;
  }
  if (joined && view && ordered) {
    if (!(yield* joined.open())) return null;
    joined.release();
    const bytes = joined.payload;
    original = joined.length * width + bytes;
    // A direct join supplies only survivors. Its admission already
    // counted every body at the correct match multiplicity.
    if (payloads && plan === joined.plan) payloads.bytes.filtered = bytes;
    if (!admit(original) || !canDispatch(joined.length)) return null;
    if (!keys.length && create() < 0) return null;
    if (!joined.length) meter.paths?.record(keys.length ? "group/typed" : "aggregate/typed", 0, 0);
    while (visits < joined.length) {
      const count = Math.min(INTEGER_BATCH, joined.length - visits);
      if (shouldCooperate(count)) yield COOPERATE;
      joined.gather(view.source.columns, visits, count);
      visits += count;
      if (!batch(null, 0, count)) return null;
    }
  } else if (range && view && "store" in source) {
    meter.charge(range.pageCost);
    meter.guard();
    if (costs) costs.scan = range.pageCost;
    if (!keys.length && create() < 0) return null;
    const upper = Number(source.store.count() ?? -1n);
    const ok = yield* range.scan(view.source, (n, last) => {
      if (!visits && !canDispatch(last ? n : upper)) return false;
      visits += n;
      original = visits * width;
      return admit(original) && (!n || batch(null, 0, n));
    });
    if (!ok || !resident(null)) return null;
  } else if ("store" in source) {
    const store = source.store;
    const bound = source.bound ?? unboundedBound();
    const units = direct
      ? { pages: store.overlapNodeCount(bound), slabs: 0 }
      : yield* store.overlapScanUnitsSteps(bound, mask);
    // Leave deferred validation and I/O at their normal evaluation point.
    // Decline before dispatching any host work.
    if (
      (view || demand?.stages.length) &&
      (units.slabs || units.pages !== store.overlapNodeCount(bound))
    )
      return null;
    meter.charge(
      COSTS.pageRead * BigInt(units.pages) +
        COSTS.valueDecompress * BigInt(units.slabs) +
        COSTS.indexFetch * BigInt(store.pointFetches(bound)),
    );
    if (costs) costs.scan = meter.accrued;
    if (ordered?.callbacks && !canDispatch(Number(store.count() ?? -1n))) return null;
    if (!keys.length && create() < 0) return null;
    // Derived key slots can borrow the same page as their inputs.
    // Drop every view before advancing the cursor.
    const borrowed = Array.from(new Set([...reads, ...text]));
    const reverse = direct ? false : leaf.phys.pkReverse;
    const cursor = store.scanRowsStepsIter(bound, reverse);
    let prefix = 0;
    yield* cursor.foldPrefixSteps(INTEGER_BATCH, (node, first, end) => {
      // A leaf window can cross a scan-wide checkpoint. Settle its prefix
      // before evaluating any expression on the next row (cost.md §6.1).
      const size = Math.abs(end - first);
      const room = INTEGER_BATCH - prefix;
      prefix = (prefix + size) % INTEGER_BATCH;
      const mid = size <= room ? end : first + (reverse ? -room : room);
      declined = !batch(node, first, mid);
      if (!declined && !done && mid !== end) declined = !batch(node, mid, end);
      inputs.release();
      for (const lane of borrowed) lane?.release();
      return !declined && !done;
    });
    if (declined) return null;
  } else if (data && input) {
    const scan = COSTS.cteScanRow * BigInt(data.length);
    if (!admit(original)) return null;
    meter.charge(scan);
    if (costs) costs.scan = scan;
    if (ordered && !canDispatch(data.length)) return null;
    if (!keys.length && create() < 0) return null;
    if (!data.length) meter.paths?.record(keys.length ? "group/typed" : "aggregate/typed", 0, 0);
    for (const [b, block] of data.blocks.entries()) {
      const n = block[0]!.length;
      if (shouldCooperate(n)) yield COOPERATE;
      for (const f of floats) {
        f.values = block[f.c]!;
        f.missing = f.lane.missing[b];
      }
      try {
        if (!batch(null, 0, n, block)) return null;
      } catch (error) {
        if (!ordered || executionStopped(error)) throw error;
        // An ordinary materialized reference finishes its input before
        // aggregation. On an operand error, account for that same input,
        // including selections in unread blocks. canDispatch guaranteed
        // fixed, infallible producer windows and enough headroom. Never
        // dispatch a callback, probe a group or replay an earlier block.
        const stage = stages[0];
        if (!stage && !pass && !view?.stages.at(-1)?.filter) kept = data.length;
        else {
          kept += window!.counts.at(-1)!;
          for (let i = b + 1; i < data.blocks.length; i++) {
            const next = data.blocks[i]!;
            const size = next[0]!.length;
            if (shouldCooperate(size)) yield COOPERATE;
            meter.guard();
            kept += window!.run(undefined, next, 0, size, meter);
            meter.charge(inputCost(window!.counts));
            if (stage) {
              stage.matches += window!.counts[1]!;
              stage.emitted += window!.counts[1]!;
            }
          }
        }
        // If a pure attempt cannot admit the input through the fault,
        // let the spill-capable reader decide which error comes first.
        if (!resident(data) && !ordered.callbacks) return null;
        throw error;
      }
    }
  }
  cancellationCheckpoint();
  if (plan.groupKeys.length) meter.charge(BigInt(groups.size) * COSTS.stateEntry);
  let result: GroupOutput;
  try {
    result = ordered
      ? yield* finalizeLaneGroups(
          ordered.states,
          keys.length + plan.aggSpecs.length,
          null,
          groups.columns(),
        )
      : yield* finalizeGroups(groups.size, groups.columns(), folds);
  } catch (e) {
    // Resident admission includes the complete output. On a numeric trap,
    // let the ordered reader admit just the prefix before the failing group.
    // The caller restores only this fold, keeping the CTE's sealed blocks.
    if (!ordered?.callbacks && e instanceof EngineError && e.state === "numeric_value_out_of_range")
      return null;
    throw e;
  }
  if (blocking && !resident(data, groupBytes(result))) return null;
  meter.releaseQuery(held);
  if (eager) {
    const overlap = survivors + groupBytes(result);
    if (!meter.query.tryReserve(overlap)) return null;
    meter.releaseQuery(overlap);
  }
  return result;
}
