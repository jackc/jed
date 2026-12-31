// The single-producer integer aggregate path in go-typed-execution.md.
import type { BinaryOp } from "./ast.ts";
import type { ColType } from "./catalog.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import { operatorCost } from "./eval.ts";
import type { Acc, RExpr, SelectPlan } from "./executor.ts";
import { colAtNow, colNumSlot, type PNode } from "./pmap.ts";
import type { FloatColumn } from "./pipeline_float.ts";
import { inRange, isInteger, maxOf, minOf } from "./types.ts";

export const INTEGER_BATCH = 256;
export const NULL_INTEGER = Number.POSITIVE_INFINITY;
export type IntegerReader = (node: PNode | null, i: number) => number;

// Bind only repeated source operands to scratch. Downstream stages
// already have native slots and must never borrow the source ordinals.
export class IntegerInputs {
  readonly types: ColType[];
  floats?: Map<number, FloatColumn>;
  private readers = new Map<number, IntegerReader | null>();
  private resetters: ((first: number) => void)[] = [];
  private readonly width: number;
  private readonly filterColumn?: number;

  constructor(types: ColType[], filter: RExpr | null, projections: RExpr[], width = 0) {
    this.types = types;
    this.width = width;
    // A bare comparison always reads its operand before any projection.
    if (filter?.kind === "compare" && filter.lhs.kind === "column")
      this.filterColumn = filter.lhs.index;

    // Count references in the source expressions only. Bind the actual
    // readers below, once type and operator eligibility have been checked.
    const seen = new Set<number>();
    const visit = (e: RExpr, depth: number) => {
      if (!depth) return;
      if (e.kind === "column") {
        if (seen.has(e.index)) this.readers.set(e.index, null);
        else seen.add(e.index);
      } else if (
        e.kind === "and" ||
        e.kind === "or" ||
        e.kind === "compare" ||
        e.kind === "arith"
      ) {
        visit(e.lhs, depth - 1);
        visit(e.rhs, depth - 1);
      }
    };
    // bindPredicate accepts 16 levels above a binary integer projection.
    if (filter) visit(filter, 18);
    for (const e of projections) visit(e, 2);
  }

  reset(first: number) {
    for (const reset of this.resetters) reset(first);
  }

  release() {
    if (this.floats) for (const column of this.floats.values()) column.release();
  }

  repeated(c: number) {
    return this.readers.has(c);
  }

  column(c: number): IntegerReader {
    const prior = this.readers.get(c);
    if (prior === undefined) return (node, i) => readInteger(node!, i, c);
    if (prior) return prior;
    if (this.width) return this.batchColumn(c);

    let value = 0;
    if (c === this.filterColumn) {
      this.readers.set(c, () => value);
      return (node, i) => {
        value = readInteger(node!, i, c);
        return value;
      };
    }
    // OR and nullable arithmetic can skip the first bound occurrence.
    // Any use may be the one that actually needs this row's value.
    let last = -1;
    this.resetters.push(() => {
      last = -1;
    });
    const read: IntegerReader = (node, i) => {
      if (last !== i) {
        last = i;
        value = readInteger(node!, i, c);
      }
      return value;
    };
    this.readers.set(c, read);
    return read;
  }

  // A materialized producer first selects positions and then writes
  // one column at a time. Only the source filter visits every position.
  private batchColumn(c: number): IntegerReader {
    const batch = new Float64Array(this.width);
    let start = 0;
    if (c === this.filterColumn) {
      this.resetters.push((first) => {
        start = first;
      });
      this.readers.set(c, (_, i) => batch[i - start]!);
      return (node, i) => {
        const value = readInteger(node!, i, c);
        batch[i - start] = value;
        return value;
      };
    }
    this.resetters.push((first) => {
      start = first;
      batch.fill(Number.NaN);
    });
    const read: IntegerReader = (node, i) => {
      const at = i - start;
      const x = batch[at]!;
      if (!Number.isNaN(x)) return x;
      const value = readInteger(node!, i, c);
      batch[at] = value;
      return value;
    };
    this.readers.set(c, read);
    return read;
  }
}

