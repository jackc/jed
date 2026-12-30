// A direct integer-key GROUP BY resolves keys once per batch. GroupIndex owns
// the SQL keys and ordinals. The cache below is only a hint for repeat keys.
import type { ColType } from "./catalog.ts";
import { bindSelection, decodeWindow, selectedWindow } from "./integer_selection.ts";
import type { Meter } from "./cost.ts";
import { EngineError } from "./errors.ts";
import type { FloatBind } from "./pipeline_float.ts";
import type { SelectPlan, RExpr } from "./executor.ts";
import { narrowSlot } from "./format.ts";
import {
  INTEGER_BATCH,
  NULL_INTEGER,
  type IntegerInputs,
  integerCase,
  integerColumn,
  integerConstant,
  integerOp,
} from "./integer_pipeline.ts";
import type { GroupKey } from "./group_output.ts";
import type { PNode, PackedLeaf } from "./pmap.ts";
import type { BatchWork, GroupFold } from "./typed_chain.ts";
import type { GroupIndex } from "./typed_group_keys.ts";
import { intEntryValue } from "./host_type.ts";
import { intValue, nullValue, type Value } from "./value.ts";
import { maxOf, minOf } from "./types.ts";

type Fold = Extract<GroupFold, { kind: "integer" }>;
type FloatFold = Extract<GroupFold, { kind: "float" }>;
type Slots = (Float64Array | undefined)[];
type Input = {
  col: number;
  count?: Fold;
  sumInt?: Fold;
  min?: Fold;
  max?: Fold;
  saved?: Float64Array;
};
// A single input can feed several reductions. Repeated aggregates in
// HAVING and ORDER BY still own separate state and retain their charges.
function addInput(inputs: Input[], col: number, fold: Fold, op: Exclude<Fold["op"], "countStar">) {
  let input = inputs.find((t) => t.col === col && !t[op]);
  if (!input) {
    input = { col };
    inputs.push(input);
  }
  input[op] = fold;
}

function accumulate(
  x: number,
  id: number,
  count?: Float64Array,
  sum?: Float64Array,
  lo?: Float64Array,
  hi?: Float64Array,
) {
  if (x === NULL_INTEGER) return true;
  if (count) count[id]!++;
  if (sum) {
    const prev = sum[id]!;
    const next = prev === NULL_INTEGER ? x : prev + x;
    if (!Number.isSafeInteger(next)) return false;
    sum[id] = next;
  }
  if (lo && x < lo[id]!) lo[id] = x;
  if (hi && (hi[id] === NULL_INTEGER || x > hi[id]!)) hi[id] = x;
  return true;
}

// Bind numeric readers once. Slot arrays change as CTE blocks
// advance and output arrays grow, so only retain the slot and fold indices.
export function bindNumericSlots(
  folds: GroupFold[],
  work: BatchWork,
  replace?: (delta: number) => boolean,
) {
  const inputs: Input[] = [];
  const stars: Fold[] = [];
  const floats: FloatFold[] = [];
  const exact: { col: number; fold: Extract<GroupFold, { kind: "numeric" }>; uses: number }[] = [];
  for (const f of folds) {
    if (f.kind === "float") {
      if (f.first) floats.push(f);
      continue;
    }
    if (f.kind === "numeric" && typeof f.input === "number") {
      // Adjacent uses of one exact transition owe the same change. Keep
      // distinct inputs in order, as another total can shrink on this row.
      const prev = exact.at(-1);
      if (prev?.col === f.input) prev.uses++;
      else exact.push({ col: f.input, fold: f, uses: 1 });
      continue;
    }
    if (f.kind !== "integer" || f.word || f.lane || f.slot) return null;
    if (f.op === "countStar") stars.push(f);
    else addInput(inputs, f.c, f, f.op);
  }
  return (slots: Slots, row: number, id: number) => {
    for (let i = 0; i < exact.length; i++) {
      const c = exact[i]!;
      const x = slots[c.col]![row]!;
      if (x === NULL_INTEGER) continue;
      const t = c.fold.totals;
      if (c.fold.first && !t.addInteger(id, x)) return false;
      work.decimal += t.work * c.uses;
      if (replace && t.change && !replace(t.change * c.uses)) return false;
    }
    for (let i = 0; i < stars.length; i++) stars[i]!.values[id]!++;
    for (let i = 0; i < floats.length; i++) {
      const f = floats[i]!;
      const x = f.word.value;
      if (x !== null) f.totals.add(id, x);
    }
    for (let i = 0; i < inputs.length; i++) {
      const c = inputs[i]!;
      if (
        !accumulate(
          slots[c.col]![row]!,
          id,
          c.count?.values,
          c.sumInt?.values,
          c.min?.values,
          c.max?.values,
        )
      )
        return false;
    }
    return true;
  };
}

