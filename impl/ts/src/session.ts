import { SpillSet } from "./blocking.ts";
import type { ActiveTx, SessionOptions, TxStatus } from "./snapshot.ts";
import { LifetimeBudget, Meter, newQueryAccount, type QueryAccount } from "./cost.ts";
import type { Environment } from "./environment.ts";
import { StmtRng, type TxClock, newTxClock } from "./seam.ts";
import type { SequenceDef } from "./catalog.ts";
import { Privileges } from "./privileges.ts";
import { Snapshot, requireCustomVarName, txStatusOf } from "./snapshot.ts";
import type { ZoneRef } from "./timezone.ts";
import {
  DEFAULT_MAX_SQL_LENGTH,
  DEFAULT_MAX_TEMP_STORAGE_BYTES,
  DEFAULT_TEMP_BUFFERS,
  type Engine,
  discardSafe,
  rexprCallsHost,
  distinctRowKey,
  exprCallsHostFunction,
  finalizeAcc,
  foldAcc,
  laneIntKey,
  needsEagerScan,
  newAccFromSpec,
} from "./executor.ts";
import { DEFAULT_WORK_MEM } from "./spill.ts";
import { resolveZone } from "./timezone.ts";
import { engineError } from "./errors.ts";
import type { PrivilegeSet } from "./privileges.ts";
import type { Acc, AggSpec, EvalEnv, ResolvedFrame, RExpr, SelectPlan } from "./executor.ts";
import type { Value } from "./value.ts";
import type { Row } from "./storage.ts";
import { nullValue } from "./value.ts";
import { DistinctOnRuns } from "./window.ts";
import {
  evalExpressionsMaybeSteps,
  evalExprMaybeSteps,
  evalFilterMaybeSteps,
  isPendingEval,
} from "./eval.ts";
import {
  COOPERATE,
  runSync,
  sequenceSteps,
  shouldCooperate,
  syncStepIterator,
  type SequenceSteps,
  type StepIterator,
  type Steps,
} from "./execution.ts";
import { HostBatch, ReadAhead, readAheadCap } from "./host_batch.ts";
import { COSTS, DEFAULT_SCALAR_BYTES } from "./costs.ts";
import { entryBytes } from "./memsize.ts";
import { chargeHashKeys } from "./key_meter.ts";
import type { TableStore } from "./storage.ts";
import type { KeyBound } from "./pmap.ts";
import type { Notifier, PendingEvent } from "./notify.ts";
import { rexprCallsHostDef } from "./funcdef.ts";

// ReadPin is a writable-CTE read pin (spec/design/writable-cte.md §2): the pre-statement snapshot of
// each database domain a statement can read. A statement cannot attach or detach a database, so the
// attachment set is fixed for the pin's lifetime.
export interface ReadPin {
  main: Snapshot;
  temp: Snapshot;
  attached: Map<string, Snapshot>;
}

export class SessionState {
  maxScalarBytes: bigint;
  scalarBytes = { used: 0n };
  // The current statement's one StmtRng (entropy.md §5 "One StmtRng per statement"): the
  // once-resolved statement clock and the uuidv7 counter, shared by every evaluation the statement
  // makes. Replaced (never mutated in place) at each statement start like scalarBytes, so a frozen
  // cursor's session copy keeps its own statement's across later statements. Null until the first
  // statement (statementRng mints one on first use where there is no statement).
  stmtRng: StmtRng | null = null;
  // The current transaction's clock cell (entropy.md §1, transactions.md §7): the transaction clock
  // the now() family reads, which each StmtRng refers to. Transaction state: a fresh cell when an
  // explicit block begins (Engine.beginTx) and, outside one, at each statement start (the
  // autocommit statement's own transaction); savepoints never touch it. Replaced, never reset in
  // place, so a cursor's StmtRng keeps its transaction's cell after the transaction ends.
  txClock: TxClock | null = null;
  // The live query-memory budget per statement (spec/design/memory.md §2; <= 0n ⇒ unlimited, the
  // default) and the current statement's account, replaced at each statement start like scalarBytes.
  maxQueryMemoryBytes: bigint;
  queryAccount: QueryAccount;
  // The open transaction, or null under autocommit (transactions.md §4.1); the Idle/Open/Failed
  // status (session.md §2.2) is derived from this.
  tx: ActiveTx | null;
  // The execution-cost ceiling (CLAUDE.md §13; api.md §8), or 0n for unlimited. Bounds every statement
  // run on this session: its Meter aborts 54P01 the instant accrued cost reaches it.
  maxCost: bigint;
  // Recursive generated referential-action statement depth (constraints.md §6.6).
  fkActionDepth: number;
  // The per-session cumulative cost budget (spec/design/session.md §5.4) and the session's running
  // CUMULATIVE cost, held together in a LifetimeBudget object shared (by reference) with every
  // statement Meter, which live-charges into it — so partial cost of an aborted statement counts and
  // the cumulative survives the swap (TS swaps the session object by reference). SESSION state, not
  // snapshot state: the cumulative does NOT roll back with a transaction. The budget is 0n ⇒ unlimited
  // (track-only); a statement aborts 54P02 the instant lifetime.total reaches lifetime.limit.
  lifetime: LifetimeBudget;
  // The maximum input SQL length in bytes (CLAUDE.md §13; cost.md §7); 0 = unlimited; default
  // DEFAULT_MAX_SQL_LENGTH. Over-limit input is rejected 54000 at parse, before lexing.
  maxSqlLength: number;
  // Cross-process writer-gate deadline in milliseconds; zero waits indefinitely.
  lockTimeoutMs: number;
  // The work-memory budget in bytes (spec/design/spill.md §2): the memory a blocking operator holds
  // before it spills. 0 = unlimited; default DEFAULT_WORK_MEM. Never changes what a query observes.
  workMem: number;
  // The database handle's Environment (spec/design/environment.md): its loaded collations, casing
  // table, and zones, its host functions, and its random + clock sources. Every session of one handle
  // shares the handle's environment; a streaming cursor's frozen session shares it too.
  environment: Environment;
  // SESSION currval state (sequences.md §6): the last value nextval/setval(…,true) produced IN THIS
  // SESSION for each sequence (exact name). NOT in the snapshot, NOT persisted.
  sessionSeq: Map<string, bigint>;
  // SESSION lastval state (sequences.md §6): the exact name of the sequence the most recent
  // nextval ran on — null before the first nextval.
  sessionLastName: string | null;
  // Per-STATEMENT running sequence advances (sequences.md §4); flushed into the working snapshot on
  // success, discarded on error (the transactional rollback of the advance, §5).
  pendingSeq: Map<string, SequenceDef>;
  // Per-STATEMENT running currval updates → flushed into sessionSeq on success.
  pendingCurrval: Map<string, bigint>;
  // Per-STATEMENT running lastval update → flushed into sessionLastName on success.
  pendingLastName: string | null;
  // The authorization envelope (spec/design/session.md §5.3): the GRANT/REVOKE-style per-object
  // privilege model the host configures and the engine enforces (42501) at name resolution. A fresh
  // session is fully permissive (every table privilege, every function EXECUTE).
  privileges: Privileges;
  // Whether PERSISTENT DDL (CREATE/DROP/ALTER of persistent relations) is permitted on this session
  // (§5.3); a denied schema change is 42501. Default on. Its scope narrows with temporary tables
  // (temp-tables.md §5): allowTempDdl is the temp-scoped sibling gate.
  allowDdl: boolean;
  // Whether session-local TEMPORARY-table DDL is permitted (spec/design/temp-tables.md §5); a denied
  // temp DDL is 42501. Resolved at construction from opts.allowTempDdl (defaulting to allowDdl's value).
  allowTempDdl: boolean;
  // Whether a function definition may bind a host kernel (builtin-registration.md D12 item 5,
  // session.md §5.3); resolved at construction from opts.allowHostKernels, defaulting to allowDdl's
  // value.
  allowHostKernels: boolean;
  // The per-session temp-table RESIDENT budget in BYTES (temp-tables.md §6); 0 ⇒ never spill.
  tempBuffers: number;
  // The per-session temp-table storage CEILING in BYTES (temp-tables.md §7); 0 ⇒ unlimited. An
  // over-ceiling temp write aborts 54P03.
  maxTempStorageBytes: number;
  // The session-local TEMPORARY-table catalog + stores (spec/design/temp-tables.md §2): a Snapshot
  // holding only this session's temp tables, their stores, and their (UNIQUE) index stores. NEVER
  // serialized — only Engine.committed is written to the file, so a temp table makes ZERO file
  // writes. Private to this Session (it carries across the by-reference session swap and is invisible
  // to other sessions), dropped wholesale with the session. Transactional like the main snapshot: an
  // open transaction clones it into ActiveTx.tempWorking, adopted on a successful COMMIT, discarded on
  // ROLLBACK.
  tempCommitted: Snapshot;
  // The session variables (spec/design/session.md §6.1): PostgreSQL's GUC model scoped to the session
  // — a string→string map (PG GUCs are all text) the host sets (setVar/resetVar) and SQL reads with
  // current_setting. Custom (dotted) names only in v1. SESSION state, not snapshot state: it does NOT
  // roll back with a transaction (PG SET SESSION), and each session keeps its own map across the
  // by-reference swap (like the privilege envelope).
  vars: Map<string, string>;
  // The resolved session time zone (spec/design/session.md §6.2, timezones.md §9.4): the zone a
  // timestamptz is decomposed in by date_trunc / EXTRACT / the cross-family casts. Resolved once
  // (from opts.timeZone at construction, or setTimeZone) to a cheap ZoneRef (UTC = fixed 0); the
  // evaluator reads it via the active session. SESSION state (no storage effect).
  timeZone: ZoneRef;
  // The read pin for a data-modifying WITH statement (spec/design/writable-cte.md §2): the single
  // pre-statement snapshot of every database domain (main, session-local temp, each host attachment)
  // that every sub-statement reads, so the data-modifying CTEs and the primary cannot observe each
  // other's table writes (their writes still accumulate into the transaction's working sets). Set by
  // the writable-CTE orchestrator before the first sub-statement runs and cleared when it finishes
  // (success or error); null for every other statement, where reads fall through to the
  // working/committed snapshots as usual (readSnap, tempSnap, attachReadSnap).
  readPin: ReadPin | null;

