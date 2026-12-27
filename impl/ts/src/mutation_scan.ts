// A sequential mutation can test a non-throwing integer predicate on
// the leaf, then construct an old row only for a match (planner.md §5.5).
import { smallMultiples, type Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { kregOf } from "./engine_kernel.ts";
import { rowCmp3 } from "./eval.ts";
import { COOPERATE, shouldCooperate, type Steps } from "./execution.ts";
import type { RExpr } from "./executor.ts";
import { INTEGER_BATCH, integerComparison, integerOp, NULL_INTEGER } from "./integer_pipeline.ts";
import { colAt, colNumSlot, keyAt, type PNode, rowAt, unboundedBound } from "./pmap.ts";
import type { Entry, TableStore } from "./storage.ts";
import { isInteger } from "./types.ts";

export function mutationFilter(store: TableStore, expr: RExpr, mask: boolean[]) {
  if (expr.kind !== "compare" || kregOf(expr) !== undefined || expr.rhs.kind !== "constInt")
    return null;
  const cmp = integerComparison(expr);
  if (!cmp) return null;
  const op = integerOp(cmp.lhs);
  if (op?.lhs.kind !== "column") return null;
  let divisor: bigint | null = null;
  if (op.rhs) {
    if (cmp.lhs.kind !== "arith" || cmp.lhs.op !== "mod" || op.rhs.kind !== "constInt") return null;
    divisor = op.rhs.value;
    if (!Number.isSafeInteger(Number(divisor))) return null;
  }
  const col = op.lhs.index;
  const t = store.columnTypes()[col];
  if (t?.kind !== "scalar" || t.host || t.fixedDec || !isInteger(t.scalar)) return null;
  if (store.anySpillableTouched(mask)) return null;
  const rhs = { kind: "int" as const, int: expr.rhs.value };
  const mod = divisor === null ? 0 : Number(divisor);
  const perRow = COSTS.storageRowRead + cmp.cost + op.cost;
  const charge = smallMultiples(perRow);
  const bound = unboundedBound();
  const it = store.scanRowsStepsIter(bound, false);
  let leaf: PNode;
  let index = 0;
  let last = -1;
  let read: ((i: number) => number) | undefined;
  const matches = (i: number) => {
    const x = read ? read(i) : colNumSlot(leaf, i, col);
    if (x === NULL_INTEGER) return false;
    if (!Number.isNaN(x)) return cmp.test(mod ? x % mod : x);
    // A decoded row or an integer outside the exact Number range.
    const v = colAt(leaf, i, col);
    if (v.kind !== "int") return false;
    const lhs = divisor === null ? v : { kind: "int" as const, int: v.int % divisor };
    return rowCmp3(cmp.op, lhs, rhs) === "true";
  };
  return {
    pages: store.overlapNodeCount(bound),
    visited: 0,
    perRow,
    // Stop at every match so UPDATE assignments and their errors stay
    // between the same filter charges. Bound long gaps and the empty tail.
    *nextSteps(meter: Meter): Steps<Entry | null> {
      for (;;) {
        if (index > last) {
          const span = yield* it.nextLeafSteps();
          if (!span) return null;
          leaf = span.node;
          index = span.first;
          last = span.last;
          read = leaf.packed?.bindNumSlot(col);
        }
        meter.guard();
        const start = index;
        const end = Math.min(last + 1, start + INTEGER_BATCH);
        while (index < end && !matches(index)) index++;
        const found = index < end;
        if (found) index++;
        const count = index - start;
        this.visited += count;
        meter.charge(charge(count));
        meter.guard();
        if (shouldCooperate(count)) yield COOPERATE;
        if (found) return { key: keyAt(leaf, index - 1).slice(), row: rowAt(leaf, index - 1) };
      }
    },
  };
}
