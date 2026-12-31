// Deterministic cost meter (CLAUDE.md §13).
//
// A Meter accrues the execution cost of a query from the shared unit weights in COSTS
// (generated from spec/cost/schedule.toml). The cost of a given (query, database state)
// is fully deterministic and IDENTICAL across every core — a CLAUDE.md §8 divergence
// hotspot, asserted in the conformance corpus. The accrual sites (which executor /
// evaluator / storage line charges which unit) are hand-written here and in executor.ts;
// only the weights are shared data. See spec/design/cost.md.
//
// Every unit routes through the single charge() chokepoint, which enforces TWO independent
// ceilings (guard(), consulted at the unbounded-work points — per scanned row, per produced
// row, per expression node, per size-scaled decimal_work charge (immediately after it —
// cost.md §3), and per aggregate fold):
//
//   - Per-statement maxCost → 54P01 (spec/design/cost.md §6): the statement's own accrued
//     cost reaching the caller-set ceiling.
//   - Per-session lifetimeMaxCost → 54P02 (spec/design/session.md §5.4): the session's
//     CUMULATIVE cost reaching the budget. The meter live-charges its units into the
//     session's cumulative total (a shared LifetimeBudget object), so an aborted statement's
//     partial cost counts automatically and the cumulative is session state that survives a
//     transaction rollback.

import { cancellationCheckpoint } from "./cancel.ts";
import {
  CHARACTER_BYTES_PER_BLOCK,
  CHARACTER_CONTINUATIONS_PER_BLOCK,
  COSTS,
  DEFAULT_SCALAR_BYTES,
} from "./costs.ts";
import { EngineError, engineError } from "./errors.ts";
import { rowBytes, rowBytesMasked, valueBytes } from "./memsize.ts";
import type { Value } from "./value.ts";

// queryMemoryUnderflows counts releases that exceeded their account's balance — always an engine
// accounting bug. Read by the conformance harness's whole-corpus accounting mode
// (JED_CONFORMANCE_QUERY_MEMORY), which fails the record that caused it.
export const queryMemoryUnderflows = { count: 0 };

// queryMemoryPeak is the highest balance any account has reached since the conformance harness last
// reset it — the minimal passing maxQueryMemoryBytes of the record just run (memory.md §8).
export const queryMemoryPeak = { value: 0 };

// QueryAccount is a statement's live query-memory account (spec/design/memory.md §2): the running
// total and the budget (limit <= 0 ⇒ unlimited). Shared BY REFERENCE by every meter of the statement
// and by the cursor that outlives it, so all of them reserve against one total. Plain numbers: the
// logical bytes stay far below 2^53 (a huge limit is clamped to Number.MAX_SAFE_INTEGER).
export class QueryAccount {
  used = 0;
  // floor is the transaction's pending writes the account holds (memory.md §7): the opening balance,
  // moved by each within-statement sync (syncPending). The statement's releases return only what it
  // reserved, so none may take used below it. Shared with the account by every meter of the statement.
  floor = 0;
  readonly limit: number;

  constructor(limit = 0) {
    this.limit = limit;
  }

  // active reports whether the statement has a finite budget. Every admission site tests this first,
  // so the unlimited default computes no sizes.
  active(): boolean {
    return this.limit > 0;
  }

  // reserve adds bytes, or throws 54P05 when used + bytes > limit (equality allowed).
  reserve(bytes: number): void {
    if (this.tryReserve(bytes)) return;
    throw engineError(
      "query_memory_limit_exceeded",
      `query memory exceeded the limit of ${this.limit} bytes`,
    );
  }

  // tryReserve adds bytes if they fit; false (nothing reserved) when used + bytes > limit.
  tryReserve(bytes: number): boolean {
    if (this.limit <= 0) return true;
    if (bytes > this.limit - this.used) return false;
    this.used += bytes;
    if (this.used > queryMemoryPeak.value) queryMemoryPeak.value = this.used;
    return true;
  }

