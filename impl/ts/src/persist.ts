// The incremental copy-on-write commit — the host-INDEPENDENT durable-write recipe (spec/design/
// storage.md §4, spec/fileformat/format.md *Allocation & incremental commit*; transactions.md §9).
// Shared by every storage host (file.ts Node `fs`, opfs.ts Browser/OPFS), because the recipe is
// identical across hosts: the only per-host code is the BlockStore beneath SharedPaging (spec/design/
// hosts.md §3). Installed as a Engine's persistHook by the host bootstrap and called by commitTx with
// the working snapshot being published.
//
// Browser-clean: imports only host-agnostic core, no `node:*`, so it lands in a browser bundle.

import type { Engine, Snapshot } from "./executor.ts";
import {
  buildCommitManifest,
  type ManifestEntry,
  manifestEntriesOf,
  metaChecksum,
} from "./commit_manifest.ts";
import { capFirstBody } from "./cap.ts";
import { unselectedKeyPage } from "./crypto.ts";
import { EngineError, engineError } from "./errors.ts";
import { runSync, type Steps } from "./execution.ts";
import type { FileHost } from "./filehost.ts";
import {
  BatchDeadline,
  type DeadlineSlot,
  type Durability,
  type IdleTarget,
} from "./idle_flush.ts";
import {
  excludeNewer,
  incrActive,
  incrAfter,
  incrDue,
  incrLeaked,
  incrMemoryState,
  incrMerge,
  incrNewer,
  incrOrphanPages,
  incrOrphans,
  type IncrPlan,
  incrVerify,
  MAX_TXID,
  type MemReclaim,
  mergeSorted,
} from "./incr_reclaim.ts";
import { cacheBudget, type SharedPaging } from "./paging.ts";
import {
  capacity as remapCapacity,
  deferOn as remapDeferOn,
  foldSnapshot,
  migrateHint,
  planDeferral,
  RemapState,
} from "./remap.ts";
import { wallClock } from "./seam.ts";
import type { SpillSink } from "./spill.ts";
import {
  type CatPlan,
  type DeferInput,
  type FreeListPlan,
  incrementalImage,
  incrementalImageSteps,
  type IncrementalWrite,
  liveAfterIdsSteps,
  liveAfterSteps,
  type LiveCount,
  metaPage,
  orphanedPageIdsSteps,
  planFreeListSteps,
  reachablePages,
  readFloorFreeSteps,
  reclaimWalks,
  unassignPages,
  verifyLiveCountSteps,
} from "./format.ts";

// StorageBudget is the max_storage_bytes state of one storage domain (memory.md §8.1–§8.3, §8.7): the
// limit, plus the last successful in-memory commit's catalog root, which the integrity check walks
// from (integrity.ts).
export type StorageBudget = {
  // Positive: the limit in bytes over pageCount × pageSize for an in-memory domain (§8.2), over
  // live pages × pageSize for a durable one (§8.7). Zero or negative: unlimited.
  limit: bigint;
  // The catalog root the last commit wrote; 0 before the first commit (nothing to reclaim yet).
  lastCatRoot: number;
};

// BudgetCtx is the budget context of one domain's commit (memory.md §8.3, §8.7): its name (for the 54P06
// message), its committed snapshot (whose pages the commit orphans: an in-memory commit lists them, a
// durable commit's live-page delta is taken against them), whether the domain's listed pages may all
// be reused (canCompact: for an in-memory attachment, the handle has no live reader at all), and
// whether the commit stages any record version (one that stages
// none and does not grow the catalog is admitted over the limit — the repair exemption).
export type BudgetCtx = {
  name: string;
  prev: Snapshot;
  canCompact: boolean;
  stagesRows: boolean;
  // oldest is the reader watermark the commit is gated by, where the domain knows it by version (the
  // main database): an in-memory commit then reuses the free-list generations listed at or before it.
  // An attachment leaves it out and merges all or nothing by canCompact (incrMergeBudget).
  oldest?: bigint;
};

// storageBytes is the committed-storage measure: an in-memory domain's logical high-water times the
// page size (memory.md §8.2), a durable domain's live pages times the page size (§8.7) — deterministic,
// not RSS and not the file length.
export function storageBytes(db: Engine): bigint {
  const pages = db.persistHook !== null ? db.live.live : db.pageCount;
  return BigInt(pages) * BigInt(db.pageSize);
}

// admitFile is the live-page count a DURABLE commit of write would publish, admitted under the file
// form of max_storage_bytes (memory.md §8.7) before any page is written. The measure is the live
// pages — reachable from the new catalog root — times the page size, so free pages never count. A
// commit is admitted when the domain is unlimited, when it does not grow the live count, when it
// fits, or under the repair exemption (it stages no record version and adds no catalog entry and
// lengthens none). There is no forced compaction: reclaiming dead pages cannot lower
// the measure. prev is the committed snapshot the domain's live count describes; a null budget (a
// bare engine's commit) only computes the count.
function* admitFileSteps(
  db: Engine,
  write: IncrementalWrite,
  prev: Snapshot,
  budget: BudgetCtx | null,
): Steps<LiveCount> {
  let live: LiveCount;
  if (incrActive(db)) {
    // An incremental commit lists its B-tree and overflow orphans (incr_reclaim.ts).
    const after = yield* liveAfterIdsSteps(db.live, write, prev, db.paging!);
    live = after.live;
    db.incr!.tree = after.ids;
  } else {
    live = yield* liveAfterSteps(db.live, write, prev, db.paging!);
  }
  const limit = db.storageBudget.limit;
  if (
    budget === null ||
    limit <= 0n ||
    live.live <= db.live.live ||
    BigInt(live.live) * BigInt(db.pageSize) <= limit ||
    (!budget.stagesRows && !write.catGrew)
  ) {
    return live;
  }
  throw engineError(
    "storage_limit_exceeded",
    `storage of database "${budget.name}" exceeded the limit of ${limit} bytes`,
  );
}

// recordBudget remembers a successful in-memory commit's catalog root.
function recordBudget(db: Engine, staged: StagedCommit): void {
  db.storageBudget.lastCatRoot = staged.rootPage;
}