  constructor(environment: Environment, opts: SessionOptions = {}) {
    this.environment = environment;
    this.tx = null;
    this.maxScalarBytes = opts.maxScalarBytes ?? 0n;
    this.maxQueryMemoryBytes = opts.maxQueryMemoryBytes ?? 0n;
    this.queryAccount = newQueryAccount(this.maxQueryMemoryBytes);
    this.maxCost = opts.maxCost ?? 0n;
    this.fkActionDepth = 0;
    this.lifetime = new LifetimeBudget(opts.lifetimeMaxCost ?? 0n);
    this.maxSqlLength = opts.maxSqlLength ?? DEFAULT_MAX_SQL_LENGTH;
    this.lockTimeoutMs = opts.lockTimeoutMs ?? 0;
    // 0 (or unset) ⇒ the default budget, not unlimited — the zero value stays a safe finite budget
    // (unlike maxCost/lifetimeMaxCost, whose default genuinely is 0 ⇒ unlimited). Unbounded/never-spill
    // is reached at runtime via setWorkMem(0). Matches Go/Rust (api.md §2.1).
    this.workMem = opts.workMem ? opts.workMem : DEFAULT_WORK_MEM;
    this.sessionSeq = new Map();
    this.sessionLastName = null;
    this.pendingSeq = new Map();
    this.pendingCurrval = new Map();
    this.pendingLastName = null;
    this.privileges = new Privileges();
    if (opts.defaultPrivileges !== undefined) {
      this.privileges.setDefaultTable(opts.defaultPrivileges);
    }
    this.allowDdl = opts.allowDdl ?? true;
    // Back-compat default-inheritance (temp-tables.md §5): an unset allowTempDdl takes allowDdl's
    // value, so a session configured before temp tables existed behaves as before.
    this.allowTempDdl = opts.allowTempDdl ?? this.allowDdl;
    this.allowHostKernels = opts.allowHostKernels ?? this.allowDdl;
    this.tempBuffers = opts.tempBuffers ?? DEFAULT_TEMP_BUFFERS;
    this.maxTempStorageBytes = opts.maxTempStorageBytes ?? DEFAULT_MAX_TEMP_STORAGE_BYTES;
    this.tempCommitted = new Snapshot(environment);
    this.vars = new Map();
    // Resolve the configured zone once; an invalid value falls back to UTC at construction (the
    // validated path is setTimeZone, which surfaces 22023). timezones.md §9.4.
    this.timeZone = resolveZone(opts.timeZone ?? "UTC", environment) ?? { fixed: true, off: 0 };
    this.readPin = null;
  }

  // Build the session envelope for a frozen read cursor without constructing and then discarding a
  // fresh temp Snapshot, LifetimeBudget, Privileges, and five Maps. Planning/admission has
  // already completed before a cursor is created, and the frozen executor is read-only, so it needs
  // only the state evaluation and metering can observe. Mutable per-statement sequence staging stays
  // independently empty, matching a fresh SessionState; stable session facts are shared exactly as
  // snapshotEngine shared them after construction before this allocation-focused form existed.
  static frozenRead(source: SessionState, tempCommitted: Snapshot): SessionState {
    const frozen = Object.create(SessionState.prototype) as SessionState;
    frozen.tx = null;
    frozen.maxCost = source.maxCost;
    frozen.maxScalarBytes = source.maxScalarBytes;
    frozen.scalarBytes = source.scalarBytes;
    frozen.stmtRng = source.stmtRng; // the cursor keeps its statement's StmtRng (entropy.md §5)
    frozen.txClock = source.txClock; // and through it the transaction clock (entropy.md §1)
    frozen.maxQueryMemoryBytes = source.maxQueryMemoryBytes;
    frozen.queryAccount = source.queryAccount;
    frozen.fkActionDepth = source.fkActionDepth;
    frozen.lifetime = source.lifetime;
    frozen.maxSqlLength = source.maxSqlLength;
    frozen.lockTimeoutMs = source.lockTimeoutMs;
    frozen.workMem = source.workMem;
    frozen.environment = source.environment; // the handle's environment (environment.md §3)
    frozen.sessionSeq = source.sessionSeq;
    frozen.sessionLastName = source.sessionLastName;
    frozen.pendingSeq = new Map();
    frozen.pendingCurrval = new Map();
    frozen.pendingLastName = null;
    frozen.privileges = source.privileges;
    frozen.allowDdl = source.allowDdl;
    frozen.allowTempDdl = source.allowTempDdl;
    frozen.allowHostKernels = source.allowHostKernels;
    frozen.tempBuffers = source.tempBuffers;
    frozen.maxTempStorageBytes = source.maxTempStorageBytes;
    frozen.tempCommitted = tempCommitted;
    frozen.vars = source.vars;
    frozen.timeZone = source.timeZone;
    frozen.readPin = null;
    return frozen;
  }