  // release returns bytes; never throws, never below the opening balance (floor). A release past the
  // statement's own balance is an accounting bug (a release without its reservation): clamp, and
  // count it.
  release(bytes: number): void {
    if (this.limit <= 0) return;
    if (bytes > this.used - this.floor) {
      queryMemoryUnderflows.count++;
      this.used = Math.min(this.floor, this.used);
      return;
    }
    this.used -= bytes;
  }

  // syncPending brings the held pending writes to pending, the transaction's current pending bytes
  // (the within-statement check, memory.md §7.3): growth is reserved and can throw 54P05; a shrink (a
  // write that displaced a version the transaction staged) returns the difference.
  syncPending(pending: number): void {
    if (this.limit <= 0) return;
    const floor = this.floor;
    if (pending > floor) {
      this.reserve(pending - floor);
    } else {
      this.used -= floor - pending;
    }
    this.floor = pending;
  }

  // admitRow admits a projected row (memory.md §5.1).
  admitRow(row: Value[]): void {
    if (this.limit > 0) this.reserve(rowBytes(row));
  }

  // releaseRow releases a projected row leaving engine ownership (memory.md §5.3).
  releaseRow(row: Value[]): void {
    if (this.limit > 0) this.release(rowBytes(row));
  }

  // measureRows is the bytes of a buffer of projected rows, or 0 when unlimited (nothing measured).
  measureRows(rows: Value[][]): number {
    if (this.limit <= 0) return 0;
    let n = 0;
    for (let i = 0; i < rows.length; i++) n += rowBytes(rows[i]!);
    return n;
  }
}

// StateCharge is the query-memory charge an operator-state structure holds (spec/design/memory.md §6):
// the bytes it has reserved against the statement's account and not yet returned. It is released
// explicitly at the structure's spec'd release point (TS has no destructors, so every owner names that
// point). Inert (and free) when the account is unlimited.
export class StateCharge {
  readonly acct: QueryAccount;
  held = 0;

  constructor(acct: QueryAccount = UNLIMITED_QUERY_ACCOUNT) {
    this.acct = acct;
  }

  // sibling is a fresh, empty charge against the same account (an inert charge stays inert).
  sibling(): StateCharge {
    return new StateCharge(this.acct);
  }

  // active reports whether the account has a finite budget — callers skip measuring otherwise.
  active(): boolean {
    return this.acct.limit > 0;
  }

  // reserve reserves bytes through meter, so a rejection consults the cost guard first (memory.md §6.7).
  reserve(meter: Meter, bytes: number): void {
    if (this.acct.limit <= 0) return;
    meter.reserveQuery(bytes);
    this.held += bytes;
  }

  // reserveDirect reserves bytes straight against the account, for a structure with no meter in reach;
  // the caller wraps the operation in Meter.costFirst (memory.md §6.7).
  reserveDirect(bytes: number): void {
    if (this.acct.limit <= 0) return;
    this.acct.reserve(bytes);
    this.held += bytes;
  }

  // tryReserveDirect reserves bytes straight against the account if they fit, for a spill-capable
  // structure: false (nothing reserved) tells it to spill instead of throwing 54P05 (memory.md §6.6).
  tryReserveDirect(bytes: number): boolean {
    if (this.acct.limit <= 0) return true;
    if (!this.acct.tryReserve(bytes)) return false;
    this.held += bytes;
    return true;
  }

  // release returns bytes of this structure's charge.
  release(bytes: number): void {
    if (this.acct.limit <= 0) return;
    this.acct.release(bytes);
    this.held -= bytes;
  }

  // releaseAll returns everything this structure still holds.
  releaseAll(): void {
    if (this.held !== 0) {
      this.acct.release(this.held);
      this.held = 0;
    }
  }
}

// UNLIMITED_QUERY_ACCOUNT is the default account of a meter with no session context: unlimited, so it
// is never mutated (every method returns before touching `used`).
export const UNLIMITED_QUERY_ACCOUNT = new QueryAccount(0);