function readInteger(node: PNode, i: number, c: number): number {
  const slot = colNumSlot(node, i, c);
  if (!Number.isNaN(slot)) return slot;
  const v = colAtNow(node, i, c);
  if (v?.kind === "null") return NULL_INTEGER;
  if (v?.kind !== "int" && (v?.kind !== "host" || v.int === undefined)) return Number.NaN;
  const n = Number(v.int);
  return Number.isSafeInteger(n) ? n : Number.NaN;
}

// A registered integer's stored width can differ from its declared
// class. Read the use's scalar, leaving nominal tags at value boundaries.
export function integerColumn(t: ColType | undefined): boolean {
  return (
    t?.kind === "scalar" &&
    !t.fixedDec &&
    isInteger(t.scalar) &&
    (!t.host ||
      (t.host.isInt &&
        !t.host.isPreloaded &&
        t.host.comparable &&
        !t.host.customKey &&
        !t.host.storedValid))
  );
}

export function integerConstant(expr: RExpr): number | null {
  const x =
    expr.kind === "constInt" ? expr.value : expr.kind === "constHost" ? expr.value.int : undefined;
  if (x === undefined) return null;
  const n = Number(x);
  return Number.isSafeInteger(n) ? n : null;
}

function integerAtom(expr: RExpr, types: ColType[]) {
  if (expr.kind !== "column") return integerConstant(expr);
  return integerColumn(types[expr.index]) ? expr : null;
}

type Sources = Pick<IntegerInputs, "types" | "column">;

// Match numSlot's convention. NaN declines a batch before any state changes.
// A decoded column can still be read without constructing a row.
export function integerReader(
  expr: RExpr,
  inputs: Sources,
  slots?: (Float64Array | undefined)[],
): IntegerReader | null {
  if (slots && expr.kind === "column") {
    const c = expr.index;
    return slots[c] ? (_, i) => slots[c]![i]! : null;
  }
  const atom = integerAtom(expr, inputs.types);
  if (atom === null) return null;
  return typeof atom === "number" ? () => atom : inputs.column(atom.index);
}

export function integerPredicate(expr: RExpr) {
  const cmp = integerComparison(expr);
  return cmp?.lhs.kind === "column" ? { ...cmp, lhs: cmp.lhs } : null;
}

export function integerComparison(expr: RExpr) {
  if (expr.kind !== "compare" || expr.collation !== null) return null;
  const k = integerConstant(expr.rhs);
  if (k === null) return null;
  const op = expr.op;
  return { lhs: expr.lhs, cost: operatorCost(op), test: integerTest(op, k), op, k };
}

export function integerTest(op: BinaryOp, k: number) {
  return (x: number) => {
    if (x === NULL_INTEGER) return false;
    switch (op) {
      case "eq":
        return x === k;
      case "ne":
        return x !== k;
      case "lt":
        return x < k;
      case "le":
        return x <= k;
      case "gt":
        return x > k;
      case "ge":
        return x >= k;
      default:
        throw new Error("unexpected comparison");
    }
  };
}

// A projected comparison can mix a compact slot and a wide exact
// operand. Compare directly, without converting the wide side to Number.
export function integerPairTest(op: BinaryOp) {
  const test = integerTest(op, 0);
  return (x: number | bigint | null, y: number | bigint | null) =>
    x !== null && y !== null && test(x < y ? -1 : x > y ? 1 : 0);
}

export function integerOp(expr: RExpr, conditional = false) {
  if (expr.kind !== "arith") return { lhs: expr, rhs: null, cost: 0n, apply: null };
  const { op, rhs, result } = expr;
  if (
    !isInteger(result) ||
    (op !== "mul" &&
      op !== "add" &&
      op !== "sub" &&
      !((op === "mod" || op === "div") && rhs.kind === "constInt" && rhs.value !== 0n) &&
      !(conditional && op === "div" && rhs.kind === "column"))
  )
    return null;
  return numberOp(expr, conditional);
}