// StagedCommit is an in-memory commit whose pages are written into its block store but whose page
// accounting is not yet adopted (attached-databases.md §5). The pages occupy only free-list slots and
// pages past the high-water, none reachable from the published root, so dropping a staged commit leaves
// the storage exactly as the published root needs it; the next commit re-plans the same pages. Adopting
// it (adoptStaged) advances the high-water, free list, and budget record, and lists the pages the
// commit orphaned — which is sound only once its root is published.
export interface StagedCommit {
  // name is the attachment the commit belongs to ("" for a temp domain, which adopts in place).
  name: string;
  rootPage: number;
  pageCount: number;
  freeRemaining: number[];
  // mem is the commit's reclamation plan (incrPlanMemory).
  mem: MemReclaim;
}

// stagedFromWrite summarizes an incremental plan and its reclamation plan as a StagedCommit.
function stagedFromWrite(name: string, write: IncrementalWrite, mem: MemReclaim): StagedCommit {
  return {
    name,
    rootPage: write.rootPage,
    pageCount: write.pageCount,
    freeRemaining: write.freeRemaining,
    mem,
  };
}

// planInMemory plans an in-memory commit's page allocation under the domain's max_storage_bytes limit
// (memory.md §8.3), before any page is written. Without a budget context (a temp domain, which
// max_temp_storage_bytes bounds) or under an unlimited limit this is the plain incremental plan. The
// plan reuses only the base of the free list: a page of an unmerged generation may still be read by a
// pinned reader. A plan that raises the high-water past the limit fails 54P06 unless the repair
// exemption admits it; every dead page is already listed, so there is nothing to compact
// (incremental-reclaim.md §10.6).
function planInMemory(
  db: Engine,
  snap: Snapshot,
  reuse: boolean,
  budget: BudgetCtx | null,
): IncrementalWrite {
  incrMemoryState(db);
  const newer = incrNewer(db);
  const allowed = newer === null ? null : excludeNewer(null, newer, db.freePages);
  const write = incrementalImage(
    snap,
    db.pageSize,
    db.pageCount,
    db.freePages,
    db.paging,
    reuse,
    allowed,
  );
  if (budget === null || fits(db, write)) return write;
  return admitRepair(db, write, budget);
}

// incrMergeBudget merges the free-list generations the commit's reader watermark allows, before an
// in-memory commit plans (incremental-reclaim.md §10): by version where the domain knows its oldest
// reader (main), and all of them or none for an attachment, whose commits a reader's version does
// not order: all when the handle has no live reader. A commit without a budget context merges none here (a temp domain
// merges by its session's cursor watermark, stageTemp).
function incrMergeBudget(db: Engine, budget: BudgetCtx | null): void {
  if (budget === null) return;
  incrMemoryState(db);
  if (budget.oldest !== undefined) incrMerge(db, budget.oldest);
  else if (budget.canCompact) incrMerge(db, MAX_TXID);
}

// incrPlanMemory computes what in-memory commit write orphans, before any page is written: the tree,
// overflow and GiST pages of prev (the committed snapshot; null when the domain has none) outside the
// subtrees write shares with it, the body pages of a fresh domain's empty image (db.initial), and, for
// a store loaded from an image, that image's free-list chain and manifest pages. The walk reads only
// the store's own blocks (a memory store, or a temp domain's scratch file), so it runs synchronously.
function incrPlanMemory(db: Engine, write: IncrementalWrite, prev: Snapshot | null): MemReclaim {
  const inc = incrMemoryState(db);
  const due = incrDue(db);
  const tree = prev === null ? [] : runSync(orphanedPageIdsSteps(prev, write, db.paging!));
  for (const p of db.initial) tree.push(p);
  const live = db.live.live + write.pages.length - tree.length;
  if (live < 0 || live > 0xffff_ffff) {
    throw engineError("data_corrupted", "live page count out of range");
  }
  inc.tree = tree;
  const listed = incrOrphanPages(db, true, write);
  inc.tree = [];
  // A healthy store orphans each page once, and none that its free list holds. A store loaded from a
  // corrupt image can do either (a page with two referrers, a free list that names a live page):
  // fail closed here, before anything is written, rather than at adoption.
  for (let i = 1; i < listed.length; i++) {
    if (listed[i] === listed[i - 1]) {
      throw engineError("data_corrupted", "a page is referenced twice");
    }
  }
  for (let i = 0, j = 0; i < listed.length && j < db.freePages.length; ) {
    if (listed[i] < db.freePages[j]) i++;
    else if (listed[i] > db.freePages[j]) j++;
    else throw engineError("data_corrupted", "a referenced page is on the free list");
  }
  return { live: { live }, listed, due };
}

// incrAdoptMemory adopts an in-memory commit's reclamation once its root snap is committed: the orphans
// join the free list as the generation of snap's version, reusable from the next commit under the
// reader watermark. A store loaded from an image may hold dead pages no list names; the file's leak
// trigger rebuilds the list for them (canReclaim: no reader pins an older version).
function incrAdoptMemory(
  db: Engine,
  snap: Snapshot,
  staged: StagedCommit,
  canReclaim: boolean,
): void {
  const inc = incrMemoryState(db);
  const m = staged.mem;
  db.freePages = mergeSorted(staged.freeRemaining, m.listed);
  db.freeChain = [];
  if (m.listed.length > 0) inc.gens.push({ txid: snap.txid, pages: m.listed });
  inc.manifest = [];
  inc.manifestCount = 0;
  inc.known = true;
  inc.held = [];
  db.initial = [];
  db.live = m.live;
  if (m.due && canReclaim) {
    const reached = rebuildFreeList(db, snap, staged.rootPage);
    inc.gens = [];
    inc.tolerated = 0;
    db.live = { live: reached };
  }
  if (incrVerify.enabled) {
    const broken = incrCheckMemory(db, snap);
    if (broken !== null) throw new Error(broken);
  }
}

// rebuildFreeList replaces the in-RAM free list with every body page below the high-water that snap,
// the committed root, does not reach, and returns how many it reaches. The caller has checked that no
// reader pins a version older than snap's.
function rebuildFreeList(db: Engine, snap: Snapshot, catRoot: number): number {
  const paging = db.paging!;
  reclaimWalks.count++;
  const reached = reachablePages(snap, paging, catRoot);
  const free: number[] = [];
  for (let p = capFirstBody(paging.cap()); p < db.pageCount; p++) {
    if (!reached.has(p)) free.push(p);
  }
  db.freePages = free;
  db.freeGenTxid = snap.txid; // the recomputed list is proven dead at snap.txid (the §8 reuse gate)
  return reached.size;
}