  // setTimeZone sets the session time zone (spec/design/session.md §6.2, timezones.md §9.4): the zone
  // a timestamptz is decomposed in. Accepts UTC, a fixed ±HH:MM offset, or a named IANA zone a loaded
  // JTZ bundle in the handle's environment provides; a name no bundle provides (and not a built-in)
  // is 22023, the value unchanged.
  setTimeZone(zone: string): void {
    const zr = resolveZone(zone, this.environment);
    if (zr === undefined) {
      throw engineError("invalid_parameter_value", `time zone "${zone}" not recognized`);
    }
    this.timeZone = zr;
  }

  // status is this session's transaction status (Idle/Open/Failed, session.md §2.2).
  status(): TxStatus {
    return txStatusOf(this.tx);
  }
  // inTransaction reports whether an explicit transaction block is open on this session.
  inTransaction(): boolean {
    return this.tx !== null;
  }
  scalarLimit(): bigint {
    return this.maxScalarBytes > 0n ? this.maxScalarBytes : DEFAULT_SCALAR_BYTES;
  }
  // setMaxQueryMemoryBytes sets the live query-memory budget per statement (spec/design/memory.md
  // §2); non-positive restores the default, unlimited. A cursor already open keeps its own account.
  setMaxQueryMemoryBytes(bytes: bigint): void {
    this.maxQueryMemoryBytes = bytes;
    this.queryAccount = newQueryAccount(bytes);
  }
  // queryMemoryLimitSetting is the live query-memory budget, or 0n for unlimited.
  queryMemoryLimitSetting(): bigint {
    return this.maxQueryMemoryBytes > 0n ? this.maxQueryMemoryBytes : 0n;
  }
  // resetStatementMemory starts a statement's scalar allowance and query-memory account afresh, and
  // mints the statement's one StmtRng (entropy.md §5) over its transaction's clock cell: the open
  // block's, or — outside a block — a fresh cell for the statement's own transaction (entropy.md
  // §1). Under a finite budget the account opens holding the transaction's pending writes, so the
  // statement's own reservations must fit beside them (spec/design/memory.md §7).
  resetStatementMemory(): void {
    this.scalarBytes = { used: 0n };
    this.resetStatementRng();
    this.queryAccount = newQueryAccount(this.maxQueryMemoryBytes);
    if (this.queryAccount.limit > 0) {
      this.queryAccount.floor = this.pendingWriteBytes();
      this.queryAccount.used = this.queryAccount.floor;
    }
  }
  // statementRng is the current statement's StmtRng (entropy.md §5), minted at statement start by
  // resetStatementMemory. Every evaluation of the statement — each query block, subquery
  // re-execution, set-operation arm, write-path default / check / RETURNING, and a DDL statement's
  // per-row work — shares it, so the statement clock is read at most once and the uuidv7 counter
  // never restarts. A context with no statement (a unit test, plan-time folding outside one) gets
  // one on first use.
  statementRng(): StmtRng {
    return this.stmtRng ?? this.resetStatementRng();
  }
  // resetStatementRng mints a fresh StmtRng as the current statement's and returns it, at statement
  // start (resetStatementMemory). Outside a block the statement is its own transaction, so it also
  // mints a fresh transaction clock cell (entropy.md §1); inside one it keeps the block's.
  resetStatementRng(): StmtRng {
    if (this.tx === null || this.txClock === null) this.txClock = newTxClock();
    this.stmtRng = new StmtRng(this.txClock);
    return this.stmtRng;
  }
  // resetStandaloneRng mints a fresh StmtRng over a transaction clock cell of its own, leaving the
  // session's cell alone: per value by a host maintenance operation that evaluates each value as
  // its own autocommit statement would (the integrity check's domain checks, integrity-check.md
  // §3.4).
  resetStandaloneRng(): StmtRng {
    this.stmtRng = new StmtRng();
    return this.stmtRng;
  }
  // netStaging reports whether the session's writes keep the per-key record that makes pending writes
  // net (memory.md §7.1): only under a finite query-memory budget, so the default path pays nothing.
  netStaging(): boolean {
    return this.maxQueryMemoryBytes > 0n;
  }
  // pendingWriteBytes is the stored bytes the open transaction's working snapshots (main and attached
  // databases) have staged — its pending writes (memory.md §7). Session-local temp tables are bounded
  // by maxTempStorageBytes instead. Zero with no open transaction.
  pendingWriteBytes(): number {
    const tx = this.tx;
    if (tx === null) return 0;
    let sum = tx.working.stagedBytes();
    if (tx.attachWorking !== undefined) {
      for (const ws of tx.attachWorking.values()) sum += ws.stagedBytes();
    }
    return sum;
  }
  setMaxCost(limit: bigint): void {
    this.maxCost = limit;
  }
  // setLifetimeMaxCost sets the per-session cumulative cost budget (spec/design/session.md §5.4);
  // <= 0n ⇒ unlimited. A statement aborts 54P02 the instant the session's cumulative cost reaches it,
  // and once spent every further statement is rejected 54P02 at admission.
  setLifetimeMaxCost(limit: bigint): void {
    this.lifetime.limit = limit;
  }
  // lifetimeMaxCost is the current per-session cumulative cost budget (0n ⇒ unlimited).
  lifetimeMaxCost(): bigint {
    return this.lifetime.limit;
  }
  // lifetimeCost is the session's running CUMULATIVE execution cost so far (spec/design/session.md
  // §5.4) — the gauge the budget bounds. Tracked even when unlimited; survives a transaction rollback.
  lifetimeCost(): bigint {
    return this.lifetime.total;
  }
  // newMeter builds the Meter for a statement run on this session: the per-statement maxCost ceiling
  // (54P01) plus the shared LifetimeBudget (54P02) the meter live-charges into. Every statement's
  // meter is minted here, so all execution cost accrues into the cumulative.
  scratchMeter(): Meter {
    const m = new Meter();
    m.scalarLimit = this.maxScalarBytes;
    m.scalarBytes = this.scalarBytes;
    m.query = this.queryAccount;
    return m;
  }
  // finishedCostGuard is the cost-guard verdict of a finished statement that accrued cost (memory.md
  // §2): a fresh session meter at that cost reports a reached max_cost or lifetime budget. Computed
  // only when a query-memory budget is active — its one consumer, a collector's rejected admission, is
  // inert otherwise.
  finishedCostGuard(cost: bigint): unknown {
    if (this.queryAccount.limit <= 0) return null;
    const meter = this.newMeter();
    meter.accrued = cost;
    try {
      meter.guard();
    } catch (e) {
      return e;
    }
    return null;
  }
  newMeter(): Meter {
    const meter = new Meter(this.maxCost, this.lifetime);
    meter.scalarLimit = this.maxScalarBytes;
    meter.scalarBytes = this.scalarBytes;
    meter.query = this.queryAccount;
    return meter;
  }
  setMaxSqlLength(bytes: number): void {
    this.maxSqlLength = bytes;
  }
  setWorkMem(bytes: number): void {
    this.workMem = bytes;
  }
  // setDefaultPrivileges replaces the default table-privilege set — the GRANT … ON ALL TABLES default
  // (§5.3). A read-only session is PrivilegeSet.empty().with("select").
  setDefaultPrivileges(privs: PrivilegeSet): void {
    this.privileges.setDefaultTable(privs);
  }
  // grant grants privs on a specific object (table or function), beyond the default (§5.3).
  grant(privs: PrivilegeSet, object: string): void {
    this.privileges.grant(privs, object);
  }
  // revoke revokes privs from a specific object (revoke wins over grant and the default, §5.3).
  revoke(privs: PrivilegeSet, object: string): void {
    this.privileges.revoke(privs, object);
  }
  // setAllowDdl sets whether DDL is permitted on this session (§5.3); a denied change is 42501.
  setAllowDdl(allow: boolean): void {
    this.allowDdl = allow;
  }
  // setAllowTempDdl sets whether session-local temporary-table DDL is permitted (temp-tables.md §5).
  setAllowTempDdl(allow: boolean): void {
    this.allowTempDdl = allow;
  }
  // setAllowHostKernels sets whether a function definition may bind a host kernel
  // (builtin-registration.md D12 item 5).
  setAllowHostKernels(allow: boolean): void {
    this.allowHostKernels = allow;
  }
  // setTempBuffers sets the per-session temp-table resident budget in BYTES (temp-tables.md §6); 0 ⇒
  // never spill.
  setTempBuffers(bytes: number): void {
    this.tempBuffers = bytes;
  }
  // setMaxTempStorageBytes sets the per-session temp-table storage ceiling in BYTES (temp-tables.md §7);
  // 0 ⇒ unlimited. An over-ceiling temp write aborts 54P03.
  setMaxTempStorageBytes(bytes: number): void {
    this.maxTempStorageBytes = bytes;
  }
  // setVar sets a session variable (spec/design/session.md §6.1) — PostgreSQL's GUC model, scoped to
  // the session. Custom variables must be namespaced (a dotted name like myapp.tenant); a non-dotted
  // name is 42704 (no built-in setting is reachable through this map in v1 — the time_zone built-in is
  // its own slice). The name is case-insensitive (folded to lowercase, PG); the value is text. Session
  // state, not snapshot state — it does NOT roll back with a transaction.
  setVar(name: string, value: string): void {
    this.vars.set(requireCustomVarName(name), value);
  }
  // resetVar clears a session variable (§6.1). A non-dotted name is 42704 (as for setVar); an unset
  // name is a no-op (PG RESET of an unset custom variable).
  resetVar(name: string): void {
    this.vars.delete(requireCustomVarName(name));
  }
  // var reads a session variable's value (§6.1), or undefined if it is not set. The host getter never
  // throws — it is the SQL current_setting read that raises 42704 on an unset name.
  var(name: string): string | undefined {
    return this.vars.get(name.toLowerCase());
  }
  // resetVars clears every session variable (§6.1) — PostgreSQL's RESET ALL for the variable map (also
  // the per-record reset hook the conformance harness's # set: directive uses).
  resetVars(): void {
    this.vars.clear();
  }
}