// newQueryAccount starts a statement's account for the host setting: non-positive ⇒ the shared
// unlimited account (never mutated, so no allocation on the default path); a huge value clamps to
// Number.MAX_SAFE_INTEGER.
export function newQueryAccount(bytes: bigint): QueryAccount {
  if (bytes <= 0n) return UNLIMITED_QUERY_ACCOUNT;
  return new QueryAccount(
    bytes > BigInt(Number.MAX_SAFE_INTEGER) ? Number.MAX_SAFE_INTEGER : Number(bytes),
  );
}

// Stay in the exact integer range of number while possible (cost.md §4).
// Beyond it small = Infinity forces all checks through the original bigint
// counters, including when just one of the shared and statement totals is wide.
class CostCounter {
  small = 0;
  cap = Number.MAX_SAFE_INTEGER;
  private wide = 0n;
  private ceiling = 0n;
  constructor(limit: bigint = 0n) {
    this.limit = limit;
  }

  get total(): bigint {
    return this.small === Infinity ? this.wide : BigInt(this.small);
  }
  set total(value: bigint) {
    const n = Number(value);
    if (Number.isSafeInteger(n)) this.small = n;
    else {
      this.wide = value;
      this.small = Infinity;
    }
  }

  get limit(): bigint {
    return this.ceiling;
  }
  set limit(limit: bigint) {
    this.ceiling = limit;
    this.cap =
      limit > 0n ? Math.min(Number(limit), Number.MAX_SAFE_INTEGER) : Number.MAX_SAFE_INTEGER;
  }
}

// The session shares its live counter across all meters, including cursors
// and nested statements. Changes to the limit take effect immediately.
export { CostCounter as LifetimeBudget };

// Cost and cancellation errors must also stop a speculative executor.
export function executionStopped(error: unknown): boolean {
  return (
    !(error instanceof EngineError) ||
    error.state === "query_canceled" ||
    error.state === "cost_limit_exceeded" ||
    error.state === "session_cost_limit_exceeded"
  );
}

// MeterMark is a Meter's state at the start of a lane attempt that may be discarded (cost.md §6.1).
export type MeterMark = {
  accrued: bigint;
  nested: bigint;
  lifetime: bigint | undefined;
  scalarBytes: bigint;
  queryUsed: number;
  queryPeak: number;
};

// Meter accrues deterministic execution cost and enforces an optional per-statement ceiling AND an
// optional per-session budget (CLAUDE.md §13; spec/design/session.md §5.4). Threaded through the
// executor and the recursive expression evaluator; the accrued (per-statement) total is reported on
// Outcome, while the session cumulative is updated live through LifetimeBudget.
export class Meter {
  // Observations survive a discarded execution attempt. Never inspect
  // them when choosing kernels or deciding resource admission.
  declare paths?: import("./execution_paths.ts").PathProfile;
  // nested is the total of this meter's nested charges (chargeNested): a scratch meter's caller
  // forwards it, so a subquery that unmetered work runs on first use still charges the statement
  // (cost.md "Subqueries").
  nested = 0n;
  scalarBytes = { used: 0n };
  scalarLimit = DEFAULT_SCALAR_BYTES;
  reserveScalar(bytes: bigint): void {
    const limit = this.scalarLimit > 0n ? this.scalarLimit : DEFAULT_SCALAR_BYTES;
    if (bytes > limit - this.scalarBytes.used)
      throw engineError(
        "scalar_memory_limit_exceeded",
        `scalar allocations exceeded the limit of ${limit} bytes`,
      );
    this.scalarBytes.used += bytes;
  }

  // The statement's live query-memory account (spec/design/memory.md §2), shared by every meter of
  // the statement like scalarBytes; an unlimited account never computes a size.
  query: QueryAccount = UNLIMITED_QUERY_ACCOUNT;