// incrCheckMemory checks the invariant of in-memory store db, whose committed root is snap
// (incremental-reclaim.md §10.4): every body page below the high-water is reachable from the committed
// root or on the free list, none is both, and the live count is the reachable count. It returns what is
// broken, or null. A store loaded from an image keeps the leaks it began with (tolerated) until a
// rebuild. Run after every commit under incrVerify, and by the simulator on a session's temp domain
// (simulation-testing.md §8.3).
export function incrCheckMemory(db: Engine, snap: Snapshot): string | null {
  const paging = db.paging!;
  let reached: Set<number>;
  try {
    reached = reachablePages(snap, paging, db.storageBudget.lastCatRoot);
  } catch {
    return null; // an injected read fault: the check cannot run
  }
  // Before its first commit a fresh scratch domain still counts its empty image's pages as live.
  for (const p of db.initial) reached.add(p);
  const free = new Set<number>();
  for (const p of db.freePages) {
    if (reached.has(p)) {
      return `incremental reclaim: listed page ${p} is live at txid ${snap.txid}`;
    }
    free.add(p);
  }
  const leaked: number[] = [];
  for (let p = capFirstBody(paging.cap()); p < db.pageCount; p++) {
    if (!reached.has(p) && !free.has(p)) leaked.push(p);
  }
  const tolerated = incrMemoryState(db).tolerated;
  if (leaked.length !== tolerated || reached.size !== db.live.live) {
    return (
      `incremental reclaim: in-memory txid ${snap.txid} has ${leaked.length} dead pages unlisted ` +
      `(${tolerated} expected) [${leaked.slice(0, 20).join(" ")}]; ${reached.size} reachable, ` +
      `live count ${db.live.live}`
    );
  }
  return null;
}

// fits reports whether write is admitted (memory.md §8.3): an unlimited domain, a commit that does not
// raise the high-water (the shrink-and-repair exemption), or one whose new high-water fits.
function fits(db: Engine, write: IncrementalWrite): boolean {
  const limit = db.storageBudget.limit;
  return (
    limit <= 0n ||
    write.pageCount <= db.pageCount ||
    BigInt(write.pageCount) * BigInt(db.pageSize) <= limit
  );
}

// admitRepair is the repair exemption (memory.md §8.3): copy-on-write needs fresh pages before the ones
// a delete frees are dead, so a commit that stages no record version and does not grow the catalog —
// pure deletes and drops — is admitted over the limit; anything else fails 54P06. "Does not grow the
// catalog" is that the commit adds no catalog entry and lengthens none (catGrew).
function admitRepair(db: Engine, write: IncrementalWrite, budget: BudgetCtx): IncrementalWrite {
  if (!budget.stagesRows && !write.catGrew) {
    return write;
  }
  throw engineError(
    "storage_limit_exceeded",
    `storage of database "${budget.name}" exceeded the limit of ${db.storageBudget.limit} bytes`,
  );
}

// precheckBudget checks a domain's budget ahead of a multi-root commit (memory.md §8.3, §8.7), so a
// rejection in a domain committed later publishes no domain's pages: plan (an in-memory domain after
// the generation merge its commit will make), admit, then release the plan's page ids. The real commit
// re-plans the same allocation. An unlimited domain checks nothing.
export function precheckBudget(
  db: Engine,
  snap: Snapshot,
  reuse: boolean,
  budget: BudgetCtx,
): void {
  runSync(precheckBudgetSteps(db, snap, reuse, budget));
}

export function* precheckBudgetSteps(
  db: Engine,
  snap: Snapshot,
  reuse: boolean,
  budget: BudgetCtx,
): Steps<void> {
  if (db.paging === null || db.storageBudget.limit <= 0n) return;
  if (db.persistHook !== null) {
    // Plan as the commit will: a pending relaxed batch reuses only pages free at its floor. A commit
    // past its batch's deadline flushes first and plans without that restriction (validated-cow.md
    // §4.1); the answer is the same, since live pages (memory.md §8.7) do not depend on which page
    // ids a commit takes.
    const allowed = batchOpen(db) ? yield* floorFreeSteps(db) : null;
    const write = yield* incrementalImageSteps(
      snap,
      db.pageSize,
      db.pageCount,
      db.freePages,
      db.paging,
      reuse,
      allowed,
    );
    try {
      yield* admitFileSteps(db, write, budget.prev, budget);
    } finally {
      unassignPages(snap, write.pages);
    }
    return;
  }
  incrMergeBudget(db, budget);
  const write = planInMemory(db, snap, reuse, budget);
  unassignPages(snap, write.pages);
}

// Durable stores write body, free-list, descriptor, and alternate meta, then synchronize once.
// Recovery checks every descriptor dependency before selecting that meta. The committed free list
// excludes all descriptor dependencies, preserving the previous candidate during the next commit.
// Memory stores keep their free list in RAM, without descriptor overhead, and list each commit's
// orphans on it (incremental-reclaim.md §10).
// canReclaim is the caller's reader-watermark decision (default: no open streaming cursor).
// budget is the domain's committed-storage context (memory.md §8.3, §8.7): an in-memory store is
// planned under it, a durable one admitted under its file form. A durable commit without one (a bare
// engine's persistHook) takes its live-page delta against db.committed, still the previous snapshot.
// oldest is the reader watermark the commit was gated by, when the caller knows it: it lets older
// free-list generations be reused under a pinned reader (incremental-reclaim.md §3.3). A bare engine's
// commit (canReclaim undefined) reuses ungated, so every generation merges.
export function persistImpl(
  db: Engine,
  snap: Snapshot,
  canReclaim?: boolean,
  canReuse = true,
  budget: BudgetCtx | null = null,
  truncate = true,
  oldest: bigint | null = null,
): IncrementalWrite {
  return runSync(persistSteps(db, snap, canReclaim, canReuse, budget, truncate, oldest));
}

// persistSteps is persistImpl as one continuation (ts-runtime.md §11.2): the synchronous internal API
// drains it with runSync; the execution worker awaits it inside the uncancelable commit transition.
// Over a synchronous storage stack every step runs inline.
export function* persistSteps(
  db: Engine,
  snap: Snapshot,
  canReclaim?: boolean,
  canReuse = true,
  budget: BudgetCtx | null = null,
  truncate = true,
  oldest: bigint | null = null,
): Steps<IncrementalWrite> {
  // The batch deadline (validated-cow.md §4.1): the idle flusher is held off from the clock reading to
  // the publish, so it never runs inside a commit that awaits. The file's owner times every batch, a
  // synchronous one's included, since its relaxed page clients may open one; a page client's storage
  // times none.
  const deadline = timedFile(db) ? db.batchDeadline : null;
  if (deadline === null) {
    return yield* persistBodySteps(db, snap, canReclaim, canReuse, budget, truncate, oldest, null);
  }
  deadline.enter();
  try {
    return yield* persistBodySteps(
      db,
      snap,
      canReclaim,
      canReuse,
      budget,
      truncate,
      oldest,
      deadline,
    );
  } finally {
    deadline.leave();
  }
}

