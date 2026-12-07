// Host-function batch prefetch (spec/design/extensibility.md §4.2.1) — speculative batch, scalar
// replay. An evaluation site that already holds a chunk of rows asks HostBatch.setRow to call each
// eligible host function ONCE over the chunk's argument columns, then replays its ordinary
// row-at-a-time evaluation with the batch installed on the EvalEnv (env.hostBatch). The hostFunc eval
// case still charges, guards, and type-checks per row exactly as before, and evaluates its arguments
// and short-circuits NULL for any row the batch cannot answer; for a prefetched row it takes the
// kernel's outcome from the cache, skipping the argument evaluation that would charge nothing, raise
// nothing, and not short-circuit. So rows, cost, abort points, and errors are identical to
// batch-of-one by construction.
//
// A site that holds its rows (the "project" buffer) prefetches from them directly. A site that PULLS
// its rows (the streaming scan, the streaming sort / spool) first fills a ReadAhead window from its
// source — pulling is not a metered event there, and a source error is deferred to the row where the
// batch-of-one pull would have raised it (§4.2.1 "In-hand and pulled sites"). Mirrors
// impl/rust/src/executor/host_batch.rs.

import { Meter } from "./cost.ts";
import { evalExpr } from "./eval.ts";
import { EngineError } from "./errors.ts";
import { runSync, type Steps } from "./execution.ts";
import type { EvalEnv, RExpr } from "./executor.ts";
import {
  checkHostResult,
  type HostBatchFailure,
  type HostFuncEntry,
  type HostFunctions,
} from "./extension.ts";
import { HostLaneScratch } from "./host_lane.ts";
import type { Row } from "./storage.ts";
import type { Value } from "./value.ts";

// The largest chunk a site prefetches (extensibility.md §4.2.1).
export const HOST_BATCH_ROWS = 1024;

// The largest read-ahead window a pulled site fills (extensibility.md §4.2.1): every pulled row is a
// fresh allocation the window keeps alive only to batch, so the window stays small — still 64× fewer
// kernel crossings.
export const READ_AHEAD_ROWS = 64;

type HostFuncNode = Extract<RExpr, { kind: "hostFunc" }>;

