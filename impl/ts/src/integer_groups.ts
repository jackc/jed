// A direct integer GROUP BY resolves keys once per batch. GroupIndex owns
// the SQL keys and ordinals. The cache below is only a hint for repeat keys.
import type { ColType } from "./catalog.ts";
import { bindSelection, decodeWindow } from "./integer_selection.ts";
import type { Meter } from "./cost.ts";
import type { SelectPlan, RExpr } from "./executor.ts";
import { narrowSlot } from "./format.ts";
import { INTEGER_BATCH, NULL_INTEGER, type IntegerInputs, integerOp } from "./integer_pipeline.ts";
import type { GroupKey } from "./group_output.ts";
import type { PNode, PackedLeaf } from "./pmap.ts";
import type { GroupFold } from "./typed_chain.ts";
import type { GroupIndex } from "./typed_group_keys.ts";
import { isInteger } from "./types.ts";

type Fold = Extract<GroupFold, { kind: "integer" }>;
type Input = {
  col: number;
  count?: Fold;
  sumInt?: Fold;
  min?: Fold;
  max?: Fold;
  saved?: Float64Array;
};
type Predicate = (node: PNode, i: number) => boolean | null;

type Key = Extract<GroupKey, { kind: "integer" }>;
type Pair = { col: number; slot: Float64Array; keys: Key; values: Float64Array };
const MAX_EXACT_WINDOWS = 64;
type Exact = {
  fold: Extract<GroupFold, { kind: "numeric" }>;
  input: IntegerSeries;
  values: Float64Array;
};
type Apply = (x: number, y: number) => number;
type Atom = { col: number } | { literal: number };
type IntegerSeries = { first: Atom; steps: { apply: Apply; right: Atom }[]; cost: bigint };

function series(expr: RExpr, types: ColType[]): IntegerSeries | null {
  function atom(e: RExpr): Atom | null {
    if (e.kind === "constInt") {
      const literal = Number(e.value);
      return Number.isSafeInteger(literal) ? { literal } : null;
    }
    if (e.kind !== "column") return null;
    const t = types[e.index];
    return t?.kind === "scalar" && !t.host && !t.fixedDec && isInteger(t.scalar)
      ? { col: e.index }
      : null;
  }
  const steps: IntegerSeries["steps"] = [];
  let cost = 0n;
  while (expr.kind === "arith") {
    const p = integerOp(expr);
    const right = atom(expr.rhs);
    if (!p?.apply || !right) return null;
    steps.push({ apply: p.apply, right });
    cost += p.cost;
    expr = expr.lhs;
  }
  const first = atom(expr);
  return first && { first, steps: steps.reverse(), cost };
}

// Leaves with mutable row slots and packed leaves share the checked
// arithmetic program. Overflow declines to the ordered SQL evaluator.
export function bindIntegerSeries(expr: RExpr, inputs: IntegerInputs) {
  const program = series(expr, inputs.types);
  if (!program) return null;
  const read = (atom: Atom) => ("col" in atom ? inputs.column(atom.col) : () => atom.literal);
  const start = read(program.first);
  const steps = program.steps.map((s) => ({ apply: s.apply, read: read(s.right) }));
  return {
    cost: program.cost,
    read: (node: PNode, i: number) => {
      let x = start(node, i);
      for (const step of steps) {
        if (x === NULL_INTEGER || Number.isNaN(x)) break;
        x = step.apply(x, step.read(node, i));
      }
      return x;
    },
  };
}

function load(
  packed: PackedLeaf,
  input: Atom,
  first: number,
  end: number,
  values: Float64Array,
  meter: Meter,
) {
  if ("col" in input) return decodeWindow(packed, input.col, first, end, values, meter);
  values.fill(input.literal, 0, end - first);
  return true;
}

class IntegerGroups {
  private readonly decoded = new Float64Array(INTEGER_BATCH);
  readonly recent = new Uint32Array(4096);
  readonly rows = new Uint8Array(INTEGER_BATCH);
  readonly ids = new Uint32Array(INTEGER_BATCH);
  readonly inputs: Input[] = [];
  star?: Fold;
  pair?: Pair;
  readonly exact: Exact[] = [];
  decimalWork = 0;
  private readonly scratch = new Float64Array(INTEGER_BATCH);
  filter: ReturnType<typeof bindSelection> = null;
  filterCost: bigint | null = null;