// streamingScanEligible reports whether plan is the single-table, no-blocking-operator STREAMING SCAN
// shape (spec/design/cost.md §3, streaming.md §4) — a single relation, no join/aggregate/window, an
// output order the chosen bound already yields, and a real table store. Without ORDER BY, LIMIT
// observes the access path's deterministic order; with neither, the scan streams when a projection
// computes a value. With ORDER BY, a PK/PK-set bound must preserve PK
// order, or an ordered-index bound/set must walk the exact ordering index.
export function streamingScanEligible(plan: SelectPlan): boolean {
  if (
    plan.rels.length !== 1 ||
    plan.joins.length !== 0 ||
    plan.isAgg ||
    plan.hasWindow ||
    plan.rels[0]!.srf !== undefined ||
    plan.rels[0]!.cte !== undefined ||
    plan.rels[0]!.derived !== undefined
  )
    return false;
  const bound = plan.phys.relBounds[0]!;
  if (plan.order.length === 0) {
    if (plan.limit !== null) return !plan.distinct;
    // Without a LIMIT, the scan streams when a projection computes a value: the rows it reads are
    // needed only one at a time (streaming.md §4, memory.md §5.4). A projection of bare columns
    // keeps its columnar or eager lane, whose buffer is the output itself, and a scan that calls a
    // host function keeps the buffered projection, which feeds a batched kernel in larger chunks
    // than a streaming read-ahead window (extensibility.md §4.2.1).
    return (
      !plan.distinct &&
      plan.distinctOn === 0 &&
      !projectsOnlyColumns(plan) &&
      !(plan.filter !== null && callsHostKernel(plan.filter)) &&
      !plan.projections.some(callsHostKernel)
    );
  }
  if (plan.phys.pkOrdered)
    return (
      bound === null ||
      bound.kind === "pk" ||
      bound.kind === "pkSet" ||
      bound.kind === "gin" ||
      bound.kind === "gist"
    );
  const io = plan.phys.indexOrder;
  return (
    io !== null &&
    bound !== null &&
    ((bound.kind === "index" && bound.index.nameKey === io.nameKey) ||
      (bound.kind === "indexSet" && bound.indexSet.nameKey === io.nameKey))
  );
}

export function pullStreamingScanEligible(plan: SelectPlan): boolean {
  if (!streamingScanEligible(plan)) return false;
  const bound = plan.phys.relBounds[0]!;
  return bound === null || bound.kind === "pk";
}

// frameBackwardSafe reports whether a frame folds only rows at or before the current row in the scan
// order (spec/design/window.md §5.2/§6). The frame END must not look forward; a RANGE/GROUPS
// CURRENT-ROW end spans the current peer group, which pulls in later rows unless the ordering key is
// unique. A ROWS frame uses physical position, so it never expands to peers. The default frame
// (undefined/null, with a window ORDER BY) is RANGE UNBOUNDED PRECEDING TO CURRENT ROW — safe only
// when the key is unique.
export function frameBackwardSafe(
  frame: ResolvedFrame | null | undefined,
  unique: boolean,
): boolean {
  if (frame === null || frame === undefined) return unique;
  switch (frame.end.kind) {
    case "unboundedPreceding":
    case "preceding":
      return true; // strictly before the current peer group
    case "currentRow":
      return frame.mode === "rows" || unique; // ROWS = the physical row; RANGE/GROUPS = the peer group
    default:
      return false; // following / unboundedFollowing look forward
  }
}