// The ordered fold has already checked the result type and both operands.
// Its divisors can be expressions or parameters. NaN requests the exact
// checked operation, including the SQL error for division by zero.
export function numberOp(expr: Extract<RExpr, { kind: "arith" }>, conditional = false) {
  const { op, lhs, rhs, result } = expr;
  const min = Number(minOf(result));
  const max = Number(maxOf(result));
  if (op === "div" || op === "mod") {
    // Both inputs are exact integers below 2^53 in magnitude. The rounding
    // error of x/y is < 1/abs(y), too small to cross an integer boundary.
    // The width check still catches a minimum signed value divided by -1.
    const apply = (x: number, y: number) => {
      if (conditional && y === NULL_INTEGER) return Number.isNaN(x) ? x : NULL_INTEGER;
      // Division by zero produces a non-finite value outside the SQL bounds.
      const v = op === "div" ? Math.trunc(x / y) : x % y;
      return v >= min && v <= max ? v : Number.NaN;
    };
    return { lhs, rhs, apply, cost: operatorCost(op) };
  }
  const apply = (x: number, y: number) => {
    if (y === NULL_INTEGER) return NULL_INTEGER;
    const v = op === "mul" ? x * y : op === "add" ? x + y : x - y;
    return Number.isSafeInteger(v) && v >= min && v <= max ? v : Number.NaN;
  };
  return { lhs, rhs, apply, cost: operatorCost(op) };
}

export function integerProjection(
  expr: RExpr,
  inputs: Sources,
  slots?: (Float64Array | undefined)[],
  conditional = false,
): { read: IntegerReader; cost: bigint } | null {
  // Keep intermediate widths and charges, even when only the outer
  // projection will be written to a sealed block.
  let remaining = 64;
  function bind(e: RExpr): { read: IntegerReader; cost: bigint } | null {
    if (--remaining < 0) return null;
    const projection = integerOp(e, conditional);
    if (!projection) return null;
    const { lhs, rhs, apply, cost } = projection;
    if (!apply) {
      const read = integerReader(lhs, inputs, slots);
      return read && { read, cost };
    }
    const left = bind(lhs);
    const right = bind(rhs);
    if (!left || !right) return null;
    const read = (node: PNode | null, i: number) => {
      const x = left.read(node, i);
      const y = right.read(node, i);
      if (Number.isNaN(x) || Number.isNaN(y)) return Number.NaN;
      return x === NULL_INTEGER || y === NULL_INTEGER ? NULL_INTEGER : apply(x, y);
    };
    return { read, cost: cost + left.cost + right.cost };
  }
  return bind(expr);
}

// Both typed rows and packed batches select the arm before reading its
// value. The packed loop counts arm visits instead of charging per row.
export function integerCase(expr: RExpr, inputs: Sources, slots?: (Float64Array | undefined)[]) {
  if (expr.kind !== "case" || expr.coerceDecimal || expr.arms.length !== 1) return null;
  const arm = expr.arms[0]!;
  const test = integerPredicate(arm.cond);
  if (!test) return null;
  const read = integerReader(test.lhs, inputs, slots);
  function result(e: RExpr) {
    if (e.kind === "constNull") return { cost: 0n, read: () => NULL_INTEGER };
    return integerProjection(e, inputs, slots, true);
  }
  const yes = result(arm.result),
    no = result(expr.els);
  return read && yes && no ? { test, read, yes, no } : null;
}

type BindInput = (node: PNode) => (i: number) => number;