// Mix high bits for strided keys. Always verify both stored values,
// including the NULL sentinel, before accepting a cached ordinal.
function bucket(x: number, y?: number) {
  return y === undefined
    ? (x ^ (Math.imul((x + 2048) >> 12, 0x9e3779b1) >>> 4)) & 4095
    : (Math.imul(x, 257) ^ y) & 4095;
}

export function bindIntegerProbe(groups: GroupIndex, keys: number[], create: () => number) {
  if (!keys.length) return () => 0;
  if (keys.length > 2) return (slots: Slots, row: number) => groups.probe(row, slots) ?? create();
  const columns = groups.columns();
  const first = columns[0]!;
  const second = columns[1];
  if (first.kind !== "integer" || (second && second.kind !== "integer")) return null;
  const recent = new Uint32Array(4096);
  return (slots: Slots, row: number) => {
    const x = slots[keys[0]!]![row]!;
    const y = second ? slots[keys[1]!]![row]! : undefined;
    const b = bucket(x, y);
    let id = recent[b]! - 1;
    if (id < 0 || first.values[id] !== x || (second && second.values[id] !== y)) {
      id = groups.probe(row, slots) ?? create();
      recent[b] = id + 1;
    }
    return id;
  };
}

// A direct ordered reduction shares its resident map with the ordinary
// reader and spill handover. Bind the keys exactly like operand columns.
// On a cache miss, probe that same map with the full, nominally typed
// tuple. A hit verifies every component, including wide integers and NULL.
export function bindTupleProbe(
  keys: number[],
  types: ColType[],
  column: (c: number) => (j: number) => number | bigint | null,
  keyAt: (id: number) => Value[],
  lookup: (values: Value[]) => number,
) {
  const reads = keys.map(column);
  const values: (bigint | number | null)[] = [];
  const recent = new Uint32Array(4096);
  return (j: number) => {
    let hash = 0;
    for (let i = 0; i < reads.length; i++) {
      const x = reads[i]!(j);
      values[i] = x;
      hash = Math.imul(hash, 257) ^ Number(x);
    }
    const b = hash & (recent.length - 1);
    const id = recent[b]! - 1;
    if (id >= 0) {
      const tuple = keyAt(id);
      let i = 0;
      for (; i < tuple.length; i++) {
        const v = tuple[i]!;
        const x = values[i];
        if (v.kind === "null") {
          if (x !== null) break;
        } else if (v.kind !== "int" && v.kind !== "host") break;
        else if (typeof x === "number" ? Number(v.int) !== x : v.int !== x) break;
      }
      if (i === tuple.length) return id;
    }
    const found = lookup(
      values.map((x, i) => {
        if (x === null) return nullValue();
        const t = types[keys[i]!]!;
        return t.kind === "scalar" && t.host
          ? intEntryValue(t.host, BigInt(x))
          : intValue(BigInt(x));
      }),
    );
    recent[b] = found + 1;
    return found;
  };
}

type Predicate = (node: PNode, i: number) => boolean | null;

type KeyPart = {
  col: number;
  slot: Float64Array;
  keys: Extract<GroupKey, { kind: "integer" }>;
  values: Float64Array;
  bucket?: (source: Float64Array, rows: Uint8Array, kept: number) => Float64Array | null;
};
// At most two keys, each with a condition and two simple results. Each
// distinct column gets one window, also available to the aggregate fold.
class CaseInputs {
  readonly types: ColType[];
  readonly sources = new Map<number, { col: number; values: Float64Array }>();
  cost = 0n;

  constructor(types: ColType[]) {
    this.types = types;
  }

  column(col: number) {
    let source = this.sources.get(col);
    if (!source) {
      source = { col, values: new Float64Array(INTEGER_BATCH) };
      this.sources.set(col, source);
    }
    return (_node: PNode | null, r: number) => source.values[r]!;
  }