  private readonly key: number;
  private readonly keys: Extract<GroupKey, { kind: "integer" }>;
  private readonly slot: Float64Array;
  private readonly groups: GroupIndex;
  private readonly create: () => number;

  constructor(
    key: number,
    keys: Extract<GroupKey, { kind: "integer" }>,
    slot: Float64Array,
    groups: GroupIndex,
    create: () => number,
  ) {
    this.key = key;
    this.keys = keys;
    this.slot = slot;
    this.groups = groups;
    this.create = create;
  }

  batch(
    node: PNode,
    packed: PackedLeaf,
    first: number,
    end: number,
    pass: Predicate | null,
    meter: Meter,
    replace: (delta: number) => boolean,
  ) {
    const { key, keys, slot, groups, recent, ids } = this;
    const region = packed.narrowRegion(key);
    this.filterCost = null;
    let kept = this.filter ? this.filter.select(packed, first, end, meter) : -1;
    const cached = kept >= 0 ? this.filter : null;
    const rows = cached?.rows ?? this.rows;
    if (cached) this.filterCost = cached.cost;
    if (!cached) {
      kept = 0;
      for (let i = first; i < end; i++) {
        if (pass) {
          const ok = pass(node, i);
          if (ok === null) return -1;
          if (!ok) continue;
        }
        rows[kept++] = i - first;
      }
    }
    const dense = kept * 2 >= end - first;
    const pair = this.pair;
    if (pair && !decodeWindow(packed, pair.col, first, end, pair.values, meter)) return -1;
    this.decimalWork = 0;
    for (const { fold, input, values } of this.exact) {
      if (!fold.first) continue;
      const saved = "col" in input.first && cached?.inputs.get(input.first.col);
      if (saved) values.set(saved);
      else if (!load(packed, input.first, first, end, values, meter)) return -1;
      for (const step of input.steps) {
        if (!load(packed, step.right, first, end, this.scratch, meter)) return -1;
        for (let j = 0; j < kept; j++) {
          const r = rows[j]!;
          if (values[r] === NULL_INTEGER) continue;
          const x = step.apply(values[r]!, this.scratch[r]!);
          if (Number.isNaN(x)) return -1;
          values[r] = x;
        }
      }
    }
    const keyBatch =
      cached?.inputs.get(key) ??
      (dense && decodeWindow(packed, key, first, end, this.decoded, meter) ? this.decoded : null);
    for (let j = 0; j < kept; j++) {
      const i = first + rows[j]!;
      const x = keyBatch
        ? keyBatch[rows[j]!]!
        : region
          ? narrowSlot(region, packed.payload, i)
          : packed.numSlot(i, key);
      if (Number.isNaN(x)) return -1;
      // Mix high bits for strided keys. Infinity (NULL) is distinct
      // from every integer, including zero, even on a cache collision.
      const y = pair ? pair.values[rows[j]!]! : 0;
      const bucket = pair
        ? (Math.imul(x, 257) ^ y) & 4095
        : (x ^ (Math.imul((x + 2048) >> 12, 0x9e3779b1) >>> 4)) & 4095;
      let id = recent[bucket]! - 1;
      if (id < 0 || keys.values[id] !== x || (pair && pair.keys.values[id] !== y)) {
        if (pair) pair.slot[0] = y;
        slot[0] = x;
        id = groups.probe(0) ?? this.create();
        if (id < 0) return -1;
        recent[bucket] = id + 1;
      }
      ids[j] = id;
      for (let k = 0; k < this.exact.length; k++) {
        const { fold, values } = this.exact[k]!;
        const v = values[rows[j]!]!;
        if (v === NULL_INTEGER) continue;
        const t = fold.totals;
        if (fold.first && !t.addInteger(id, v)) return -1;
        this.decimalWork += t.work;
        if (t.change && !replace(t.change)) return -1;
      }
    }
    // All necessary groups are admitted. The output columns can no
    // longer move during this batch, so borrow each typed array once.
    if (this.star) {
      const values = this.star.values;
      for (let j = 0; j < kept; j++) values[ids[j]!]!++;
    }
    for (const input of this.inputs) {
      const c = input.col;
      let saved = cached?.inputs.get(c) ?? input.saved;
      const run = saved ? null : packed.narrowRegion(c);
      if (!saved && c !== key && dense && decodeWindow(packed, c, first, end, this.decoded, meter))
        saved = this.decoded;
      const count = input.count?.values;
      const sum = input.sumInt?.values;
      const lo = input.min?.values;
      const hi = input.max?.values;
      for (let j = 0; j < kept; j++) {
        const id = ids[j]!;
        const i = first + rows[j]!;
        const x =
          c === key
            ? keys.values[id]!
            : saved
              ? saved[rows[j]!]!
              : run
                ? narrowSlot(run, packed.payload, i)
                : packed.numSlot(i, c);
        if (Number.isNaN(x)) return -1;
        if (x === NULL_INTEGER) continue;
        if (count) count[id]!++;
        if (sum) {
          const prev = sum[id]!;
          const next = prev === NULL_INTEGER ? x : prev + x;
          if (!Number.isSafeInteger(next)) return -1;
          sum[id] = next;
        }
        if (lo && x < lo[id]!) lo[id] = x;
        if (hi && (hi[id] === NULL_INTEGER || x > hi[id]!)) hi[id] = x;
      }
    }
    return kept;
  }
}