function* persistBodySteps(
  db: Engine,
  snap: Snapshot,
  canReclaim: boolean | undefined,
  canReuse: boolean,
  budget: BudgetCtx | null,
  truncate: boolean,
  oldest: bigint | null,
  deadline: BatchDeadline | null,
): Steps<IncrementalWrite> {
  let allowed: Set<number> | null = null;
  let pending = false;
  let now = 0n;
  let read = false;
  if (db.paging !== null && db.persistHook !== null) {
    pending = batchOpen(db);
    db.paging.checkDurableCommit();
    if (deadline !== null && (pending || relaxedFile(db))) {
      // One clock reading per relaxed commit, or per commit that begins inside a batch (rule 1); past
      // the deadline, flush the batch before planning (rule 3). A failed flush is the commit's error and
      // poisons the storage.
      read = true;
      now = db.environment.clockSource().nowMicros();
      if (pending && deadline.passed(now)) {
        yield* db.paging.flushPendingSteps();
        deadline.clear();
        pending = false;
      }
    }
    // Fold the generations no reader can observe; the rest stay off this commit's reuse
    // (incremental-reclaim.md §3.3).
    let newer: Set<number> | null = null;
    if (incrActive(db)) {
      if (canReclaim === undefined || canReclaim) incrMerge(db, snap.txid);
      else if (oldest !== null) incrMerge(db, oldest);
      newer = incrNewer(db);
    }
    allowed = yield* reuseAllowedSteps(db, pending);
    if (newer !== null) allowed = excludeNewer(allowed, newer, db.freePages);
  }
  // Deferral (deferred-interior.md §9.4): a durable commit defers interior pages when the plan fits
  // the list, else folds -- writes every stale interior fresh and publishes an empty list. The decision
  // is a pure function of the committed list, the dirty-node structure, the committed free list and the
  // high-water, taken before allocation.
  let defer: DeferInput | null = null;
  const deferring =
    db.paging !== null &&
    db.persistHook !== null &&
    remapDeferOn(db.pageSize, db.paging.codec() !== null);
  if (deferring) {
    const paging = db.paging!;
    const committed = paging.remap();
    const plan = planDeferral(
      snap,
      budget?.prev ?? db.committed,
      committed,
      migrateHint(db.freePages, db.pageCount),
      remapCapacity(db.pageSize, paging.codec() !== null),
    );
    if (plan === null) foldSnapshot(snap, committed.parents());
    else defer = { plan };
  }
  // The catalog steps of the plan (format.md *Catalog*, *Commit* step 2; *Deferral* step 5). A relaxed
  // batch is open while its pending set is non-empty, so a relaxed commit must write at least one
  // page, and so must a page client's, whose delta lists at least one (spec/pageservice/README.md
  // §3.5); and a catalog tree node at the migration page is moved.
  const durable = db.paging !== null && db.persistHook !== null;
  const cat: CatPlan = {
    mustWrite: relaxedFile(db) || (durable && db.paging!.trustsMeta()),
    migrate: durable ? migrateHint(db.freePages, db.pageCount) : 0,
  };
  let write: IncrementalWrite;
  if (db.paging !== null && db.persistHook === null) {
    incrMergeBudget(db, budget);
    write = planInMemory(db, snap, canReuse, budget);
  } else {
    write = yield* incrementalImageSteps(
      snap,
      db.pageSize,
      db.pageCount,
      db.freePages,
      db.paging,
      canReuse,
      allowed,
      defer,
      cat,
    );
  }
  if (deferring && write.remap === null) write.remap = new RemapState(); // a fold publishes an empty list
  if (db.paging === null) return write; // a bare engine with no byte store: nothing to write
  const reclaim = canReclaim ?? db.openStreams === 0;
  // DURABLE (file or OPFS — both reopened, both set a persistHook; the OPFS host leaves `path` null, so
  // durability is keyed on persistHook, not path) persists the free-list in-commit; an IN-MEMORY main
  // store (persistHook null) keeps its free-list in RAM.
  if (db.persistHook !== null) {
    const live = yield* admitFileSteps(db, write, budget?.prev ?? db.committed, budget);
    const capReached = yield* commitFileSteps(
      db,
      snap,
      write,
      live,
      reclaim,
      canReuse,
      allowed,
      truncate,
    );
    // A synchronous commit's own barrier ends the batch it began in.
    if (deadline !== null && read) {
      deadline.afterCommit(
        !pending,
        relaxedFile(db) && !capReached,
        now,
        idleTarget(db),
        db.environment.clockSource(),
      );
    }
  } else commitInMemory(db, snap, write, budget?.prev ?? null, reclaim);
  snap.catGrew = false; // the commit is done; the fact was its plan's
  return write;
}

// idleTarget is db's domain as its idle flusher flushes it (validated-cow.md §4.1 rule 5), read when the
// timer fires: the storage then in place (compaction may have replaced it), flushed like the cap flush
// under a page-service owner's writer gate, so it never runs beside a client's begin_write or commit.
function idleTarget(db: Engine): IdleTarget {
  return {
    pending: () => {
      const paging = db.paging;
      return (
        paging !== null && timedFile(db) && !paging.commitRequiresReopen() && paging.hasPending()
      );
    },
    flush: (begin) => {
      let release: (() => void) | null = null;
      if (db.flushGate !== null) {
        release = db.flushGate();
        if (release === null) return false;
      }
      try {
        if (begin()) runSync(capFlushSteps(db));
      } finally {
        release?.();
      }
      return true;
    },
  };
}

// armClientBatch arms db's idle flusher for a batch a relaxed page client's commit started on its
// service (validated-cow.md §4.1 rule 4): the service runs on another thread, so it asks the engine
// thread to (owner.ts).
export function armClientBatch(db: Engine): void {
  if (!timedFile(db)) return;
  db.batchDeadline.armClientBatch(idleTarget(db), db.environment.clockSource());
}

