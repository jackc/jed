// A bounded run of successive numeric projections. Keep positions relative
// to one source window. Bare columns forward their slot, even across a
// permutation, while arithmetic owns just its checked result window.
import type { ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { checkedIntegerArith, checkedIntegerNeg, operatorCost } from "./eval.ts";
import type { Value } from "./value.ts";
import type { RExpr } from "./executor.ts";
import {
  INTEGER_BATCH,
  NULL_INTEGER,
  integerColumn,
  integerConstant,
  integerOp,
  numberOp,
  integerPredicate,
} from "./integer_pipeline.ts";
import { decodeWindow, selectedWindow } from "./integer_selection.ts";
import { colAtNow, type PackedLeaf, type PNode } from "./pmap.ts";
import { COSTS } from "./costs.ts";
import { overflow } from "./store.ts";
import { inRange, isFloat, isInteger } from "./types.ts";

// A sealed reader advances the validity view along with the values.
// Packed input uses one reader-owned mask per requested float column.
export type FloatView = { width: "f32" | "f64"; missing?: Uint8Array };
type Slot = { values: Float64Array; first?: number; float?: FloatView };
export type ColumnProjection = {
  filter: RExpr | null;
  expressions: RExpr[];
  required?: boolean[];
  // Materialization can price a complete input window by qualifier.
  // Streaming readers instead account for prefixes at a fixed row rate.
  filterWork?: { units: bigint };
};
type Test = { column: Slot; low: number; high: number; invert: boolean; cost: bigint };
type Step = { test?: Test; calculations: ((rows: Uint8Array, n: number) => boolean)[] };
type Slots = (Float64Array | undefined)[];

// The first predicate reads a contiguous range. Later predicates
// compact the previous selection in place, keeping source order.
function selectPositions(test: Test, rows: Uint8Array, n: number, first: boolean) {
  const { column, low, high, invert } = test;
  const xs = column.values;
  let kept = 0;
  for (let j = 0; j < n; j++) {
    const r = first ? j : rows[j]!;
    const x = xs[r]!;
    if (x !== NULL_INTEGER && (x >= low && x <= high) !== invert) rows[kept++] = r;
  }
  return kept;
}

// The consumer indexes surviving positions, while its input columns stay
// in the producer's original order. Wide integers occur only in a packed
// or decoded scan. Preserve their exact carriers for an ordered consumer.
export class ProjectedColumns {
  columns: Slots = [];
  rows = new Uint8Array(0);
  wide = new Map<Float64Array, bigint[]>();
  floats: (FloatView | undefined)[] = [];
  decimals: (((offset: number) => bigint | null) & { scale: number })[] = [];

  payload: (((j: number) => Value) | undefined)[] = [];

  // A gathered hit and a computed result retain the exact coefficients
  // which don't fit in a compact slot. The wide sidecar is per binding.
  write(col: Float64Array, row: number, x: number | bigint | null) {
    if (x === null) {
      col[row] = NULL_INTEGER;
      return;
    }
    const n = Number(x);
    col[row] = n;
    if (!Number.isSafeInteger(n)) {
      let side = this.wide.get(col);
      if (!side) {
        side = [];
        this.wide.set(col, side);
      }
      side[row] = BigInt(x);
    }
  }

  bindCount(c: number) {
    const f = this.floats[c];
    return f
      ? (j: number) => (f.missing?.[this.rows[j]!] ? null : 1)
      : (j: number) => (this.columns[c]![this.rows[j]!] === NULL_INTEGER ? null : 1);
  }

  // Match the packed float reader contract. Bind once by logical
  // ordinal, then follow its source through each block and selection.
  bindFloatSlot(c: number, width: "f32" | "f64") {
    const f = this.floats[c];
    if (f?.width !== width) return;
    return (j: number) => {
      const r = this.rows[j]!;
      return f.missing?.[r] ? null : this.columns[c]![r]!;
    };
  }

  // A projected callback must never require restarting a previous
  // window. Decoded leaves and i64 values outside the compact range
  // still supply an exact column to that consumer. Wide values are
  // ordered correctly against the safe integer bounds of these tests.
  decodeExact(node: PNode, s: Slot & { col: number }, first: number, end: number) {
    for (let i = first; i < end; i++) {
      const v = colAtNow(node, i, s.col);
      if (!v) return false;
      if (v.kind === "null") {
        s.values[i - first] = NULL_INTEGER;
        continue;
      }
      if (v.kind !== "int" && !(v.kind === "host" && v.int !== undefined)) return false;
      const n = Number(v.int);
      s.values[i - first] = n;
      if (!Number.isSafeInteger(n)) {
        let wide = this.wide.get(s.values);
        if (!wide) {
          wide = [];
          this.wide.set(s.values, wide);
        }
        wide[i - first] = v.int!;
      }
    }
    return true;
  }

  read(c: number, j: number): number | bigint | null {
    const col = this.columns[c]!;
    const row = this.rows[j]!;
    const x = col[row]!;
    const f = this.floats[c];
    if (f) return f.missing?.[row] ? null : x;
    if (x === NULL_INTEGER) return null;
    return Number.isSafeInteger(x) ? x : this.wide.get(col)![row]!;
  }
}

export type IntegerRead = (j: number) => number | bigint | null;

export function checkedOperation(
  e: Extract<RExpr, { kind: "arith" }>,
  left: IntegerRead,
  right: IntegerRead,
) {
  const { apply, cost } = numberOp(e);
  const read = (j: number) => {
    const x = left(j);
    const y = right(j);
    if (x === null || y === null) return null;
    if (typeof x === "number" && typeof y === "number") {
      const n = apply(x, y);
      if (!Number.isNaN(n)) return n;
    }
    return checkedIntegerArith(e, BigInt(x), BigInt(y));
  };
  return { read, cost };
}

// The producer and the consumer both preserve the resolved width of
// every arithmetic node. A cast to another layout is a different kernel.
export function checkedSlotType(e: RExpr) {
  if (e.kind !== "cast" && e.kind !== "neg" && e.kind !== "arith") return null;
  if (e.kreg?.hostResult || (e.kind === "cast" && e.to)) return null;
  const type = e.kind === "cast" ? e.target : e.result;
  return isInteger(type) ? type : null;
}

// Bind a fixed-price argument, alias or grouping expression to the same
// immediate positions. Never run an operand on a rejected position.
export function bindCheckedSlot(expr: RExpr, types: ColType[], input: ProjectedColumns) {
  let remaining = 64;
  let omitted = 0n;
  function bind(e: RExpr): { read: IntegerRead; cost: bigint } | null {
    if (--remaining < 0) return null;
    if (e.kind === "column" && integerColumn(types[e.index]))
      return { read: (j) => input.read(e.index, j), cost: 0n };
    if (e.kind === "constInt") {
      const x = Number(e.value);
      const literal = Number.isSafeInteger(x) ? x : e.value;
      return { read: () => literal, cost: 0n };
    }
    const type = checkedSlotType(e);
    if (!type) return null;
    if (e.kind === "cast" || e.kind === "neg") {
      const arg = bind(e.operand);
      if (!arg) return null;
      return {
        cost: arg.cost + (e.kind === "neg" ? operatorCost("neg") : COSTS.operatorEval),
        read(j) {
          const x = arg.read(j);
          if (x === null) return null;
          if (e.kind === "neg") return checkedIntegerNeg(e, BigInt(x));
          if (!inRange(type, BigInt(x))) throw overflow(type);
          return x;
        },
      };
    }
    if (e.kind !== "arith") return null;
    const left = bind(e.lhs);
    const right = bind(e.rhs);
    if (!left || !right) return null;
    // The operator price precedes both arguments. On a left-side
    // failure an entire right subtree remains unvisited. Track just
    // these branches so the successful loop pays no per-node debits.
    const lhs =
      left.cost && right.cost
        ? (j: number) => {
            try {
              return left.read(j);
            } catch (error) {
              omitted += right.cost;
              throw error;
            }
          }
        : left.read;
    const { read, cost } = checkedOperation(e, lhs, right.read);
    return { read, cost: cost + left.cost + right.cost };
  }
  const result = bind(expr);
  return result && { ...result, reached: () => result.cost - omitted };
}

function selectedFloat(
  s: Slot & { col: number },
  f: FloatView,
  node: PNode,
  first: number,
  rows: Uint8Array,
  count: number,
) {
  const read = node.packed?.bindFloatSlot(s.col, f.width);
  for (let j = 0; j < count; j++) {
    const r = rows[j]!;
    let x: number | null;
    if (read) x = read(first + r);
    else {
      const v = colAtNow(node, first + r, s.col);
      if (v?.kind === f.width) x = v.value;
      else if (v?.kind === "null") x = null;
      else return false;
    }
    f.missing![r] = Number(x === null);
    s.values[r] = x ?? 0;
  }
  return true;
}

// Bind only expressions already accepted by the ordinary
// typed reader. NULL represents the absence of a packed source (a sealed
// integer block). A sealed reader owns all bindings, never the input.
export function bindColumnWindow(
  types: ColType[] | null,
  projections: ColumnProjection[],
  residual: RExpr | null,
  sourceAliases?: number[],
  projected?: ProjectedColumns,
  sealedFloats?: (FloatView | undefined)[],
  selected?: (step: number, block: Slots, rows: Uint8Array, count: number) => void,
) {
  let remaining = 32;
  const sources = new Map<number, Slot & { col: number }>();
  let prior: Slot[] | undefined;
  function column(col: number) {
    if (prior) return prior[col];
    col = sourceAliases?.[col] ?? col;
    let slot = sources.get(col);
    if (!slot) {
      if (!remaining--) return null;
      let float = sealedFloats?.[col];
      const t = types?.[col];
      if (types && !integerColumn(t)) {
        if (t?.kind !== "scalar" || t.host || !isFloat(t.scalar)) return null;
        float = {
          width: t.scalar === "f32" ? "f32" : "f64",
          missing: new Uint8Array(INTEGER_BATCH),
        };
      }
      slot = { col, float, values: new Float64Array(types ? INTEGER_BATCH : 0) };
      sources.set(col, slot);
    }
    return slot;
  }
  function atom(e: RExpr): Slot | null | undefined {
    if (e.kind === "column") return column(e.index);
    const literal = integerConstant(e);
    if (literal === null || !remaining--) return null;
    return { values: new Float64Array(INTEGER_BATCH).fill(literal) };
  }
  function comparison(e: RExpr) {
    const t = integerPredicate(e);
    if (!t) return null;
    const slot = column(t.lhs.index);
    if (!slot || slot.float) return null;
    // The input and constant are exact integers. The adjacent endpoints
    // beyond the safe range are still exact and describe an empty range.
    const { op, k } = t;
    const low = op === "gt" ? k + 1 : op === "le" || op === "lt" ? -Infinity : k;
    const high = op === "lt" ? k - 1 : op === "ge" || op === "gt" ? Infinity : k;
    return { column: slot, low, high, invert: op === "ne", cost: t.cost };
  }
  const filterWork = types && projections[0]?.filterWork;
  const qualifiers: Test[] = [];
  // A WHERE conjunction rejects NULL just like false. Charge each AND
  // at its leftmost leaf, which sees exactly the rows reaching that AND.
  function conjunction(e: RExpr, unit = 0n, depth = 16): boolean {
    if (!depth || qualifiers.length >= 32) return false;
    if (e.kind === "and")
      return (
        conjunction(e.lhs, unit + operatorCost(e.kind), depth - 1) &&
        conjunction(e.rhs, 0n, depth - 1)
      );
    const test = comparison(e);
    if (!test) return false;
    test.cost += unit;
    qualifiers.push(test);
    return true;
  }
  const steps: Step[] = [];
  for (const { filter, expressions, required } of projections) {
    let test: Test | undefined;
    if (filter) {
      if (!prior && filterWork) {
        if (!conjunction(filter)) return null;
        test = qualifiers[0];
      } else {
        test = comparison(filter) ?? undefined;
        if (!test) return null;
      }
    }
    const calculations: Step["calculations"] = [];
    const output: Slot[] = [];
    for (const e of expressions) {
      if (e.kind === "column" && required && !required[output.length]) {
        output.length++;
        continue;
      }
      if (e.kind !== "arith") {
        const slot = atom(e);
        if (!slot) return null;
        output.push(slot);
        continue;
      }
      const apply = integerOp(e)?.apply;
      const left = atom(e.lhs);
      const right = atom(e.rhs);
      if (!apply || !left || !right || left.float || right.float || !remaining--) return null;
      const values = new Float64Array(INTEGER_BATCH);
      output.push({ values });
      calculations.push((rows, n) => {
        const xs = left.values,
          ys = right.values;
        // A wide input can participate in an exact comparison or be
        // forwarded, but never feed a compact arithmetic operation.
        if (projected?.wide.has(xs) || projected?.wide.has(ys)) return false;
        for (let j = 0; j < n; j++) {
          const r = rows[j]!;
          const x = xs[r]!;
          const z = x === NULL_INTEGER ? NULL_INTEGER : apply(x, ys[r]!);
          if (Number.isNaN(z)) return false;
          values[r] = z;
        }
        return true;
      });
    }
    steps.push({ test, calculations });
    prior = output;
  }
  if (residual) {
    const test = comparison(residual);
    if (!test) return null;
    steps.push({ test, calculations: [] });
  }
  const source = [...sources.values()];
  const firstTest = source.find((slot) => slot === steps[0]?.test?.column);
  // Decode each additional qualifier column just once, after the earlier
  // tests have narrowed the selection. Its values also serve projection.
  const remainingTests = qualifiers.slice(1).map((test) => {
    const read = source.find((s) => s === test.column && s !== firstTest && sources.has(s.col));
    if (read) sources.delete(read.col);
    return { test, read };
  });
  const projectedSource = remainingTests.length ? [...sources.values()] : source;
  const rows = new Uint8Array(INTEGER_BATCH);
  // No selection will overwrite these positions between sealed blocks.
  const lastFilter = steps.findLastIndex((s) => s.test);
  const identity = lastFilter < 0;
  if (identity) for (let i = 0; i < rows.length; i++) rows[i] = i;
  const counts = new Uint16Array(steps.length + 1);
  // The failing survivor gives both endpoints of the consumed prefix.
  // Only earlier filters between them can have a different count. Record
  // the last such filter each position passed, in one bounded vector.
  const passed =
    projected && types && steps.findIndex((s) => s.test) < lastFilter
      ? new Uint16Array(INTEGER_BATCH)
      : undefined;
  function prefix(j: number) {
    const end = rows[j]! + 1;
    const reached = new Uint16Array(counts.length);
    if (passed) {
      for (let r = 0; r < end; r++) reached[passed[r]!]!++;
      for (let i = lastFilter - 1; i > 0; i--) reached[i]! += reached[i + 1]!;
    }
    reached[0] = end;
    for (let i = 0; i < lastFilter; i++) if (!steps[i]!.test) reached[i + 1] = reached[i]!;
    reached.fill(j + 1, lastFilter + 1);
    return reached;
  }
  const output = prior;
  const values = output?.map((slot) => slot.values);
  const floats = output?.map((s) => s.float) ?? sealedFloats;
  if (projected) {
    projected.rows = rows;
    projected.floats = floats ?? [];
  }
  // Bind by slot identity at the last projection. Separate computations
  // get distinct slots even if the first block happens to compare equal.
  const aliases = !types && output ? output.map((slot, i) => (slot.first ??= i)) : sourceAliases;
  // The caller keeps the ordered loop for reverse scans and for ranges
  // crossing a stage's OFFSET or LIMIT. No stage can stop this range early.
  function run(
    packed: PackedLeaf | undefined,
    block: Slots | undefined,
    first: number,
    end: number,
    meter: Meter,
    node?: PNode | null,
  ) {
    if (block) {
      for (const s of source) s.values = block[s.col]!;
      if (output)
        for (let i = 0; i < output.length; i++) {
          if (output[i]) values![i] = output[i]!.values;
        }
    } else if (firstTest) {
      if (
        (!packed || !decodeWindow(packed, firstTest.col, first, end, firstTest.values, meter)) &&
        !(node && projected?.decodeExact(node, firstTest, first, end))
      )
        return -1;
    }
    let n = end - first;
    let units = 0n;
    counts[0] = n;
    passed?.fill(0, 0, n);
    for (let i = 0; i < steps.length; i++) {
      const step = steps[i]!;
      const test = step.test;
      if (test) {
        if (i === 0 && filterWork) units = test.cost * BigInt(n);
        n = selectPositions(test, rows, n, i === 0);
        if (i === 0 && remainingTests.length) {
          for (const { test, read } of remainingTests) {
            if (!n) break;
            if (read && (!packed || !selectedWindow(read, packed, first, end, rows, n, meter)))
              return -1;
            units += test.cost * BigInt(n);
            n = selectPositions(test, rows, n, false);
          }
        }
        if (passed && i < lastFilter) {
          for (let j = 0; j < n; j++) passed[rows[j]!] = i + 1;
        }
      } else if (i === 0 && !identity) {
        for (let j = 0; j < n; j++) rows[j] = j;
      }
      counts[i + 1] = n;
      if (!n) continue;
      if (selected && block) selected(i, block, rows, n);
      if (i === 0 && !block) {
        for (const s of projectedSource) {
          if (s.float) {
            if (!node || !selectedFloat(s, s.float, node, first, rows, n)) return -1;
            continue;
          }
          if (
            s !== firstTest &&
            (!packed || !selectedWindow(s, packed, first, end, rows, n, meter)) &&
            !(node && projected?.decodeExact(node, s, first, end))
          )
            return -1;
        }
      }
      for (const compute of step.calculations) if (!compute(rows, n)) return -1;
    }
    // A declined window leaves the ordered loop responsible for its cost.
    if (filterWork) filterWork.units = units;
    return n;
  }
  return { run, rows, counts, values, floats, aliases, prefix };
}