  // queryMemoryActive reports whether the statement has a finite query-memory budget. Every admission
  // site tests this first, so the unlimited default computes no sizes.
  queryMemoryActive(): boolean {
    return this.query.limit > 0;
  }
  // reserveQuery reserves bytes of live query memory, or throws 54P05 (equality allowed). A rejected
  // reservation consults the meter's cost guard first, so a step that has already reached a cost
  // ceiling reports the cost error (memory.md §2) — even where the charging site itself does not
  // guard. A successful reservation adds no guard point.
  reserveQuery(bytes: number): void {
    try {
      this.query.reserve(bytes);
    } catch (e) {
      this.guard();
      throw e;
    }
  }
  // syncPending is the within-statement pending-write check (memory.md §7.3): bring the account's held
  // pending writes to pending. A rejected growth consults the cost guard first (memory.md §2).
  syncPending(pending: number): void {
    try {
      this.query.syncPending(pending);
    } catch (e) {
      this.guard();
      throw e;
    }
  }
  // releaseQuery returns bytes of live query memory; never throws, never below zero.
  releaseQuery(bytes: number): void {
    this.query.release(bytes);
  }
  // costFirst runs `fn` — work that reserves without this meter (a spill structure, sorter, or top-k
  // heap reserving through its StateCharge, memory.md §6.7) — and applies the cost-wins rule to a 54P05
  // it raises: the cost guard is consulted first, so a step that already reached a cost ceiling reports
  // the cost error. Sound at any point on the error's way out, because accrued cost only grows.
  costFirst<T>(fn: () => T): T {
    try {
      return fn();
    } catch (e) {
      if (e instanceof EngineError && e.state === "query_memory_limit_exceeded") this.guard();
      throw e;
    }
  }
  // stateCharge is a fresh operator-state charge against this statement's account (memory.md §6).
  stateCharge(): StateCharge {
    return new StateCharge(this.query);
  }
  // admitRow admits a projected row appended to a row buffer (memory.md §5.1).
  admitRow(row: Value[]): void {
    if (this.query.limit > 0) this.reserveQuery(rowBytes(row));
  }
  // admitRowMasked admits a pre-projection row under the plan's touched mask (memory.md §3).
  admitRowMasked(row: Value[], mask: boolean[]): void {
    if (this.query.limit > 0) this.reserveQuery(rowBytesMasked(row, mask));
  }
  // admitValue admits a value appended to a buffered row (memory.md §5.1).
  admitValue(v: Value): void {
    if (this.query.limit > 0) this.reserveQuery(valueBytes(v));
  }
  // releaseRow releases a discarded projected row.
  releaseRow(row: Value[]): void {
    if (this.query.limit > 0) this.query.release(rowBytes(row));
  }
  // releaseRowMasked releases a discarded pre-projection row under the plan's touched mask.
  releaseRowMasked(row: Value[], mask: boolean[]): void {
    if (this.query.limit > 0) this.query.release(rowBytesMasked(row, mask));
  }
  // releaseRows releases a whole discarded buffer of projected rows.
  releaseRows(rows: Value[][]): void {
    if (this.query.limit > 0) {
      let n = 0;
      for (let i = 0; i < rows.length; i++) n += rowBytes(rows[i]!);
      this.query.release(n);
    }
  }
  // releaseRowsMasked releases a whole discarded buffer of pre-projection rows under the mask.
  releaseRowsMasked(rows: Value[][], mask: boolean[]): void {
    if (this.query.limit > 0) {
      let n = 0;
      for (let i = 0; i < rows.length; i++) n += rowBytesMasked(rows[i]!, mask);
      this.query.release(n);
    }
  }