// bindBatchDeadline keeps db's batch deadline in a page-service owner's shared state (validated-cow.md
// §4.1 rule 4), where its service reads and sets it under the writer gate.
export function bindBatchDeadline(db: Engine, slot: DeadlineSlot): void {
  db.batchDeadline.bind(slot, db.environment.clockSource() === wallClock());
}

// setDurability sets the handle's durability settings on domain db: synchronous = off and its
// time-based flush (validated-cow.md §4, §4.1). A durable domain only batches; in-memory and page-client
// storage never read the settings.
export function setDurability(db: Engine, d: Durability): void {
  db.relaxed = d.relaxed;
  const slot = db.batchDeadline.slot();
  db.batchDeadline.stop();
  db.batchDeadline = new BatchDeadline(d.flushIntervalMs, d.idleFlush);
  if (slot !== null) bindBatchDeadline(db, slot);
}

// durabilityOf is db's durability settings, which a file attachment follows.
export function durabilityOf(db: Engine): Durability {
  return {
    relaxed: db.relaxed,
    flushIntervalMs: db.batchDeadline.intervalMs,
    idleFlush: db.batchDeadline.idle,
  };
}

// stopIdleFlush ends db's idle flusher (close, detach, a role change).
export function stopIdleFlush(db: Engine): void {
  db.batchDeadline.stop();
}

// DirectorySync makes the directory holding the database file at path durable, through files (null is
// the OS). Registered by the Node host (file.ts), so this module stays browser-clean.
type DirectorySync = (files: FileHost | null, path: string) => void;
// relaxedFile reports whether db's commits batch their barrier (synchronous = off, validated-cow.md
// §4): a durable domain of a relaxed handle.
function relaxedFile(db: Engine): boolean {
  return db.relaxed && db.persistHook !== null && db.paging !== null;
}

// timedFile reports whether db's commits time batches (validated-cow.md §4.1 rule 1): a durable domain
// with a non-zero interval that is not a page client's storage, whose owner times its batches.
function timedFile(db: Engine): boolean {
  return (
    db.batchDeadline.timed() &&
    db.persistHook !== null &&
    db.paging !== null &&
    !db.paging.trustsMeta()
  );
}

// reuseAllowedSteps is the reuse restriction of the commit about to plan (validated-cow.md §4 rule 3).
// With nothing pending the floor is the committed generation, so a relaxed domain records the pages
// free now — the floor's free list — and allows them all; while a batch is pending only those not yet
// consumed may be reused, since a page freed during the batch may still be needed by the floor. The
// restriction binds every commit that begins inside a batch, a synchronous = on owner's included,
// since its relaxed page clients may have opened one (page-service.md §6).
function* reuseAllowedSteps(db: Engine, pending: boolean): Steps<Set<number> | null> {
  if (pending) return yield* floorFreeSteps(db);
  if (relaxedFile(db)) {
    db.floorFree = new Set(db.freePages);
    db.floorFreeTxid = db.paging!.floorMetaTxid();
  }
  return null;
}

// floorFreeSteps is the restriction a pending batch plans under, without recording a new floor. A page
// client's is the reuse list its owner sent. A batch this domain did not start — a page-service
// owner's batch a relaxed client's commit opened — has no recorded floor list, so the floor's is read
// from its meta; a list that cannot be read allows no reuse.
function* floorFreeSteps(db: Engine): Steps<Set<number>> {
  if (db.serviceBatch !== null) return db.serviceBatch.reuse;
  const paging = db.paging!;
  const floor = paging.floorMetaTxid();
  if (db.floorFree !== null && db.floorFreeTxid === floor) return db.floorFree;
  let free: number[] = [];
  try {
    free = yield* readFloorFreeSteps(paging);
  } catch {
    // No reuse: always safe inside the batch.
  }
  db.floorFree = new Set(free);
  db.floorFreeTxid = floor;
  return db.floorFree;
}

// batchOpen reports whether the commit about to plan begins inside a batch: the domain's own pending
// set, or on a page client its owner's from a relaxed write_begun (spec/pageservice/README.md §3.5).
function batchOpen(db: Engine): boolean {
  return db.serviceBatch !== null || db.paging!.hasPending();
}

// batchEntries is the pending set the commit about to plan carries in its manifest.
function batchEntries(db: Engine): ManifestEntry[] {
  return db.serviceBatch?.pending ?? db.paging!.pendingEntries();
}

// capFlush ends a batch that reached the cap (validated-cow.md §4). TypeScript has no second engine
// thread, so it runs inline after the commit that reached the cap, which is already published and
// still succeeds. A failed barrier may have dropped pending pages from the OS cache ("fsyncgate"), so
// pages the published snapshot needs could now read stale: the storage is revoked, and every later
// read, commit, and close fails 58030 until the database is reopened through recovery.
function* capFlushSteps(db: Engine): Steps<void> {
  const paging = db.paging!;
  try {
    yield* paging.flushPendingSteps();
  } catch (e) {
    revokeAfterFlush(paging, e);
  }
}

// revokeAfterFlush revokes paging after its deferred barrier failed with e (validated-cow.md §4).
function revokeAfterFlush(paging: SharedPaging, e: unknown): void {
  const msg = e instanceof Error ? e.message : String(e);
  paging.revoke(
    engineError("io_error", "a deferred durability flush failed; reopen the database: " + msg),
  );
}

// domainFloor is the local floor of file domain db (validated-cow.md §4.2): the txid of its newest
// generation known durable. Meaningless for an in-memory domain and for a page client's storage, whose
// pager records every commit as durable; the caller handles both.
export function domainFloor(db: Engine): bigint {
  const floor = db.paging?.localFloor() ?? 0n;
  return floor > db.floorBase ? floor : db.floorBase;
}

// carriedFloor is the floor base of the storage that replaces db's (compaction, a rekey, a
// page-service role change): the new image is adopted as an opened one is, so its own floor starts
// over, and the floor never moves back (validated-cow.md §4.2). A page client's storage carries only
// the base it was given.
export function carriedFloor(db: Engine): bigint {
  if (db.persistHook === null || db.paging === null || db.paging.trustsMeta()) return db.floorBase;
  return domainFloor(db);
}

