// A bounded run of successive integer projections. Keep positions relative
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
import type { PackedLeaf } from "./pmap.ts";

type Slot = { values: Float64Array };
type Projection = { filter: RExpr | null; expressions: RExpr[] };
type Test = { column: Slot; pass: (x: number) => boolean };
type Step = { test?: Test; calculations: ((rows: Uint8Array, n: number) => boolean)[] };
type Slots = (Float64Array | undefined)[];

// Bind only fixed-cost expressions already accepted by the ordinary
// typed reader. NULL represents the absence of a packed source (a sealed
// integer block). A sealed reader owns all bindings, never the input.
export function bindIntegerWindow(
  types: ColType[] | null,
  projections: Projection[],
  residual: RExpr | null,
) {
  let remaining = 32;
  const sources = new Map<number, Slot & { col: number }>();
  let prior: Slot[] | undefined;
  function column(col: number) {
    if (prior) return prior[col];
    let slot = sources.get(col);
    if (!slot) {
      if (!remaining-- || (types && !integerColumn(types[col]))) return null;
      slot = { col, values: new Float64Array(types ? INTEGER_BATCH : 0) };
      sources.set(col, slot);
    }
    return slot;
  }
  function atom(e: RExpr) {
    if (e.kind === "column") return column(e.index);
    const literal = integerConstant(e);
    if (literal === null || !remaining--) return null;
    return { values: new Float64Array(INTEGER_BATCH).fill(literal) };
  }
  function comparison(e: RExpr) {
    const t = integerPredicate(e);
    if (!t) return null;
    const slot = column(t.lhs.index);
    return slot && { column: slot, pass: t.test };
  }
  const steps: Step[] = [];
  for (const { filter, expressions } of projections) {
    const test = filter && comparison(filter);
    if (filter && !test) return null;
    const calculations: Step["calculations"] = [];
    const output: Slot[] = [];
    for (const e of expressions) {
      if (e.kind !== "arith") {
        const slot = atom(e);
        if (!slot) return null;
        output.push(slot);
        continue;
      }
      const apply = integerOp(e)?.apply;
      const left = atom(e.lhs);
      const right = atom(e.rhs);
      if (!apply || !left || !right || !remaining--) return null;
      const values = new Float64Array(INTEGER_BATCH);
      output.push({ values });
      calculations.push((rows, n) => {
        const xs = left.values,
          ys = right.values;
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
  const counts = new Uint16Array(steps.length + 1);
  const output = prior;
  const values = output?.map((slot) => slot.values);
  // The caller keeps the ordered loop for reverse scans and for ranges
  // crossing a stage's OFFSET or LIMIT. No stage can stop this range early.
  function run(
    packed: PackedLeaf | undefined,
    block: Slots | undefined,
    first: number,
    end: number,
    meter: Meter,
  ) {
    if (block) {
      for (const s of source) s.values = block[s.col]!;
      if (output) for (let i = 0; i < output.length; i++) values![i] = output[i]!.values;
    } else if (firstTest) {
      if (!decodeWindow(packed!, firstTest.col, first, end, firstTest.values, meter)) return -1;
    }
    let n = end - first;
    counts[0] = n;
    for (let i = 0; i < steps.length; i++) {
      const step = steps[i]!;
      const test = step.test;
      if (test) {
        let kept = 0;
        const xs = test.column.values;
        for (let j = 0; j < n; j++) {
          const r = i ? rows[j]! : j;
          if (test.pass(xs[r]!)) rows[kept++] = r;
        }
        n = kept;
      } else if (i === 0) {
        for (let j = 0; j < n; j++) rows[j] = j;
      }
      counts[i + 1] = n;
      if (!n) continue;
      if (i === 0 && packed) {
        for (const s of source) {
          if (s !== firstTest && !selectedWindow(s, packed, first, end, rows, n, meter)) return -1;
        }
      }
      for (const compute of step.calculations) if (!compute(rows, n)) return -1;
    }
    if (!steps.length) for (let j = 0; j < n; j++) rows[j] = j;
    return n;
  }
  return { run, rows, counts, values };
}