export function bindIntegerGroups(
  plan: SelectPlan,
  types: ColType[],
  groups: GroupIndex,
  folds: GroupFold[],
  slots: (Float64Array | undefined)[],
  create: () => number,
) {
  const slot = slots[0];
  if (plan.groupKeys.length < 1 || plan.groupKeys.length > 2 || plan.groupExprs.length || !slot)
    return null;
  const keys = groups.columns()[0];
  if (keys?.kind !== "integer") return null;
  const integer = (col: number) => {
    const t = types[col];
    return t?.kind === "scalar" && !t.host && !t.fixedDec && isInteger(t.scalar);
  };
  const key = plan.groupKeys[0]!;
  if (!integer(key)) return null;
  const result = new IntegerGroups(key, keys, slot, groups, create);
  if (plan.groupKeys.length === 2) {
    const col = plan.groupKeys[1]!,
      keys = groups.columns()[1],
      slot = slots[1];
    if (!integer(col) || keys?.kind !== "integer" || !slot) return null;
    result.pair = { col, keys, slot, values: new Float64Array(INTEGER_BATCH) };
  }
  let windows = 0;
  for (let i = 0; i < folds.length; i++) {
    const f = folds[i]!;
    if (f.kind === "numeric") {
      const operand = plan.aggSpecs[i]!.operand;
      if (!operand) return null;
      const input = series(operand, types);
      if (!input) return null;
      // Wide SELECTs keep the typed row loop. Only distinct operands
      // need another window of scratch space.
      if (f.first && ++windows > MAX_EXACT_WINDOWS) return null;
      const values = f.first
        ? new Float64Array(INTEGER_BATCH)
        : result.exact.find((t) => t.fold.totals === f.totals)?.values;
      if (!values) return null;
      result.exact.push({ fold: f, input, values });
      continue;
    }
    if (f.kind !== "integer") return null;
    if (f.op === "countStar") {
      if (result.star) return null;
      result.star = f;
      continue;
    }
    const operand = plan.aggSpecs[i]!.operand;
    if (operand?.kind !== "column" || !integer(operand.index)) return null;
    let input = result.inputs.find((t) => t.col === operand.index);
    if (!input) {
      input = { col: operand.index };
      result.inputs.push(input);
    }
    if (input[f.op]) return null;
    input[f.op] = f;
  }
  for (const input of result.inputs) {
    input.saved = result.exact.find(
      ({ input: s }) => !s.steps.length && "col" in s.first && s.first.col === input.col,
    )?.values;
  }
  result.filter = bindSelection(plan.filter, types, []);
  return result;
}