// projectsOnlyColumns reports whether every projection is a bare column reference (none computes a
// value). An empty projection list counts as bare.
function projectsOnlyColumns(plan: SelectPlan): boolean {
  return plan.projections.every((p) => p.kind === "column");
}

// vectorizedProjectEligible reports whether plan is a shape projectColumnar specializes: a bare-column
// projection over a single base table with no join / aggregate / window / DISTINCT / ORDER BY / LIMIT /
// OFFSET and no index/GIN/GiST bound — a plain `SELECT c0, c3, … FROM t [WHERE …]` whose output is the
// (optionally filtered) scan-order rows narrowed to a column subset. A residual filter is allowed (A3):
// projectColumnar applies it over the lanes into a selection vector. Pure plan inspection (charges
// nothing), so a bail is free and the general materialize path runs with identical results + cost; the
// store / paging / spillable / column-range gates live in projectColumnar, which declines to that path.
// LIMIT/OFFSET is excluded deliberately: a LIMIT with no ORDER BY streams with an early exit
// (streamingScanEligible), which the whole-table gather must not steal.
export function vectorizedProjectEligible(plan: SelectPlan): boolean {
  if (plan.isAgg || plan.hasWindow || plan.distinct) return false;
  if (plan.rels.length !== 1 || plan.joins.length !== 0) return false;
  const rel = plan.rels[0]!;
  if (
    rel.srf !== undefined ||
    rel.cte !== undefined ||
    rel.derived !== undefined ||
    rel.lateral === true
  ) {
    return false;
  }
  // No ORDER BY / LIMIT / OFFSET (those route to a streaming / sort / index path). A residual filter is
  // fine — projectColumnar vectorizes it (A3).
  if (plan.order.length !== 0 || plan.limit !== null || plan.offset !== null) return false;
  // Full scan or a primary-key bound only — an index / GIN / GiST / point-set bound changes the scan
  // mechanics (needsEagerScan), so it keeps the general materialize path.
  if (needsEagerScan(plan.phys.relBounds[0])) return false;
  // Every projection must be a bare column reference: a bare "column" evaluates to row[index] with zero
  // operator_eval, so gathering it from a dense lane is cost-identical. An expression projection
  // (`c0 + 1`, a function call) charges operator_eval and needs a row — it keeps the row path.
  if (plan.projections.length === 0) return false;
  return plan.projections.every((p) => p.kind === "column");
}

// vectorizedSpecEligible reports whether one aggregate is a kernel the vectorized aggregate path
// folds: a plain (non-DISTINCT, non-FILTER, non-ordered-set, non-hypothetical) COUNT(*) / COUNT(col) /
// SUM / AVG over an integer, decimal, or float / MIN(col) / MAX(col) whose operand (where it has one)
// is a bare column reference (memory.md §5.4). The decimal folds — SUM(i64|decimal) → "sumDecimal",
// AVG over an integer or decimal → "avg" — charge a decimalWork that depends on the running sum
// (cost.md §3), but inside the shared foldAcc, and each accumulator meets its group's survivors in scan
// order on either path, so every fold charges the same amount; the fold raises no data error (the cap
// is checked at finalize, decimal.md §2). MIN/MAX fold ANY type through valueCmp. The ordered-set /
// hypothetical / json plans are excluded by the switch's default; reusing the shared foldAcc keeps the
// fold byte-identical to the scalar path (the scalar grouped path folds through it).
export function vectorizedSpecEligible(spec: AggSpec): boolean {
  if (spec.distinct === true) return false;
  if (spec.filter !== undefined && spec.filter !== null) return false;
  if (spec.order !== undefined && spec.order !== null) return false;
  switch (spec.plan) {
    case "countStar":
      return spec.operand === null;
    case "count":
    case "sumInt":
    case "sumDecimal":
    case "avg":
    case "sumFloat":
    case "avgFloat":
    case "min":
    case "max":
      // A bare column, or an expression operand (memory.md §5.4): evaluated per survivor, and safe
      // to discard so a run that raises can be replaced by the row path (cost.md §6.1). An operand
      // that calls host code keeps the row path, where an aggregate operand is a host batching site
      // (extensibility.md §4.2.1); the lane would call its kernel one survivor at a time.
      return (
        spec.operand !== null &&
        (spec.operand.kind === "column" ||
          (discardSafe(spec.operand) && !rexprCallsHost(spec.operand)))
      );
    default:
      return false;
  }
}

// operandCol is the bare-column ordinal an eligible aggregate reads (its operand `{kind:"column"}`), or
// null for COUNT(*) (which folds no value) and for an expression operand, which its reader
// evaluates instead.
export function operandCol(spec: AggSpec): number | null {
  return spec.operand !== null && spec.operand.kind === "column" ? spec.operand.index : null;
}

// LaneAt is the survivor value source for the vectorized fold — the ONE seam that differs between the
// row path (a Row[] of full rows) and the columnar path (dense per-column lanes + an optional A3
// selection vector). `at(j, col)` reads survivor j's value in column col, so the fold kernels below are
// written once and run either way. Cost is unaffected: both feed the same values in scan order.
export type LaneAt = (j: number, col: number) => Value;
// LaneRowAt is survivor j's whole row — what an expression operand is evaluated over.
export type LaneRowAt = (j: number) => Row;

// foldAggWhole folds one WHOLE-TABLE grand-total group over `nsurv` survivors from `at`, returning the
// finalized aggregate results [agg0, …] (the synthetic row for a () group — no key columns). It builds
// one Acc per spec and folds each survivor's operand value through the shared foldAcc (identical acc
// state, hence finalizeAcc, to the scalar path), charging aggregateAccumulate once per (survivor × spec)
// in bulk — the identical total to the scalar loop (per row × spec), cost-safe because the caller gates
// to the unmetered lane (no per-row guard to preserve).
export function foldAggWhole(...args: Parameters<typeof foldAggWholeSteps>): Value[] {
  return runSync(foldAggWholeSteps(...args));
}

export function* foldAggWholeSteps(
  specs: AggSpec[],
  at: LaneAt,
  rowAt: LaneRowAt,
  nsurv: number,
  zone: ZoneRef,
  env: EvalEnv,
  meter: Meter,
): Steps<Value[]> {
  const accs = specs.map((s) => newAccFromSpec(s, zone));
  // The whole-table group's entry (memory.md §6.2), returned once the group is finalized.
  const charge = meter.stateCharge();
  if (charge.active()) charge.reserve(meter, entryBytes([]));
  try {
    for (let si = 0; si < specs.length; si++) {
      const spec = specs[si]!;
      meter.charge(COSTS.aggregateAccumulate * BigInt(nsurv));
      const oc = operandCol(spec);
      // An expression operand is evaluated over the survivor's row (charging its operators, as the
      // row path does per survivor).
      const expr = oc === null ? spec.operand : null;
      for (let j = 0; j < nsurv; j++) {
        // Cancellation and the ceilings, at most every 256 records (the Rust core's cadence).
        if ((j & 255) === 0) meter.guard();
        if (shouldCooperate()) yield COOPERATE;
        let v: Value;
        if (oc !== null) v = at(j, oc);
        else if (expr === null)
          v = nullValue(); // COUNT(*) folds no value
        else {
          const r = evalExprMaybeSteps(expr, rowAt(j), env, meter);
          v = isPendingEval(r) ? yield* r : r;
        }
        foldAcc(accs[si]!, v, meter);
      }
    }
    return accs.map((a) => finalizeAcc(a, meter));
  } finally {
    charge.releaseAll();
  }
}