// One eligible call node's prefetched outcomes over the site's current chunk.
type Slot = {
  // The call node itself (in the site's expression tree) — compared by identity. A node outside this
  // site's expression list (a subquery's) never matches.
  node: HostFuncNode;
  // The site row index of outcomes[0].
  base: number;
  // How many chunk rows the prefetch settled: the whole chunk, or through the row the kernel reported
  // failing. A row at or past base + valid starts a new chunk.
  valid: number;
  // Per chunk row: its batch row (an index into results, or results.length for the row the kernel
  // reported failing), or -1 — not prefetched (a NULL / unfetched argument) or already taken.
  member: number[];
  // The kernel's results for the leading batch rows it answered — the slot's own result buffer,
  // reused from chunk to chunk.
  results: Value[];
  // The error of batch row results.length, when the kernel did not answer every row.
  failure: HostBatchFailure | null;
  // The argument columns handed to the kernel, reused from chunk to chunk (a chunk's results are dead
  // once the next prefetch refills them), and one row's argument values while gathering.
  cols: Value[][];
  rowVals: Value[];
  // A lane kernel's argument and output lanes, reused from chunk to chunk as cols is.
  lanes: HostLaneScratch;
};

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
    case "constBytea":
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
      if (
        e.args.length > 0 &&
        registry.functionAt(e.id).batchable() &&
        e.args.every(triviallyEvaluable)
      ) {
        out.push({
          node: e,
          base: 0,
          valid: 0,
          member: [],
          results: [],
          failure: null,
          cols: e.args.map((): Value[] => []),
          rowVals: new Array<Value>(e.args.length),
          lanes: new HostLaneScratch(),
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
  private readonly slots: Slot[];
  private readonly registry: HostFunctions;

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

  // Make row `i` of the site current. When a slot's chunk does not settle it, prefetch a new chunk
  // starting at `i` over rows[i..end) (at most HOST_BATCH_ROWS rows, further capped by the meter's
  // headroom).
  setRow(i: number, rows: Row[], end: number, env: EvalEnv, meter: Meter): void {
    this.row = i;
    const headroom = meter.headroom();
    for (const slot of this.slots) {
      if (i < slot.base || i >= slot.base + slot.valid)
        this.prefetch(slot, i, rows, end, env, headroom);
    }
  }

  // Forget every chunk — the site's row indexes restart (a new read-ahead window).
  reset(): void {
    for (const slot of this.slots) slot.valid = 0;
  }

  // keepSlots drops the slots whose call node keep rejects, returning null when none is left.
  keepSlots(keep: (call: HostFuncNode) => boolean): HostBatch | null {
    const kept = this.slots.filter((slot) => keep(slot.node));
    return kept.length === 0 ? null : new HostBatch(kept, this.registry);
  }

  // The prefetched result of call node `node` for the current row, or undefined when the batch cannot
  // answer it (the caller then calls the kernel for this row alone). The row the kernel reported
  // failing throws its error here. An outcome is taken once.
  take(node: RExpr): Value | undefined {
    for (const slot of this.slots) {
      if (slot.node !== node) continue;
      const i = this.row - slot.base;
      if (i < 0 || i >= slot.valid) return undefined;
      const b = slot.member[i]!;
      if (b < 0) return undefined;
      slot.member[i] = -1;
      if (b < slot.results.length) return slot.results[b];
      if (b === slot.results.length && slot.failure !== null) throw slot.failure.error;
      return undefined;
    }
    return undefined;
  }

  // Prefetch one slot's chunk starting at site row `start`.
  private prefetch(
    slot: Slot,
    start: number,
    rows: Row[],
    end: number,
    env: EvalEnv,
    headroom: bigint | undefined,
  ): void {
    const call = slot.node;
    const hf = this.registry.functionAt(call.id);
    let n = Math.min(end - start, HOST_BATCH_ROWS);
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
    const member = slot.member;
    member.length = n;
    // Gather the argument columns over the chunk rows whose arguments are all non-NULL and fetched;
    // `member` maps each chunk row to its batch row.
    const cols = slot.cols;
    for (const col of cols) col.length = 0;
    const vals = slot.rowVals;
    const scratch = new Meter();
    let batchRows = 0;
    for (let k = 0; k < n; k++) {
      member[k] = -1;
      const row = rows[start + k]!;
      let ok = true;
      for (let j = 0; j < call.args.length; j++) {
        const a = call.args[j]!;
        if (unfetchedArg(a, row, env)) {
          ok = false;
          break;
        }
        let v: Value;
        try {
          v = evalExpr(a, row, env, scratch);
        } catch {
          ok = false;
          break;
        }
        if (v.kind === "null") {
          ok = false;
          break;
        }
        vals[j] = v;
      }
      if (!ok) continue;
      for (let j = 0; j < vals.length; j++) cols[j]!.push(vals[j]!);
      member[k] = batchRows++;
    }
    if (batchRows === 0) return;
    slot.failure = hf.callBatch(cols, batchRows, slot.results, slot.lanes);
    if (slot.failure !== null) {
      // The chunk settles through the failing row: a later row starts a new chunk.
      const failing = slot.results.length;
      for (let k = 0; k < n; k++) {
        if (member[k] === failing) {
          slot.valid = k + 1;
          break;
        }
      }
    }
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
          if (e instanceof EngineError && e.code() === "57014") throw e;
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

  constructor(hf: HostFuncEntry) {
    this.hf = hf;
  }

  // call returns the cast function's checked result for value k (non-NULL) of a run of n values,
  // where at(j) reads value j. A metered loop passes its meter, which caps a chunk at the values its
  // headroom could pay the declared cost for, plus the one that trips it; an unmetered loop passes
  // null.
  call(k: number, n: number, at: (j: number) => Value, meter: Meter | null): Value {
    const hf = this.hf;
    if (!hf.batchable()) return checkHostResult(hf.result, hf.callOne(at(k)));
    if (k < this.base || k >= this.base + this.valid) this.prefetch(k, n, at, meter);
    const b = this.member[k - this.base]!;
    if (b >= 0 && b < this.results.length) return checkHostResult(hf.result, this.results[b]!);
    if (b === this.results.length && this.failure !== null) throw this.failure.error;
    // Unreachable for a non-NULL value inside the settled chunk; answer it alone to be safe.
    return checkHostResult(hf.result, hf.callOne(at(k)));
  }

  // Call the kernel once over the non-NULL values of the chunk starting at value start.
  private prefetch(start: number, n: number, at: (j: number) => Value, meter: Meter | null): void {
    const hf = this.hf;
    let size = Math.min(n - start, HOST_BATCH_ROWS);
    if (meter !== null && hf.cost > 0n) {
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
    this.failure = hf.callBatch(this.col, col.length, this.results, this.lanes);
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