// waiterFlushSteps is a waiter flush of file domain db (validated-cow.md §4.2): the stabilizing barrier
// of an adopted generation, then a flush of the pending batch, which shortens the file like the cap
// flush, then a barrier of its own when the handle has run none since its open; afterwards the adopted
// generation is the floor. A failed barrier revokes the storage, as a failed cap flush does, and is the
// waiter's 58030. The caller excludes the domain's commits: on a page-service owner it holds the writer
// gate.
export function* waiterFlushSteps(db: Engine): Steps<void> {
  const paging = db.paging;
  if (paging === null) throw engineError("io_error", "database storage is closed");
  // The floor is a claim about the file a reader of this name opens, so its directory entry must be
  // durable too, as before the first commit.
  syncDirectoryOnce(db);
  // A barrier may await, so the idle flusher is held off as it is from a commit (§4.1 rule 5).
  const deadline = timedFile(db) ? db.batchDeadline : null;
  deadline?.enter();
  try {
    yield* paging.flushToFloorSteps();
    // The flush ended the batch and its deadline (validated-cow.md §4.1).
    deadline?.clear();
  } catch (e) {
    revokeAfterFlush(paging, e);
    if (e instanceof EngineError) throw e;
    throw engineError("io_error", e instanceof Error ? e.message : String(e));
  } finally {
    deadline?.leave();
  }
}

let directorySync: DirectorySync | null = null;

// registerDirectorySync installs the host's directory barrier for syncDirectoryOnce (called once, at
// file.ts module load).
export function registerDirectorySync(fn: DirectorySync): void {
  directorySync = fn;
}

// syncDirectoryOnce makes the database file's directory durable before the first durable commit after
// open (validated-cow.md §3). A process that crashed between a compaction's or create's rename and its
// directory sync leaves the new file in place but its directory entry unsynced; a later power loss could
// revert the rename and bring back the older file, losing every commit made since. Syncing a file never
// makes its directory entry durable, so the first writer does it once. Best effort, like every
// directory sync, and skipped under fsync=off. A store without a path (OPFS, in memory) has no directory.
function syncDirectoryOnce(db: Engine): void {
  if (db.dirSynced || db.path === null) return;
  db.dirSynced = true;
  if (db.paging === null || db.paging.skipsSync() || directorySync === null) return;
  try {
    directorySync(db.fileHost, db.path);
  } catch {
    // Best effort: an unresolvable path skips the directory barrier, as every directory sync may.
  }
}

// writeKeyBlockSteps writes a credential change's key block (spec/design/encryption.md §5;
// spec/fileformat/encrypted.md §5): a stabilization barrier (any pending relaxed batch flushed, the file
// synced, and its directory once), then the copy that is not the selected one, a barrier, the other copy,
// a barrier; only then does the codec adopt block. The caller holds the writer gate. A failure poisons the
// storage, so the handle must be reopened; recovery then unlocks with exactly one of the old and new
// credentials. A block derived before another change won the gate is not the selected copy's next
// generation: 55006 before anything is written.
export function* writeKeyBlockSteps(db: Engine, block: Uint8Array): Steps<void> {
  const paging = db.paging;
  if (paging === null) throw engineError("io_error", "database storage is closed");
  const codec = paging.codec()!;
  yield* paging.flushPendingSteps();
  paging.checkDurableCommit();
  if (!codec.follows(block)) {
    throw engineError("object_in_use", "the credential was changed concurrently");
  }
  syncDirectoryOnce(db);
  try {
    yield* paging.syncSteps();
    const first = unselectedKeyPage(yield* paging.readPageSteps(2), yield* paging.readPageSteps(3));
    const page = new Uint8Array(db.pageSize);
    page.set(block, 0);
    yield* paging.writePagesSteps([{ index: first, bytes: page }]);
    yield* paging.syncSteps();
    yield* paging.writePagesSteps([{ index: 5 - first, bytes: page }]);
    yield* paging.syncSteps();
  } catch (e) {
    paging.poison();
    throw e;
  }
  codec.setKeyBlock(block);
}

// clientCommitPlannedHook is a test and simulator seam, null otherwise: it fires in a page client's
// commitFileSteps after its plan, with the commit's remap list installed and before its delta is sent,
// where the simulator's `revoke commit` step revokes the write transaction (simulation-testing.md §5,
// deferred-interior.md §9.11).
let clientCommitPlannedHook: (() => void) | null = null;

// setClientCommitPlannedHook installs (or, with null, removes) the seam.
export function setClientCommitPlannedHook(hook: (() => void) | null): void {
  clientCommitPlannedHook = hook;
}