// groupByIntKey buckets `nsurv` survivors from `at` by their single group key of an integer layout
// class (an integer, date, time or timestamp — laneIntKey) and folds each aggregate per group,
// returning the finalized synthetic rows [key, agg0, …] in scan-order-of-first-appearance. The bucket
// is a Map<bigint, number> over the key's integer (a bijection of the scalar path's value-canonical
// group key for a column of an integer class) plus one sentinel group for NULL keys. The fold reuses foldAcc (byte-identical acc state); aggregateAccumulate is charged once per
// (survivor × spec) in bulk — the identical total to the scalar loop. The bucketing is unmetered
// (cost.md §3), so the bigint map is a free internal choice. The caller has verified every needed lane
// is populated.
export function groupByIntKey(...args: Parameters<typeof groupByIntKeySteps>): Value[][] {
  return runSync(groupByIntKeySteps(...args));
}

export function* groupByIntKeySteps(
  specs: AggSpec[],
  keyCol: number,
  keyExpr: RExpr | null,
  at: LaneAt,
  rowAt: LaneRowAt,
  nsurv: number,
  zone: ZoneRef,
  env: EvalEnv,
  meter: Meter,
): Steps<Value[][]> {
  const groups: { key: Value; accs: Acc[] }[] = [];
  const index = new Map<bigint, number>();
  let nullGi = -1;
  const opCols = specs.map((spec) => operandCol(spec));
  // The group table's entries (memory.md §6.2): all groups are finalized before any group row is
  // admitted, so the whole table is returned after the last finalize.
  const charge = meter.stateCharge();

  try {
    meter.charge(COSTS.aggregateAccumulate * BigInt(nsurv) * BigInt(specs.length));
    for (let j = 0; j < nsurv; j++) {
      if ((j & 255) === 0) meter.guard();
      if (shouldCooperate()) yield COOPERATE;
      // An expression key is evaluated over the survivor's row before its operands (memory.md §5.4).
      let kv: Value;
      if (keyExpr === null) kv = at(j, keyCol);
      else {
        const r = evalExprMaybeSteps(keyExpr, rowAt(j), env, meter);
        kv = isPendingEval(r) ? yield* r : r;
      }
      let gi: number;
      // A key of an integer layout class rides the lane as its integer (laneIntKey): an integer, a
      // date, time or timestamp, or an integer-class host value (host-types.md §3).
      const ki = laneIntKey(kv);
      if (ki !== null) {
        const g = index.get(ki);
        if (g === undefined) {
          if (charge.active()) charge.reserve(meter, entryBytes([kv]));
          gi = groups.length;
          index.set(ki, gi);
          groups.push({ key: kv, accs: specs.map((s) => newAccFromSpec(s, zone)) });
        } else {
          gi = g;
        }
      } else {
        // A NULL key (the only other case for an integer-class column) buckets into one sentinel
        // group, exactly as the scalar path groups all NULLs together.
        if (nullGi < 0) {
          if (charge.active()) charge.reserve(meter, entryBytes([nullValue()]));
          nullGi = groups.length;
          groups.push({ key: nullValue(), accs: specs.map((s) => newAccFromSpec(s, zone)) });
        }
        gi = nullGi;
      }
      const accs = groups[gi]!.accs;
      for (let si = 0; si < specs.length; si++) {
        const oc = opCols[si]!;
        let v: Value;
        if (oc !== null) v = at(j, oc);
        else {
          const expr = specs[si]!.operand;
          if (expr === null)
            v = nullValue(); // COUNT(*) folds no value
          else {
            const r = evalExprMaybeSteps(expr, rowAt(j), env, meter);
            v = isPendingEval(r) ? yield* r : r;
          }
        }
        foldAcc(accs[si]!, v, meter);
      }
    }

    const out: Value[][] = [];
    for (const g of groups) {
      if (shouldCooperate()) yield COOPERATE;
      const srow: Value[] = [g.key];
      for (const a of g.accs) srow.push(finalizeAcc(a, meter));
      out.push(srow);
    }
    return out;
  } finally {
    charge.releaseAll();
  }
}

// streamRows is the lazy pull pipeline behind a streaming cursor (spec/design/streaming.md §3/§4, S3):
// execStreamingScan's per-row loop as a function* generator (the natural pull form in JS). It scans the
// snapshot store, resolves touched columns, applies WHERE, and projects — YIELDING ONE output row at a
// time, accruing the identical cost units at the identical sites as the eager path. So a fully-drained
// streaming query observes the same rows + total cost (streaming.md §6), while a caller that stops early
// abandons the generator (its for-of returns the inner scanIter) and faults no further leaves. The
// LIMIT check sits AFTER the yield, so once the window is full the generator returns BEFORE the for-of
// pulls another row (matching execStreamingScan's stop-after-the-limit-th-row, cost.md §3).
export function streamRowsSteps(
  ...args: Parameters<typeof streamRowsSequence>
): StepIterator<Value[]> {
  return sequenceSteps(streamRowsSequence(...args));
}

export function streamRows(...args: Parameters<typeof streamRowsSequence>): Generator<Value[]> {
  return syncStepIterator(streamRowsSteps(...args));
}

export function bufferedRowsSteps(
  ...args: Parameters<typeof bufferedRowsSequence>
): StepIterator<Value[]> {
  return sequenceSteps(bufferedRowsSequence(...args));
}

export function bufferedRows(...args: Parameters<typeof bufferedRowsSequence>): Generator<Value[]> {
  return syncStepIterator(bufferedRowsSteps(...args));
}

