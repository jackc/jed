// A bounded run of successive numeric projections. Keep positions relative
// to one source window. Bare columns forward their slot, even across a
// permutation, while arithmetic owns just its checked result window.
import type { ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import type { RExpr } from "./executor.ts";
import {
  INTEGER_BATCH,
  NULL_INTEGER,
  integerColumn,
  integerConstant,
  integerOp,
  integerPredicate,
} from "./integer_pipeline.ts";
import { decodeWindow, selectedWindow } from "./integer_selection.ts";
import { colAtNow, type PackedLeaf, type PNode } from "./pmap.ts";
import { isFloat } from "./types.ts";

// A sealed reader advances the validity view along with the values.
// Packed input uses one reader-owned mask per requested float column.
export type FloatView = { width: "f32" | "f64"; missing?: Uint8Array };
type Slot = { values: Float64Array; first?: number; float?: FloatView };
type Projection = { filter: RExpr | null; expressions: RExpr[]; required?: boolean[] };
type Test = { column: Slot; low: number; high: number; invert: boolean };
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
  readonly wide = new Map<Float64Array, bigint[]>();
  floats: (FloatView | undefined)[] = [];
  decimals: (((offset: number) => bigint | null) & { scale: number })[] = [];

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

// Bind only fixed-cost expressions already accepted by the ordinary
// typed reader. NULL represents the absence of a packed source (a sealed
// integer block). A sealed reader owns all bindings, never the input.
export function bindColumnWindow(
  types: ColType[] | null,
  projections: Projection[],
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
    return { column: slot, low, high, invert: op === "ne" };
  }
  const steps: Step[] = [];
  for (const { filter, expressions, required } of projections) {
    const test = filter && comparison(filter);
    if (filter && !test) return null;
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
    steps.push({ test: test ?? undefined, calculations });
    prior = output;
  }
  if (residual) {
    const test = comparison(residual);
    if (!test) return null;
    steps.push({ test, calculations: [] });
  }
  const source = [...sources.values()];
  const firstTest = source.find((slot) => slot === steps[0]?.test?.column);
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
    counts[0] = n;
    passed?.fill(0, 0, n);
    for (let i = 0; i < steps.length; i++) {
      const step = steps[i]!;
      const test = step.test;
      if (test) {
        n = selectPositions(test, rows, n, i === 0);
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
        for (const s of source) {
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
    return n;
  }
  return { run, rows, counts, values, floats, aliases, prefix };
}