// Write tree/catalog first so reclamation can read the new catalog. Joint allocation then reserves
// descriptor and free-list pages from the prior safe free set, protecting every new write from reuse.
// The inline/overflow descriptor hashes those body pages and the single final sync publishes them.
// live is the admitted live-page count the meta publishes (memory.md §8.7). Returns whether the commit
// reached the relaxed batch cap (a flush followed).
// Each write, barrier, and read below completes before the next begins, in the synchronous order
// (ts-runtime.md §11.2); after beginDurableCommitSteps any failure keeps the commit guard armed.
function* commitFileSteps(
  db: Engine,
  snap: Snapshot,
  write: IncrementalWrite,
  live: LiveCount,
  canReclaim: boolean,
  canReuse: boolean,
  allowed: Set<number> | null,
  truncate: boolean,
): Steps<boolean> {
  syncDirectoryOnce(db);
  const paging = db.paging!;
  yield* paging.beginDurableCommitSteps();
  const relaxed = relaxedFile(db);
  const direct = !relaxed && paging.canStageGrowth();
  if (!direct) yield* paging.reserveSteps(write.pageCount);
  yield* paging.writePagesSteps(write.pages);
  // A relaxed batch's pending set joins the manifest and stays off the free list (validated-cow.md §4).
  const pending = batchEntries(db);
  // An incremental commit lists what it orphans (incr_reclaim.ts); the leak trigger decides a rebuild.
  let incr: IncrPlan | null = null;
  let listed: number[] = [];
  let held: number[] = [];
  if (incrActive(db)) {
    ({ listable: listed, held } = incrOrphans(db, pending, write));
    incr = { listed, due: incrDue(db) };
  }
  // Deferral (deferred-interior.md §9): the walks below read interiors from disk, so they need this
  // commit's list; the committed one comes back on any failure (§9.11): a page client's commit the
  // owner refused leaves the handle usable, and its next commit plans its deferral from the resident
  // list, which must not name pages the refused commit wrote.
  const prevRemap = paging.remap();
  paging.setRemap(write.remap ?? new RemapState());
  let published = false;
  try {
    const plan: FreeListPlan = yield* planFreeListSteps(
      snap,
      paging,
      write,
      db.liveAtCompaction,
      db.freeGenTxid,
      db.pageSize,
      canReclaim,
      canReuse,
      pending,
      allowed,
      // Only the file's owner lowers the high-water, and only against a durable floor: a commit inside a
      // relaxed batch may not cut pages the batch has yet to make durable (validated-cow.md §4).
      truncate && pending.length === 0,
      incr,
    );
    if (clientCommitPlannedHook !== null && paging.trustsMeta()) clientCommitPlannedHook();
    yield* verifyLiveCountSteps(snap, paging, write, live);
    if (!direct) yield* paging.reserveSteps(plan.newPageCount);
    yield* paging.writePagesSteps(plan.pages);
    // The commit's own entries (its body and free-list pages) join the pending set of a relaxed commit.
    const codec = paging.codec();
    const dirty = manifestEntriesOf([...write.pages, ...plan.pages], codec !== null);
    const manifest = buildCommitManifest(
      db.pageSize,
      snap.txid,
      [...pending, ...dirty],
      plan.manifestIds,
      codec !== null,
    );
    yield* paging.writePagesSteps(manifest.pages);
    const growthTarget = direct
      ? paging.stageGrowth(Math.max(write.pageCount, plan.newPageCount))
      : null;
    const meta = metaPage(
      db.pageSize,
      snap.txid,
      write.rootPage,
      plan.newPageCount,
      plan.head,
      live.live,
      manifest,
      codec !== null ? { root: write.rootTag, freeList: plan.headTag } : undefined,
    );
    // Deferral (deferred-interior.md §9.2): the list rides in the meta's last third, written before the
    // checksum is final and before an encrypted meta is sealed.
    if (write.remap !== null && write.remap.size > 0) {
      write.remap.encode(meta);
      new DataView(meta.buffer, meta.byteOffset, meta.byteLength).setUint32(
        32,
        metaChecksum(meta),
        false,
      );
    }
    // The slot not holding the floor (format.md, *Slot alternation*): txid & 1 under synchronous = on.
    const slot = paging.commitSlot();
    // An encrypted meta is sealed for its slot over its manifest chain (encrypted.md §6).
    if (codec !== null) yield* codec.sealMetaSteps(slot, meta, manifest.pages);
    yield* paging.writePagesSteps([{ index: slot, bytes: meta }]);
    // One durability barrier covers body + descriptor + meta; a relaxed commit defers it to a flush.
    if (!relaxed) yield* paging.syncSteps(growthTarget);
    paging.finishDurableCommit(snap.txid, metaChecksum(meta));
    paging.recordCommit(snap.txid, metaChecksum(meta), slot, !relaxed, dirty);
    // Trailing truncation lowered the high-water: shorten the file once the new meta is durable — now
    // under synchronous = on, at the batch's flush under synchronous = off — keeping one growth step of
    // slack (pager.md §7).
    yield* paging.settleTruncationSteps(
      plan.newPageCount,
      plan.newPageCount < db.pageCount,
      !relaxed,
    );
    const capReached = relaxed && paging.batchCapReached();
    db.lastCommitMeta = meta;
    db.lastCommitWritten = [...write.pages, ...plan.pages, ...manifest.pages].map((pg) => pg.index);
    if (incr !== null) incrAfter(db, snap.txid, plan, listed, held, pending);
    db.pageCount = plan.newPageCount;
    db.freePages = plan.persisted;
    db.freeChain = plan.pages.map((pg) => pg.index);
    if (paging.trustsMeta() && db.freeChain.length === 0) {
      // A lone free page is not worth a chain and stays in memory (serializeFreeList). A page client
      // may not keep it: its owner reads the free list from the file and would not grant the page
      // (spec/pageservice/README.md §6.4). It is unlisted until the owner's next rebuild.
      db.freePages = [];
    }
    db.liveAtCompaction = plan.newLive;
    db.freeGenTxid = plan.newGen;
    db.live = live;
    snap.publishGist(write.diskGist);
    // Deferral (deferred-interior.md §9): the list this commit published stays installed.
    published = true;
    if (incr !== null && db.incr!.unknownBefore) {
      // A commit after a foreign one could not orphan that commit's wholesale pages: they stay
      // unlisted until a rebuild.
      db.incr!.tolerated = Math.max(0, incrLeaked(db));
    }
    if (capReached) yield* capFlushSteps(db);
    return capReached;
  } finally {
    if (!published) paging.setRemap(prevRemap);
  }
}

// commitInMemory is the IN-MEMORY branch of persistImpl: a MemoryBlockStore is never reopened, so it
// keeps its free-list in RAM and persists NO page_type 7 pages (writing them would waste memory pages);
// the meta write + sync are no-ops on the store. The commit lists the pages it orphans in prev, the
// committed snapshot, on that in-RAM list (incremental-reclaim.md §10).
function commitInMemory(
  db: Engine,
  snap: Snapshot,
  write: IncrementalWrite,
  prev: Snapshot | null,
  canReclaim: boolean,
): void {
  const paging = db.paging!;
  const staged = stagedFromWrite("", write, incrPlanMemory(db, write, prev));
  paging.reserve(write.pageCount);
  for (const pg of write.pages) {
    paging.writeBlock(pg.index, pg.bytes);
    paging.invalidate(pg.index);
  }
  paging.sync(); // a no-op on a MemoryBlockStore
  // A memory store is never reopened, so its meta carries no live-page count (memory.md §8.7).
  const meta = metaPage(db.pageSize, snap.txid, write.rootPage, write.pageCount, 0, 0);
  paging.writeBlock(Number(snap.txid & 1n), meta);
  paging.sync();
  snap.publishGist(write.diskGist);
  adoptStaged(db, snap, staged, canReclaim);
}

// commitDurableAttachment durably commits a FILE-backed host attachment's working snapshot into its own
// byte store (attached-databases.md §5, Slice 2): the SAME durable recipe as the main persist
// (persistImpl — v25 persists the free-list in-commit for a file store), then the post-commit residency
// flip (demoteCleanLeaves — bplus-reshape.md B4). The caller advances snap.txid before calling. Runs
// under the writer gate. An in-memory attachment uses stageInMemory instead (no fsync). budget is the
// attachment's committed-storage context (memory.md §8.7).
export function* commitDurableAttachmentSteps(
  db: Engine,
  snap: Snapshot,
  canReclaim: boolean,
  canReuse: boolean,
  budget: BudgetCtx,
): Steps<void> {
  yield* persistSteps(db, snap, canReclaim, canReuse, budget);
  yield* snap.demoteCleanLeavesSteps();
}