  bind(expr: RExpr) {
    const branch = integerCase(expr, this);
    if (!branch) return null;
    const { test, yes, no } = branch;
    const projected = new Float64Array(INTEGER_BATCH);
    const bucket: KeyPart["bucket"] = (source, rows, kept) => {
      let matches = 0;
      for (let j = 0; j < kept; j++) {
        const r = rows[j]!;
        const hit = test.test(source[r]!);
        if (hit) matches++;
        const v = (hit ? yes : no).read(null, r);
        if (Number.isNaN(v)) return null;
        projected[r] = v;
      }
      // CASE and its comparison are already in the stage's fixed cost.
      this.cost += BigInt(matches) * yes.cost + BigInt(kept - matches) * no.cost;
      return projected;
    };
    return { col: test.lhs.index, bucket };
  }
}
const MAX_EXACT_WINDOWS = 64;
type Exact = {
  fold: Extract<GroupFold, { kind: "numeric" }>;
  input: IntegerSeries;
  values: Float64Array;
};
type Apply = (x: number, y: number) => number;
type Atom = { col: number } | { literal: number };
type IntegerSeries = {
  first: Atom;
  steps: { apply: Apply; right: Atom; wideAdd: boolean }[];
  cost: bigint;
};

function series(
  expr: RExpr,
  types: ColType[],
  slots?: (Float64Array | undefined)[],
): IntegerSeries | null {
  function atom(e: RExpr): Atom | null {
    if (e.kind !== "column") {
      const literal = integerConstant(e);
      return literal === null ? null : { literal };
    }
    if (slots) return slots[e.index] ? { col: e.index } : null;
    return integerColumn(types[e.index]) ? { col: e.index } : null;
  }
  const steps: IntegerSeries["steps"] = [];
  let cost = 0n;
  while (expr.kind === "arith") {
    const p = integerOp(expr);
    const right = atom(expr.rhs);
    if (!p?.apply || !right) return null;
    const wideAdd =
      expr.op === "add" &&
      Number(minOf(expr.result)) <= Number.MIN_SAFE_INTEGER &&
      Number(maxOf(expr.result)) >= Number.MAX_SAFE_INTEGER;
    steps.push({ apply: p.apply, right, wideAdd });
    cost += p.cost;
    expr = expr.lhs;
  }
  const first = atom(expr);
  return first && { first, steps: steps.reverse(), cost };
}