function* streamRowsSequence(
  sp: SelectPlan,
  env: EvalEnv,
  meter: Meter,
  store: TableStore,
  bound: KeyBound,
  empty: boolean,
  point:
    | { kind: "deferred"; key: Uint8Array }
    | { kind: "prefetched"; row: Row | undefined }
    | null,
): SequenceSteps<Value[]> {
  if (empty || sp.limit === 0n) return;
  const offset = sp.offset ?? 0n;
  const distinct = sp.distinct;
  const seen = new SpillSet(env.exec.session.workMem, env.exec.spillSink, meter.stateCharge());
  // DISTINCT ON over the scan's own order (planner.md §4): the last kept key.
  const onRuns = sp.distinctOn > 0 ? new DistinctOnRuns(sp.order.slice(0, sp.distinctOn)) : null;
  // A pkReverse plan (ORDER BY the full PK all-DESC) walks the tree backward; everything else forward.
  const input =
    point === null
      ? store.scanRowsStepsIter(bound, sp.phys.pkReverse)
      : sequenceSteps(pointRowsSequence(store, point));
  const pull = function* (): Steps<Row | null> {
    const r = yield* input.nextSteps();
    return r.done === true ? null : r.value;
  };
  // A host call in the WHERE or projection reads the scan ahead into a window and replays it row by
  // row (extensibility.md §4.2.1 "In-hand and pulled sites"): the pull charges nothing, and a storage
  // error is deferred to the row at which the per-row pull would have met it.
  const ra = ReadAhead.forSite(
    sp.filter,
    sp.projections,
    env.exec.session.environment.hostFunctions(),
  );
  const filterEnv: EvalEnv = ra?.filter ? { ...env, hostBatch: ra.filter } : env;
  const projectEnv: EvalEnv = ra?.project ? { ...env, hostBatch: ra.project } : env;
  try {
    let passed = 0n;
    let produced = 0n;
    for (;;) {
      let rawRow: Row | null;
      let at = -1; // the row's read-ahead window index, or -1
      if (ra !== null) {
        const remaining = sp.limit === null ? null : offset + sp.limit - passed;
        const i = yield* ra.nextSteps(readAheadCap(meter, COSTS.storageRowRead, remaining), pull);
        rawRow = i === null ? null : ra.rows[i]!;
        at = i ?? -1;
      } else {
        rawRow = yield* pull();
      }
      if (rawRow === null) break;
      if (shouldCooperate()) yield COOPERATE;
      meter.guard(); // enforce the cost ceiling per scanned row (CLAUDE.md §13)
      meter.charge(COSTS.storageRowRead);
      // Materialize the touched columns left unfetched by the lazy load (large-values.md §14); the chain
      // reads were already metered in the up-front block (cost.md §3).
      const row = yield* store.resolveColumnsSteps(rawRow, sp.relMasks[0]!);
      if (sp.filter !== null) {
        if (at >= 0) ra!.setRow(ra!.filter, at, env, meter);
        const passes = evalFilterMaybeSteps(sp.filter, row, filterEnv, meter);
        if (!(isPendingEval(passes) ? yield* passes : passes)) continue;
      }
      // A row of the previous kept row's ON-key run is dropped unprojected, as after the sort
      // (grammar.md §11.1).
      if (onRuns !== null && !onRuns.onNewRun(row)) continue;
      if (distinct) {
        // DISTINCT (cost.md §3): project EVERY scanned filtered row (the dedup key, charged even for a
        // duplicate — the §3 asymmetry), drop a value already seen, then OFFSET/LIMIT window the survivors.
        if (at >= 0) ra!.setRow(ra!.project, at, env, meter);
        const projected = evalExpressionsMaybeSteps(sp.projections, row, projectEnv, meter);
        const tuple = isPendingEval(projected) ? yield* projected : projected;
        chargeHashKeys(meter, tuple); // the dedup set receives the row (cost.md §3)
        const key = distinctRowKey(tuple);
        // A new value reserves its dedup entry until the scan ends (memory.md §6.2).
        if (!meter.costFirst(() => seen.insert(key, tuple))) continue;
        passed += 1n;
        if (passed <= offset) continue;
        meter.charge(COSTS.rowProduced);
        produced += 1n;
        yield { kind: "item", value: tuple };
      } else {
        passed += 1n;
        if (passed <= offset) continue;
        meter.charge(COSTS.rowProduced);
        produced += 1n;
        if (at >= 0) ra!.setRow(ra!.project, at, env, meter);
        const projected = evalExpressionsMaybeSteps(sp.projections, row, projectEnv, meter);
        yield { kind: "item", value: isPendingEval(projected) ? yield* projected : projected };
      }
      // The LIMIT short-circuit (cost.md §3): once the window is full, stop WITHOUT pulling another row —
      // so no further leaf is faulted (the streaming early-exit win). The check is after the yield, so the
      // loop pulls the next row only when another is actually needed.
      if (sp.limit !== null && produced >= sp.limit) return;
    }
  } finally {
    if (input.returnSteps !== undefined) yield* input.returnSteps();
    seen.close();
  }
}

function* pointRowsSequence(
  store: TableStore,
  point: { kind: "deferred"; key: Uint8Array } | { kind: "prefetched"; row: Row | undefined },
): SequenceSteps<Row> {
  const row =
    point.kind === "prefetched" ? point.row : (yield* store.getWithUnitsSteps(point.key, [])).row;
  if (row !== undefined) yield { kind: "item", value: row };
}

// bufferedRows is the lazy pull pipeline behind a BUFFERED cursor for a blocking plan
// (spec/design/streaming.md §4, S4): a function* generator whose body runs the BLOCKING part
// (engine.execSelectEmit) on its first .next() — buffering the input (correctly: a sort/group/dedup/
// join must see it all) and charging the scan/sort/group/dedup cost — then YIELDS its buffer one row at
// a time. A "project" row is projected (charging rowProduced + projection) on emission; a "sorted" row
// is pulled from the SortedRows iterator and projected (the streaming-sort output, streaming.md §4/§7);
// an "identity"/"final" row is handed out (already projected). So building the generator runs no work (a 54P01 cost
// abort surfaces during the first pull, not at query() — streaming.md §6), peak output memory is one
// row, a caller's early exit (abandoning the generator) skips the projection of the rows it never pulls,
// and a fully-drained query observes the same rows + total cost as the eager path (streaming.md §6).
function* bufferedRowsSequence(
  engine: Engine,
  plan: SelectPlan,
  env: EvalEnv,
  meter: Meter,
  params: Value[],
): SequenceSteps<Value[]> {
  const em = yield* engine.execSelectEmitSteps(plan, env, meter, params);
  if (em.mode === "final") {
    // Already projected + charged — hand each row out (no further cost); it leaves engine ownership,
    // so its query-memory charge is released (memory.md §5.3).
    for (const row of em.rows) {
      if (shouldCooperate()) yield COOPERATE;
      meter.releaseRow(row);
      yield { kind: "item", value: row };
    }
    return;
  }
  if (em.mode === "sorted") {
    // The streaming sort's lazy output: pull the next windowed row from the SortedRows iterator, charge
    // rowProduced, and project it (streaming.md §4/§7). The try/finally releases any undrained spill runs
    // when the generator is returned early (a caller's early exit) or completes (§5).
    const sorted = em.sorted!;
    // An eligible host call in the projection reads the sorted output ahead into a window and replays
    // it row by row (extensibility.md §4.2.1): the pull is unmetered and the sort's charge is returned
    // only at close, so no charge moves.
    const ra =
      em.sortedFinal || em.sortedIdentity
        ? null
        : ReadAhead.forSite(null, plan.projections, engine.session.environment.hostFunctions());
    const projectEnv: EvalEnv = ra === null ? env : { ...env, hostBatch: ra.project! };
    try {
      for (let i = 0; i < em.end; i++) {
        if (shouldCooperate()) yield COOPERATE;
        let row: Row | null;
        let at = -1; // the row's read-ahead window index, or -1
        if (ra !== null) {
          const k = ra.next(readAheadCap(meter, COSTS.rowProduced, BigInt(em.end - i)), () =>
            sorted.next(),
          );
          row = k === null ? null : ra.rows[k]!;
          at = k ?? -1;
        } else {
          row = sorted.next();
        }
        if (row === null) break;
        if (!em.sortedFinal) {
          meter.guard(); // enforce the cost ceiling / cancellation per produced row (CLAUDE.md §13)
          meter.charge(COSTS.rowProduced);
        }
        if (at >= 0) ra!.setRow(ra!.project, at, env, meter);
        const projected = em.sortedIdentity
          ? row
          : evalExpressionsMaybeSteps(plan.projections, row, projectEnv, meter);
        yield {
          kind: "item",
          value: isPendingEval(projected) ? yield* projected : projected,
        };
      }
    } finally {
      sorted.close();
    }
    return;
  }
  if (em.mode === "columnar") {
    // Columnar projection (packed-leaf.md §11 Tracks A2–A4): gather each row from the dense lanes — a
    // bare-column projection with no full-width row — charging only rowProduced (a bare column ref is a
    // zero-cost slot read). An early exit skips the rowProduced of the rows it never pulls.
    const cols = em.cols!;
    const projCols = em.projCols!;
    try {
      for (let j = em.start; j < em.end; j++) {
        if (shouldCooperate()) yield COOPERATE;
        meter.guard(); // enforce the cost ceiling / cancellation per produced row (CLAUDE.md §13)
        meter.charge(COSTS.rowProduced);
        // The row path evaluates each bare-column projection here, whose evaluator entry guards the
        // ceiling after the row's charge; this emission must stop at the same row (cost.md §6.1). A
        // no-op with no ceiling.
        meter.guard();
        yield { kind: "item", value: projCols.map((c) => cols[c]![j]!) };
      }
    } finally {
      // Exhausted or closed: the lanes' charge is returned with them (memory.md §6.5).
      em.columnarCharge?.releaseAll();
    }
    return;
  }
  // The projection's host-function batch prefetch (extensibility.md §4.2.1), if any call in it is
  // eligible: host calls prefetch a chunk at a time and replay row by row.
  const batch =
    em.mode === "project"
      ? HostBatch.forExprs(plan.projections, engine.session.environment.hostFunctions())
      : null;
  const benv: EvalEnv = batch === null ? env : { ...env, hostBatch: batch };
  for (let i = em.start; i < em.end; i++) {
    if (shouldCooperate()) yield COOPERATE;
    meter.guard(); // enforce the cost ceiling / cancellation per produced row (CLAUDE.md §13)
    meter.charge(COSTS.rowProduced);
    if (em.mode === "identity") {
      // A pre-projected buffer row leaves engine ownership (memory.md §5.3).
      const row = em.rows[i]!;
      meter.releaseRow(row);
      yield { kind: "item", value: row };
    } else {
      batch?.setRow(i, em.rows, em.end, env, meter);
      const projected = evalExpressionsMaybeSteps(plan.projections, em.rows[i]!, benv, meter);
      yield { kind: "item", value: isPendingEval(projected) ? yield* projected : projected };
    }
  }
}