// tempSpills counts the session-local temp domains spilled to a scratch file in this process
// (temp-tables.md §6) — the conformance harness's forced temp-spill mode reports it, so a run that never
// actually spilled cannot pass silently. Rust's TEMP_SPILLS.
export const tempSpills = { count: 0 };

// stageTemp stages a TEMP snapshot's dirty pages into the domain's store (temp-tables.md §6): the SAME
// incremental copy-on-write serialize as a file/in-memory commit, but with NO meta slot and NO sync — a
// temp domain is never reopened and has no durability barrier — then the residency flip (clean leaves
// demote to OnDisk, faulted back through the temp pool: the compact packed footprint). ZERO main-file
// writes: only the temp byte store is touched, so the zero-file-write invariant (temp-tables.md §2, D1)
// holds by construction. Assigns page ids on snap in place. Staged pages occupy only free-list slots and
// pages past the high-water, so the caller stages BEFORE the main persist and adopts (adoptStaged) after
// it: a failure anywhere in between leaves the temp store matching its still-committed root.
//
// Spill-to-disk (temp-tables.md §6): once the domain's page bytes exceed tempBuffers (0 ⇒ never) and the
// host has a spill sink, the in-RAM store migrates to a scratch file and the pool is bounded by
// tempBuffers. Residency only — the page layout, and so results, cost, and the 54P03 point, are
// unchanged. An in-memory or OPFS database passes a null sink (or one without createScratchStore) and
// stays resident.
//
// prev is the domain's committed snapshot, whose pages this commit orphans (null before the first
// commit of a scratch build). canMerge is the session's cursor watermark: with no streaming cursor open
// over the domain, every listed orphan is reusable (incremental-reclaim.md §10).
export function stageTemp(
  db: Engine,
  snap: Snapshot,
  prev: Snapshot | null,
  canMerge: boolean,
  tempBuffers: number,
  sink: SpillSink | null,
): StagedCommit {
  const paging = db.paging!;
  incrMemoryState(db);
  if (canMerge) incrMerge(db, MAX_TXID);
  const staged = stageInMemoryPrev(db, snap, null, prev, "");
  const bytes = staged.pageCount * db.pageSize;
  if (
    !db.spilled &&
    tempBuffers > 0 &&
    bytes > tempBuffers &&
    sink?.createScratchStore !== undefined
  ) {
    paging.migrateStore(sink.createScratchStore());
    db.spilled = true;
    tempSpills.count++;
  }
  if (db.spilled) {
    // Re-applied every commit, so a later temp_buffers change takes effect.
    paging.setCapacity(tempBuffers === 0 ? Number.MAX_SAFE_INTEGER : cacheBudget(tempBuffers));
  }
  return staged;
}

// stageInMemory is the first half of a temp or in-memory attachment commit: write snap's dirty pages
// into the in-RAM store and take the residency flip, but adopt none of the page accounting. An in-memory attachment stages in
// commitTx and adopts only after main persists and the roots publish (attached-databases.md §5):
// adopting first would let a failed main persist leave a free list computed from an unpublished root,
// so a later commit could overwrite pages the published root still references.
export function stageInMemory(
  db: Engine,
  snap: Snapshot,
  budget: BudgetCtx | null,
  name: string,
): StagedCommit {
  incrMergeBudget(db, budget);
  return stageInMemoryPrev(db, snap, budget, budget?.prev ?? null, name);
}

// stageInMemoryPrev is stageInMemory after the generation merge. prev is the domain's committed
// snapshot (null when it has none): the commit lists the pages it orphans in it.
function stageInMemoryPrev(
  db: Engine,
  snap: Snapshot,
  budget: BudgetCtx | null,
  prev: Snapshot | null,
  name: string,
): StagedCommit {
  const paging = db.paging!;
  // The base of the free list is always reusable here: a page reaches it only when no reader pinned a
  // version at which it was live, and a later reader pins a later version (transactions.md §8).
  const write = planInMemory(db, snap, true, budget);
  let mem: MemReclaim;
  try {
    mem = incrPlanMemory(db, write, prev);
  } catch (e) {
    unassignPages(snap, write.pages);
    throw e;
  }
  paging.reserve(write.pageCount);
  for (const pg of write.pages) {
    paging.writeBlock(pg.index, pg.bytes);
    // Drop any stale pool entry: a reused free page comes back for a new node, and the pool caches by
    // page id (bufferpool.ts invalidate). A no-op for a fresh page.
    paging.invalidate(pg.index);
  }
  // No meta write, no sync: never reopened, no durability barrier.
  snap.catGrew = false; // the commit is planned and written; the fact was its plan's
  snap.publishGist(write.diskGist);
  snap.demoteCleanLeaves();
  return stagedFromWrite(name, write, mem);
}

// adoptStaged is the second half of stageTemp / stageInMemory: adopt a staged commit's page accounting
// and list the pages it orphaned, now that snap, its root, is committed. canReclaim is whether no
// reader pins a version older than snap's (it gates only the leak rebuild of a store loaded from an
// image).
export function adoptStaged(
  db: Engine,
  snap: Snapshot,
  staged: StagedCommit,
  canReclaim: boolean,
): void {
  db.pageCount = staged.pageCount;
  recordBudget(db, staged);
  incrAdoptMemory(db, snap, staged, canReclaim);
}

// repairKeyBlockSteps finishes a credential change a crash interrupted (spec/design/encryption.md §5;
// spec/fileformat/encrypted.md §5): when the two key-block copies differ, the opener that unwrapped the
// selected copy writes it over the other, between barriers. A read-only open leaves the pair alone, which
// is safe because selection already prefers the newer copy.
export function* repairKeyBlockSteps(db: Engine): Steps<void> {
  const paging = db.paging;
  const codec = paging?.codec() ?? null;
  if (paging === null || codec === null) return;
  const page2 = yield* paging.readPageSteps(2);
  const page3 = yield* paging.readPageSteps(3);
  if (bytesEqual(page2, page3)) return;
  const stale = unselectedKeyPage(page2, page3);
  yield* paging.syncSteps();
  yield* paging.writePagesSteps([{ index: stale, bytes: codec.keyBlockPage(db.pageSize) }]);
  yield* paging.syncSteps();
}

function bytesEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
  return true;
}