  // Total cost accrued so far FOR THIS STATEMENT (CLAUDE.md §13) — the figure reported on Outcome
  // and asserted by the `# cost:` directive.
  private readonly statement: CostCounter;
  get accrued(): bigint {
    return this.statement.total;
  }
  set accrued(value: bigint) {
    this.statement.total = value;
  }
  // The caller-set per-statement cost ceiling, or 0 (the default) for unlimited. A positive value
  // bounds an untrusted query: once accrued cost reaches it, the next guard() throws 54P01
  // (spec/design/cost.md §6). Carried from the session's maxCost setting (spec/design/api.md §8).
  get limit(): bigint {
    return this.statement.limit;
  }
  set limit(limit: bigint) {
    this.statement.limit = limit;
  }
  // The session lifetime budget (spec/design/session.md §5.4), or undefined for a meter with no
  // session context (the unit-test / scratch-meter path). When present, every charge() also accrues
  // into the session's cumulative total, and guard() throws 54P02 once it reaches the budget.
  lifetime: CostCounter | undefined;

  constructor(limit: bigint = 0n, lifetime?: CostCounter) {
    this.statement = new CostCounter(limit);
    this.lifetime = lifetime;
  }

  // Debit only the available budget. Further charges in the same batch
  // debit zero until guard reports the exhausted ceiling (cost.md §6).
  charge(units: bigint): void {
    if (!this.tryCharge(units)) this.chargeWide(units);
  }

  // Fused charge and guard. The common case proves that neither ceiling
  // was reached, leaving only the cancellation check.
  chargeGuard(units: bigint): void {
    if (this.tryCharge(units)) return cancellationCheckpoint();
    this.chargeWide(units);
    this.guard();
  }

  private tryCharge(units: bigint): boolean {
    const n = Number(units);
    const s = this.statement;
    const l = this.lifetime;
    // Both increments are nonnegative. Any unsafe sum exceeds cap.
    // Never derive the slow debit from a rounded value.
    const next = s.small + n;
    if (n >= 0 && next < s.cap && (!l || l.small + n < l.cap)) {
      s.small = next;
      if (l) l.small += n;
      return true;
    }
    return false;
  }

  private chargeWide(units: bigint): void {
    const l = this.lifetime;
    if (this.limit > 0n && units > this.limit - this.accrued) units = this.limit - this.accrued;
    if (l !== undefined && l.limit > 0n && units > l.limit - l.total) units = l.limit - l.total;
    // Adding nothing leaves both totals as they are.
    if (units <= 0n) return;
    this.accrued = saturatingCostAdd(this.accrued, units);
    if (this.lifetime !== undefined)
      this.lifetime.total = saturatingCostAdd(this.lifetime.total, units);
  }

  // chargeNested adds a nested execution's cost to this statement (cost.md §3 "Subqueries"): the
  // nested run already counted it toward the session's cumulative gauge and checked the lifetime
  // budget, so only the statement total, and its ceiling, take it here.
  chargeNested(units: bigint): void {
    this.nested = saturatingCostAdd(this.nested, units);
    if (this.limit > 0n && units > this.limit - this.accrued) units = this.limit - this.accrued;
    if (units <= 0n) return;
    this.accrued = saturatingCostAdd(this.accrued, units);
  }

  // mark records what a discarded lane attempt must give back (cost.md §6.1): the accrued cost, the
  // session cumulative total, the scalar-byte allowance, and the
  // query-memory balance (with the tooling peak).
  mark(): MeterMark {
    return {
      accrued: this.accrued,
      nested: this.nested,
      lifetime: this.lifetime?.total,
      scalarBytes: this.scalarBytes.used,
      queryUsed: this.query.used,
      queryPeak: queryMemoryPeak.value,
    };
  }

  // rewind restores a mark: the attempt made between the two leaves no trace on the meter. The caller
  // has closed everything the attempt produced, so its own releases ran first.
  rewind(mark: MeterMark): void {
    this.accrued = mark.accrued;
    this.nested = mark.nested;
    if (this.lifetime !== undefined && mark.lifetime !== undefined)
      this.lifetime.total = mark.lifetime;
    this.scalarBytes.used = mark.scalarBytes;
    if (this.query.limit > 0) {
      this.query.used = mark.queryUsed;
      // A discarded attempt's reservations are no part of what the statement needed (the tooling
      // peak is the minimal passing budget).
      queryMemoryPeak.value = mark.queryPeak;
    }
  }