// Leaf inputs and projected integer slots share the checked arithmetic
// program. The reader of a CTE switches its slot to each block in turn.
export function bindIntegerSeries(
  expr: RExpr,
  inputs: IntegerInputs,
  slots?: (Float64Array | undefined)[],
) {
  const program = series(expr, inputs.types, slots);
  if (!program) return null;
  const read = (atom: Atom) => {
    if ("literal" in atom) return () => atom.literal;
    return slots ? (_: PNode | null, i: number) => slots[atom.col]![i]! : inputs.column(atom.col);
  };
  const start = read(program.first);
  const steps = program.steps.map((s) => ({ apply: s.apply, read: read(s.right) }));
  return {
    cost: program.cost,
    read: (node: PNode | null, i: number) => {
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
  readonly recent: Uint32Array;
  readonly rows = new Uint8Array(INTEGER_BATCH);
  readonly ids = new Uint32Array(INTEGER_BATCH);
  readonly inputs: Input[] = [];
  readonly floats: { bind: FloatBind; totals: FloatFold["totals"]; values?: (number | null)[] }[] =
    [];
  readonly stars: Fold[] = [];
  pair?: KeyPart;
  cases?: CaseInputs;
  readonly exact: Exact[] = [];
  decimalWork = 0;
  private readonly scratch = new Float64Array(INTEGER_BATCH);
  filter: ReturnType<typeof bindSelection> = null;
  filterCost: bigint | null = null;

  private readonly key: KeyPart | null;
  private readonly groups: GroupIndex;
  private readonly create: () => number;

  constructor(key: KeyPart | null, groups: GroupIndex, create: () => number) {
    this.key = key;
    this.recent = new Uint32Array(key ? 4096 : 0);
    this.groups = groups;
    this.create = create;
  }

  // The selected window may already hold a key column. Otherwise selectedWindow
  // filled its own scratch, once even when both parts use the same column.
  private keyValues(c: number) {
    if (c === this.key?.col) return this.key.values;
    if (c === this.pair?.col) return this.pair.values;
    return this.cases?.sources.get(c)?.values;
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
    const { key, pair, groups, recent, ids } = this;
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
    this.decimalWork = 0;
    if (this.cases) this.cases.cost = 0n;
    if (!kept) return 0;
    // Check every selected expression before mutating any state. An
    // arithmetic fault leaves error ordering to the ordinary consumer.
    for (const { bind, values } of this.floats) {
      if (!values) continue;
      const read = bind(packed);
      if (!read) return -1;
      try {
        for (let j = 0; j < kept; j++) values[j] = read(first + rows[j]!);
      } catch (error) {
        if (error instanceof EngineError) return -1;
        throw error;
      }
    }
    if (!key) return this.foldFloats(packed, first, rows, kept);
    const { keys, slot } = key;
    const dense = kept * 2 >= end - first;
    const left =
      cached?.inputs.get(key.col) ?? selectedWindow(key, packed, first, end, rows, kept, meter);
    if (!left) return -1;
    const right =
      pair &&
      (pair.col === key.col
        ? left
        : (cached?.inputs.get(pair.col) ??
          selectedWindow(pair, packed, first, end, rows, kept, meter)));
    if (pair && !right) return -1;
    if (this.cases) {
      for (const src of this.cases.sources.values()) {
        const saved =
          src.col === key.col ? left : src.col === pair?.col ? right : cached?.inputs.get(src.col);
        if (saved) src.values = saved;
        else if (!selectedWindow(src, packed, first, end, rows, kept, meter)) return -1;
      }
    }
    // Dispatch and check expressions once per window. Stored keys can go
    // straight to the same group lookup with no per-row arithmetic tests.
    const xs = key.bucket ? key.bucket(left, rows, kept) : left;
    const ys = pair?.bucket ? pair.bucket(right!, rows, kept) : right;
    if (!xs || (pair && !ys)) return -1;
    for (const { fold, input, values } of this.exact) {
      if (!fold.first) continue;
      const saved =
        "col" in input.first &&
        (cached?.inputs.get(input.first.col) ?? this.keyValues(input.first.col));
      if (saved) values.set(saved);
      else if (!load(packed, input.first, first, end, values, meter)) return -1;
      for (const step of input.steps) {
        const rhs =
          ("col" in step.right &&
            (cached?.inputs.get(step.right.col) ?? this.keyValues(step.right.col))) ||
          this.scratch;
        if (rhs === this.scratch && !load(packed, step.right, first, end, rhs, meter)) return -1;
        // The SQL result covers every exact JS integer. Adding a finite
        // slot to the NULL sentinel (+Infinity) preserves NULL. Decline
        // at the first inexact prefix, even if a later step could cancel it.
        if (step.wideAdd) {
          for (let j = 0; j < kept; j++) {
            const r = rows[j]!;
            const x = values[r]! + rhs[r]!;
            if (!Number.isSafeInteger(x) && x !== NULL_INTEGER) return -1;
            values[r] = x;
          }
          continue;
        }
        for (let j = 0; j < kept; j++) {
          const r = rows[j]!;
          if (values[r] === NULL_INTEGER) continue;
          const x = step.apply(values[r]!, rhs[r]!);
          if (Number.isNaN(x)) return -1;
          values[r] = x;
        }
      }
    }
    for (let j = 0; j < kept; j++) {
      const r = rows[j]!;
      const x = xs[r]!;
      const y = ys ? ys[r]! : 0;
      const b = bucket(x, pair ? y : undefined);
      let id = recent[b]! - 1;
      if (id < 0 || keys.values[id] !== x || (pair && pair.keys.values[id] !== y)) {
        if (pair) pair.slot[0] = y;
        slot[0] = x;
        id = groups.probe(0) ?? this.create();
        if (id < 0) return -1;
        recent[b] = id + 1;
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
    // A repeated COUNT(*) (e.g. in HAVING) has its own output and charge.
    for (const star of this.stars) {
      const values = star.values;
      for (let j = 0; j < kept; j++) values[ids[j]!]!++;
    }
    if (this.floats.length && this.foldFloats(packed, first, rows, kept) < 0) return -1;
    for (const input of this.inputs) {
      const c = input.col;
      let saved = cached?.inputs.get(c) ?? this.keyValues(c) ?? input.saved;
      const run = saved ? null : packed.narrowRegion(c);
      if (!saved && dense && decodeWindow(packed, c, first, end, this.decoded, meter))
        saved = this.decoded;
      const count = input.count?.values;
      const sum = input.sumInt?.values;
      const lo = input.min?.values;
      const hi = input.max?.values;
      for (let j = 0; j < kept; j++) {
        const id = ids[j]!;
        const i = first + rows[j]!;
        const x = saved
          ? saved[rows[j]!]!
          : run
            ? narrowSlot(run, packed.payload, i)
            : packed.numSlot(i, c);
        if (Number.isNaN(x)) return -1;
        if (!accumulate(x, id, count, sum, lo, hi)) return -1;
      }
    }
    return kept;
  }

  // The ungrouped fold has one pre-admitted group and zero-filled
  // ordinals. In both cases the running totals retain scan order.
  private foldFloats(p: PackedLeaf, first: number, rows: Uint8Array, kept: number) {
    const ids = this.ids;
    for (const { bind, totals, values } of this.floats) {
      if (values) {
        for (let j = 0; j < kept; j++) {
          const x = values[j]!;
          if (x !== null) totals.add(ids[j]!, x);
        }
      } else {
        const read = bind(p);
        if (!read) return -1;
        for (let j = 0; j < kept; j++) {
          const x = read(first + rows[j]!);
          if (x !== null) totals.add(ids[j]!, x);
        }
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
  if (plan.groupKeys.length > 2) return null;
  if (!plan.groupKeys.length && !folds.every((f) => f.kind === "float")) return null;
  const integer = (col: number) => integerColumn(types[col]);
  const columns = groups.columns();
  let cases: CaseInputs | undefined;
  function bindKey(part: number): KeyPart | null {
    const keys = columns[part],
      slot = slots[part];
    if (keys?.kind !== "integer" || !slot) return null;
    let col = plan.groupKeys[part]!;
    let bucket: KeyPart["bucket"];
    if (col >= types.length) {
      const expr = plan.groupExprs[col - types.length];
      if (expr?.kind === "case") {
        cases ??= new CaseInputs(types);
        const part = cases.bind(expr);
        if (!part) return null;
        return { ...part, keys, slot, values: new Float64Array(INTEGER_BATCH) };
      }
      if (
        expr?.kind !== "arith" ||
        (expr.op !== "div" && expr.op !== "mod") ||
        expr.lhs.kind !== "column" ||
        expr.rhs.kind !== "constInt"
      )
        return null;
      const apply = integerOp(expr)?.apply;
      const divisor = Number(expr.rhs.value);
      if (!apply || !Number.isSafeInteger(divisor)) return null;
      const projected = new Float64Array(INTEGER_BATCH);
      bucket = (source, rows, kept) => {
        for (let j = 0; j < kept; j++) {
          const r = rows[j]!;
          const x = source[r]!;
          const v = x === NULL_INTEGER ? x : apply(x, divisor);
          if (Number.isNaN(v)) return null;
          projected[r] = v;
        }
        return projected;
      };
      col = expr.lhs.index;
    }
    return integer(col)
      ? { col, keys, slot, bucket, values: new Float64Array(INTEGER_BATCH) }
      : null;
  }
  const key = plan.groupKeys.length ? bindKey(0) : null;
  if (plan.groupKeys.length && !key) return null;
  const result = new IntegerGroups(key, groups, create);
  if (plan.groupKeys.length === 2) {
    const pair = bindKey(1);
    if (!pair) return null;
    result.pair = pair;
  }
  let windows = 0;
  for (let i = 0; i < folds.length; i++) {
    const f = folds[i]!;
    if (f.kind === "float") {
      const operand = plan.aggSpecs[i]!.operand;
      const bind = f.word.packed;
      if (!bind || !operand) return null;
      if (f.first) {
        const direct = operand.kind === "column";
        if (!direct && ++windows > MAX_EXACT_WINDOWS) return null;
        result.floats.push({
          bind,
          totals: f.totals,
          values: direct ? undefined : new Array(INTEGER_BATCH),
        });
      }
      continue;
    }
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
      result.stars.push(f);
      continue;
    }
    const operand = plan.aggSpecs[i]!.operand;
    if (operand?.kind !== "column" || !integer(operand.index)) return null;
    addInput(result.inputs, operand.index, f, f.op);
  }
  for (const input of result.inputs) {
    input.saved = result.exact.find(
      ({ input: s }) => !s.steps.length && "col" in s.first && s.first.col === input.col,
    )?.values;
  }
  result.cases = cases;
  result.filter = bindSelection(plan.filter, types, []);
  return result;
}
