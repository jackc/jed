// Host-function batch prefetch (spec/design/extensibility.md §4.2.1) — speculative batch, scalar
// replay. HostBatch.setRow calls each eligible function over a bounded chunk's
// argument columns. Evaluation consumes the outcomes in row order. Missing
// outcomes still evaluate their arguments and observe strict NULL handling.
// A direct fold may accumulate fixed charges across ready rows (cost.md §6.1).
//
// A site that holds its rows (the "project" buffer) prefetches from them directly. A site that PULLS
// its rows (the streaming scan, the streaming sort / spool) first fills a ReadAhead window from its
// source — pulling is not a metered event there, and a source error is deferred to the row where the
// batch-of-one pull would have raised it (§4.2.1 "In-hand and pulled sites"). Mirrors
// impl/rust/src/executor/host_batch.rs.

import type { ColType } from "./catalog.ts";
import { cancellationCheckpoint } from "./cancel.ts";
import { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
import {
  checkedIntegerArith,
  checkedIntegerNeg,
  evalExpr,
  hostCallResult,
  operatorCost,
} from "./eval.ts";
import { EngineError } from "./errors.ts";
import { runSync, type Steps } from "./execution.ts";
import type { AggSpec, Engine, EvalEnv, RExpr } from "./executor.ts";
import {
  checkHostResult,
  type HostBatchFailure,
  type HostFuncEntry,
  type HostFunctions,
} from "./extension.ts";
import { HostContext } from "./host_context.ts";
import { HostLaneScratch, laneResultValue, PackedInput } from "./host_lane.ts";
import type { HostSig } from "./host_type.ts";
import { integerColumn, integerPairTest, NULL_INTEGER } from "./integer_pipeline.ts";
import { decodeWindow } from "./integer_selection.ts";
import { checkedOperation, type ProjectedColumns } from "./integer_window.ts";
import { floatProjection, type FloatBind, type FloatRead } from "./pipeline_float.ts";
import type { PackedLeaf } from "./pmap.ts";
import type { AggregateFilters, FoldSelection } from "./span_filter.ts";
import type { Row } from "./storage.ts";
import { inRange, isInteger, isFloat, minOf, maxOf } from "./types.ts";
import { overflow } from "./store.ts";
import type { Value } from "./value.ts";

// The largest chunk a site prefetches (extensibility.md §4.2.1).
export const HOST_BATCH_ROWS = 1024;

// The direct aggregate window also bounds new scratch on packed leaves.
const FOLD_BATCH_ROWS = 256;

// A local debit for one bounded run of already prefetched work (cost.md §6.1).
// Its maximum fits an exact number. Actual charges, including a failed
// expression's reached prefix, are written to both counters together.
export class FoldCharges {
  active = false;
  pending = 0;
  // Zero-based position within a row if a transition throws.
  failedOperand = 0;
  readonly filter: number;
  readonly decimal = Number(COSTS.decimalWork);
  private readonly bound: bigint;

  constructor(bound: bigint, filter: bigint) {
    this.filter = Number(filter);
    this.bound = bound;
  }

  begin(m: Meter): void {
    this.active = !m.pendingTrips(this.bound);
  }

  get maxInputCost() {
    return this.bound / BigInt(FOLD_BATCH_ROWS);
  }

  flush(m: Meter): void {
    if (this.pending) m.charge(BigInt(this.pending));
    this.pending = 0;
    this.active = false;
  }
}

// The largest read-ahead window a pulled site fills (extensibility.md §4.2.1): every pulled row is a
// fresh allocation the window keeps alive only to batch, so the window stays small — still 64× fewer
// kernel crossings.
export const READ_AHEAD_ROWS = 64;

type HostFuncNode = Extract<RExpr, { kind: "hostFunc" }>;

// A direct fold already has a leaf or a survivor lane. Read only the
// requested argument columns, leaving deferred values to normal evaluation.
type ColumnAt = (row: number, column: number) => Value | undefined;
export type FoldLane = NonNullable<HostLaneScratch["numeric"]>;

// Exact integers (including SQL NULL). Once an operand consumes a call
// we may no longer decline and retry a calculation in another representation.
type IntegerRead = (m: Meter, at: ColumnAt, leaf?: PackedLeaf) => bigint | null;
type WindowRead = ((offset: number) => bigint | number | null) & {
  scale?: number;
  payload?: (offset: number) => Value;
};
// Direct results need no expression reader. Only a proven identical
// immutable result can share its lane and compact positions.
export type OrderedInput = WindowRead | { lane: FoldLane; member: number[]; price: number };

function integerValue(v: Value): bigint | null {
  if (v.kind === "null") return null;
  if (v.kind === "int" || (v.kind === "host" && v.int !== undefined)) return v.int!;
  throw new Error("expected an integer fold operand");
}

// Preserve a wide integer until its consumer. Safe integers can use
// the same checked arithmetic as the packed SQL pipeline.
function exactNumber(v: bigint | number): bigint | number {
  const n = Number(v);
  return Number.isSafeInteger(n) ? n : v;
}

// One eligible call node's prefetched outcomes over the site's current chunk.
type Slot = {
  // The call node itself (in the site's expression tree) — compared by identity. A node outside this
  // site's expression list (a subquery's) never matches.
  node: HostFuncNode;
  // Slots with a FILTER may only prefetch inside their own ready mask.
  selection?: FoldSelection;
  // Used only after the entire window is known to fit a safe integer.
  foldPrice: number;
  // The site row index of outcomes[0].
  base: number;
  // How many chunk rows the prefetch settled: the whole chunk, or through the row the kernel reported
  // failing. A row at or past base + valid starts a new chunk.
  valid: number;
  // Per chunk row: its batch row (an index into the answers, or their count for the row the kernel
  // reported failing), or -1 — not prefetched (a NULL / unfetched argument) or already taken.
  member: number[];
  // The kernel's results for the leading batch rows it answered — the slot's own result buffer,
  // reused from chunk to chunk.
  results: Value[];
  // The error just after the answered prefix, when the kernel did not answer every row.
  failure: HostBatchFailure | null;
  // The argument columns handed to the kernel, reused from chunk to chunk (a chunk's results are dead
  // once the next prefetch refills them), and one row's argument values while gathering.
  cols: Value[][];
  rowVals: Value[];
  // A lane kernel's argument and output lanes, reused from chunk to chunk as cols is.
  lanes: HostLaneScratch;
  // A packed argument reads a column number or repeats one constant value.
  sources?: (number | Value)[];
  // Only complete packed gathers can supply the next compatible site.
  copyTo?: Slot;
  copied?: { pass: number; count: number };
  // Distinct strict tuples can still share one source column before
  // the other arguments remove their own NULLs.
  common?: PackedInput;
  // Identical immutable floating calls may consume a complete result.
  // The owner's snapshot is never handed to a host as a writable lane.
  sameResult?: Slot;
  snapshot?: Float32Array | Float64Array;
  // Each batch row's size-scaled argument charge (HostFuncEntry.sizeCharge), measured when the
  // function declares one, so replay charges it without re-evaluating the arguments.
  sizes: bigint[];
  // The speculative call context the prefetch binds (host_context.ts).
  ctx: HostContext;
  // Set once a prefetch's kernel used its context in a way that must happen at replay's point (a
  // charge, a reservation, a failure): the chunk is discarded and every later row of the site calls
  // the kernel batch-of-one.
  disabled: boolean;
};

// Link each packed consumer to the next one with the same ordered
// sources and declared types. The signature fixes the lane form and
// preserves nominal identity. Conversions and other literals keep the
// ordinary gather. No search or type comparison remains in a window.
function linkPackedInputs(slots: Slot[]): void {
  const tails = new Map<string, Slot>();
  const types = new Map<HostSig, number>();
  const selections = new Map<FoldSelection, number>();
  let results: Map<HostFuncEntry, Map<string, Slot>> | undefined;
  let columns: Map<string, Slot> | undefined;
  sites: for (const slot of slots) {
    const { args, fn, argTypes, strict } = slot.node;
    if (!fn.laneForms || argTypes !== fn.argTypes) continue;
    let key = strict ? "!" : "?";
    // A different aggregate mask may have the same number of accepted
    // positions while selecting entirely different records.
    let scope = "";
    if (slot.selection) {
      if (!selections.has(slot.selection)) selections.set(slot.selection, selections.size);
      scope = "f" + selections.get(slot.selection) + "/";
      key += scope;
    }
    for (let j = 0; j < args.length; j++) {
      const type = argTypes[j]!;
      if (!types.has(type)) types.set(type, types.size);
      const arg = args[j]!;
      key += ":" + types.get(type);
      switch (arg.kind) {
        case "column":
          key += "c" + arg.index;
          break;
        case "param":
          key += "p" + arg.index;
          break;
        case "constInt":
          key += "i" + arg.value;
          break;
        case "constBool":
          key += arg.value ? "t" : "f";
          break;
        case "constNull":
          key += "n";
          break;
        default:
          continue sites;
      }
    }
    // The entry fixes the declared signature. Require the ordinary call
    // form and its static context, with no site-specific preparation,
    // coercion, variadic binding, operator or cast options.
    const call = slot.node;
    const cls = fn.laneForms.result.cls;
    if (
      slot.lanes.numeric &&
      (cls === "float32" || cls === "float64") &&
      fn.volatility === "immutable" &&
      !fn.perByte &&
      !fn.prepare &&
      typeof fn.result === "string" &&
      call.result === fn.result &&
      !call.res &&
      call.info === fn.staticInfo &&
      !call.info?.prep &&
      !call.callSigs &&
      !call.op &&
      !call.operator &&
      !call.viaCast &&
      !call.volatile &&
      !fn.variadic &&
      !fn.variadicAny
    ) {
      results ??= new Map();
      let byArgs = results.get(fn);
      if (!byArgs) {
        byArgs = new Map();
        results.set(fn, byArgs);
      }
      const coll = call.coll;
      const identity = key + (coll ? (coll.indeterminate ? "?" : "!") + coll.name : "");
      const owner = byArgs.get(identity);
      if (owner) {
        owner.snapshot ??=
          cls === "float32" ? new Float32Array(FOLD_BATCH_ROWS) : new Float64Array(FOLD_BATCH_ROWS);
        slot.sameResult = owner;
        // This site needs no writable inputs on a successful fold.
        // Keep linking distinct consumers of the original inputs.
        continue;
      }
      byArgs.set(identity, slot);
    }
    const prior = tails.get(key);
    if (prior) {
      prior.copyTo = slot;
      slot.copied = { pass: -1, count: 0 };
    } else if (strict) {
      // Use a single common source as the initial candidate list.
      // Match both the storage column and the resolved representation.
      for (let j = 0; j < args.length; j++) {
        const arg = args[j]!;
        const form = fn.laneForms.args[j]!;
        if (arg.kind !== "column" || !PackedInput.supports(form.cls)) continue;
        columns ??= new Map();
        const source = scope + arg.index + ":" + types.get(argTypes[j]!);
        const other = columns.get(source);
        if (!other) columns.set(source, slot);
        else if (other !== slot && (!other.common || other.common.key === source)) {
          other.common ??= new PackedInput(source, arg.index, form.cls, FOLD_BATCH_ROWS);
          slot.common = other.common;
          break;
        }
      }
    }
    tails.set(key, slot);
  }
}

// The result lane itself enforces the width and type of each primitive.
// Keep ordinary result checks for generic signatures, constrained carriers
// and classes that need further validation or conversion.
function numericOperand(call: HostFuncNode, spec?: AggSpec): boolean {
  const { laneForms, result } = call.fn;
  if (!laneForms || call.res !== undefined) return false;
  if (typeof result !== "string" && (result.valueKind || result.storedValid)) return false;
  const c = laneForms.result.cls;
  if (c === "int16" || c === "int32" || c === "int64") return !spec || integerAccumulator(spec);
  if (!spec) return false;
  if (c === "float32" || c === "float64")
    return spec.plan === "count" || (typeof result === "string" && floatAccumulator(spec));
  return c === "bool" && spec.plan === "count";
}

function floatAccumulator(spec: AggSpec): boolean {
  return (
    spec.plan === "count" ||
    spec.plan === "sumFloat" ||
    spec.plan === "avgFloat" ||
    ((spec.plan === "min" || spec.plan === "max") && !!spec.floatWidth)
  );
}

// SUM and AVG of the same immutable result have the same transition.
// Pair only direct operands, leaving expression and error order alone.
function floatPairs(slots: Slot[], specs: AggSpec[]) {
  if (slots.length !== specs.length) return;
  const first = new Map<Slot, number>();
  const pairs: number[] = [];
  for (const [i, slot] of slots.entries()) {
    const spec = specs[i]!;
    if (spec.operand !== slot.node || spec.plan === "sumInt") return;
    if (spec.plan !== "sumFloat" && spec.plan !== "avgFloat") continue;
    const source = slot.sameResult ?? slot;
    if (!source.snapshot) continue;
    const prior = first.get(source);
    if (prior === undefined) first.set(source, i);
    else if (specs[prior]!.floatWidth === spec.floatWidth) {
      pairs[prior] = i;
      pairs[i] = -1;
      first.delete(source);
    }
  }
  return pairs.length ? pairs : undefined;
}

type FloatPrograms = Map<RExpr, { packed: FloatBind; slots: number }>;

function integerAccumulator(spec: AggSpec): boolean {
  if (spec.plan === "min" || spec.plan === "max") {
    const t = spec.integerResult;
    return !t || (t.comparable && !t.customKey && !t.valueKind && !t.storedValid);
  }
  return (
    spec.plan === "count" ||
    spec.plan === "sumInt" ||
    spec.plan === "sumDecimal" ||
    spec.plan === "avg"
  );
}

// A checked numeric tree over packed or projected inputs. Calls, when present, are
// compact typed lanes supplied by the prefetcher. An ordinary expression
// needs no registration or gather. Both feed the same ordered consumer.
export function bindOrderedFold(
  specs: AggSpec[],
  types: ColType[],
  params: Value[],
  key: number | undefined,
  filter: bigint,
  conditions = 0n,
  callbacks?: { slots: Slot[]; charges: FoldCharges; floats?: FloatPrograms },
  projected?: ProjectedColumns,
) {
  let leaf: PackedLeaf;
  let first = 0;
  let keys: Float64Array | undefined;
  let keyOffset = 0;
  const columns = new Map<number, WindowRead>();
  const binders: ((leaf: PackedLeaf) => boolean)[] = [];
  const column = (c: number): WindowRead => {
    if (projected) return (offset) => projected.read(c, offset);
    const cached = columns.get(c);
    if (cached) return cached;
    let read: ((row: number) => number) | undefined;
    binders.push((p) => {
      read = p.bindNumSlot(c);
      return true;
    });
    const get = (offset: number) => {
      const i = first + offset;
      const n = c === key && keys ? keys[keyOffset + offset]! : read ? read(i) : leaf.numSlot(i, c);
      if (!Number.isNaN(n)) return n === NULL_INTEGER ? null : n;
      const x = integerValue(leaf.col(i, c));
      return x === null ? null : exactNumber(x);
    };
    columns.set(c, get);
    return get;
  };
  let next = 0;
  let remaining = 0;
  let bound = key === undefined ? 0n : COSTS.stateEntry;
  // Count all arms for admission, but debit only the nodes reached.
  // In particular, a NULL left operand still evaluates the right one.
  function price(cost: bigint): number {
    bound += cost;
    return Number(cost);
  }
  const bind = (e: RExpr): WindowRead | undefined => {
    if (--remaining < 0) return;
    switch (e.kind) {
      case "hostFunc": {
        const slot = callbacks?.slots[next++];
        if (!slot || slot.node !== e) return;
        const lane = slot.lanes.numeric!;
        return (offset) => {
          charges.pending += slot.foldPrice;
          const pos = slot.member[offset]!;
          return pos < 0 ? null : exactNumber(lane.values![pos]!);
        };
      }
      case "column":
        return integerColumn(types[e.index]) ? column(e.index) : undefined;
      case "arith": {
        if (!isInteger(e.result) || e.kreg?.hostResult?.valueKind) return;
        const left = bind(e.lhs);
        const right = bind(e.rhs);
        if (!left || !right) return;
        const { read, cost } = checkedOperation(e, left, right);
        const units = price(cost);
        return (offset) => {
          charges.pending += units;
          return read(offset);
        };
      }
      case "neg": {
        if (!isInteger(e.result) || e.kreg?.hostResult?.valueKind) return;
        const child = bind(e.operand);
        if (!child) return;
        const units = price(operatorCost("neg"));
        const lo = Number(minOf(e.result)),
          hi = Number(maxOf(e.result));
        return (offset) => {
          charges.pending += units;
          const x = child(offset);
          if (x === null) return null;
          if (typeof x === "number" && -x >= lo && -x <= hi) return -x;
          return checkedIntegerNeg(e, BigInt(x));
        };
      }
      case "cast": {
        if (!isInteger(e.target) || e.to || e.kreg?.hostResult?.valueKind) return;
        const child = bind(e.operand);
        if (!child) return;
        const units = price(COSTS.operatorEval);
        // The planner leaves casts in aggregate operands. A valid
        // integer literal can bind once, but keeps every cast charge.
        if (e.operand.kind === "constInt" && inRange(e.target, e.operand.value)) {
          const n = exactNumber(e.operand.value);
          return () => {
            charges.pending += units;
            return n;
          };
        }
        const lo = Number(minOf(e.target)),
          hi = Number(maxOf(e.target));
        return (offset) => {
          charges.pending += units;
          const x = child(offset);
          if (x !== null && !(typeof x === "number" ? x >= lo && x <= hi : inRange(e.target, x)))
            throw e.kreg?.hostResult?.outOfRange() ?? overflow(e.target);
          return x;
        };
      }
      case "case": {
        if (e.coerceDecimal || callbacks || !projected) return;
        // CASE evaluates the comparisons in order. Only read and
        // charge the selected arm, including its checked arithmetic.
        const arms: { test: (j: number) => boolean; result: WindowRead }[] = [];
        for (const { cond, result } of e.arms) {
          if (cond.kind !== "compare" || cond.collation) return;
          const left = bind(cond.lhs),
            right = bind(cond.rhs),
            value = bind(result);
          if (!left || !right || !value) return;
          const test = integerPairTest(cond.op);
          const cost = price(operatorCost(cond.op));
          arms.push({
            test(j) {
              charges.pending += cost;
              return test(left(j), right(j));
            },
            result: value,
          });
        }
        const other = bind(e.els);
        if (!other) return;
        const cost = price(COSTS.operatorEval);
        return (j) => {
          charges.pending += cost;
          for (const arm of arms) if (arm.test(j)) return arm.result(j);
          return other(j);
        };
      }
      case "coalesce": {
        if (e.coerceDecimal) return;
        const args: WindowRead[] = [];
        for (const arg of e.args) {
          const read = bind(arg);
          if (!read) return;
          args.push(read);
        }
        const units = price(COSTS.operatorEval);
        return (offset) => {
          charges.pending += units;
          for (const read of args) {
            const x = read(offset);
            if (x !== null) return x;
          }
          return null;
        };
      }
      case "constNull":
        return () => null;
      case "constInt": {
        const x = exactNumber(e.value);
        return () => x;
      }
      case "constHost":
      case "param": {
        const v = e.kind === "param" ? params[e.index]! : e.value;
        if (v.kind === "null") return () => null;
        if (v.kind !== "int" && !(v.kind === "host" && v.int !== undefined)) return;
        const x = exactNumber(v.int!);
        return () => x;
      }
    }
  };
  const reads: OrderedInput[] = [];
  for (const spec of specs) {
    if (spec.plan === "countStar") {
      reads.push(() => 1);
      continue;
    }
    if (!spec.operand) return;
    if (spec.plan === "count" && spec.operand.kind === "column") {
      const c = spec.operand.index;
      // COUNT only needs validity. In particular neither NaN nor either
      // infinity can stand in for SQL NULL in a floating-point slot.
      reads.push(
        projected
          ? projected.bindCount(c)
          : (offset) => (leaf.isNull(first + offset, c) ? null : 1),
      );
      continue;
    }
    if (
      projected &&
      spec.operand.kind === "column" &&
      (spec.plan === "min" || spec.plan === "max")
    ) {
      const c = spec.operand.index;
      if (projected.payload[c]) {
        if (spec.collation || types[c]?.kind !== "scalar" || types[c].host) return;
        const read: WindowRead = projected.bindCount(c);
        read.payload = projected.payload[c];
        reads.push(read);
        continue;
      }
    }
    if (spec.plan === "sumDecimal" || spec.plan === "avg") bound += 9n * COSTS.decimalWork;
    if (
      projected &&
      spec.operand.kind === "column" &&
      (spec.plan === "sumDecimal" || spec.plan === "avg")
    ) {
      const exact = projected.decimals[spec.operand.index];
      if (exact) {
        reads.push(exact);
        continue;
      }
    }
    if (callbacks && spec.operand.kind === "hostFunc") {
      const slot = callbacks.slots[next++];
      if (!slot || slot.node !== spec.operand) return;
      const source = slot.sameResult ?? slot;
      reads.push({ lane: source.lanes.numeric!, member: source.member, price: slot.foldPrice });
      continue;
    }
    const projection = callbacks?.floats?.get(spec.operand);
    // A sibling can be ordinary floating-point SQL, including a bare
    // column. Preserve cast and arithmetic charges at each reached node.
    const sql =
      !projection && floatAccumulator(spec)
        ? floatProjection(spec.operand, { types }, undefined, 6, {
            bind: () => undefined,
            charge: (units) => {
              charges.pending += units;
            },
          })
        : null;
    const packed = projection?.packed ?? sql?.packed;
    if (packed) {
      next += projection?.slots ?? 0;
      bound += sql?.cost ?? 0n;
      if (projected) {
        const read = packed(projected);
        if (!read) return;
        reads.push(read);
        continue;
      }
      let read: FloatRead | undefined;
      binders.push((p) => {
        read = packed(p);
        return !!read;
      });
      reads.push((offset) => read!(first + offset));
      continue;
    }
    if (!integerAccumulator(spec)) return;
    remaining = 64;
    const read = bind(spec.operand);
    if (!read) return;
    reads.push(read);
  }
  // The callback admission proof already includes all fixed call prices.
  // Without callbacks only operators, filter and accumulator work remain.
  const limit = (bound + filter + conditions) * BigInt(FOLD_BATCH_ROWS);
  if (limit > BigInt(Number.MAX_SAFE_INTEGER)) return;
  const charges = callbacks?.charges ?? new FoldCharges(limit, filter);
  const group = key === undefined ? undefined : column(key);
  let scratch: Float64Array | undefined;
  // Decode the key once, including when another operand uses it. A wide
  // integer outside the safe range leaves the exact reader in charge.
  const decodeKeys = (size: number, selected: FoldSelection | null, meter: Meter) => {
    if (selected?.keys) {
      keys = selected.keys;
      keyOffset = first - selected.first;
    } else {
      scratch ??= new Float64Array(FOLD_BATCH_ROWS);
      keys = decodeWindow(leaf, key!, first, first + size, scratch, meter) ? scratch : undefined;
      keyOffset = 0;
    }
    return keys;
  };
  let ready = false;
  const start = (p: PackedLeaf, row: number) => {
    first = row;
    if (leaf === p) return ready;
    leaf = p;
    ready = false;
    for (const bind of binders) if (!bind(p)) return false;
    ready = true;
    return true;
  };
  return {
    kind: "ordered" as const,
    start,
    reads,
    column,
    group,
    decodeKeys,
    charges,
    fill: undefined,
  };
}

// Whether `e` is free and cannot raise, so a prefetch may evaluate it without a meter: a column or
// outer-column reference, a parameter, or a scalar constant (not a row/array/range constant).
function triviallyEvaluable(e: RExpr): boolean {
  switch (e.kind) {
    case "column":
    case "outerColumn":
    case "param":
    case "constInt":
    case "constFloat":
    case "constBool":
    case "constText":
    case "constBpchar":
    case "constDecimal":
    case "constEnum":
    case "constHost":
    case "constTimestamp":
    case "constTimestamptz":
    case "constDate":
    case "constInterval":
    case "constJson":
    case "constJsonb":
    case "constJsonPath":
    case "constNull":
      return true;
    default:
      return false;
  }
}

// A packed gather accepts only ready arguments. Bind the other calls
// through the projected consumer, which prepares selected operands.
export function needsArgumentColumns(spec: AggSpec): boolean {
  const e = spec.operand;
  return e?.kind === "hostFunc" && !e.args.every(triviallyEvaluable);
}

// Whether a column argument's stored value is still unfetched (a deferred large value,
// large-values.md §14): resolving it is engine I/O that can raise, so the prefetch leaves that row to
// replay (extensibility.md §4.2.1 rule 2).
function unfetchedArg(a: RExpr, row: Row, env: EvalEnv): boolean {
  if (a.kind === "column") return row[a.index]!.kind === "unfetched";
  if (a.kind === "outerColumn") {
    return env.outer[env.outer.length - a.level]![a.index]!.kind === "unfetched";
  }
  return false;
}

// Collect the eligible call nodes reachable from `e` (extensibility.md §4.2.1): a batch-kernel,
// non-volatile host call with at least one argument, all trivially evaluable, reached only through
// nodes that evaluate every operand (a cast, unary minus, NOT, IS [NOT] NULL, arithmetic, comparison).
function collect(e: RExpr, registry: HostFunctions, out: Slot[]): void {
  switch (e.kind) {
    case "hostFunc":
      // A zero-argument call is never prefetched: its kernel receives no columns, so it could not
      // learn the batch's row count.
      // A call whose prepare failed fails at its first call, which replay reaches.
      if (
        e.args.length > 0 &&
        e.fn.batchable() &&
        !(e.info?.prep?.failed ?? false) &&
        e.args.every(triviallyEvaluable)
      ) {
        out.push({
          node: e,
          foldPrice: Number(e.fn.cost),
          base: 0,
          valid: 0,
          member: [],
          results: [],
          failure: null,
          cols: e.args.map((): Value[] => []),
          rowVals: new Array<Value>(e.args.length),
          lanes: new HostLaneScratch(),
          sizes: [],
          ctx: new HostContext(),
          disabled: false,
        });
      }
      return;
    case "cast":
    case "neg":
    case "not":
    case "isNull":
      collect(e.operand, registry, out);
      return;
    case "arith":
    case "compare":
      collect(e.lhs, registry, out);
      collect(e.rhs, registry, out);
      return;
    default:
      return;
  }
}

// The prefetched host-function outcomes of one evaluation site (extensibility.md §4.2.1).
export class HostBatch {
  // The site's current row index, set by setRow before each row's evaluation.
  private row = 0;
  // One pass has a single leaf, start and selection. An interrupted
  // pass cannot donate pending inputs to the next one.
  private pass = 0;
  private borrowedPositions = false;
  private readonly slots: Slot[];
  private readonly registry: HostFunctions;
  private arithmeticCost = 0n;
  private floatPrograms?: FloatPrograms;
  private charges?: FoldCharges;
  private composed?: Map<
    RExpr,
    (m: Meter, at: ColumnAt, leaf?: PackedLeaf) => bigint | null | undefined
  >;

  private constructor(slots: Slot[], registry: HostFunctions) {
    this.slots = slots;
    this.registry = registry;
  }

  // The batch for a site that evaluates every expression of `exprs` once per row, or null when no call
  // in them is eligible (§4.2.1).
  static forExprs(exprs: RExpr[], registry: HostFunctions | null): HostBatch | null {
    if (registry === null) return null;
    const slots: Slot[] = [];
    for (const e of exprs) collect(e, registry, slots);
    return slots.length === 0 ? null : new HostBatch(slots, registry);
  }

  static forFold(
    keys: RExpr[],
    specs: AggSpec[],
    env: EvalEnv,
    types: ColType[],
    filters?: AggregateFilters,
  ): HostBatch | null {
    const registry = env.exec.session.environment.hostFunctions();
    if (registry === null) return null;
    const slots: Slot[] = [];
    for (const e of keys) collect(e, registry, slots);
    if (keys.length === 1 && slots[0] && slots[0].node === keys[0] && numericOperand(slots[0].node))
      slots[0].lanes.numeric = { answered: 0 };
    // Discover the call sites before binding any operand. A plain
    // arithmetic sibling can appear on either side of a callback.
    const starts = specs.map((s, i) => {
      const start = slots.length;
      const selection = filters?.masks[i];
      if (!s.operand || (s.filter && !selection)) return start;
      collect(s.operand, registry, slots);
      if (selection) for (let j = start; j < slots.length; j++) slots[j]!.selection = selection;
      return start;
    });
    if (!slots.length) return null;
    const batch = new HostBatch(slots, registry);
    for (const [i, s] of specs.entries()) {
      if (!s.operand) continue;
      const start = starts[i]!;
      const end = starts[i + 1] ?? slots.length;
      const slot = start < end ? slots[start] : undefined;
      if (slot && slot.node === s.operand && numericOperand(slot.node, s))
        slot.lanes.numeric = { answered: 0 };
      else if (
        floatAccumulator(s) &&
        ((s.operand.kind === "arith" && isFloat(s.operand.result)) ||
          (s.operand.kind === "cast" && isFloat(s.operand.target)))
      ) {
        batch.bindFloat(s.operand, slots.slice(start, end), types);
      } else if (
        integerAccumulator(s) &&
        (s.operand.kind === "arith" || s.operand.kind === "neg")
      ) {
        batch.bindArithmetic(s.operand, slots.slice(start, end), types, env.params);
      }
    }
    if (slots.length > 1) linkPackedInputs(slots);
    return batch;
  }

  // Only complete, fixed-price operands can share the budget proof.
  // An i64 input summed over an i64 row count spans at most ten
  // base-10000 groups. Use the actual work at each transition.
  bindCharges(
    specs: AggSpec[],
    filter: bigint,
    grouped: boolean,
    conditions = 0n,
  ): FoldCharges | undefined {
    if (this.slots.some(({ node }) => node.fn.perByte !== 0n || node.info?.prep)) return;
    let bound = this.arithmeticCost + (grouped ? COSTS.stateEntry : 0n);
    for (const spec of specs) {
      const e = spec.operand;
      if (!e) continue;
      if (e.kind === "hostFunc" && this.slots.some((s) => s.node === e && s.lanes.numeric))
        bound += e.fn.cost;
      else if (e.kind !== "column" && !this.composed?.has(e) && !this.floatPrograms?.has(e)) return;
      if (spec.plan === "sumDecimal" || spec.plan === "avg") bound += 9n * COSTS.decimalWork;
    }
    const window = (bound + filter + conditions) * BigInt(FOLD_BATCH_ROWS);
    if (window > BigInt(Number.MAX_SAFE_INTEGER)) return;
    this.charges = new FoldCharges(window, filter);
    return this.charges;
  }

  // Bind complete typed lanes for the aggregate operands. Only a successful packed
  // gather proves that a missing position is a rejection or a strict NULL.
  // On any decline, keep all prefetched outcomes live for the row reader.
  bindReduction(
    specs: AggSpec[],
    types: ColType[],
    params: Value[],
    key?: number,
    projected?: ProjectedColumns,
  ) {
    if (!this.charges) return;
    let repeated = false;
    for (const slot of this.slots) {
      if (!slot.lanes.numeric) return;
      if (slot.sameResult) repeated = true;
      if (projected && slot.node.argTypes !== slot.node.fn.argTypes) return;
      for (const [j, arg] of slot.node.args.entries()) {
        if (arg.kind !== "column") continue;
        const t = types[arg.index];
        if (t?.kind !== "scalar" || t.host?.storedValid) return;
        if (projected) {
          const cls = slot.node.fn.laneForms!.args[j]!.cls;
          if (cls === "float32" || cls === "float64") {
            if (!projected.floats[arg.index] || t.host || !isFloat(t.scalar)) return;
          } else if (!integerColumn(t) || (cls !== "int16" && cls !== "int32" && cls !== "int64"))
            return;
        }
      }
    }
    const fill = (
      first: number,
      end: number,
      at: ColumnAt,
      env: EvalEnv,
      meter: Meter,
      leaf: PackedLeaf | undefined,
      selected: FoldSelection | null,
    ): boolean => {
      this.pass++;
      // A prior window can still supply ordinary reads after a partial
      // fill. Check every reader before overwriting any shared snapshot.
      if (repeated)
        for (const slot of this.slots) {
          if (slot.disabled || (slot.valid > 0 && first < slot.base + slot.valid)) return false;
        }
      for (const slot of this.slots) {
        if (!repeated && (slot.disabled || (slot.valid > 0 && first < slot.base + slot.valid)))
          return false;
        if (slot.sameResult) {
          const owner = slot.sameResult;
          const lane = slot.lanes.numeric!;
          slot.base = first;
          slot.valid = end - first;
          slot.failure = null;
          // A successful direct reduction only reads the owner's
          // positions. The row reader marks answers consumed, so give
          // it independent maps only on a partial fill or handover.
          slot.member.length = 0;
          this.borrowedPositions = true;
          lane.answered = owner.lanes.numeric!.answered;
          lane.values = owner.snapshot;
          continue;
        }
        const complete = this.prefetch(
          slot,
          first,
          at,
          end,
          env,
          meter,
          meter.headroom(),
          leaf,
          slot.selection ?? selected ?? undefined,
          projected,
        );
        if (!complete) return false;
        if (slot.snapshot) {
          const lane = slot.lanes.numeric!;
          if (lane.answered) slot.snapshot.set(lane.values! as Float32Array | Float64Array);
          lane.values = slot.snapshot;
        }
      }
      return true;
    };
    if (
      projected ||
      key !== undefined ||
      this.composed ||
      this.floatPrograms ||
      specs.some((s) => s.filter || s.operand?.kind !== "hostFunc")
    ) {
      const window = bindOrderedFold(
        specs,
        types,
        params,
        key,
        0n,
        0n,
        {
          slots: this.slots,
          charges: this.charges,
          floats: this.floatPrograms,
        },
        projected,
      );
      return window && { ...window, fill };
    }
    if (specs.length !== this.slots.length) return;
    const pairs = repeated ? floatPairs(this.slots, specs) : undefined;
    const lanes: FoldLane[] = [];
    let price = 0;
    for (const [i, slot] of this.slots.entries()) {
      const spec = specs[i]!;
      if (spec.operand !== slot.node) return;
      // SUM's bounded prefix check assumes at most 32 input bits.
      if (spec.plan === "sumInt" && slot.node.fn.laneForms!.result.cls === "int64") return;
      price += slot.foldPrice;
      lanes.push(slot.lanes.numeric!);
    }
    return { kind: "direct" as const, lanes, price, fill, pairs };
  }

  // Make row `i` of the site current. When a slot's chunk does not settle it, prefetch a new chunk
  // starting at `i` over rows[i..end) (at most HOST_BATCH_ROWS rows, further capped by the meter's
  // headroom).
  setRow(
    i: number,
    rows: Row[] | ColumnAt,
    end: number,
    env: EvalEnv,
    meter: Meter,
    leaf?: PackedLeaf,
    selected?: FoldSelection,
  ): void {
    if (this.borrowedPositions) {
      for (const slot of this.slots) {
        if (!slot.sameResult || !slot.valid || slot.member.length) continue;
        const source = slot.sameResult.member;
        slot.member.length = slot.valid;
        for (let j = 0; j < slot.valid; j++) slot.member[j] = source[j]!;
      }
      this.borrowedPositions = false;
    }
    this.row = i;
    this.pass++;
    for (const slot of this.slots) {
      if (slot.disabled || (slot.selection && slot.selection.first < 0)) continue;
      if (i < slot.base || i >= slot.base + slot.valid) {
        const active = this.charges?.active;
        if (active) this.charges!.flush(meter);
        this.prefetch(
          slot,
          i,
          rows,
          end,
          env,
          meter,
          meter.headroom(),
          leaf,
          slot.selection ?? selected,
        );
        if (active) this.charges!.begin(meter);
      }
    }
  }

  // Forget every chunk — the site's row indexes restart (a new read-ahead window).
  reset(): void {
    this.borrowedPositions = false;
    for (const slot of this.slots) slot.valid = 0;
  }

  // keepSlots drops the slots whose call node keep rejects, returning null when none is left.
  keepSlots(keep: (call: HostFuncNode) => boolean): HostBatch | null {
    const kept = this.slots.filter((slot) => keep(slot.node));
    return kept.length === 0 ? null : new HostBatch(kept, this.registry);
  }

  private ready(slot: Slot): boolean {
    const i = this.row - slot.base;
    if (slot.disabled || i < 0 || i >= slot.valid) return false;
    const b = slot.member[i]!;
    if (b < 0) return false;
    const direct = slot.lanes.numeric;
    if (direct ? b < direct.answered : slot.results[b] !== undefined) return true;
    return slot.failure !== null && b === (direct?.answered ?? slot.results.length);
  }

  private readySlot(node: RExpr): Slot | undefined {
    for (const slot of this.slots) {
      if (slot.node === node) return this.ready(slot) ? slot : undefined;
    }
    return undefined;
  }

  // A direct call whose outcome is ready needs no second column decode.
  // Normal evaluation still takes it, charges the call and checks its type.
  covers(node: RExpr): boolean {
    return node.kind === "hostFunc" && this.readySlot(node) !== undefined;
  }

  // The prefetched result of call node `node` for the current row, or undefined when the batch cannot
  // answer it (the caller then calls the kernel for this row alone). A hit first charges the row's
  // size-scaled argument cost, measured by the prefetch, on m and guards — where the batch-of-one
  // call charges it, before its kernel. The row the kernel reported failing then throws its error
  // here. An outcome is taken once.
  take(node: RExpr, m: Meter): Value | undefined {
    const slot = this.readySlot(node);
    if (!slot) return undefined;
    const b = this.consume(slot, m);
    if (slot.lanes.numeric) {
      const f = slot.node.fn;
      return laneResultValue(f.laneForms!.result, f.result, slot.lanes.numeric.values!, b)!;
    }
    return slot.results[b];
  }

  // At a fold root the accumulator can read the unboxed carrier. Settle
  // the expression's cost here where evalHostFuncNode would have done so.
  takeNumber(node: RExpr, m: Meter): number | bigint | undefined {
    if (node.kind !== "hostFunc" || !node.fn.laneForms) return undefined;
    const slot = this.readySlot(node);
    if (!slot?.lanes.numeric) return undefined;
    const b = this.consumeFold(slot, m);
    return slot.lanes.numeric.values![b];
  }

  private consumeFold(slot: Slot, m: Meter): number {
    if (this.charges?.active) {
      this.charges.pending += slot.foldPrice;
      cancellationCheckpoint();
    } else m.chargeGuard(slot.node.fn.cost);
    return this.consume(slot, m);
  }

  takeFold(
    node: RExpr,
    m: Meter,
    at: ColumnAt,
    leaf?: PackedLeaf,
  ): number | bigint | null | undefined {
    const result =
      node.kind === "hostFunc" ? this.takeNumber(node, m) : this.composed?.get(node)?.(m, at, leaf);
    // A missing slot may require ordinary evaluation, including I/O.
    if (result === undefined) this.charges?.flush(m);
    return result;
  }

  // Use the ordinary checked floating tree, with a distinct compact
  // output lane at each eligible call. Only a complete gather can run it.
  private bindFloat(root: RExpr, calls: Slot[], types: ColType[]): void {
    let next = 0;
    const projection = floatProjection(root, { types }, undefined, 6, {
      bind: (node) => {
        const slot = calls[next++];
        if (!slot || slot.node !== node) return;
        return (i) => {
          this.charges!.pending += slot.foldPrice;
          const pos = (slot.sameResult ?? slot).member[i - slot.base]!;
          return pos < 0 ? null : (slot.lanes.numeric!.values![pos]! as number);
        };
      },
      charge: (units) => {
        this.charges!.pending += units;
      },
    });
    if (!projection?.packed || next !== calls.length) return;
    this.arithmeticCost += projection.cost;
    for (const slot of calls) slot.lanes.numeric = { answered: 0 };
    this.floatPrograms ??= new Map();
    this.floatPrograms.set(root, { packed: projection.packed, slots: calls.length });
  }

  // Bind a small expression tree once. Each call has its own prefetched
  // slot in left-to-right order, even for two identical subexpressions.
  private bindArithmetic(root: RExpr, calls: Slot[], types: ColType[], params: Value[]): void {
    let next = 0;
    let remaining = 64;
    // Prefixes follow the evaluator's entry order. On an error the last
    // entered node gives the debit without revisiting any operands.
    const fixed = calls.every(({ node }) => node.fn.perByte === 0n && !node.info?.prep);
    let total = 0n;
    let reached = 0n;
    const bind = (e: RExpr): IntegerRead | null => {
      if (--remaining < 0) return null;
      switch (e.kind) {
        case "arith": {
          if (!isInteger(e.result) || e.kreg?.hostResult?.valueKind) return null;
          const cost = operatorCost(e.op);
          total += cost;
          const prefix = total;
          const left = bind(e.lhs);
          const right = bind(e.rhs);
          if (!left || !right) return null;
          return (m, at, leaf) => {
            if (fixed) reached = prefix;
            else {
              m.guard();
              m.charge(cost);
            }
            const a = left(m, at, leaf);
            const b = right(m, at, leaf);
            return a === null || b === null ? null : checkedIntegerArith(e, a, b);
          };
        }
        case "neg": {
          if (!isInteger(e.result) || e.kreg?.hostResult?.valueKind) return null;
          const cost = operatorCost("neg");
          total += cost;
          const prefix = total;
          const child = bind(e.operand);
          if (!child) return null;
          return (m, at, leaf) => {
            if (fixed) reached = prefix;
            else {
              m.guard();
              m.charge(cost);
            }
            const x = child(m, at, leaf);
            return x === null ? null : checkedIntegerNeg(e, x);
          };
        }
        case "column": {
          const c = e.index;
          if (!integerColumn(types[c])) return null;
          return (m, at, leaf) => {
            if (!fixed) m.guard();
            if (leaf) {
              const x = leaf.numSlot(this.row, c);
              if (!Number.isNaN(x)) return x === Infinity ? null : BigInt(x);
            }
            // A wider integer bypasses the safe-number slot. Fixed-width
            // integer columns never require a deferred page read.
            return integerValue(at(this.row, c)!);
          };
        }
        case "constInt":
        case "constNull":
        case "constHost":
        case "param": {
          const v = e.kind === "param" ? params[e.index] : e.kind === "constHost" ? e.value : null;
          if (
            v &&
            v.kind !== "null" &&
            v.kind !== "int" &&
            !(v.kind === "host" && v.int !== undefined)
          )
            return null;
          const x = v ? integerValue(v) : e.kind === "constInt" ? e.value : null;
          return (m) => {
            if (!fixed) m.guard();
            return x;
          };
        }
        case "hostFunc": {
          const slot = calls[next++];
          if (!slot || slot.node !== e || e.res !== undefined) return null;
          const result = e.fn.result;
          if (typeof result === "string" ? !isInteger(result) : !result.isInt || result.valueKind)
            return null;
          total += e.fn.cost;
          const prefix = total;
          return (m) => {
            if (fixed) reached = prefix;
            const b = fixed ? this.consume(slot, m) : this.consumeFold(slot, m);
            const typed = slot.lanes.numeric;
            if (typed) return BigInt(typed.values![b]!);
            return integerValue(hostCallResult(e, e.fn, slot.results[b]!));
          };
        }
        default:
          return null;
      }
    };
    const read = bind(root);
    if (!read || next !== calls.length) return;
    this.arithmeticCost += total;
    const price = Number(total);
    for (const slot of calls) if (numericOperand(slot.node)) slot.lanes.numeric = { answered: 0 };
    this.composed ??= new Map();
    this.composed.set(root, (m, at, leaf) => {
      // Decline before the first debit on a strict NULL, deferred argument
      // or context miss. Ordinary evaluation can still take the other slots.
      for (const slot of calls) if (!this.ready(slot)) return undefined;
      if (!fixed) return read(m, at, leaf);
      if (this.charges?.active) {
        cancellationCheckpoint();
        try {
          const x = read(m, at, leaf);
          this.charges.pending += price;
          return x;
        } catch (error) {
          this.charges.pending += Number(reached);
          throw error;
        }
      }
      if (m.pendingTrips(total)) return undefined;
      m.guard();
      try {
        return read(m, at, leaf);
      } finally {
        m.charge(reached);
      }
    });
  }

  private consume(slot: Slot, m: Meter): number {
    const i = this.row - slot.base;
    const b = slot.member[i]!;
    slot.member[i] = -1;
    if (b < slot.sizes.length) m.chargeGuard(slot.sizes[b]!);
    // A prepared call's prepare is charged at its first kernel call, where the batch-of-one call
    // charges it (a call whose prepare failed is never prefetched).
    const prep = slot.node.info?.prep ?? null;
    if (prep !== null) prep.settle(m);
    if (b < (slot.lanes.numeric?.answered ?? slot.results.length)) return b;
    throw slot.failure!.error;
  }

  // Resolve a repeated input once. Leave any argument conversion to the
  // existing Value gather. No callback runs on a miss.
  private gatherPacked(
    slot: Slot,
    leaf: PackedLeaf | undefined,
    start: number,
    env: EvalEnv,
    selected?: FoldSelection,
    projected?: ProjectedColumns,
  ): number | null {
    const call = slot.node;
    const hf = call.fn;
    if (!hf.laneForms || call.argTypes !== hf.argTypes) return null;
    slot.sources ??= [];
    const sources = slot.sources;
    let scratch: Meter | undefined;
    try {
      for (let j = 0; j < call.args.length; j++) {
        const a = call.args[j]!;
        if (a.kind === "column") sources[j] = a.index;
        else {
          if (unfetchedArg(a, [], env)) return null;
          scratch ??= new Meter();
          const v = evalExpr(a, [], env, scratch);
          if (v.kind === "unfetched") return null;
          sources[j] = v;
        }
      }
      if (projected)
        return slot.lanes.projected(
          hf.laneForms.args,
          sources,
          projected,
          slot.member,
          call.strict,
          selected,
        );
      return slot.lanes.packed(
        hf.laneForms.args,
        sources,
        leaf!,
        start,
        slot.member,
        call.strict,
        selected,
        slot.common,
        this.pass,
      );
    } catch {
      // The normal gather defers any read error to the row reaching the call.
      return null;
    }
  }

  private gather(
    slot: Slot,
    start: number,
    rows: Row[] | ColumnAt,
    env: EvalEnv,
    selected?: FoldSelection,
  ): number {
    const call = slot.node;
    const hf = call.fn;
    const strict = call.strict;
    const column = typeof rows === "function" ? rows : null;
    const member = slot.member;
    const n = member.length;
    // Gather the argument columns over the chunk rows whose arguments are all fetched, and non-NULL
    // for a strict call; `member` maps each chunk row to its batch row.
    const cols = slot.cols;
    for (const col of cols) col.length = 0;
    const vals = slot.rowVals;
    const sizes = slot.sizes;
    const scratch = new Meter();
    const empty: Row = [];
    let batchRows = 0;
    for (let k = 0; k < n; k++) {
      member[k] = -1;
      if (selected && !selected.keep[start + k - selected.first]) continue;
      const row = typeof rows === "function" ? empty : rows[start + k]!;
      let ok = true;
      for (let j = 0; j < call.args.length; j++) {
        const a = call.args[j]!;
        let v: Value | undefined;
        try {
          if (column && a.kind === "column") v = column(start + k, a.index);
          else if (!unfetchedArg(a, row, env)) v = evalExpr(a, row, env, scratch);
        } catch {
          // A later column decode can fail. Let its actual evaluation
          // report the error if the row passes WHERE and reaches this call.
          ok = false;
          break;
        }
        if (!v || v.kind === "unfetched" || (strict && v.kind === "null")) {
          ok = false;
          break;
        }
        vals[j] = v;
      }
      if (!ok) continue;
      for (let j = 0; j < vals.length; j++) cols[j]!.push(vals[j]!);
      if (hf.perByte > 0n) sizes.push(hf.sizeCharge(vals));
      member[k] = batchRows++;
    }
    return batchRows;
  }

  // Prefetch one slot's chunk starting at site row `start`. The kernel runs under a speculative
  // context on meter; a call that uses the context otherwise disables the slot (Slot.disabled).
  private prefetch(
    slot: Slot,
    start: number,
    rows: Row[] | ColumnAt,
    end: number,
    env: EvalEnv,
    meter: Meter,
    headroom: bigint | undefined,
    leaf?: PackedLeaf,
    selected?: FoldSelection,
    projected?: ProjectedColumns,
  ): boolean {
    const call = slot.node;
    const hf = call.fn;
    let n = Math.min(end - start, typeof rows === "function" ? FOLD_BATCH_ROWS : HOST_BATCH_ROWS);
    // Every replayed row charges at least the declared cost, so the kernel never runs on more rows
    // than the remaining budget could pay for, plus the one that trips it (§4.2.1).
    if (headroom !== undefined && hf.cost > 0n) {
      const cap = (headroom > 0n ? headroom : 0n) / hf.cost + 1n;
      if (cap < BigInt(n)) n = Number(cap);
    }
    slot.base = start;
    slot.valid = n;
    slot.failure = null;
    slot.results.length = 0;
    if (slot.lanes.numeric) slot.lanes.numeric.answered = 0;
    slot.sizes.length = 0;
    const member = slot.member;
    const copied = slot.copied;
    // Each call's own budget can shorten the requested range.
    const ready = copied?.pass === this.pass && member.length === n;
    member.length = n;
    const packed = ready
      ? copied.count
      : leaf || projected
        ? this.gatherPacked(slot, leaf, start, env, selected, projected)
        : null;
    // Forward pristine inputs before the host can write to them. Never
    // overwrite a position map that still serves an earlier prefetch.
    const next = slot.copyTo;
    if (
      packed !== null &&
      next &&
      !next.disabled &&
      (!next.valid || start >= next.base + next.valid)
    ) {
      next.member.length = n;
      for (let k = 0; k < n; k++) next.member[k] = member[k]!;
      if (packed) next.lanes.copyPacked(slot.lanes);
      next.copied!.pass = this.pass;
      next.copied!.count = packed;
    }
    const batchRows = packed ?? this.gather(slot, start, rows, env, selected);
    if (batchRows === 0) return packed !== null && n === end - start;
    if (packed !== null && hf.perByte > 0n)
      slot.lanes.sizeCharges(hf.laneForms!.args, hf.perByte, packed, slot.sizes);
    slot.ctx.bindFunc(hf, env.exec, env.rng, meter, call.coll, call.info ?? null, true);
    slot.failure =
      packed === null
        ? hf.callBatch(slot.ctx, slot.cols, batchRows, slot.results, slot.lanes, call.argTypes)
        : hf.runLanes(slot.ctx, batchRows, slot.results, slot.lanes);
    if (slot.ctx.abandoned) {
      // The kernel charged, reserved or failed through its context: those must happen at replay's
      // point, so the chunk is dropped and the site calls the kernel row by row.
      slot.disabled = true;
      slot.failure = null;
      slot.results.length = 0;
      slot.valid = 0;
      return false;
    }
    if (slot.failure !== null) {
      // The chunk settles through the failing row: a later row starts a new chunk.
      const failing = slot.lanes.numeric?.answered ?? slot.results.length;
      for (let k = 0; k < n; k++) {
        if (member[k] === failing) {
          slot.valid = k + 1;
          break;
        }
      }
      return false;
    }
    return packed !== null && n === end - start;
  }
}

// A pulled site's read-ahead window (extensibility.md §4.2.1 "In-hand and pulled sites"): rows read
// ahead of replay from a source whose pull is not a metered event, plus the site's batches over them.
// The site hands rows out one at a time with next() and evaluates each through its unchanged per-row
// pipeline.
export class ReadAhead {
  // The current window, in source order.
  rows: Row[] = [];
  // The window index of the next row to hand out.
  private pos = 0;
  // A source error met while filling the window — raised once every row read before it has been
  // handed out (exactly where the batch-of-one pull would have raised it), dropped if replay stops
  // first. `hasDeferred` distinguishes a thrown undefined.
  private deferred: unknown = undefined;
  private hasDeferred = false;
  // The source reported its end.
  private ended = false;
  // The site's WHERE prefetch, if its predicate has an eligible call.
  readonly filter: HostBatch | null;
  // The site's projection prefetch, if a projection item has an eligible call.
  readonly project: HostBatch | null;

  private constructor(filter: HostBatch | null, project: HostBatch | null) {
    this.filter = filter;
    this.project = project;
  }

  // The window for a site evaluating `filter` (if any) and `project` per row, or null when neither has
  // an eligible call — the site then pulls row by row as before.
  static forSite(
    filter: RExpr | null,
    project: RExpr[],
    registry: HostFunctions | null,
  ): ReadAhead | null {
    const f = filter === null ? null : HostBatch.forExprs([filter], registry);
    const p = HostBatch.forExprs(project, registry);
    return f === null && p === null ? null : new ReadAhead(f, p);
  }

  // Point the window at a new source (the next interval of an interval-set scan).
  restart(): void {
    this.rows = [];
    this.pos = 0;
    this.deferred = undefined;
    this.hasDeferred = false;
    this.ended = false;
  }

  // The window index of the next source row, refilling the window with up to `cap` rows from `pull`
  // (null at the source's end; a throw is a source error) once it is spent; null at the source's end;
  // or a throw of the deferred source error once every row read before it has been handed out.
  next(cap: number, pull: () => Row | null): number | null {
    return runSync(
      // biome-ignore lint/correctness/useYield: synchronous source adapted to the shared continuation path.
      this.nextSteps(cap, function* () {
        return pull();
      }),
    );
  }

  *nextSteps(cap: number, pull: () => Steps<Row | null>): Steps<number | null> {
    if (this.pos === this.rows.length) {
      if (this.hasDeferred) this.raiseDeferred();
      if (this.ended) return null;
      this.rows = [];
      this.pos = 0;
      this.filter?.reset();
      this.project?.reset();
      while (this.rows.length < Math.max(cap, 1)) {
        let row: Row | null;
        try {
          row = yield* pull();
        } catch (e) {
          // Cancellation unwinds the active continuation immediately; it is not a speculative
          // storage fault to replay after rows already held by the read-ahead window.
          if (e instanceof EngineError && e.code === "57014") throw e;
          this.deferred = e;
          this.hasDeferred = true;
          break;
        }
        if (row === null) {
          this.ended = true;
          break;
        }
        this.rows.push(row);
      }
      if (this.rows.length === 0) {
        if (this.hasDeferred) this.raiseDeferred();
        return null;
      }
    }
    return this.pos++;
  }

  // Make window row `i` current for `batch` (one of this window's, or null), prefetching from it if
  // needed.
  setRow(batch: HostBatch | null, i: number, env: EvalEnv, meter: Meter): void {
    batch?.setRow(i, this.rows, this.rows.length, env, meter);
  }

  private raiseDeferred(): never {
    const e = this.deferred;
    this.deferred = undefined;
    this.hasDeferred = false;
    throw e;
  }
}

// The read-ahead window size (extensibility.md §4.2.1): at most READ_AHEAD_ROWS; on a metered handle
// at most the rows the remaining budget could pay `unit` (the per-row charge replay makes first) for,
// plus the one that trips it; and at most `remaining` (when not null), the rows the site can still
// emit.
export function readAheadCap(meter: Meter, unit: bigint, remaining: bigint | null): number {
  let n = READ_AHEAD_ROWS;
  if (remaining !== null && remaining < BigInt(n)) n = Number(remaining > 1n ? remaining : 1n);
  const h = meter.headroom();
  if (h !== undefined && unit > 0n) {
    const payable = (h > 0n ? h : 0n) / unit;
    if (payable < BigInt(n)) n = Number(payable) + 1;
  }
  return n;
}

// HostRowWindow is an in-hand site's chunk of evaluation rows built from rows it holds in another
// shape (extensibility.md §4.2.1): RETURNING's [base | other] rows, MERGE's source rows placed in the
// [target | source] layout. The batch prefetches from the window, rebuilt (and the batch reset)
// whenever the site's row leaves it. Owned by one site; never shared.
export class HostRowWindow {
  readonly batch: HostBatch;
  // The site row index of rows[0].
  private base = 0;
  private rows: Row[] = [];

  constructor(batch: HostBatch) {
    this.batch = batch;
  }

  // Make site row i (of n) current for the window's batch, rebuilding the window from i (at most
  // HOST_BATCH_ROWS rows, each made by build) when i is outside it, and prefetching as needed. Returns
  // the window's row i.
  setRow(i: number, n: number, build: (k: number) => Row, env: EvalEnv, meter: Meter): Row {
    if (i < this.base || i >= this.base + this.rows.length) {
      this.base = i;
      this.rows = [];
      for (let k = i; k < n && k - i < HOST_BATCH_ROWS; k++) this.rows.push(build(k));
      this.batch.reset();
    }
    this.batch.setRow(i - this.base, this.rows, this.rows.length, env, meter);
    return this.rows[i - this.base]!;
  }
}

// HostValueRun is the prefetch of one registered cast's function over a run of values in hand — a
// per-value cast loop (extensibility.md §4.2.1): the loop replays its per-value charge, guard and
// result check unchanged and takes each value's kernel outcome from the run's current chunk. A
// single-row kernel or a volatile function is never prefetched: each value is then a batch-of-one
// call. Owned by one loop; never shared.
export class HostValueRun {
  private readonly hf: HostFuncEntry;
  // The executing engine the kernels' contexts read the session from.
  private readonly exec: Engine;
  // The speculative context a prefetch binds (host_context.ts).
  private readonly ctx = new HostContext();
  // Set once a prefetch's kernel used its context in a way that must happen at the value's own call
  // (Slot.disabled): every later value is a batch-of-one call.
  private noBatch = false;
  // The chunk's first value and how many values it settled (all of them, or through the value the
  // kernel reported failing).
  private base = 0;
  private valid = 0;
  // Per chunk value: its batch row, or -1 for a NULL value.
  private readonly member: number[] = [];
  private readonly col: Value[][] = [[]];
  private readonly results: Value[] = [];
  private failure: HostBatchFailure | null = null;
  private readonly lanes = new HostLaneScratch();

  constructor(hf: HostFuncEntry, exec: Engine) {
    this.hf = hf;
    this.exec = exec;
  }

  // callOne answers value v with a batch-of-one call under a context on meter.
  private callOne(v: Value, meter: Meter): Value {
    const hf = this.hf;
    const frame = hf.takeFrame();
    frame.args[0] = v;
    frame.ctx.bindFunc(
      hf,
      this.exec,
      this.exec.session.statementRng(),
      meter,
      null,
      hf.staticInfo,
      false,
    );
    return checkHostResult(hf.result, hf.callFrame(frame));
  }

  // call returns the cast function's checked result for value k (non-NULL) of a run of n values,
  // where at(j) reads value j. The loop passes its meter, whose headroom caps a chunk at the values it
  // could pay the declared cost for, plus the one that trips it, when capped is set; the kernel's
  // context charges it either way.
  call(k: number, n: number, at: (j: number) => Value, meter: Meter, capped: boolean): Value {
    const hf = this.hf;
    if (!hf.batchable() || this.noBatch) return this.callOne(at(k), meter);
    if (k < this.base || k >= this.base + this.valid) {
      this.prefetch(k, n, at, meter, capped);
      if (this.noBatch) return this.callOne(at(k), meter);
    }
    const b = this.member[k - this.base]!;
    if (b >= 0 && b < this.results.length) return checkHostResult(hf.result, this.results[b]!);
    if (b === this.results.length && this.failure !== null) throw this.failure.error;
    // Unreachable for a non-NULL value inside the settled chunk; answer it alone to be safe.
    return this.callOne(at(k), meter);
  }

  // Call the kernel once over the non-NULL values of the chunk starting at value start, under a
  // speculative context; a call that uses the context sets noBatch instead.
  private prefetch(
    start: number,
    n: number,
    at: (j: number) => Value,
    meter: Meter,
    capped: boolean,
  ): void {
    const hf = this.hf;
    let size = Math.min(n - start, HOST_BATCH_ROWS);
    if (capped && hf.cost > 0n) {
      const headroom = meter.headroom();
      if (headroom !== undefined) {
        const payable = (headroom > 0n ? headroom : 0n) / hf.cost;
        if (payable < BigInt(size)) size = Number(payable) + 1;
      }
    }
    this.base = start;
    this.valid = size;
    this.failure = null;
    this.results.length = 0;
    const member = this.member;
    member.length = size;
    const col = this.col[0]!;
    col.length = 0;
    for (let k = 0; k < size; k++) {
      const v = at(start + k);
      if (v.kind === "null") {
        member[k] = -1;
        continue;
      }
      member[k] = col.length;
      col.push(v);
    }
    if (col.length === 0) return;
    const ctx = this.ctx;
    ctx.bindFunc(hf, this.exec, this.exec.session.statementRng(), meter, null, hf.staticInfo, true);
    this.failure = hf.callBatch(ctx, this.col, col.length, this.results, this.lanes);
    if (ctx.abandoned) {
      this.noBatch = true;
      this.failure = null;
      this.results.length = 0;
      this.valid = 0;
      return;
    }
    if (this.failure !== null) {
      const failing = this.results.length;
      for (let k = 0; k < size; k++) {
        if (member[k] === failing) {
          this.valid = k + 1;
          break;
        }
      }
    }
  }
}