  // refund takes back `units` a lane charged for work the row path would not yet have done when it
  // raised the same error (cost.md §6.2): the statement and session totals both give them up. Only
  // for an unmetered statement, where no ceiling has been crossed.
  refund(units: bigint): void {
    this.accrued -= units;
    if (this.lifetime !== undefined) this.lifetime.total -= units;
  }

  // pendingTrips reports whether `pending` cost a lane has earned but not yet charged would trip a
  // ceiling (cost.md §6.1): the lane stops its attempt there, within one batch of the ceiling.
  pendingTrips(pending: bigint): boolean {
    const s = this.statement;
    const l = this.lifetime;
    const n = Number(pending);
    if (s.small + n < s.cap && (!l || l.small + n < l.cap)) return false;
    const h = this.headroom();
    return h !== undefined && pending >= h;
  }

  // hasCeiling reports whether a per-statement maxCost or a session lifetime budget is armed.
  hasCeiling(): boolean {
    return this.limit > 0n || (this.lifetime !== undefined && this.lifetime.limit > 0n);
  }

  // headroom is the cost still payable before a ceiling trips — the smaller remaining per-statement /
  // lifetime budget — or undefined when neither is armed. Bounds how far a host-function batch
  // prefetch may run ahead of replay (extensibility.md §4.2.1).
  headroom(): bigint | undefined {
    const stmt = this.limit > 0n ? this.limit - this.accrued : undefined;
    const l = this.lifetime;
    const life = l !== undefined && l.limit > 0n ? l.limit - l.total : undefined;
    if (stmt !== undefined && life !== undefined) return stmt < life ? stmt : life;
    return stmt ?? life;
  }

  // Unlimited meters can defer charges without budget checkpoints.
  isUnmetered(): boolean {
    return this.limit <= 0n && (this.lifetime === undefined || this.lifetime.limit <= 0n);
  }

  // Direct charges stop at the first ceiling. Statement wins a tie.
  guard(): void {
    cancellationCheckpoint();
    const s = this.statement;
    const l = this.lifetime;
    if (s.small < s.cap && (!l || l.small < l.cap)) return;
    this.guardWide();
  }

  private guardWide(): void {
    const stmtOver = this.limit > 0n && this.accrued >= this.limit;
    const l = this.lifetime;
    const lifeOver = l !== undefined && l.limit > 0n && l.total >= l.limit;
    if (!stmtOver && !lifeOver) return;
    if (!stmtOver && l !== undefined) {
      throw engineError(
        "session_cost_limit_exceeded",
        `session exceeded the lifetime cost limit of ${l.limit} (accrued ${l.total})`,
      );
    }
    throw engineError(
      "cost_limit_exceeded",
      `query exceeded the cost limit of ${this.limit} (accrued ${this.accrued})`,
    );
  }
}

// smallMultiples returns k ↦ unit × k with the products for k < 64 built once, so a per-row charge
// of a small multiple of a cost unit builds no bigint.
export function smallMultiples(unit: bigint): (k: number) => bigint {
  const table: bigint[] = Array.from({ length: 64 }, (_, k) => unit * BigInt(k));
  return (k: number): bigint => (k < 64 ? table[k]! : unit * BigInt(k));
}

// Each Unicode scalar has one leading byte. The remaining UTF-8 bytes
// price multibyte work identically for packed and resident text.
const valueBlockCost = smallMultiples(COSTS.valueBlock);
export function characterCost(bytes: number, characters: number): bigint {
  return valueBlockCost(
    Math.floor(bytes / CHARACTER_BYTES_PER_BLOCK) +
      Math.floor((bytes - characters) / CHARACTER_CONTINUATIONS_PER_BLOCK),
  );
}

function saturatingCostAdd(a: bigint, b: bigint): bigint {
  const n = a + b;
  return n > 9223372036854775807n ? 9223372036854775807n : n;
}