// Bind the single inline producer once. A declined range resumes through
// streamRowsSteps with its original meter, accumulators and cursor position.
export function bindIntegerFold(
  body: SelectPlan,
  plan: SelectPlan,
  filter: RExpr | null,
  types: ColType[],
  accs: Acc[],
  meter: Meter,
  record: (
    scan: bigint,
    test: bigint,
    producer: bigint,
    residual: bigint,
    examined: number,
    projected: number,
    kept: number,
  ) => void,
) {
  if (
    plan.aggSpecs.some((s) => s.filter) ||
    body.projections.length !== 1 ||
    body.limit !== null ||
    body.offset !== null ||
    body.phys.pkReverse
  )
    return null;
  let sum: Acc | undefined;
  for (const [i, a] of accs.entries()) {
    if (a.plan === "countStar") continue;
    const e = plan.aggSpecs[i]!.operand;
    if (e?.kind !== "column" || e.index !== 0) return null;
    if (a.plan === "sumInt") sum = a;
    else if (a.plan !== "count") return null;
  }

  const source = body.filter && integerPredicate(body.filter);
  const residual = filter && integerPredicate(filter);
  if ((body.filter && !source) || (filter && residual?.lhs.index !== 0)) return null;
  const projection = integerOp(body.projections[0]!);
  if (!projection) return null;
  // Intern column bindings so a previously read predicate or left operand
  // can supply a later use without another lookup or per-row cache.
  const columns = new Map<number, BindInput>();
  function operand(expr: RExpr): BindInput | null {
    const atom = integerAtom(expr, types);
    if (atom === null) return null;
    if (typeof atom === "number") return () => () => atom;
    const c = atom.index;
    let bind = columns.get(c);
    if (!bind) {
      bind = (node) => node.packed?.bindNumSlot(c) ?? ((i) => readInteger(node, i, c));
      columns.set(c, bind);
    }
    return bind;
  }
  const testRead = source && operand(source.lhs);
  const leftRead = operand(projection.lhs);
  const rightRead = projection.rhs && operand(projection.rhs);
  if (!leftRead || (projection.rhs && !rightRead) || (source && !testRead)) return null;
  const same = leftRead === rightRead;
  const projectUnit = COSTS.rowProduced + projection.cost;
  const foldUnit = COSTS.aggregateAccumulate * BigInt(accs.length);
  return (node: PNode, first: number, end: number): boolean => {
    meter.guard();
    const read = testRead?.(node);
    const left = leftRead === testRead ? null : leftRead(node);
    const right = rightRead === testRead || same ? null : rightRead?.(node);
    let projected = 0;
    let rows = 0;
    // SUM(i16/i32) has at most 256 signed 32-bit terms per partial.
    // Check both prefix extrema against the exact running i64 total.
    let count = 0;
    let partial = 0;
    let low = 0;
    let high = 0;
    for (let i = first; i < end; i++) {
      const filtered = read ? read(i) : NULL_INTEGER;
      if (source) {
        if (Number.isNaN(filtered)) return false;
        if (!source.test(filtered)) continue;
      }
      projected++;
      const lhs = left ? left(i) : filtered;
      let v = lhs;
      if (projection.apply && lhs !== NULL_INTEGER) {
        const rhs = right ? right(i) : same ? lhs : filtered;
        v = projection.apply(lhs, rhs);
      }
      if (Number.isNaN(v)) return false;
      if (residual && !residual.test(v)) continue;
      rows++;
      if (v === NULL_INTEGER) continue;
      count++;
      if (sum) {
        partial += v;
        low = Math.min(low, partial);
        high = Math.max(high, partial);
      }
    }
    const scanned = BigInt(end - first);
    const scan = scanned * COSTS.storageRowRead;
    const test = scanned * (source?.cost ?? 0n);
    const producer = scan + test + BigInt(projected) * projectUnit;
    const consumer = BigInt(projected) * (residual?.cost ?? 0n);
    const total = producer + consumer + BigInt(rows) * foldUnit;
    if (meter.pendingTrips(total)) return false;

    if (
      sum &&
      (!inRange("i64", sum.sumInt + BigInt(low)) || !inRange("i64", sum.sumInt + BigInt(high)))
    )
      return false;
    meter.charge(total);
    record(scan, test, producer, consumer, end - first, projected, rows);
    for (const a of accs) {
      if (a.plan === "countStar") a.count += BigInt(rows);
      else if (a.plan === "count") a.count += BigInt(count);
      else if (count > 0) {
        a.sumInt += BigInt(partial);
        a.seen = true;
      }
    }
    return true;
  };
}