// Host-owned OS coordination surface: the presence-EX ownership a file database or attachment holds
// (a page-service owner or a non-serving owner, spec/design/page-service.md §4.1). It lives beside
// Attachment so the executor never imports the Node host.
export interface FileCoordinatorHost {
  readonly path: string;
  checkPid(): void;
  close(): void;
}

// Attachment is one host-attached DATABASE-scoped database in a handle's namespace
// (spec/design/attached-databases.md §2): a named (storage, mode) pair reachable by a database
// qualifier. Its MUTABLE storage identity (page accounting, block store + pager) lives here — an
// Engine over an in-RAM MemoryBlockStore, exactly like the temp domain (newAttachedStorage). The
// immutable committed snapshot lives in the core's attached roots under the same key, so a reader pins
// it lock-free together with every other root. An attachment is file-backed (Slice 2 — storage.path is
// non-null, a FileBlockStore behind the pager, committed durably via commitDurableAttachment) or
// in-memory (storage.path is null, a MemoryBlockStore, committed via stageInMemory). The storage Engine's
// path is the sole source of the file/memory distinction.
export type Attachment = {
  name: string; // exact qualifier name (the registry key)
  readOnly: boolean; // a read-only attachment rejects every write (DML + DDL) with 25006 (§4)
  storage: Engine; // the block store (file or in-memory) + pager + page accounting
  coordinator: FileCoordinatorHost | null;
  // svc is set for a file attachment under the page service (spec/design/page-service.md §5.5): its
  // own owner or page-client role over the attached file, through an inner handle whose storage is
  // `storage`. Its commit runs through that role. null for every other attachment.
  svc: ServiceAttachmentHandle | null;
};

// ServiceAttachmentHandle is a file attachment under the page service as the executor sees it
// (shared.ts implements it): commitServiceAttachment commits the attachment's working snapshot through
// its inner handle, under the gate the writer holds, and returns the attachment's committed snapshot.
export interface ServiceAttachmentHandle {
  // summary is the commit's table set (change-notifications.md §2.2): a client sends it in
  // commit_end, an owner sends its watchers notices of it; null when unknown.
  commitServiceAttachment(
    snap: Snapshot,
    stagesRows: boolean,
    summary: PendingEvent | null,
  ): Snapshot;
}

// AttachmentCore is the minimal view of the shared core the executor needs for attachment routing
// (spec/design/attached-databases.md §5): the core-owned registry, the reader-liveness watermark, and
// whether MAIN is durable (the one-durable-writer count, §5). SharedCore (shared.ts) implements it
// structurally; a bare/transient engine carries `core = null`. Declared here (not imported from
// shared.ts) because shared.ts imports the Engine, not the reverse.
export interface AttachmentCore {
  attachments: Map<string, Attachment>;
  // The handle's change-notification state (change-notifications.md §4).
  notifier: Notifier;
  // wantsTableSets reports whether a commit computes its table sets: a hook wants them, a page client
  // sends them in commit_end, a serving owner sends them to watchers (change-notifications.md §4).
  wantsTableSets(): boolean;
  hasLiveReaders(): boolean;
  mainIsDurable(): boolean;
  // The committed-storage budget hooks (memory.md §8.3): an attachment's published committed root,
  // whether the reader watermark allows compacting the committed snapshots, and the multi-root
  // precheck of every limited in-memory domain before any domain packs a page.
  committedAttachment(name: string): Snapshot | undefined;
  canCompactCommitted(): boolean;
  precheckBudgetsSteps(
    main: Snapshot | null,
    mainStagesRows: boolean,
    attached: [string, Snapshot][],
  ): Steps<void>;
}

// isReservedScope reports whether a database qualifier names one of the two implicit reserved scopes
// `main` / `temp` (attached-databases.md §3), which resolve to the SAME store the bare name would — so
// a qualified reference to one keeps every existing fast path. An undefined qualifier (a bare
// implicit-scope name) counts as reserved for routing: it too keeps the temp-first funnels.
export function isReservedScope(q: string | undefined): boolean {
  if (q === undefined) return true;
  return q === "main" || q === "temp";
}

// isAttachmentScope reports whether a database qualifier names a HOST-ATTACHED database (not undefined,
// not reserved main/temp) — the case that routes to the attachment registry rather than the implicit
// temp-first funnels, and the case that gates off index-bound pushdown this slice (attached-databases.md §8).
export function isAttachmentScope(q: string | undefined): boolean {
  return !isReservedScope(q);
}

// callsHostKernel reports whether e calls a host kernel: a preloaded host function's, or a function
// definition's bound to one (funcdef.ts).
function callsHostKernel(e: RExpr): boolean {
  return exprCallsHostFunction(e) || rexprCallsHostDef(e);
}
