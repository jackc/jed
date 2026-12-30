package jed

// Thread-safe shared database core + the per-caller Session handle (CLAUDE.md §3,
// spec/design/session.md §2.4, transactions.md §8/§10).
//
// The single-handle *Engine is fast and simple but not safe to share across goroutines: a read
// and a write touch db.session.tx / db.committed without synchronization, so one *Engine cannot serve a
// reader goroutine and a writer goroutine at once (the race detector would flag it). Real
// parallelism — many readers running concurrently with an in-flight writer, never blocking it or
// each other — needs the committed state behind a goroutine-safe cell, decoupled from any single
// handle. That is exactly the §3 model: one committed version published behind a cell, at most one
// writer (a short commit window), and readers that pin the committed snapshot and run lock-free.
//
// Shape (the converged §2.4 design — SharedDB/ReadHandle/WriteHandle folded into two types):
//   - Database is the shared core: it wraps a *sharedCore (safe to share, cheap to copy — a pointer)
//     and mints Sessions (ReadSession / WriteSession / Session).
//   - sharedCore holds the published committed root — the file Snapshot — in an atomic.Pointer[roots]
//     (so a reader pins it with a lock-free Load and a writer publishes with a single Store), the
//     single-writer gate (a cancelable mutex held for the write transaction's life, so a second WriteSession blocks —
//     bbolt semantics), and the live-reader registry (pinned versions → the reclamation watermark, §8).
//   - Session is the unified per-caller handle = the §3 envelope + a private *Engine + an access mode:
//       - A READ ONLY session (ReadSession) pins the committed snapshot at mint (a lock-free Load) and
//         registers its version; it serves reads from that pinned, immutable snapshot — never blocked
//         by and never blocking a writer — and a write through it is 25006. Close() deregisters (Go has
//         no Drop, so it is the caller's responsibility, `defer s.Close()`), advancing the watermark.
//       - A READ WRITE session (WriteSession) holds the writer gate, captures the committed snapshot as
//         a private working set (an eager open READ WRITE block over a private *Engine — the BEGIN READ
//         WRITE form, §2.4), and on Commit publishes the working snapshot into the cell at the next
//         version (the §3 commit window — a single atomic Store). Rollback / Close discards it.
//       - A configured session (Session) runs autocommit with the lazy gate: an autocommit read pins
//         the latest committed for that one statement (no gate); an autocommit write takes the gate per
//         statement, publishes, releases; BEGIN/COMMIT/ROLLBACK open and end an explicit block.
//
// File-backed sharing (7c) reuses the same publish point plus the §9 persist chokepoint: the
// shared core carries the storage identity (path / page size / pager+buffer-pool / the mutable
// page accounting) in a *storage — since B3 (bplus-reshape.md) EVERY core has one, file- or
// memory-backed — and a writer's publish routes through sharedCore.persist: the incremental
// copy-on-write file.go recipe, driven by the shared core under the writer gate (an in-memory
// core packs the same dirty pages into its memoryBlockStore — one commit path). Readers' snapshot isolation comes for free from the persistent (copy-on-write)
// stores (pmap.go): a pinned snapshot is immutable and shares structure with later versions, so
// pinning is a pointer Load and readers concurrently reading it race-free, faulting clean pages
// through the mutex-guarded sharedPaging alongside the committing writer. Continuous within-session
// reclamation (v25) makes the watermark gate LOAD-BEARING: the free-list reuse is gated by freeGenTxid
// (a page dead at the list's generation is reused only once oldest_live ≥ generation), and reader pin
// registration is atomic with the snapshot load (pinLatest) with publish under the same lock, so the
// watermark can never miss a reader mid-registration (transactions.md §8).
//
// The host-facing single handle is *Database (the back-compat bridge — §2.1): the shared core PLUS
// one long-lived default *Session, whose delegators (Execute/Query/Begin/.../ExecuteScript) drive
// that default session. Create / OpenDatabase return it; it is also the
// goroutine-safe core itself (Go needs no Rust-style !Send split), so the same *Database both
// drives the single-handle path and mints additional concurrent sessions.

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// afterPersistHook is a test-only seam (nil in production, a single nil-check per commit): it fires in
// publish() AFTER the durable persist but BEFORE the roots.Store, the window in which the just-committed
// version is durable yet not yet published — so a reader that pins here still gets the PRIOR committed
// version (the reuse-gate fallback-reader race, transactions.md §8). Used by the deterministic
// pin-registration regression test; the fault-injection seam (pager.go) is the precedent.
var afterPersistHook func()

// roots is the published committed root (spec/design/transactions.md §2): the file Snapshot. Held in
// an atomic.Pointer so a reader pins it with a lock-free Load and a writer publishes a new one with a
// single Store — the §3 short commit window. A published snapshot is immutable, so concurrent readers
// never race. (A wrapper struct rather than a bare atomic.Pointer[snapshot] so a second published root
// can be re-added without reshaping the pin discipline.)
type roots struct {
	committed *snapshot // the committed FILE snapshot (the `main` database)
	// attached is the published committed root of every host-attached DATABASE-scoped in-memory
	// database (spec/design/attached-databases.md §5), keyed by exact attachment name. A reader
	// pins the whole roots in one lock-free Load, so it sees a CONSISTENT cross-database snapshot
	// (main + every attachment together). nil/empty when nothing is attached — the common case, and
	// byte-for-byte the pre-attachment behavior. Session-local `temp` is NOT here: it is
	// session-private (held on sessionState.tempCommitted), invisible to other sessions by design, so
	// only DATABASE-scoped roots are published. The N-root commit (attached-databases.md §5) swaps
	// every touched root in this one struct with a single Store.
	attached map[string]*snapshot
}

// attachSnapshots returns the attached root for name (exact), or nil. A tiny helper so the
// resolution funnels stay readable; a nil map (nothing attached) yields nil.
func (r *roots) attachSnapshot(name string) *snapshot {
	if r.attached == nil {
		return nil
	}
	return r.attached[name]
}

// sharedCore is the goroutine-safe state shared by every handle minted from one Database
// (CLAUDE.md §3): the published committed roots, the single-writer gate, and the live registry.
type sharedCore struct {
	// workMem is the handle's default work-memory budget in the internal form (0 never spills):
	// OpenOptions.WorkMem, or the default. A session whose SessionOptions.WorkMem is 0 starts from it,
	// and Session.SetWorkMem(0) returns to it (api.md §2.1, spill.md §3).
	workMem int
	// roots is the published committed root (the file Snapshot). A reader pins it with a lock-free
	// Load; a writer publishes a new one with a single Store — the §3 short commit window. A
	// published roots and its Snapshot are immutable, so concurrent readers never race.
	roots atomic.Pointer[roots]
	// writeMu is the single-writer gate: a goroutine holds it for its whole write transaction, so a
	// second Write blocks until the holder commits or rolls back (CLAUDE.md §3 — at most one writer).
	writeMu writerGate
	// waiterDelayNanos is the waiter delay (waiterDelay) in nanoseconds; a test lengthens it so that a
	// queue always drains before the flush, whatever the machine's load.
	waiterDelayNanos atomic.Int64
	// liveMu guards live, the live-reader registry (transactions.md §8): pinned version → refcount.
	// Its minimum key is the reclamation watermark (several readers may pin the same version).
	liveMu sync.Mutex
	live   map[uint64]int
	// storage is the storage identity (spec/design/session.md §2.4) — since B3 (bplus-reshape.md)
	// every core has one, file- or memory-backed. Its mutable page accounting is touched only under
	// the writer gate, so its own mutex is uncontended; paging itself is goroutine-safe
	// (sharedPaging).
	storage *storage
	// attachments is the registry of host-attached DATABASE-scoped databases (attached-databases.md
	// §2/§5), keyed by exact name. Each attachment's MUTABLE storage identity (block store + pager
	// + page accounting) lives here; its immutable published root lives in roots.attached under the same
	// key. Populated by Database.Attach / cleared by Database.Detach (host-API, §4), both under the
	// writer gate. nil/empty when nothing is attached — the common case, byte-for-byte the
	// pre-attachment behavior. Session-local temp is NOT here (it is session-private, on sessionState).
	attachmentsMu   sync.RWMutex
	attachments     map[string]*attachment
	attachmentCount atomic.Int64
	coordinator     *fileCoordinator
	// handoff and role are set under the page service (LockingAuto) (page-service.md §4, §8): role is the
	// handle's current role — the owner, a page client, or neither between roles — replaced between
	// transactions by pageservice_handoff.go. liveGen is the role generation the live registry belongs
	// to (guarded by liveMu): a pin of an older role deregisters as a no-op. writerRole is the role the
	// current writer took its gate under (guarded by writeMu).
	handoff    *serviceHandoff
	role       atomic.Pointer[serviceRole]
	liveGen    uint64
	writerRole *serviceRole
	planEpoch  atomic.Uint64
	// serviceAttachCount counts the file attachments under the page service (pageservice_attach.go).
	// heldGates and writerPins are the current writer's: the gates it took after writeMu, in real-path
	// order, and its pins on read-only service attachments (guarded by writeMu).
	serviceAttachCount atomic.Int64
	heldGates          []gateRef
	writerPins         []attachPin
	// name is the attachment an inner handle serves ("" for a host-facing handle: main).
	name string
	// notifier is the commit hook, its event queue, and the newest txid reported per database
	// (change-notifications.md §4).
	notifier notifier
	// inlineNotices makes a serving owner write commit notices on the publishing goroutine (the
	// deterministic simulator) instead of each watcher's writer (spec/pageservice/README.md §3.8).
	inlineNotices atomic.Bool
	// env is the handle's Environment (spec/design/environment.md), supplied in the create/open
	// options (or a fresh empty one), shared (by pointer) into every minted session's sessionState and
	// every attachment's snapshot. Never nil; immutable for the handle's lifetime.
	env *Environment
}

func (c *sharedCore) acquireWriter(timeoutMs uint64) error {
	return c.acquireWriterScoped(timeoutMs, true)
}

func (c *sharedCore) acquireWriterCancel(timeoutMs uint64, done <-chan struct{}) error {
	return c.acquireWriterScopedCancel(timeoutMs, true, done)
}

// acquireWriterScoped takes the in-process writer lock, then (when gates is set) the gates of main and
// of the service attachments, in real-path order (page-service.md §5.5). Attach and Detach take only the
// in-process lock: they change only this handle's registry, so they never wait for another process.
func (c *sharedCore) acquireWriterScoped(timeoutMs uint64, gates bool) error {
	return c.acquireWriterScopedCancel(timeoutMs, gates, nil)
}

func (c *sharedCore) acquireWriterScopedCancel(timeoutMs uint64, gates bool, done <-chan struct{}) error {
	if err := c.writeMu.lock(done, timeoutMs); err != nil {
		return err
	}
	if c.handoff == nil {
		if err := c.checkCoordinatorPIDs(); err != nil {
			c.writeMu.Unlock()
			return err
		}
	}
	if gates && (c.handoff != nil || c.serviceAttachCount.Load() > 0) {
		// Under the page service a writer takes the owner's gate — its own, or through begin_write — and
		// an owner then adopts any client commit published since its last transaction (page-service.md
		// §5.5, §7).
		if err := c.acquireGates(timeoutMs, done); err != nil {
			c.writeMu.Unlock()
			return err
		}
	}
	if err := doneErr(done); err != nil {
		c.releaseWriter()
		return err
	}
	return nil
}

func (c *sharedCore) releaseWriter() {
	releaseAttachPins(c.writerPins)
	releaseGates(c, c.heldGates)
	c.writerPins, c.heldGates = nil, nil
	c.writeMu.Unlock()
}

// tryAcquireWriterLocal claims the in-process writer lock only if it is free right now (no gates —
// the Attach/Detach scope of acquireWriterScoped), else fails 55006 with busy as the message. A
// host-API act never waits for the writer gate (api.md §2.3): the gate may be held by a session on
// this very goroutine (an open BEGIN / Update block), which waiting would deadlock, so like Compact
// it reports object_in_use and the host ends the transaction first. Released by releaseWriter.
func (c *sharedCore) tryAcquireWriterLocal(busy string) error {
	if !c.writeMu.TryLock() {
		return newError(ObjectInUse, busy)
	}
	if c.handoff == nil {
		if err := c.checkCoordinatorPIDs(); err != nil {
			c.writeMu.Unlock()
			return err
		}
	}
	return nil
}

// wantsTableSets reports whether a commit computes its table sets: a hook wants them, a page client
// sends them in commit_end, a serving owner sends them to watchers (change-notifications.md §4).
func (c *sharedCore) wantsTableSets() bool {
	return c.notifier.enabled() || c.hasSharedCoordinator()
}

// stageCommitSummary hands main's table set for the commit of txid to the page client's connection,
// which sends it in commit_end (spec/pageservice/README.md §3.5). A commit with no staged set sends it
// unknown.
func (c *sharedCore) stageCommitSummary(txid uint64, summary *pendingEvent) {
	if cl := c.pageClient(); cl != nil {
		cl.stageCommitSummary(txid, summary)
	}
}

// hasSharedCoordinator reports whether other processes may commit to this database or one of its
// attachments, so a read session refreshes at its first read: true under the page service.
func (c *sharedCore) hasSharedCoordinator() bool {
	return c.handoff != nil || c.serviceAttachCount.Load() > 0
}

func (c *sharedCore) checkCoordinatorPIDs() error {
	if c.coordinator != nil {
		if err := c.coordinator.checkPID(); err != nil {
			return err
		}
	}
	if c.attachmentCount.Load() == 0 {
		return nil
	}
	c.attachmentsMu.RLock()
	defer c.attachmentsMu.RUnlock()
	for _, attachment := range c.attachments {
		if attachment.coordinator != nil {
			if err := attachment.coordinator.checkPID(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *sharedCore) attachment(name string) *attachment {
	c.attachmentsMu.RLock()
	defer c.attachmentsMu.RUnlock()
	return c.attachments[name]
}

// refreshShared brings a transaction begin up to date with other processes: an owner adopts its page
// clients' commits (page-service.md §7). A page client refreshes only at a read begin that pins a local
// reader (refreshAndPin): a begin_read pin taken here would have no reader to keep it
// (spec/pageservice/README.md §6.3).
func (c *sharedCore) refreshShared() error {
	if c.handoff != nil {
		return c.adoptForeign(c.pageOwner())
	}
	return nil
}

// attachMode is an attachment's write disposition (attached-databases.md §4). A read-only attachment
// rejects every write (DML + DDL) with 25006 before any I/O — the natural mode for a reference
// database — and never competes for the one-durable-writer slot (§5).
type attachMode int

const (
	attachReadWrite attachMode = iota
	attachReadOnly
)

// attachment is one host-attached DATABASE-scoped database in a handle's namespace
// (attached-databases.md §2): a named (storage, published-root) quad reachable by a database
// qualifier. The storage identity (mutable page accounting, writer-gated) lives here; the immutable
// committed snapshot lives in roots.attached[name] so a reader pins it lock-free with every other
// root. An attachment is file-backed (Slice 2 — storage.path != "", a fileBlockStore behind the pager,
// committed durably via storage.commitDurable) or in-memory (storage.path == "", a memoryBlockStore
// committed via stageInMemory). The storage kind is the sole source of the file/memory distinction — no
// separate flag.
type attachment struct {
	name        string           // exact qualifier name (the map key)
	mode        attachMode       // readWrite | readOnly (§4)
	storage     *storage         // the block store (file or in-memory) + pager + page accounting
	coordinator *fileCoordinator // independent file lock domain; nil for memory/locking=none
	// svc is the inner handle of a file attachment under the page service (pageservice_attach.go): its
	// own owner or page-client role over the attached file; storage is svc's. realPath is the attached
	// file's resolved path, the writer-gate order key (page-service.md §5.5).
	svc      *Database
	realPath string
}

// isFile reports whether this attachment is file-backed (durable, Slice 2) rather than in-memory. A
// file-backed database has a non-empty backing path; an in-memory one has "". The write-commit path
// branches on it (durable commitDurable vs pointer-swap stageInMemory) and the one-durable-writer rule
// (§5) counts only file-backed attachments.
func (a *attachment) isFile() bool { return a.storage.path != "" }

// storage is the storage identity of a database (spec/design/session.md §2.4; bplus-reshape.md B3):
// the open pager + leaf buffer pool and the mutable page accounting, shared by every session over
// the one byte store. Since B3 EVERY database has one — a file-backed database over a
// fileBlockStore, an in-memory database over a memoryBlockStore (with a pinned, unbounded pool —
// an in-memory database is resident by definition) — so the commit path is one path: persist packs
// dirty pages into the store either way, and the store's sync is what durability means for that
// host (a no-op in memory). pageCount/freePages are mutated only under the writer gate (so mu is
// uncontended); paging is itself goroutine-safe, so readers fault pages concurrently with the
// committing writer.
type storage struct {
	mu        sync.Mutex // guards pageCount/freePages (the writer-gate-serialized page accounting)
	pageSize  uint32     // fixed into the file at creation
	pageCount uint32     // on-disk high-water; persisted in the meta slot
	freeChain *freeChain // the pages the persisted free-list chain occupies, or nil
	freePages []uint32   // free-list — reused lowest-first: read at open (P6.2) plus the orphans each
	//                      commit lists (incr_reclaim.go); watermark-gated safe.
	paging *sharedPaging
	// reclaimWithinSession turns on the periodic rebuild (maybeCompact) of a never-reopened store under
	// the symbol-table prototype switch; every domain sets it. Without the switch each commit lists its
	// own orphans (incr_reclaim.go) and this is unused.
	reclaimWithinSession bool
	// liveAtCompaction is the reachable page count recorded at the last compaction — the cheap trigger basis:
	// compaction re-runs only once the pages off the free list pass ~2× it (periodic ~2× bound, no per-commit walk).
	liveAtCompaction uint32
	// freeGenTxid is the version the current freePages list is "as of" — the last compaction's txid, or the
	// committed version at open. It gates within-session reuse under the reader-liveness watermark
	// (transactions.md §8): a page dead at generation G is safe to reuse only once no live reader pins a
	// version older than G. commitDurable reuses the free-list only when oldest_live ≥ freeGenTxid; otherwise
	// it allocates from the high-water and the free-list waits (still persisted). With no reader pinning an
	// older version (single-handle, reconstruct-on-open, all readers current) the gate always passes, so the
	// on-disk byte layout is byte-for-byte unchanged.
	freeGenTxid uint64
	// incr is the incremental-reclamation state (incr_reclaim.go); nil until first used.
	incr     *incrState
	readOnly bool      // opened read-only (api.md §2.1): every session is then read-only, a write is 25006. Always false in-memory.
	path     string    // the backing file path; "" for an in-memory database (surfaced by Database.Path / Session.Path)
	spill    spillHost // host scratch files for spill and temp-table spill; independent of path, nil when unavailable
	// budget is the committed-storage budget (memory.md §8): the in-memory form (Q4a) or the file form
	// (§8.7).
	budget storageBudget
	// live is the live-page accounting of the domain's committed state (memory.md §8.7): persisted in a
	// file's meta, and kept for an in-memory domain's reclamation (incremental-reclaim.md §10).
	live liveCount
	// initial is the body pages of the empty image a fresh scratch domain (temp, in-memory attachment,
	// rebuild scratch) was seeded with. Its first snapshot does not adopt that image's catalog tree, so
	// the first commit lists these pages as orphans; nil afterwards.
	initial []uint32
	// stagedTxid is the version of the last in-memory commit this domain adopted (adoptStagedLocked),
	// whose catalog root budget.lastCatRoot records: the integrity check matches its pinned snapshot to
	// that root (spec/design/integrity-check.md §3.1). Unused for a file, whose meta carries both.
	stagedTxid uint64
	// spilled is whether this temp domain has migrated from its in-RAM store to a scratch file in the
	// host spill directory (temp-tables.md §6). Once spilled it stays spilled; its pool is then bounded
	// by tempBuffers instead of pinned. Always false for a main or attached domain.
	spilled bool
	// files is the file host a file-backed domain's compaction goes through (filehost.go); nil is the
	// OS. Only the deterministic simulator sets another.
	files fileHost
	// dirSynced is whether this handle has made the file's directory entry durable (syncDirectoryOnce).
	dirSynced bool
	// lastMeta and lastWritten are the last file commit's meta page and the page indices it wrote —
	// what a page-service owner publishes to its clients (spec/pageservice/README.md §4). Recorded
	// only when recordCommits is set (a serving owner), so the alone path does no extra work.
	recordCommits bool
	lastMeta      []byte
	lastWritten   []uint32
	// serviceClient is set on a page client's storage: its file is the owner's, reached through the
	// service store (page-service.md §4.2).
	serviceClient bool
	// relaxed is the handle's synchronous = off (validated-cow.md §4): a file commit defers its barrier
	// to a flush. Ignored in memory and on a page client's storage, whose commits the owner syncs.
	relaxed bool
	// flushing is the in-flight background cap flush, if any; every later storage operation waits for
	// it first (awaitFlush), so it changes only when the barrier runs, never what is written.
	flushing *backgroundFlush
	// inlineFlush runs the cap flush in the committing goroutine instead (the deterministic simulator).
	inlineFlush bool
	// floorFree is the free list as of the floor — recorded by the first commit of a relaxed batch —
	// the only pages a pending commit may reuse (validated-cow.md §4 rule 3).
	floorFree map[uint32]bool
	// servicePending and serviceReuse are a page client's view of its owner's batch for the write
	// transaction in progress, from a relaxed write_begun (spec/pageservice/README.md §3.5): the pending
	// set its cumulative manifest lists, and the only free pages it may reuse while that set is
	// non-empty. Empty outside a relaxed client's write transaction.
	servicePending []manifestEntry
	serviceReuse   map[uint32]bool
	// deadline is the time-based flush of a relaxed batch (validated-cow.md §4.1): the handle's
	// FlushInterval, its clock, and the batch deadline its commits and idle flusher share.
	deadline deadlineFlush
	// floorBase is the local floor this domain reached before its paging was last replaced (compaction,
	// a rekey, a page-service role change): the floor never moves back (validated-cow.md §4.2).
	floorBase uint64
	// clientPlanning reports, on a page-service owner, whether a relaxed page client holds the writer
	// gate, and so plans against the pending batch; nil on a domain that is not an owner. A waiter flush
	// never runs then (validated-cow.md §4.2 rule 2). Set by the role change.
	clientPlanning func() bool
}

// waiterDelay is how long a durable wait lets the writers queue drain before it flushes
// (validated-cow.md §4.2 rule 3). A compatibility pin.
const waiterDelay = 2 * time.Millisecond

// waiterFlushOutcome is what a waiter flush did (validated-cow.md §4.2).
type waiterFlushOutcome int

const (
	// waiterFlushed: the floor is the newest generation.
	waiterFlushed waiterFlushOutcome = iota
	// waiterDeferred: a relaxed page client is planning against the batch; try again once it ends its
	// write.
	waiterDeferred
)

// floorTxid is the local floor (validated-cow.md §4.2): the txid of the newest generation of this file
// domain known durable. Meaningless for an in-memory domain and for a page client's storage, whose
// pager records every commit as durable; the caller handles both. It waits for a barrier in flight.
// Caller holds st.mu.
func (st *storage) floorTxid() uint64 {
	floor := st.floorBase
	if st.paging != nil {
		_ = st.paging.withPager(func(p *pager) error { floor = max(floor, p.floorTxid); return nil })
	}
	return floor
}

// carryFloor keeps the floor across a replacement of the paging: the new image is adopted as an opened
// one is, so its own floor starts over. Caller holds st.mu, before it replaces st.paging.
func (st *storage) carryFloor() {
	if !st.serviceClient {
		st.floorBase = st.floorTxid()
	}
}

// waiterFlush is a waiter flush (validated-cow.md §4.2): stabilize an adopted generation and make every
// pending commit durable, so that the newest generation is the floor, unless a relaxed page client is
// planning against the batch. A failed barrier revokes the storage, as a failed cap flush does. A
// read-only handle runs no barrier. Caller holds st.mu, which every commit of the domain holds from its
// plan to its publish (rule 1) and under which the planning check is made (rule 2).
func (st *storage) waiterFlush() (waiterFlushOutcome, error) {
	if err := st.awaitFlush(); err != nil {
		return waiterFlushed, err
	}
	if st.readOnly || st.paging == nil {
		return waiterFlushed, nil
	}
	if st.clientPlanning != nil && st.clientPlanning() {
		return waiterDeferred, nil
	}
	// The floor is a claim about the file a reader of this name opens, so its directory entry must be
	// durable too, as before the first commit.
	st.syncDirectoryOnce()
	paging := st.paging
	err := paging.withPager(func(p *pager) error { return p.flushToFloor() })
	if err != nil {
		paging.revoke(newError(IOError, "a deferred durability flush failed; reopen the database: "+err.Error()))
		return waiterFlushed, err
	}
	st.deadline.clear()
	return waiterFlushed, nil
}

// backgroundFlush is one background cap flush (validated-cow.md §4).
type backgroundFlush struct {
	done chan struct{}
	err  error
}

// awaitFlush waits for an in-flight background flush. Its error is the barrier's, which also poisoned
// the pager, so the next commit fails regardless. Caller holds st.mu.
func (st *storage) awaitFlush() error {
	f := st.flushing
	if f == nil {
		return nil
	}
	<-f.done
	st.flushing = nil
	return f.err
}

// flush makes every pending commit durable (validated-cow.md §4): close, detach, ownership release, and
// a page client's begin_write. shrink is false only for the begin_write flush, which leaves a
// pending trailing-truncation shrink to the owner's next barrier: the Node core runs that flush on its
// service worker, outside the engine's pager, so every core does the same and file lengths agree
// (format.md *Trailing truncation*). Caller holds st.mu.
func (st *storage) flush(shrink bool) error {
	if err := st.awaitFlush(); err != nil {
		return err
	}
	if st.paging == nil {
		return nil
	}
	if err := st.paging.withPager(func(p *pager) error { return p.flushPending(shrink) }); err != nil {
		return err
	}
	st.deadline.clear()
	return nil
}

// startCapFlush ends a batch that reached the cap: the flush runs on its own goroutine (or inline for
// the simulator), and the domain's next operation waits for it. Its failure poisons the pager, so the
// next commit and close report it; the commit that reached the cap is already published. Caller holds
// st.mu, after a relaxed commit.
func (st *storage) startCapFlush() {
	paging := st.paging
	if st.inlineFlush {
		_ = capFlush(paging)
		return
	}
	f := &backgroundFlush{done: make(chan struct{})}
	st.flushing = f
	go func() {
		f.err = capFlush(paging)
		close(f.done)
	}()
}

// capFlush runs one cap flush. A failed barrier may have dropped pending pages from the OS cache
// ("fsyncgate"), so pages the published snapshot needs could now read stale: the storage is revoked,
// and every later read, commit, and close fails 58030 until the database is reopened through recovery.
func capFlush(paging *sharedPaging) error {
	err := paging.withPager(func(p *pager) error { return p.flushPending(true) })
	if err != nil {
		paging.revoke(newError(IOError, "a deferred durability flush failed; reopen the database: "+err.Error()))
	}
	return err
}

// reuseAllowed is the reuse restriction of the commit about to plan (validated-cow.md §4 rule 3).
// With nothing pending the floor is the committed generation, so a relaxed domain records the pages
// free now — the floor's free list — and allows them all; while a batch is pending only those not yet
// consumed may be reused, since a page freed during the batch may still be needed by the floor. The
// restriction binds every commit that begins inside a batch, a synchronous = on owner's included,
// since its relaxed page clients may have opened one (page-service.md §6). Caller holds st.mu.
func (st *storage) reuseAllowed(pending bool) map[uint32]bool {
	if pending {
		return st.floorFreeFor(true)
	}
	if st.relaxedFile() {
		st.recordFloorFree()
	}
	return nil
}

// recordFloorFree records the committed free list as the floor's, for a batch about to start: by the
// domain's own first relaxed commit, or by a relaxed page client's (README.md §3.5). Caller holds st.mu.
func (st *storage) recordFloorFree() {
	st.floorFree = make(map[uint32]bool, len(st.freePages))
	for _, p := range st.freePages {
		st.floorFree[p] = true
	}
}

// floorFreeFor is the restriction a pending batch plans under, without recording a new floor. A page
// client's is the reuse list its owner sent.
func (st *storage) floorFreeFor(pending bool) map[uint32]bool {
	if !pending {
		return nil
	}
	if st.serviceClient {
		if st.serviceReuse == nil {
			return map[uint32]bool{}
		}
		return st.serviceReuse
	}
	if st.floorFree == nil {
		return map[uint32]bool{}
	}
	return st.floorFree
}

// batchEntries is the pending set the commit about to plan carries in its manifest: the domain's own,
// or, on a page client, its owner's from a relaxed write_begun. Caller holds st.mu.
func (st *storage) batchEntries() []manifestEntry {
	if st.serviceClient {
		return st.servicePending
	}
	var pending []manifestEntry
	_ = st.paging.withPager(func(p *pager) error { pending = p.pendingEntries(); return nil })
	return pending
}

// batchOpen reports whether the commit about to plan begins inside a batch. Caller holds st.mu.
func (st *storage) batchOpen() bool {
	if st.serviceClient {
		return len(st.servicePending) > 0
	}
	open := false
	_ = st.paging.withPager(func(p *pager) error { open = len(p.pending) > 0; return nil })
	return open
}

// relaxedFile reports whether this domain's commits batch their barrier.
func (st *storage) relaxedFile() bool {
	return st.relaxed && st.path != "" && !st.serviceClient
}

// syncDirectoryOnce makes the database file's directory durable before the first durable commit after
// open (validated-cow.md §3). A process that crashed between a compaction's or create's rename and its
// directory sync leaves the new file in place but its directory entry unsynced; a later power loss could
// revert the rename and bring back the older file, losing every commit made since. Syncing a file never
// makes its directory entry durable, so the first writer does it once. Best effort, like every
// directory sync, and skipped under fsync=off.
func (st *storage) syncDirectoryOnce() {
	if st.dirSynced || st.path == "" || st.serviceClient {
		return
	}
	st.dirSynced = true
	var noSync bool
	_ = st.paging.withPager(func(p *pager) error { noSync = p.skipsSync(); return nil })
	if noSync {
		return
	}
	files := st.fileHost()
	if real, err := files.realPath(st.path); err == nil {
		files.syncDir(filepath.Dir(real))
	}
}

// fileHost is the file host this domain's file operations go through.
func (st *storage) fileHost() fileHost {
	if st.files == nil {
		return osFiles
	}
	return st.files
}

// storageBudget is the max_storage_bytes state of one domain (memory.md §8.1–§8.3, §8.7): the
// limit, plus what the last successful commit wrote, so a commit that would exceed the limit can first
// compact the committed snapshot (its catalog root and written pages).
type storageBudget struct {
	// limit is the limit in bytes when positive — over pageCount × pageSize in memory, over live pages ×
	// pageSize for a file; zero or negative is unlimited.
	limit int64
	// lastCatRoot is the catalog root the last commit wrote; 0 before the first commit (nothing to
	// reclaim yet).
	lastCatRoot pageRef
	// lastWritten is the pages the last commit wrote.
	lastWritten []uint32
}

// record remembers a successful in-memory commit's catalog root and written pages.
func (b *storageBudget) record(staged stagedCommit) {
	b.lastCatRoot = staged.root
	b.lastWritten = append([]uint32(nil), staged.written...)
}

// stagedCommit is an in-memory commit whose pages are written into its block store but whose page
// accounting is not yet adopted (attached-databases.md §5). The pages occupy only free-list slots and
// pages past the high-water, none reachable from the published root, so dropping a staged commit leaves
// the storage exactly as the published root needs it; the next commit re-plans the same pages. Adopting
// it (adoptStaged) advances the high-water, free list, and budget record, then runs the post-commit
// compaction relative to the new root — which is sound only once that root is published.
type stagedCommit struct {
	// name is the attachment the commit belongs to ("" for a temp domain, which adopts in place).
	name          string
	root          pageRef
	pageCount     uint32
	freeRemaining []uint32
	// written is the pages the commit wrote (unioned into the compaction's live set; the budget record).
	written []uint32
	// mem is the commit's reclamation plan (incr_reclaim.go); nil under the periodic-rebuild fallback.
	mem *memReclaim
}

// newStagedCommit summarizes a written incremental plan as a stagedCommit.
func newStagedCommit(name string, write incrementalWrite) stagedCommit {
	written := make([]uint32, len(write.pages))
	for i, pg := range write.pages {
		written[i] = pg.index
	}
	return stagedCommit{
		name:          name,
		root:          write.root,
		pageCount:     write.pageCount,
		freeRemaining: write.freeRemaining,
		written:       written,
	}
}

// budgetCtx is the budget context of one domain's commit (memory.md §8.3, §8.7): its name (for the
// 54P06 message), its committed snapshot (what a forced compaction rebuilds the free list from, and
// what a file commit's live-page delta orphans pages of), and whether the reader watermark allows
// compacting that snapshot — no live reader pins an older version.
type budgetCtx struct {
	name       string
	prev       *snapshot
	canCompact bool
	// stagesRows is whether the commit stages any record version; one that stages none and does not
	// grow the catalog is admitted over the limit (the repair exemption, memory.md §8.3).
	stagesRows bool
	// guard, when set, is checked under storage.mu before the commit writes anything: a page-service
	// commit fails 08006 when the handle's role changed since its transaction began (README.md §6.5).
	guard func() error
	// oldest is the reader watermark the commit was gated by, when oldestKnown (incr_reclaim.go: it
	// lets older free-list generations be reused under a pinned reader).
	oldest      uint64
	oldestKnown bool
}

// budgetDomain is one dirtied attachment's working snapshot, as precheckBudgets takes it.
type budgetDomain struct {
	name string
	snap *snapshot
}

// errStorageLimit is the 54P06 for a commit of database name that would exceed its max_storage_bytes
// limit (memory.md §8.3).
func errStorageLimit(name string, limit int64) error {
	return newError(StorageLimitExceeded,
		`storage of database "`+name+`" exceeded the limit of `+strconv.FormatInt(limit, 10)+` bytes`)
}

// persist is the synchronous commit chokepoint. File commits write the dirty
// pages and validated-COW descriptor, then publish meta and perform one sync.
// The reader watermark and presence lease still govern reuse and reclamation.
func (c *sharedCore) persist(snap *snapshot, stagesRows bool) error {
	// The reader-liveness watermark (transactions.md §8) gates two things at the main-domain commit:
	//   - canReclaim (oldest_live == the new version, i.e. no reader live at an older version) lets the
	//     periodic COMPACT recompute the free-list (freeing this commit's fresh orphans);
	//   - canReuse (oldest_live ≥ the free-list's generation) lets this commit REUSE the free-list — a
	//     page dead at generation G is only safe to overwrite once no reader pins a version older than G.
	// Both consult the SAME registry; single-handle / all-readers-current keeps oldest_live == committed, so
	// both hold and the behavior (and on-disk bytes) are identical to an ungated commit.
	var guard func() error
	if c.handoff != nil {
		r := c.writerRole
		if r == nil || r.client == nil && r.owner == nil {
			return errStaleRole()
		}
		if r.client != nil {
			return c.persistClient(snap, stagesRows, r)
		}
		guard = c.roleGuard(r)
	}
	oldest := c.oldestLiveVersion(snap.txid)
	canReclaim := oldest == snap.txid
	canReuse := oldest >= c.storage.freeGenTxid
	budget := &budgetCtx{
		name:        c.domainName(),
		prev:        c.roots.Load().committed,
		canCompact:  c.canCompactCommitted(),
		stagesRows:  stagesRows,
		guard:       guard,
		oldest:      oldest,
		oldestKnown: true,
	}
	return c.storage.commitDurable(snap, canReclaim, canReuse, budget)
}

// persistClient is a page client's commit (page-service.md §5.6, §6): the ordinary validated-COW
// recipe over the service store, never reclaiming (free-list rebuilds are owner-only), reusing the free
// list only under the owner's reuse grant, and never compacting for its storage budget. The store's
// sync sends the CommitDelta. A failure after which the owner certainly did not commit leaves the
// pager usable; any other (the outcome unknown) keeps it poisoned until reopen.
func (c *sharedCore) persistClient(snap *snapshot, stagesRows bool, r *serviceRole) error {
	budget := &budgetCtx{name: c.domainName(), prev: c.roots.Load().committed, stagesRows: stagesRows, guard: c.roleGuard(r)}
	err := c.storage.commitDurable(snap, false, r.client.reuseGrant, budget)
	// The commit ends the write transaction, whatever its outcome: the owner's batch it named is gone.
	c.storage.setServiceBatch(nil, nil)
	if err == nil {
		return nil
	}
	// A lost acknowledgement: the outcome is resolved by re-election (README.md §6.5).
	var lost *psCommitLost
	if errors.As(err, &lost) {
		return c.resolveLostCommit(r, lost)
	}
	_ = r.paging.withPager(func(p *pager) error {
		if store, ok := p.store.(*serviceBlockStore); ok {
			store.discard()
		}
		// A page read the commit made after the pager began it (its plan's or its verification walk's)
		// can report the owner's revocation of the write transaction (writeRevoked): the owner then
		// holds no write transaction and no commit frame was sent, so it certainly did not commit
		// (deferred-interior.md §9.11).
		var notCommitted *psCommitNotCommitted
		if errors.As(err, &notCommitted) {
			p.poisoned = false
			p.abandonValidatedCommit()
			err = notCommitted.err
		} else if r.client.revoked.Load() {
			p.poisoned = false
			p.abandonValidatedCommit()
		}
		return nil
	})
	r.paging.pool.invalidateAll()
	return err
}

// commitDurable serializes the writer and gates allocation through the reader
// watermark. Files use validated COW; memory stores retain their no-op barriers.
// The same path serves the main database and writable file attachments.
// A commit is admitted against the domain's max_storage_bytes budget first: an in-memory one by its
// page high-water (memory.md §8.3; budget nil for a domain without one), a file one by its live pages
// (§8.7; budget always set — it names the previous snapshot the live-page delta reads).
func (st *storage) commitDurable(snap *snapshot, canReclaim, canReuse bool, budget *budgetCtx) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if budget != nil && budget.guard != nil {
		if err := budget.guard(); err != nil {
			return err
		}
	}
	if st.path != "" {
		if err := st.awaitFlush(); err != nil {
			return err
		}
		pending := st.batchOpen()
		if err := st.paging.withPager(func(p *pager) error {
			return p.checkValidatedCommit()
		}); err != nil {
			return err
		}
		// The batch deadline (validated-cow.md §4.1): one clock reading, and st.mu held from it to the
		// publish, so the idle flusher never runs inside a commit. The file's owner times every batch, a
		// synchronous one's included, since its relaxed page clients may open one: a relaxed commit reads
		// the clock, and so does any commit that begins inside a batch (rule 1).
		timed := st.timedFlush() && (pending || st.relaxedFile())
		var now int64
		if timed {
			now = st.deadline.clock.nowMicros()
			if pending && st.deadline.passed(now) {
				// Past the deadline: flush the batch before planning (rule 3).
				if err := st.paging.withPager(func(p *pager) error { return p.flushPending(true) }); err != nil {
					return err
				}
				st.deadline.clear()
				pending = false
			}
		}
		// fold the generations no reader can observe; the rest stay off
		// this commit's reuse.
		var newer map[uint32]bool
		if st.incrActive() {
			switch {
			case canReclaim:
				st.incrMerge(snap.txid)
			case budget != nil && budget.oldestKnown:
				st.incrMerge(budget.oldest)
			}
			newer = st.incrNewer()
		}
		allowed := st.reuseAllowed(pending)
		if newer != nil {
			allowed = excludeNewer(allowed, newer, st.freePages)
		}
		// Deferral (remap.go): defer interior pages when this commit can; otherwise, if any interior
		// is stale, fold — write every stale interior fresh and empty the remap list.
		// The decision is §9.4's: a pure function of the committed list, the dirty-node structure, the
		// committed free list and the high-water, taken before allocation.
		var d *deferCtx
		encrypted := st.paging.codec() != nil
		if deferOn(int(st.pageSize), encrypted) {
			var prev *snapshot
			if budget != nil {
				prev = budget.prev
			}
			d = snap.planDeferral(prev, st.paging.remap, migrateHint(st.freePages, st.pageCount), remapCapFor(int(st.pageSize), encrypted))
		}
		if d == nil {
			snap.unstale(st.paging.remap.parents()) // fold: the published list is empty
		}
		// The catalog steps of the plan (format.md *Catalog*, *Commit* step 2; *Deferral* step 5). A
		// relaxed batch is open while its pending set is non-empty, so a relaxed commit must write at
		// least one page, and so must a page client's, whose delta lists at least one
		// (spec/pageservice/README.md §3.5); and a catalog tree node at the migration page is moved.
		snap.catMustWrite = st.relaxedFile() || st.serviceClient
		snap.catMigrate = migrateHint(st.freePages, st.pageCount)
		write, err := snap.incrementalImageDeferred(st.pageSize, st.pageCount, st.freePages, canReuse, allowed, st.paging, d)
		snap.catMustWrite = false
		snap.catMigrate = 0
		if err != nil {
			return err
		}
		if deferOn(int(st.pageSize), encrypted) && write.remap == nil {
			write.remap = newRemapState() // a folded commit publishes an empty list
		}
		live, err := st.admitFile(write, budget)
		if err != nil {
			return err
		}
		capReached, err := st.commitFile(snap, write, live, canReclaim, canReuse, allowed)
		if err != nil {
			return err
		}
		if timed {
			// A synchronous commit's own barrier ends the batch it began in (rule 3).
			st.afterTimedCommit(!pending, st.relaxedFile() && !capReached, now)
		}
		snap.catGrew = false // the commit is done; the fact was its plan's
		return nil
	}
	st.incrMergeBudget(budget)
	write, err := st.planInMemory(snap, canReuse, budget)
	if err != nil {
		return err
	}
	var prev *snapshot
	if budget != nil {
		prev = budget.prev
	}
	if err := st.commitInMemory(snap, write, prev, canReclaim); err != nil {
		return err
	}
	snap.catGrew = false // as above
	return nil
}

// clientCommitPlannedHook is a test and simulator seam, nil otherwise: it fires in a page client's
// commitFile after its plan, with the commit's remap list installed and before its delta is sent, where
// the simulator's `revoke commit` step revokes the write transaction (simulation-testing.md §5,
// deferred-interior.md §9.11).
var clientCommitPlannedHook func()

// commitFile writes body pages before planning reclamation so the reachability
// walk sees the new catalog. It allocates the free-list and manifest together,
// then publishes the alternate meta (carrying live, the live-page count this
// commit publishes — memory.md §8.7) and syncs once. It reports whether the commit
// reached the relaxed batch cap (a flush follows). Caller holds st.mu and has
// checked writer admission before assigning dirty-node page ids.
func (st *storage) commitFile(snap *snapshot, write incrementalWrite, live liveCount, canReclaim, canReuse bool, allowed map[uint32]bool) (bool, error) {
	st.syncDirectoryOnce()
	relaxed := st.relaxedFile()
	var growth commitGrowthStore
	if err := st.paging.withPager(func(p *pager) error {
		if err := p.beginValidatedCommit(); err != nil {
			return err
		}
		if !relaxed && !st.serviceClient {
			growth, _ = p.store.(commitGrowthStore)
		}
		if growth == nil {
			if err := p.reserve(write.pageCount); err != nil {
				return err
			}
		}
		for _, pg := range write.pages {
			if err := p.writeBlock(pg.index, pg.bytes); err != nil {
				return err
			}
			st.paging.pool.invalidate(pg.index)
		}
		return nil
	}); err != nil {
		return false, err
	}
	pending := st.batchEntries()
	// Only the file's owner lowers the high-water, and only against a durable floor: a page client's
	// delta never shrinks it, and a commit inside a relaxed batch may not cut pages the floor's batch
	// has yet to make durable (format.md *Trailing truncation*, validated-cow.md §4).
	truncate := !st.serviceClient && len(pending) == 0
	// Deferral (remap.go): the walks below read interiors from disk, so they need this commit's list.
	// Any failure from here on restores the committed list (deferred-interior.md §9.11): a page
	// client's commit the owner refused leaves the handle usable, and its next commit plans its
	// deferral from the resident list, which must not name pages the refused commit wrote.
	prevRemap := st.paging.remap
	st.paging.remap = write.remap
	published := false
	defer func() {
		if !published {
			st.paging.remap = prevRemap
		}
	}()
	var incr *incrPlan
	var listed, held []uint32
	if st.incrActive() {
		listed, held = st.incrOrphans(write, pending)
		incr = &incrPlan{listed: listed, due: st.incrDue()}
	}
	plan, err := planValidatedCommit(snap, st.paging, write, st.pageSize, st.liveAtCompaction, st.freeGenTxid, canReclaim, canReuse, truncate, live.live, pending, allowed, incr)
	if err != nil {
		return false, err
	}
	if st.serviceClient && clientCommitPlannedHook != nil {
		clientCommitPlannedHook()
	}
	if expFreeCheck != nil { // EXPERIMENT
		expFreeCheck(st.freePages, plan.free, canReclaim && (st.liveAtCompaction == 0 || reclaimDue(write.pageCount, len(write.freeRemaining), st.liveAtCompaction)), len(pending) > 0, st.serviceClient, canReuse)
	}
	if err := verifyLiveCount(snap, st.paging, write, live); err != nil {
		return false, err
	}
	capReached := false
	var sealed []byte
	if err := st.paging.withPager(func(p *pager) error {
		if growth == nil {
			if err := p.reserve(plan.pageCount); err != nil {
				return err
			}
		}
		for _, pg := range plan.pages {
			if err := p.writeBlock(pg.index, pg.bytes); err != nil {
				return err
			}
			st.paging.pool.invalidate(pg.index)
		}
		// Both allocation passes have now written their pages. Use the
		// ordinary data barrier if neither pass extended the file.
		high := max(write.pageCount, plan.pageCount)
		target := p.allocatedPages
		if growth == nil || high <= target {
			growth = nil
		} else {
			target = p.growthTarget(high)
			if err := p.stageSlack(growth, high, target); err != nil {
				return err
			}
		}
		slot := p.commitSlot()
		var err error
		if sealed, err = sealMeta(p, slot, plan.meta, plan.manifest); err != nil {
			return err
		}
		if err := p.writeBlock(slot, sealed); err != nil {
			return err
		}
		if !relaxed {
			if err := p.syncWithGrowth(growth); err != nil {
				return err
			}
			p.allocatedPages = target
		}
		p.finishValidatedCommit(sealed, slot, !relaxed, plan.dirty)
		// Trailing truncation lowered the high-water: shorten the file once the new meta is durable —
		// now under synchronous = on, at the batch's flush under synchronous = off — keeping one growth
		// step of slack (pager.md §7).
		p.settleTruncation(plan.pageCount, plan.pageCount < st.pageCount, !relaxed)
		capReached = relaxed && p.batchCapReached()
		return nil
	}); err != nil {
		return false, err
	}
	snap.publishGistRoots(write.gistRoots)
	if st.recordCommits {
		st.lastMeta = sealed
		st.lastWritten = st.lastWritten[:0]
		for _, pg := range write.pages {
			st.lastWritten = append(st.lastWritten, pg.index)
		}
		for _, pg := range plan.pages {
			st.lastWritten = append(st.lastWritten, pg.index)
		}
	}
	if incr != nil {
		st.incrAfter(snap.txid, plan, listed, held, pending)
	}
	st.pageCount, st.freePages, st.freeChain = plan.pageCount, plan.free, plan.chain
	if st.serviceClient && plan.chain == nil {
		// A lone free page is not worth a chain and stays in memory (serializeFreeList). A page
		// client may not keep it: its owner reads the free list from the file and would not grant
		// the page (spec/pageservice/README.md §6.4). It is unlisted until the owner's next rebuild.
		st.freePages = nil
	}
	st.liveAtCompaction, st.freeGenTxid = plan.live, plan.generation
	st.live = live
	if incr != nil && st.incr.unknownBefore {
		// A commit after a foreign one could not orphan that commit's wholesale pages: they stay
		// unlisted until a rebuild.
		st.incr.tolerated = int(max(0, st.incrLeaked()))
	}
	if incr != nil && incrVerify {
		st.incrCheck(snap, write, plan)
	}
	published = true // the list stays: st.paging.remap is write.remap (remap.go)
	switch {
	case write.retained == 0 && prevRemap.len() > 0 && write.remap.len() == 0:
		remapStat('f')
	case write.remap.len() > 0:
		remapStat('d')
	default:
		remapStat('e')
	}
	if capReached {
		st.startCapFlush()
	}
	return capReached, nil
}

// commitInMemory is the IN-MEMORY branch of commitDurable: a memoryBlockStore is never reopened, so it
// keeps its free-list in RAM and persists NO page_type 7 pages (writing them would waste memory pages);
// the meta write + sync are no-ops on the store. The commit lists the pages it orphans in prev, the
// committed snapshot, on that in-RAM list (incremental-reclaim.md §10). Caller holds st.mu.
func (st *storage) commitInMemory(snap *snapshot, write incrementalWrite, prev *snapshot, canReclaim bool) error {
	staged := newStagedCommit("", write)
	if st.incrMemory() {
		var err error
		if staged.mem, err = st.incrPlanMemory(write, prev); err != nil {
			return err
		}
	}
	// A memory store is never reopened, so its meta carries no live-page count (memory.md §8.7).
	meta := metaPage(plainCap(st.pageSize), st.pageSize, snap.txid, write.root, write.pageCount, pageRef{}, 0)
	if err := st.paging.withPager(func(p *pager) error {
		if err := p.reserve(write.pageCount); err != nil {
			return err
		}
		for _, pg := range write.pages {
			if err := p.writeBlock(pg.index, pg.bytes); err != nil {
				return err
			}
			st.paging.pool.invalidate(pg.index)
		}
		if err := p.sync(); err != nil { // a no-op on a memoryBlockStore
			return err
		}
		if err := p.writeBlock(uint32(snap.txid&1), meta); err != nil {
			return err
		}
		return p.sync()
	}); err != nil {
		return err
	}
	snap.publishGistRoots(write.gistRoots)
	return st.adoptStagedLocked(snap, staged, canReclaim)
}

// planInMemory plans an in-memory commit's page allocation under the domain's max_storage_bytes limit
// (memory.md §8.3), before any page is written. Without a budget context (a temp domain, which
// max_temp_storage_bytes bounds) or under an unlimited limit this is the plain incremental plan. The
// plan reuses only the base of the free list: a page of an unmerged generation may still be read by a
// pinned reader. A plan that raises the high-water past the limit fails 54P06 unless the repair
// exemption admits it; every dead page is already listed, so there is nothing to compact
// (incremental-reclaim.md §10.6). Caller holds st.mu.
func (st *storage) planInMemory(snap *snapshot, reuse bool, budget *budgetCtx) (incrementalWrite, error) {
	incr := st.incrMemory()
	var allowed map[uint32]bool
	if incr {
		if newer := st.incrNewer(); newer != nil {
			allowed = excludeNewer(nil, newer, st.freePages)
		}
	}
	write, err := snap.incrementalImageAllowed(st.pageSize, st.pageCount, st.freePages, reuse, allowed, st.paging)
	if err != nil {
		return incrementalWrite{}, err
	}
	if budget == nil || st.fits(write) {
		return write, nil
	}
	// The symbol-table prototype's fallback: a forced compaction of the committed snapshot.
	if !incr && budget.canCompact {
		freed, err := st.forceCompact(budget.prev)
		if err != nil {
			return incrementalWrite{}, err
		}
		if freed {
			// Planning assigned set-once page ids to the dirty nodes; clear them so the re-plan draws
			// from the enlarged free list.
			snap.unassignPages(write.pages)
			write, err = snap.incrementalImage(st.pageSize, st.pageCount, st.freePages, true, st.paging)
			if err != nil {
				return incrementalWrite{}, err
			}
			if st.fits(write) {
				return write, nil
			}
		}
	}
	return st.admitRepair(write, budget)
}

// admitRepair is the repair exemption (memory.md §8.3): copy-on-write needs fresh pages before the
// ones a delete frees are dead, so a commit that stages no record version and does not grow the
// catalog — pure deletes and drops — is admitted over the limit; anything else fails 54P06. "Does
// not grow the catalog" is that the commit adds no catalog entry and lengthens none (catGrew).
func (st *storage) admitRepair(write incrementalWrite, budget *budgetCtx) (incrementalWrite, error) {
	if !budget.stagesRows && !write.catGrew {
		return write, nil
	}
	return incrementalWrite{}, errStorageLimit(budget.name, st.budget.limit)
}

// admitFile returns the live-page count a FILE commit of write would publish, admitted under the file
// form of max_storage_bytes (memory.md §8.7) before any page is written. The measure is the live pages
// — reachable from the new catalog root — times the page size, so neither free pages nor the
// co-resident append-only allocation counts. A commit is admitted when the domain is unlimited, when it
// does not grow the live count, when it fits, or under the repair exemption (it stages no record version
// and adds no catalog entry and lengthens none). There is no forced compaction: reclaiming
// dead pages cannot lower the measure. Caller holds st.mu.
func (st *storage) admitFile(write incrementalWrite, budget *budgetCtx) (liveCount, error) {
	var live liveCount
	var err error
	if st.incrActive() {
		live, st.incr.tree, err = st.live.afterIDs(write, budget.prev, st.paging)
	} else {
		live, err = st.live.after(write, budget.prev, st.paging)
	}
	if err != nil {
		return liveCount{}, err
	}
	limit := st.budget.limit
	if limit <= 0 ||
		live.live <= st.live.live ||
		uint64(live.live)*uint64(st.pageSize) <= uint64(limit) ||
		(!budget.stagesRows && !write.catGrew) {
		return live, nil
	}
	return liveCount{}, errStorageLimit(budget.name, limit)
}

// fits reports whether write is admitted (memory.md §8.3): an unlimited domain, a commit that does
// not raise the high-water (the shrink-and-repair exemption), or one whose new high-water fits.
func (st *storage) fits(write incrementalWrite) bool {
	return st.budget.limit <= 0 ||
		write.pageCount <= st.pageCount ||
		uint64(write.pageCount)*uint64(st.pageSize) <= uint64(st.budget.limit)
}

// forceCompact is the forced compaction of memory.md §8.3: rebuild the free list from the committed
// snapshot prev (the last commit's catalog root and written pages), ignoring the periodic trigger.
// Reports whether it freed any page the free list did not already hold. Caller holds st.mu.
func (st *storage) forceCompact(prev *snapshot) (bool, error) {
	if st.budget.lastCatRoot.page == 0 {
		return false, nil // no commit yet: nothing has been orphaned
	}
	reached, err := prev.reachablePages(st.paging, nil)
	if err != nil {
		return false, err
	}
	for _, p := range st.budget.lastWritten {
		reached[p] = true
	}
	var free []uint32
	for p := st.paging.cap().firstBody(); p < st.pageCount; p++ {
		if !reached[p] {
			free = append(free, p)
		}
	}
	if len(free) <= len(st.freePages) {
		return false, nil
	}
	st.freePages, st.freeChain = free, nil
	st.liveAtCompaction = uint32(len(reached))
	st.freeGenTxid = prev.txid
	return true, nil
}

// precheckBudget checks a domain's budget ahead of a multi-root commit (memory.md §8.3, §8.7), so a
// rejection in a domain committed later publishes no domain's pages: plan (an in-memory domain with any
// forced compaction; a file with its live-page admission), then release the plan's page ids. The real
// commit re-plans the same allocation.
func (st *storage) precheckBudget(snap *snapshot, reuse bool, budget *budgetCtx) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.budget.limit <= 0 {
		return nil
	}
	if st.path != "" {
		if err := st.awaitFlush(); err != nil {
			return err
		}
		// Plan as the commit will: a pending relaxed batch reuses only pages free at its floor. A commit
		// past its batch's deadline flushes first and plans without that restriction (validated-cow.md
		// §4.1); the answer is the same, since live pages (memory.md §8.7) do not depend on which page
		// ids a commit takes.
		write, err := snap.incrementalImageAllowed(st.pageSize, st.pageCount, st.freePages, reuse, st.floorFreeFor(st.batchOpen()), st.paging)
		if err != nil {
			return err
		}
		_, admitted := st.admitFile(write, budget)
		snap.unassignPages(write.pages)
		return admitted
	}
	st.incrMergeBudget(budget)
	write, err := st.planInMemory(snap, reuse, budget)
	if err != nil {
		return err
	}
	snap.unassignPages(write.pages)
	return nil
}

// endsFree reports whether the free list holds the page just below the high-water, so a commit that
// may reuse it truncates the file (format.md *Trailing truncation*). Caller holds the writer gate.
func (st *storage) endsFree() bool {
	n := len(st.freePages)
	return n > 0 && st.freePages[n-1] == st.pageCount-1
}

// storageBytes is the committed-storage measure: an in-memory domain's logical high-water times the
// page size (memory.md §8.2), a file-backed domain's live pages times the page size (§8.7).
func (st *storage) storageBytes() int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	pages := st.pageCount
	if st.path != "" {
		pages = st.live.live
	}
	return int64(pages) * int64(st.pageSize)
}

// compact replaces this domain's storage with the from-scratch image of snap at txid (host
// compaction, spec/design/api.md §2.6) and returns the committed snapshot reloaded from it. A file is
// rewritten through compactFile; an in-memory domain swaps in a new memoryBlockStore. The caller holds
// the writer gate and the reader watermark lock. The image has no free list and no garbage, so the
// page accounting restarts from it, and the storage budget forgets the last commit's pages (none of
// them is dead now).
func (st *storage) compact(snap *snapshot, txid uint64) (*snapshot, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	// The compacted image is durable on its own, which empties any pending batch; only an in-flight
	// background flush of the old file must finish first (validated-cow.md §4).
	if err := st.awaitFlush(); err != nil {
		return nil, err
	}
	if err := st.paging.withPager(func(p *pager) error { return p.checkValidatedCommit() }); err != nil {
		return nil, err
	}
	capacity := st.paging.capacity()
	var paging *sharedPaging
	if st.path != "" {
		var err error
		paging, err = compactFile(st.fileHost(), st.path, snap, st.pageSize, txid, st.paging, capacity)
		if err != nil {
			return nil, err
		}
	} else {
		image, err := snap.ToImage(st.pageSize, txid)
		if err != nil {
			return nil, err
		}
		p, err := pagerFromStore(newMemoryBlockStoreOwning(image)) // image is fresh: no defensive copy
		if err != nil {
			return nil, err
		}
		paging = newSharedPaging(p, capacity)
	}
	// A file's old pager is already closed and poisoned here, so a failed reload leaves the handle
	// needing a reopen; an in-memory domain keeps its old store untouched.
	loaded, err := loadEngineSharedPaging(paging, snap.env)
	if err != nil {
		return nil, err
	}
	st.carryFloor()
	st.paging = paging
	st.deadline.clear() // the new image is durable: no batch is pending (validated-cow.md §4.1)
	st.pageCount = loaded.pageCount
	st.freePages, st.freeChain = loaded.freePages, loaded.freeChain
	st.liveAtCompaction = loaded.liveAtCompaction
	st.freeGenTxid = loaded.freeGenTxid
	st.incr = loaded.incr
	st.live = loaded.live
	st.initial = nil // the loaded snapshot adopted its image's catalog tree
	st.budget.lastCatRoot = pageRef{}
	st.budget.lastWritten = nil
	st.dirSynced = true // compaction's own directory barrier made the new entry durable
	return loaded.committed, nil
}

// rekey rotates the data key, or converts between the plaintext and encrypted variants
// (spec/design/encryption.md §5, encrypted.md §12): it rebuilds every tree of snap under target's
// layout in a scratch domain (its pages written through spill once they pass the pool budget, sealed
// under a throwaway key when the target is encrypted), then writes the from-scratch image under target
// (nil: plaintext) and renames it over the file as compaction does. A record or key the target cannot
// store, or an image over max_storage_bytes, fails before the rename with the file untouched. The
// caller holds the writer gate and the reader watermark lock; name names the database in errors.
func (st *storage) rekey(snap *snapshot, txid uint64, target *pageCodec, spill spillHost, name string) (*snapshot, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.awaitFlush(); err != nil {
		return nil, err
	}
	if err := st.paging.withPager(func(p *pager) error { return p.checkValidatedCommit() }); err != nil {
		return nil, err
	}
	var scratch *pageCodec
	if target != nil {
		var err error
		if scratch, err = scratchCodec(); err != nil {
			return nil, err
		}
	}
	build, err := newScratchStorage(st.pageSize, scratch)
	if err != nil {
		return nil, err
	}
	defer build.close()
	capacity := st.paging.capacity()
	// The scratch domain spills past the handle's page-cache budget (bytes), like a temp domain.
	budget := max(capacity, 1<<20)
	built := snap.emptied(capOf(st.pageSize, target != nil), build.paging)
	// The build stages one snapshot again and again; a clone of its last staged state stands for the
	// committed snapshot whose pages the next stage orphans.
	var staged0 *snapshot
	err = snap.rebuildRows(built, int64(budget/4), func(s *snapshot) error {
		staged, err := build.stageTemp(s, staged0, true, budget, spill)
		if err != nil {
			return err
		}
		if err := build.adoptTemp(s, staged, true); err != nil {
			return err
		}
		s.clearStaged()
		s.freezeMutationGenerations()
		staged0 = s.clone()
		return nil
	})
	if err != nil {
		return nil, err
	}
	paging, err := rewriteFile(st.fileHost(), st.path, built, st.pageSize, txid, st.paging, capacity, target, name, st.budget.limit)
	if err != nil {
		return nil, err
	}
	loaded, err := loadEngineSharedPaging(paging, snap.env)
	if err != nil {
		return nil, err
	}
	st.carryFloor()
	st.paging = paging
	st.deadline.clear() // the new image is durable: no batch is pending (validated-cow.md §4.1)
	st.pageCount = loaded.pageCount
	st.freePages, st.freeChain = loaded.freePages, loaded.freeChain
	st.liveAtCompaction = loaded.liveAtCompaction
	st.freeGenTxid = loaded.freeGenTxid
	st.incr = loaded.incr
	st.live = loaded.live
	st.initial = nil // the loaded snapshot adopted its image's catalog tree
	st.budget.lastCatRoot = pageRef{}
	st.budget.lastWritten = nil
	st.dirSynced = true // the rewrite's own directory barrier made the new entry durable
	return loaded.committed, nil
}

// writeKeyBlock writes a credential change's key block (spec/design/encryption.md §5): a stabilization
// barrier (any pending batch flushed, the file synced, and its directory once), then the copy that is
// not the selected one, a barrier, the other copy, a barrier. The caller holds the writer gate. A
// failure poisons the pager, so the handle must be reopened; recovery then unlocks with exactly one of
// the old and new credentials.
func (st *storage) writeKeyBlock(block []byte) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.flush(true); err != nil {
		return err
	}
	if err := st.paging.withPager(func(p *pager) error { return p.checkValidatedCommit() }); err != nil {
		return err
	}
	codec := st.paging.codec()
	// A credential change that won the gate first already wrote this generation: two different
	// copies of one generation must never both reach the disk (encrypted.md §5).
	if keyBlockGeneration(block) != keyBlockGeneration(codec.selectedKeyBlock())+1 {
		return newError(ObjectInUse, "the credential was changed concurrently")
	}
	st.syncDirectoryOnce()
	err := st.paging.withPager(func(p *pager) error {
		if err := p.sync(); err != nil {
			return err
		}
		page2, err := p.readBlock(2)
		if err != nil {
			return err
		}
		page3, err := p.readBlock(3)
		if err != nil {
			return err
		}
		first := unselectedKeyPage(page2, page3)
		page := make([]byte, st.pageSize)
		copy(page, block)
		if err := p.writeBlock(first, page); err != nil {
			return err
		}
		if err := p.sync(); err != nil {
			return err
		}
		if err := p.writeBlock(5-first, page); err != nil {
			return err
		}
		return p.sync()
	})
	if err != nil {
		return err
	}
	codec.setKeyBlock(block)
	return nil
}

// close releases a file-backed storage's open pager (closing the underlying file); a no-op for an
// in-memory store whose memoryBlockStore close is itself a no-op. Used by Database.Detach for a file
// attachment (attached-databases.md §4) so detaching releases the OS handle.
func (st *storage) close() error {
	if st.paging == nil {
		return nil
	}
	// A relaxed domain's pending commits become durable before the file is released (validated-cow.md
	// §4); a failed flush is what close reports.
	st.mu.Lock()
	ferr := st.flush(true)
	st.stopIdleFlush()
	st.mu.Unlock()
	if err := st.paging.close(); err != nil && ferr == nil {
		ferr = err
	}
	return ferr
}

// hasLiveReaders reports whether any cross-session reader currently pins a committed snapshot (the live
// registry, transactions.md §8). Used as the within-session compaction watermark for a host attachment
// (attached-databases.md §5): the committing writer holds the write gate but is not itself in `live`,
// so an empty registry means no other session can observe a page the commit is about to reclaim.
func (c *sharedCore) hasLiveReaders() bool {
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	return len(c.live) > 0
}

// oldestLiveVersion is the oldest version a live reader pinned, floored at newTxid (the version this
// commit publishes) so "no live reader" reads as newTxid — the safe case for compaction. Any live
// reader pins a version older than newTxid (it opened before this commit), so a non-empty registry
// yields a value < newTxid and defers compaction (transactions.md §8, the reclamation watermark).
func (c *sharedCore) oldestLiveVersion(newTxid uint64) uint64 {
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	oldest := newTxid
	for v := range c.live {
		if v < oldest {
			oldest = v
		}
	}
	return oldest
}

// pinLatest atomically loads the published roots and registers a reader pin on the committed version,
// returning the roots and the pinned version — the load and the registration happen under one liveMu
// acquisition, so the writer's reclamation watermark (oldestLiveVersion, also under liveMu) can never
// observe a version chosen by a reader that has not yet registered (transactions.md §8). Closing this
// load→register window is what makes the free-list reuse gate sound: without it a reader could pin a
// version the writer's watermark had already judged free to reclaim. The caller deregisters via
// deregisterPin (idiomatically on Session.Close / cursor Close). Publish (roots.Store) takes the same
// lock, so a reader either sees the new committed and pins it, or is counted at the old version.
func (c *sharedCore) pinLatest() (*roots, uint64, uint64) {
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	rt := c.roots.Load()
	v := rt.committed.txid
	c.live[v]++
	return rt, v, c.liveGen
}

// refreshAndPin is a read begin: refresh against other processes (shared mode's meta refresh, or a
// page client's begin_read), then pin the latest committed version for a local reader. A page client's
// begin_read pin stays reserved until the local pin is registered, so no concurrent reader's end can
// release it in between (spec/pageservice/README.md §6.3).
func (c *sharedCore) refreshAndPin() (*roots, uint64, uint64, error) {
	if c.handoff != nil {
		return c.beginServiceRead()
	}
	if err := c.refreshShared(); err != nil {
		return nil, 0, 0, err
	}
	rt, v, gen := c.pinLatest()
	return rt, v, gen, nil
}

// deregisterPin drops one reader pin on version v registered under role generation gen (the inverse of
// pinLatest / the per-query pin), advancing the watermark when the last pin at v closes. A pin of an
// older page-service role is gone already: the role change started an empty registry.
func (c *sharedCore) deregisterPin(gen, v uint64) {
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	if gen != c.liveGen || c.live[v] == 0 {
		return
	}
	if c.live[v]--; c.live[v] <= 0 {
		delete(c.live, v)
		if cl := c.pageClient(); cl != nil {
			cl.releasePin(v)
		}
	}
}

// maybeCompact is the periodic rebuild never-reopened stores (session temp, in-memory attachments,
// in-memory main) ran before their commits listed their own orphans (incremental-reclaim.md §10). It
// now runs only under the Go-only symbol-table prototype switch (incrMemory false). It reclaims
// copy-on-write orphans IN RAM by rebuilding the free-list from the live (reachable) set. It is:
//   - a no-op for a non-reclaim domain (reclaimWithinSession false);
//   - deferred while any older version is pinned (canReclaim false): compaction frees pages unreachable
//     from the committed root, which an older reader may still observe, so it waits for the pins to drain;
//   - periodic: it walks (O(pages)) only once the pages off the free list pass ~2× the live count at the
//     last compaction (reclaimDue), so the walk is amortized O(height)/commit.
//
// Runs under the writer gate (caller holds st.mu). canReclaim is the caller's watermark
// decision — true iff no live reader/cursor pins a version older than this commit.
func (st *storage) maybeCompact(snap *snapshot, written []uint32, canReclaim bool) error {
	if !st.reclaimWithinSession || !canReclaim {
		return nil
	}
	if !reclaimDue(st.pageCount, len(st.freePages), st.liveAtCompaction) {
		return nil
	}
	_, err := st.rebuildFreeList(snap, written)
	return err
}

// rebuildFreeList replaces the in-RAM free list with every body page below the high-water that snap
// does not reach (written: the pages its commit wrote), and reports how many it reaches. The caller
// has checked that no reader pins a version older than snap's.
func (st *storage) rebuildFreeList(snap *snapshot, written []uint32) (int, error) {
	reclaimWalks.Add(1)
	reached, err := snap.reachablePages(st.paging, nil)
	if err != nil {
		return 0, err
	}
	for _, p := range written {
		reached[p] = true
	}
	free := make([]uint32, 0, int(st.pageCount)-len(reached))
	for p := st.paging.cap().firstBody(); p < st.pageCount; p++ {
		if !reached[p] {
			free = append(free, p)
		}
	}
	st.freePages, st.freeChain = free, nil
	st.liveAtCompaction = uint32(len(reached))
	st.freeGenTxid = snap.txid // the recomputed list is proven dead at snap.txid (the reuse generation gate, §8)
	return len(reached), nil
}

// tempSpills counts the session-local temp domains spilled to a scratch file in this process
// (temp-tables.md §6) — the conformance harness's forced temp-spill mode reports it (tempSpills), so a
// run that never actually spilled cannot pass silently.
var tempSpills atomic.Uint64

// tempSpills reports how many session-local temp domains have spilled to a scratch file in this
// process (spec/design/temp-tables.md §6) — conformance tooling, never a production signal.
func tempSpillsForTooling() uint64 { return tempSpills.Load() }

// stageTemp stages a TEMP snapshot's dirty pages into the domain's store (temp-tables.md §6): the SAME
// incremental copy-on-write serialize as a file/in-memory commit, but with NO meta slot and NO sync — a
// temp domain is never reopened and has no durability barrier — then the residency flip (clean leaves
// demote to OnDisk, faulted back through the temp pool: the compact packed footprint). ZERO main-file
// writes: only the temp byte store is touched, so the zero-file-write invariant (temp-tables.md §2, D1)
// is preserved by construction. Assigns page ids on snap in place. Staged pages occupy only free-list
// slots and pages past the high-water, so the caller stages BEFORE the main persist and adopts
// (adoptTemp) after it: a failure anywhere in between leaves the temp store matching its
// still-committed root. No budget context — a temp domain is bounded by maxTempStorageBytes instead.
//
// Spill-to-disk (temp-tables.md §6): once the domain's page bytes exceed tempBuffers (0 ⇒ never) and
// the host has a spill directory, the in-RAM store migrates to a scratch file there and the pool is
// bounded by tempBuffers — re-applied every commit so a later tempBuffers change takes effect.
// Residency only: the page layout, and so results, cost, and the 54P03 point, are unchanged.
//
// prev is the domain's committed snapshot, whose pages this commit orphans (nil before the first
// commit of a scratch build). canMerge is the session's cursor watermark: with no streaming cursor open
// over the domain, every listed orphan is reusable (incremental-reclaim.md §10).
func (st *storage) stageTemp(snap, prev *snapshot, canMerge bool, tempBuffers int, spill spillHost) (stagedCommit, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	// A temp/in-memory store keeps its free-list in RAM (no meta), so it persists no free-list pages.
	if canMerge && st.incrMemory() {
		st.incrMerge(math.MaxUint64)
	}
	staged, err := st.stageInMemoryLocked(snap, nil, prev, "")
	if err != nil {
		return stagedCommit{}, err
	}
	bytes := uint64(staged.pageCount) * uint64(st.pageSize)
	if !st.spilled && tempBuffers > 0 && bytes > uint64(tempBuffers) && spill != nil {
		store, err := newScratchBlockStore(spill)
		if err != nil {
			return stagedCommit{}, err
		}
		if err := st.paging.withPager(func(p *pager) error { return p.migrateStore(store) }); err != nil {
			return stagedCommit{}, err
		}
		st.spilled = true
		tempSpills.Add(1)
	}
	if st.spilled {
		capacity := math.MaxInt
		if tempBuffers > 0 {
			capacity = cacheBudget(tempBuffers)
		}
		st.paging.setCapacity(capacity)
	}
	return staged, nil
}

// adoptTemp is the second half of a temp commit (stageTemp): adopt the staged page accounting and the
// orphans the commit listed, relative to snap, the now-committed temp root. canReclaim is the caller's
// cursor watermark (no open streaming cursor may hold an older temp tree).
func (st *storage) adoptTemp(snap *snapshot, staged stagedCommit, canReclaim bool) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.adoptStagedLocked(snap, staged, canReclaim)
}

// stageInMemory is the first half of an in-memory attachment commit: write snap's dirty pages into the in-RAM store and
// take the residency flip, but adopt none of the page accounting. An in-memory attachment stages in
// commitTx and adopts only after main persists and the roots publish (attached-databases.md §5):
// adopting first would let a failed main persist leave a free list computed from an unpublished root,
// so a later commit could overwrite pages the published root still references.
func (st *storage) stageInMemory(snap *snapshot, budget *budgetCtx, name string) (stagedCommit, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.incrMergeBudget(budget)
	var prev *snapshot
	if budget != nil {
		prev = budget.prev
	}
	return st.stageInMemoryLocked(snap, budget, prev, name)
}

// stageInMemoryLocked is stageInMemory with st.mu held. prev is the domain's committed snapshot (nil
// when it has none): the commit lists the pages it orphans in it.
func (st *storage) stageInMemoryLocked(snap *snapshot, budget *budgetCtx, prev *snapshot, name string) (stagedCommit, error) {
	// The base of the free list is always reusable here: a page reaches it only when no reader pinned a
	// version at which it was live, and a later reader pins a later version (transactions.md §8).
	write, err := st.planInMemory(snap, true, budget)
	if err != nil {
		return stagedCommit{}, err
	}
	staged := newStagedCommit(name, write)
	if st.incrMemory() {
		if staged.mem, err = st.incrPlanMemory(write, prev); err != nil {
			snap.unassignPages(write.pages)
			return stagedCommit{}, err
		}
	}
	if err := st.paging.withPager(func(p *pager) error {
		if err := p.reserve(write.pageCount); err != nil {
			return err
		}
		for _, pg := range write.pages {
			if err := p.writeBlock(pg.index, pg.bytes); err != nil {
				return err
			}
			// Drop any stale pool entry: within-session compaction may hand this page id back for a new
			// node, and the pool caches by page id (bufferpool.go invalidate). A no-op for a fresh page.
			st.paging.pool.invalidate(pg.index)
		}
		return nil // no meta write, no sync: never reopened, no durability barrier
	}); err != nil {
		return stagedCommit{}, err
	}
	snap.publishGistRoots(write.gistRoots)
	snap.demoteCleanLeaves()
	return staged, nil
}

// adoptStagedLocked is the second half of stageTemp / stageInMemory: adopt a staged commit's page accounting and run
// the post-commit compaction relative to snap, its now-committed root. Caller holds st.mu.
func (st *storage) adoptStagedLocked(snap *snapshot, staged stagedCommit, canReclaim bool) error {
	st.pageCount = staged.pageCount
	st.budget.record(staged)
	st.stagedTxid = snap.txid
	if staged.mem != nil {
		return st.incrAdoptMemory(snap, staged, canReclaim)
	}
	st.freePages, st.freeChain = staged.freeRemaining, nil
	return st.maybeCompact(snap, staged.written, canReclaim)
}

// adoptAttachments adopts the in-memory attachment commits commitTx staged, after main persisted and
// the roots published (attached-databases.md §5): advance each attachment's page accounting and run its
// post-commit compaction relative to its now-published root in attached. Compaction is safe only when
// no cross-session reader pins an older root (the live registry; the committing writer holds the gate
// but is not in live) — read here, after publish, so a reader that pinned during the commit is counted.
// The commit is already published, so a compaction walk that cannot read a page only skips this
// reclamation: the free list stays the plan's, and the read error surfaces on the next read of that page.
func (c *sharedCore) adoptAttachments(staged []stagedCommit, attached map[string]*snapshot) {
	if len(staged) == 0 {
		return
	}
	canReclaim := !c.hasLiveReaders()
	for _, commit := range staged {
		att, snap := c.attachment(commit.name), attached[commit.name]
		if att == nil || snap == nil {
			continue
		}
		att.storage.mu.Lock()
		_ = att.storage.adoptStagedLocked(snap, commit, canReclaim)
		att.storage.mu.Unlock()
	}
}

// attachmentBudget is the budget context of in-memory attachment name's commit (memory.md §8.3), or
// nil when it has no published root. Its committed root and the watermark are read before the commit
// packs: the forced compaction rebuilds the free list from that root.
func (c *sharedCore) attachmentBudget(name string, stagesRows bool) *budgetCtx {
	prev := c.roots.Load().attached[name]
	if prev == nil {
		return nil
	}
	return &budgetCtx{name: name, prev: prev, canCompact: c.attachmentQuiet(), stagesRows: stagesRows}
}

// attachmentQuiet is the reader gate of an in-memory attachment's reclamation (transactions.md §8): no
// live reader at all. A reader pins the handle's version, which an attachment-only commit does not
// advance, so a reader at the current version may hold any older root of the attachment; comparing its
// version with the committed one (canCompactCommitted) would let a commit reuse pages it still reads.
func (c *sharedCore) attachmentQuiet() bool { return !c.hasLiveReaders() }

// withStorage resolves the storage of database name (`main` or an attachment, exact name;
// 42704 otherwise — the session-local temp domain is not an attachment).
func (c *sharedCore) withStorage(name string) (*storage, error) {
	lname := name
	if lname == "main" {
		return c.storage, nil
	}
	if lname != "temp" {
		if att := c.attachment(lname); att != nil {
			return att.storage, nil
		}
	}
	return nil, newError(UndefinedObject, `database "`+name+`" is not attached`)
}

// spillsPlaintext reports whether this handle has a scratch target that is not sealed (scratch
// encryption off, spec/design/encryption.md §6): an encrypted database may not join it.
func (c *sharedCore) spillsPlaintext() bool {
	return c.storage.spill != nil && !spillEncrypts(c.storage.spill)
}

// committedVersion is the current published committed version (the monotonic commit counter).
func (c *sharedCore) committedVersion() uint64 { return c.roots.Load().committed.txid }

// canCompactCommitted reports whether the committed snapshots may be compacted now (memory.md §8.3):
// no live reader pins a version older than the currently committed one. A reader AT that version keeps
// every page the compaction keeps; one pinned earlier could still fault a page it would free.
func (c *sharedCore) canCompactCommitted() bool {
	committed := c.committedVersion()
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	for v := range c.live {
		if v < committed {
			return false
		}
	}
	return true
}

// precheckBudgets checks every limited domain of a multi-root commit before any domain
// writes a page (memory.md §8.3): attachments commit before main, so a later domain's 54P06 must not
// follow an earlier domain's pack and compaction. main is the working main snapshot persisted at
// publish (nil when main is unchanged and does not persist, transactions.md §2.1) and mainTxid the
// version publish will give it; attached the dirtied attachments' working snapshots.
func (c *sharedCore) precheckBudgets(main *snapshot, mainTxid uint64, mainStagesRows bool, attached []budgetDomain) error {
	canCompact := c.canCompactCommitted()
	// By name, so which domain a 54P06 names never depends on map iteration order.
	sort.Slice(attached, func(i, j int) bool { return attached[i].name < attached[j].name })
	for _, d := range attached {
		prev := c.attachedRoot(d.name)
		att := c.attachment(d.name)
		if prev == nil || att == nil {
			continue
		}
		reuse, compactable := true, c.attachmentQuiet()
		if att.svc != nil {
			// A service attachment's commit runs through its inner handle: its reader registry (which
			// counts other processes' pins when it owns the file) gates reuse and compaction.
			inner := att.svc.core
			compactable = inner.canCompactCommitted()
			oldest := inner.oldestLiveVersion(prev.txid + 1)
			inner.storage.mu.Lock()
			reuse = oldest >= inner.storage.freeGenTxid
			inner.storage.mu.Unlock()
			if r := inner.writerRole; r != nil && r.client != nil {
				reuse, compactable = r.client.reuseGrant, false
			}
		}
		budget := &budgetCtx{name: d.name, prev: prev, canCompact: compactable, stagesRows: d.snap.stagedBytes() != 0}
		if err := att.storage.precheckBudget(d.snap, reuse, budget); err != nil {
			return err
		}
	}
	if main == nil {
		return nil
	}
	oldest := c.oldestLiveVersion(mainTxid)
	c.storage.mu.Lock()
	canReuse := oldest >= c.storage.freeGenTxid
	c.storage.mu.Unlock()
	budget := &budgetCtx{
		name: "main", prev: c.roots.Load().committed, canCompact: canCompact, stagesRows: mainStagesRows,
		oldest: oldest, oldestKnown: true,
	}
	return c.storage.precheckBudget(main, canReuse, budget)
}

// readOnlyMode reports whether this core is a read-only file-backed database (a write is 25006).
// In-memory cores are always writable.
func (c *sharedCore) readOnlyMode() bool { return c.storage.readOnly }

// pageSize is the page size minted sessions serialize/split at: the store's page size, fixed at
// creation. A session's stores must split at that page size so they match the physical pages
// persist writes — and so every core builds byte-identical databases (CLAUDE.md §8).
func (c *sharedCore) pageSize() uint32 { return c.storage.pageSize }

// pageCount is the page high-water of the backing store (file- or memory-backed).
func (c *sharedCore) pageCount() uint32 {
	c.storage.mu.Lock()
	defer c.storage.mu.Unlock()
	return c.storage.pageCount
}

// path is the backing file path for a file-backed core; "" in-memory.
func (c *sharedCore) path() string { return c.storage.path }

// sharedCoreFromEngine lifts a freshly opened/created/loaded *engine (file.go / loadEngine) into a
// shared core: its committed snapshot becomes the published roots and its storage identity (page
// size / pager / page accounting) becomes the storage. Since B3 every such engine carries a paging
// context — a file's fileBlockStore or an in-memory memoryBlockStore — so this is the one
// constructor for both hosts. The committed snapshot's stores already carry the shared paging, so
// every pinned snapshot faults clean pages through the one pool (pager.md).
func sharedCoreFromEngine(e *engine) *sharedCore { return sharedCoreFromEngineCoordinated(e, nil) }

func sharedCoreFromEngineCoordinated(e *engine, coordinator *fileCoordinator) *sharedCore {
	if e.paging == nil {
		panic("every engine lifted into a shared core carries a paging context (B3)")
	}
	// The opened engine's work_mem is the handle's default (OpenOptions.WorkMem, applied by
	// applyOpenWorkMem); every session minted from the handle starts from it (api.md §2.1).
	c := &sharedCore{live: make(map[uint64]int), coordinator: coordinator, env: e.session.env, workMem: e.session.workMem}
	c.waiterDelayNanos.Store(int64(waiterDelay))
	c.roots.Store(&roots{committed: e.committed})
	c.storage = &storage{
		pageSize:  e.pageSize,
		pageCount: e.pageCount,
		freePages: e.freePages,
		freeChain: e.freeChain,
		paging:    e.paging,
		readOnly:  e.readOnly,
		path:      e.path,
		spill:     e.spill,
		// v25: the main domain (file or in-memory) reclaims within-session — the open path reads the
		// persisted free-list and no longer reconstructs it, so mid-session orphans must be returned at
		// each commit or they would leak permanently (format.md *Reclamation*).
		reclaimWithinSession: true,
		liveAtCompaction:     e.liveAtCompaction,
		freeGenTxid:          e.freeGenTxid, // the loaded free-list is "as of" the committed version (§8 reuse gate)
		incr:                 e.incr,
		live:                 e.live,
	}
	return c
}

// Database is a handle to an open database, returned by [Create], [CreateMemory], [Open], [OpenRemote], and
// [Deserialize]. It is safe for concurrent use by multiple goroutines. Close it when done.
//
// The methods that run SQL directly on a Database (Exec, Query, QueryRow, ExecuteScript, and the
// Prepared variants) each use a new autocommit session that is discarded afterwards: committed
// data persists, but session state such as bindings, the time zone, or privileges does not
// carry over to the next call. Use [Database.Session] for a session whose state lasts, and
// [Database.Begin] for a transaction. A Session is for one goroutine at a time; give each
// goroutine its own.
type Database struct {
	core *sharedCore
}

// AttachSource is the database that [Database.Attach] attaches: a new, empty in-memory database
// ([AttachMemory]) or an existing database file ([AttachFile]).
type AttachSource struct {
	file            bool   // false = in-memory (Slice 1b); true = file-backed (Slice 2)
	path            string // the file path, when file is true
	locking         Locking
	fileLockTimeout *time.Duration
	maxStorageBytes int64 // the attachment's committed-storage limit (memory.md §8.1); <= 0 is unlimited
	// credential unlocks an encrypted file attachment (spec/design/encryption.md §5).
	credential *Credential
}

// AttachFileOptions controls how an attached file coordinates with other processes that open
// it. An attached file coordinates on its own, independent of the attaching handle.
type AttachFileOptions struct {
	// Locking selects how the file coordinates with other processes; LockingAuto by default.
	Locking Locking
	// FileLockTimeout is how long Attach waits for another process that holds the file. nil
	// selects the default, five seconds; a pointer to zero tries once without waiting. A negative
	// value fails with SQLSTATE 22023 before the file is opened.
	FileLockTimeout *time.Duration
}

// AttachMemory returns a source for a new, empty in-memory database. Its contents are lost when
// it is detached or the handle closes.
func AttachMemory() AttachSource { return AttachSource{} }

// AttachFile returns a source for the existing database file at path. The file keeps its own
// page size. The zero AttachFileOptions selects the defaults.
func AttachFile(path string, opts AttachFileOptions) AttachSource {
	return AttachSource{file: true, path: path, locking: opts.Locking, fileLockTimeout: opts.FileLockTimeout}
}

// WithMaxStorageBytes returns a copy of the source with the attachment's committed-storage limit
// set to bytes: a commit that would grow the attached database past it fails with SQLSTATE 54P06.
// An in-memory attachment counts its highest page count times its page size, a file attachment
// its live pages times its page size. 0 selects the default, no limit; Unlimited also sets none;
// any other negative value makes Attach fail with SQLSTATE 22023.
func (s AttachSource) WithMaxStorageBytes(bytes int64) AttachSource {
	s.maxStorageBytes = bytes
	return s
}

// WithCredential returns a copy of the source that unlocks an encrypted file with credential.
// Attach then fails with SQLSTATE 28P02 if the file is encrypted and credential is nil, 28P01 if
// credential does not match, 28P03 if the file is not encrypted, and 55000 for an in-memory
// source. Attaching an encrypted file also needs a handle that encrypts its scratch files (55000
// otherwise): open or create the handle with ScratchEncryptionOn, or encrypt its main database.
func (s AttachSource) WithCredential(credential *Credential) AttachSource {
	s.credential = credential
	return s
}

// errCredentialWithoutFile is the 55000 for a credential on an in-memory database: nothing is at rest
// (encryption.md §5).
func errCredentialWithoutFile() error {
	return newError(ObjectNotInPrerequisiteState, "an in-memory database cannot be encrypted")
}

// errNotEncrypted is the 28P03 for a credential operation on a plaintext file (encryption.md §5).
func errNotEncrypted() error {
	return newError(CredentialNotApplicable, "the database is not encrypted")
}

// MemoryOptions are the settings for [CreateMemory]: exactly the settings an in-memory database
// uses. The zero value selects every default.
type MemoryOptions struct {
	// PageSize is the page size in bytes, a power of two from 256 to 65536; another value fails
	// with SQLSTATE 0A000. 0 selects DefaultPageSize. It determines the bytes of the serialized
	// database.
	PageSize uint32
	// Environment supplies the loaded Unicode and time-zone data, the host functions, and the
	// random and clock sources. Every session, attachment, and temporary table of the handle
	// shares it. nil uses a fresh, empty Environment.
	Environment *Environment
	// MaxStorageBytes limits the database's committed storage, counted as its highest page count
	// times the page size: a commit that would grow it past the limit fails with SQLSTATE 54P06.
	// 0 selects the default, no limit; Unlimited also sets none; any other negative value fails
	// with 22023. Database.SetMaxStorageBytes changes it later.
	MaxStorageBytes int64
}

// CreateMemory creates a new, empty in-memory database that never touches the filesystem; its
// contents are lost when it is closed. Invalid options fail before anything is built: a bad
// PageSize with SQLSTATE 0A000, a bad MaxStorageBytes with 22023. The caller must Close the
// returned Database.
func CreateMemory(opts MemoryOptions) (*Database, error) {
	var err error
	if opts.MaxStorageBytes, err = hostLimit("MaxStorageBytes", opts.MaxStorageBytes, 0, 0); err != nil {
		return nil, err
	}
	pageSize := opts.PageSize
	if pageSize == 0 {
		pageSize = DefaultPageSize
	}
	if err := checkPageSize(int(pageSize), false); err != nil {
		return nil, err
	}
	env := opts.Environment
	if env == nil {
		env = NewEnvironment()
	}
	db := newInMemoryWithPageSize(pageSize, env)
	db.core.storage.budget.limit = opts.MaxStorageBytes
	return db, nil
}

// CreateOptions are the settings for [Create]: the create-time settings recorded in the new file,
// and the open settings of the returned handle. The zero value selects every default.
type CreateOptions struct {
	// PageSize is the page size in bytes, a power of two from 256 to 65536; another value fails
	// with SQLSTATE 0A000. 0 selects DefaultPageSize. It is fixed for the life of the file.
	PageSize uint32
	// KDF holds the Argon2id parameters that stretch a passphrase Open.Credential; they are
	// recorded in the file. The zero value selects DefaultArgon2Params. It is ignored for a key
	// credential or a plaintext file.
	KDF Argon2Params
	// Open configures the returned handle exactly as the same OpenOptions would configure a handle
	// from [Open]: cache budget, work memory, durability, locking, owner settings, Environment,
	// storage limit, and scratch encryption. A non-nil Open.Credential creates an encrypted file
	// that only that credential unlocks; it needs a PageSize of at least 1024 (SQLSTATE 0A000
	// otherwise). Open.ReadOnly contradicts creating a file and fails with SQLSTATE 22023.
	Open OpenOptions
}

// Create creates a new database file at path and returns its handle. An empty path fails with
// SQLSTATE 22023 (use [CreateMemory] for an in-memory database), and a file that already exists
// with 58P02. Invalid options fail before anything is created. The caller must Close the returned
// Database.
func Create(path string, opts CreateOptions) (*Database, error) {
	if path == "" {
		return nil, newError(InvalidParameterValue, "database path must not be empty")
	}
	o := opts.Open
	if err := o.validateDurations(); err != nil {
		return nil, err
	}
	if err := o.normalizeLimits(); err != nil {
		return nil, err
	}
	if o.ReadOnly {
		return nil, newError(InvalidParameterValue, "a database cannot be created read-only")
	}
	pageSize := opts.PageSize
	if pageSize == 0 {
		pageSize = DefaultPageSize
	}
	if err := checkPageSize(int(pageSize), false); err != nil {
		return nil, err
	}
	if o.Environment == nil {
		o.Environment = NewEnvironment()
	}
	env := o.Environment
	coordinator, real, err := prepareCreateCoordinator(path, o.Locking, durationMillisPtr(o.FileLockTimeout))
	if err != nil {
		return nil, err
	}
	e, err := create(real, databaseOptions{PageSize: pageSize, noSync: o.SkipFsync, env: env, credential: o.Credential, kdf: opts.KDF, cacheBytes: o.CacheBytes})
	if err != nil {
		if coordinator != nil {
			coordinator.close()
		}
		return nil, err
	}
	if o.ScratchEncryption == ScratchEncryptionOn {
		e.spill = sealScratch(e.spill, true, env)
	}
	applyOpenWorkMem(e, o.WorkMem)
	if coordinator != nil && coordinator.lease() == leaseServiceOwner {
		// A creator that later yields reconnects as a page client with these settings, the
		// credential included.
		o.Locking = LockingAuto
		return startServiceOwner(e, coordinator, newServiceHandoff(osLocks, real, o))
	}
	c := sharedCoreFromEngineCoordinated(e, coordinator)
	c.storage.budget.limit = o.MaxStorageBytes
	c.storage.setSynchronous(o.Synchronous == SynchronousOff, flushIntervalMs(o.FlushInterval), c.env)
	return databaseOver(c), nil
}

// newInMemoryWithPageSize builds a fresh, empty in-memory database that serializes/splits at
// pageSize (unexported — CreateMemory and the test helpers are its callers). The page-backed
// B-tree's fan-out tracks the page size (spec/fileformat/format.md), so an in-memory tree must be
// built at the size it will serialize to; that is why PageSize is a MemoryOptions field.
//
// B3 (bplus-reshape.md): an in-memory database is a memoryBlockStore seeded with the empty
// from-scratch image, read/written through the same pager + Packed path as a file. txid 0 is the
// pre-first-commit version (the same committed version an in-memory core always started at); the
// first commit publishes txid 1 into the alternate meta slot. env is the handle's Environment.
func newInMemoryWithPageSize(pageSize uint32, env *Environment) *Database {
	image, err := newSnapshot(env).ToImage(pageSize, 0)
	if err != nil {
		panic("an empty in-memory image always serializes: " + err.Error())
	}
	e, err := loadEngine(image, env)
	if err != nil {
		panic("an empty in-memory image always loads: " + err.Error())
	}
	return databaseOver(sharedCoreFromEngine(e))
}

// Open opens the existing database file at path. The zero OpenOptions selects the defaults. A
// missing file fails with SQLSTATE 58P01 (use [Create] to make a new database), a damaged file
// with XX001, and invalid options with 22023. A process may hold only one handle per file:
// opening a file that is already open in this process fails with SQLSTATE 55006, so share the
// one Database instead. The caller must Close the returned Database.
func Open(path string, opts OpenOptions) (*Database, error) {
	if err := opts.validateDurations(); err != nil {
		return nil, err
	}
	if err := opts.normalizeLimits(); err != nil {
		return nil, err
	}
	mode, err := resolvedLocking(opts.Locking)
	if err != nil {
		return nil, err
	}
	if mode == LockingAuto {
		return openServiceDatabase(path, opts)
	}
	coordinator, real, err := prepareOpenCoordinator(path, mode, durationMillisPtr(opts.FileLockTimeout), nil)
	if err != nil {
		return nil, err
	}
	opts.Locking = LockingNone
	e, err := openWithOptions(real, opts)
	if err != nil {
		if coordinator != nil {
			coordinator.close()
		}
		return nil, err
	}
	c := sharedCoreFromEngineCoordinated(e, coordinator)
	c.storage.budget.limit = opts.MaxStorageBytes
	c.storage.setSynchronous(opts.Synchronous == SynchronousOff, flushIntervalMs(opts.FlushInterval), c.env)
	return databaseOver(c), nil
}

// newSession is a default session state for this handle: newSession over its Environment, with
// the handle's work_mem.
func (c *sharedCore) newSession() sessionState {
	s := newSession(c.env)
	s.workMem = c.workMem
	return s
}

// databaseOver wraps a shared core as the host handle.
func databaseOver(c *sharedCore) *Database {
	return &Database{core: c}
}

// Environment returns the handle's Environment, which every session, attachment, and temporary
// table of the database uses.
func (db *Database) Environment() *Environment { return db.core.env }

// LoadedCollations returns the collations loaded into the handle's Environment, sorted by name.
// The built-in C collation is not listed.
func (db *Database) LoadedCollations() []CollationInfo { return db.core.env.LoadedCollations() }

// LoadedTimeZones returns the time zones loaded into the handle's Environment, sorted by name.
// UTC and fixed offsets are built in and not listed.
func (db *Database) LoadedTimeZones() []TimeZoneInfo { return db.core.env.LoadedTimeZones() }

// Version returns the database's current committed version, a counter that increases by one
// with every commit.
func (db *Database) Version() uint64 { return db.core.roots.Load().committed.txid }

// oldestLiveTxid is the oldest still-live snapshot version (transactions.md §8) — the Phase-6
// reclamation watermark. With live readers it is the minimum version any of them pinned; with none
// it is the committed version (nothing older is reachable). The map scan is order-independent (a
// minimum), so no hash-map iteration order leaks (CLAUDE.md §8).
func (db *Database) oldestLiveTxid() uint64 {
	oldest := db.core.roots.Load().committed.txid
	db.core.liveMu.Lock()
	defer db.core.liveMu.Unlock()
	for v := range db.core.live {
		if v < oldest {
			oldest = v
		}
	}
	return oldest
}

// setMaxStorageBytesRaw sets the committed-storage limit of database name — `main` or an attachment — in
// bytes (spec/design/memory.md §8.1); zero or negative is unlimited. Shared by every session on the
// handle and checked at each later commit: an in-memory database's page high-water (§8.2), a
// file-backed database's live pages (§8.7). A name that is not attached is 42704.
func (db *Database) setMaxStorageBytesRaw(name string, bytes int64) error {
	st, err := db.core.withStorage(name)
	if err != nil {
		return err
	}
	st.mu.Lock()
	st.budget.limit = bytes
	st.mu.Unlock()
	return nil
}

// StorageBytes returns the committed storage of database name ("main" or an attachment) in
// bytes: the measure that MaxStorageBytes limits. An in-memory database counts its highest page
// count times its page size, a file its live pages times its page size. It is not the process's
// memory use or the file's length. A name that is not attached fails with SQLSTATE 42704.
func (db *Database) StorageBytes(name string) (int64, error) {
	st, err := db.core.withStorage(name)
	if err != nil {
		return 0, err
	}
	return st.storageBytes(), nil
}

// AttachOptions are the settings for [Database.Attach].
type AttachOptions struct {
	// ReadOnly makes every write to the attached database fail with SQLSTATE 25006. A read-only
	// attached file is opened without write access.
	ReadOnly bool
}

// Attach makes source available to SQL as database name, so statements can refer to its tables
// as name.table. Attaching is possible only through this method, never from SQL. name must not
// be empty, "main", "temp", or an existing attachment (SQLSTATE 42710). Attaching a file can fail
// as Open does (58P01, XX001, …). ctx is checked before Attach starts and while it waits for
// another process that holds the file; a canceled wait fails with SQLSTATE 57014. Call
// [Database.Detach] to remove the attachment; closing the Database also closes it.
func (db *Database) Attach(ctx context.Context, name string, source AttachSource, opts AttachOptions) error {
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	return contextError(ctx, db.attach(name, source, opts.ReadOnly, done))
}

// attach is Attach after its entry check; done abandons the file-lock wait.
func (db *Database) attach(name string, source AttachSource, readOnly bool, done <-chan struct{}) error {
	limit, err := hostLimit("MaxStorageBytes", source.maxStorageBytes, 0, 0)
	if err != nil {
		return err
	}
	source.maxStorageBytes = limit
	if source.fileLockTimeout != nil {
		if err := validateDuration("FileLockTimeout", *source.fileLockTimeout); err != nil {
			return err
		}
	}
	lname := name
	if lname == "" {
		return newError(DuplicateObject, "attachment name must not be empty")
	}
	// Open a file source BEFORE taking the writer gate (an open may block on I/O and can fail): a
	// standalone engine over the file, whose committed snapshot + storage identity become the attachment.
	var st *storage
	var root *snapshot
	var coordinator *fileCoordinator
	var svc *Database
	var svcPath string
	if !source.file && source.credential != nil {
		return errCredentialWithoutFile()
	}
	locking := LockingNone
	if source.file {
		var err error
		if locking, err = resolvedLocking(source.locking); err != nil {
			return err
		}
	}
	if source.file && locking == LockingAuto {
		// Under the page service the attachment is owner or page client of its file, elected as an open
		// is (page-service.md §5.5).
		var err error
		svc, svcPath, err = db.core.openServiceAttachment(name, source.path, source, readOnly, done)
		if err != nil {
			return err
		}
		// An encrypted attachment may not join a handle that spills to plaintext scratch files
		// (spec/design/encryption.md §6).
		if inner := svc.core.storage; inner.paging != nil && inner.paging.codec() != nil && db.core.spillsPlaintext() {
			_ = svc.Close()
			return newError(ObjectNotInPrerequisiteState, "an encrypted database cannot be attached to a handle whose scratch files are not encrypted")
		}
		st = svc.core.storage
		root = svc.core.roots.Load().committed
	} else if source.file {
		var real string
		var err error
		coordinator, real, err = prepareOpenCoordinator(source.path, locking, durationMillisPtr(source.fileLockTimeout), done)
		if err != nil {
			return err
		}
		// Through main's file host (filehost.go), so the simulated filesystem serves attachments too.
		e, err := openVia(db.core.storage.fileHost(), real, OpenOptions{ReadOnly: readOnly, Locking: LockingNone, Environment: db.core.env, Credential: source.credential})
		if err != nil {
			if coordinator != nil {
				coordinator.close()
			}
			return err
		}
		// An encrypted attachment may not join a handle that spills to plaintext scratch files
		// (spec/design/encryption.md §6).
		if e.encrypted() && db.core.spillsPlaintext() {
			_ = e.Close()
			if coordinator != nil {
				coordinator.close()
			}
			return newError(ObjectNotInPrerequisiteState, "an encrypted database cannot be attached to a handle whose scratch files are not encrypted")
		}
		st = &storage{
			pageSize:  e.pageSize,
			pageCount: e.pageCount,
			freePages: e.freePages,
			freeChain: e.freeChain,
			paging:    e.paging,
			readOnly:  e.readOnly,
			path:      e.path,
			spill:     e.spill,
			files:     db.core.storage.files,
			// v25: a file attachment persists + reclaims like the main file domain.
			reclaimWithinSession: true,
			liveAtCompaction:     e.liveAtCompaction,
			freeGenTxid:          e.freeGenTxid,
			incr:                 e.incr,
			budget:               storageBudget{limit: source.maxStorageBytes},
			live:                 e.live,
			// A file attachment follows the handle's synchronous setting (validated-cow.md §4).
			relaxed:     db.core.storage.relaxed,
			inlineFlush: db.core.storage.inlineFlush,
			deadline:    db.core.storage.deadline.settings(),
		}
		root = e.committed // its stores fault through st.paging; loadEnginePaged bound storePaging too
	}
	c := db.core
	// release closes the just-opened file when the attach fails.
	release := func() {
		switch {
		case svc != nil:
			_ = svc.Close()
		case st != nil:
			_ = st.close()
		}
		if coordinator != nil {
			coordinator.close()
		}
	}
	if err := c.tryAcquireWriterLocal(`cannot attach database "` + name + `" while a write transaction is open`); err != nil {
		release()
		return err
	}
	c.attachmentsMu.Lock()
	if lname == "main" || lname == "temp" || c.attachments[lname] != nil {
		c.attachmentsMu.Unlock()
		c.releaseWriter()
		release() // the name is taken
		return newError(DuplicateObject, `database "`+name+`" already exists`)
	}
	defer c.releaseWriter()
	if st == nil {
		// A fresh in-memory attachment: an empty root whose NEW stores attach to its own paging (the same
		// seam session-local temp uses — a snapshot's storePaging is "the paging new stores bind to").
		st = newAttachedStorage(c.pageSize())
		st.budget.limit = source.maxStorageBytes
		empty := newSnapshot(c.env)
		empty.storePaging = st.paging
		root = empty
	}
	mode := attachReadWrite
	if readOnly {
		mode = attachReadOnly
	}
	if c.attachments == nil {
		c.attachments = make(map[string]*attachment)
	}
	c.attachments[lname] = &attachment{name: lname, mode: mode, storage: st, coordinator: coordinator, svc: svc, realPath: svcPath}
	c.attachmentCount.Add(1)
	if svc != nil {
		c.serviceAttachCount.Add(1)
	}
	c.attachmentsMu.Unlock()
	c.liveMu.Lock() // read and publish under the pin lock (§8): a page client adopts main under it too
	old := c.roots.Load()
	na := make(map[string]*snapshot, len(old.attached)+1)
	for k, v := range old.attached {
		na[k] = v
	}
	na[lname] = root
	c.notifier.attached(lname, root.txid)
	c.roots.Store(&roots{committed: old.committed, attached: na})
	c.liveMu.Unlock()
	return nil
}

// Detach removes the attached database name and releases its storage; an in-memory attachment's
// contents are discarded. It never waits: it fails with SQLSTATE 55006 while a write transaction
// is open or any session holds an open transaction or unfinished result, and with 42704 when no
// database of that name is attached ("main" and "temp" cannot be detached).
func (db *Database) Detach(name string) error {
	lname := name
	c := db.core
	if err := c.tryAcquireWriterLocal(`cannot detach database "` + name + `" while a write transaction is open`); err != nil {
		return err
	}
	c.attachmentsMu.Lock()
	if lname == "main" || lname == "temp" || c.attachments[lname] == nil {
		c.attachmentsMu.Unlock()
		c.releaseWriter()
		return newError(UndefinedObject, `database "`+name+`" is not attached`)
	}
	c.liveMu.Lock()
	inUse := len(c.live) > 0
	c.liveMu.Unlock()
	if inUse {
		c.attachmentsMu.Unlock()
		c.releaseWriter()
		return newError(ObjectInUse, `cannot detach database "`+name+`" while it is in use`)
	}
	att := c.attachments[lname]
	delete(c.attachments, lname)
	c.attachmentCount.Add(-1)
	if att.svc != nil {
		c.serviceAttachCount.Add(-1)
		// Keep the plan-cache epoch monotone: planEpochNow no longer sums this inner handle's epoch.
		c.planEpoch.Add(att.svc.core.planEpoch.Load() + 1)
	}
	c.attachmentsMu.Unlock()
	c.liveMu.Lock() // read and publish under the pin lock (§8): a page client adopts main under it too
	old := c.roots.Load()
	na := make(map[string]*snapshot, len(old.attached))
	for k, v := range old.attached {
		if k != lname {
			na[k] = v
		}
	}
	c.roots.Store(&roots{committed: old.committed, attached: na})
	c.notifier.detached(lname)
	c.liveMu.Unlock()
	c.releaseWriter()
	if att.svc != nil {
		// Close the inner handle: an owner drains its clients and hands ownership on; a client closes
		// its connection (README.md §6.5).
		return att.svc.Close()
	}
	// Release a file attachment's OS handle once it is unpublished and unreferenced (a no-op for an
	// in-memory attachment). No live reader can still fault it — detach-in-use was rejected above.
	err := att.storage.close()
	if att.coordinator != nil {
		att.coordinator.close()
	}
	return err
}

// Compact reclaims the unused space of database name ("main" or an attachment) by rewriting it
// from its committed state and replacing its storage atomically (a file through a temporary file
// and a rename). Data, query results, and costs are unchanged. ctx is checked before
// Compact starts. It never waits: it fails with SQLSTATE 55006 while a write transaction or any
// reader is open on this handle or another process has the file open, 25006 for a read-only
// database, and 42704 for a name that is not attached. Compact is not reachable from SQL and is
// not charged to any cost limit.
func (db *Database) Compact(ctx context.Context, name string) error {
	if err := doneErr(contextDone(ctx)); err != nil {
		return contextError(ctx, err)
	}
	return db.compact(name, name, nil)
}

// rekeyTarget is what Rekey rewrites a database under: the new codec, or nil for plaintext.
type rekeyTarget struct {
	codec *pageCodec
}

// Rekey rewrites the database file name ("main" or a file attachment) under a new encryption
// key. With a non-nil cred the result is encrypted for cred, which rotates the key of an
// encrypted file or encrypts a plaintext one; with a nil cred the result is plaintext. kdf holds
// the Argon2id parameters for a passphrase cred; the zero value selects the defaults. When Rekey
// returns, only cred unlocks the file. Copies of the file made earlier still open with their old
// credential.
//
// Rekey replaces the file as [Database.Compact] does and has the same limits: it never waits, and
// fails with SQLSTATE 55006 while a reader or write transaction is open or another process holds
// the file. ctx is checked before Rekey starts and again after the passphrase is stretched. A
// row or index key that does not fit the new page layout (an encrypted page holds 40 bytes less)
// or a result over the storage limit (54P06) fails before the file is replaced, leaving it
// untouched. Other errors: 42704 for a name that is not attached, 25006 for a read-only
// database, 55000 for an in-memory database or when encrypting through a handle whose scratch
// files are not encrypted, 0A000 when encrypting a page size below 1024, and 22023 for Argon2id
// parameters out of range.
//
// When the file is shared under LockingAuto, only the owning handle can rekey it, and only while
// no client has a transaction open. Each client then fails at its next transaction with
// SQLSTATE 28P04 (28P02 if the file was encrypted before) and must reopen the file.
func (db *Database) Rekey(ctx context.Context, name string, cred *Credential, kdf Argon2Params) error {
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	c := db.core
	if name != "main" {
		att := c.attachment(name)
		if att == nil || name == "temp" {
			return newError(UndefinedObject, `database "`+name+`" is not attached`)
		}
	}
	st, err := c.withStorage(name)
	if err != nil {
		return err
	}
	st.mu.Lock()
	var source *pageCodec
	if st.paging != nil {
		source = st.paging.codec()
	}
	file, pageSize := st.path != "", st.pageSize
	st.mu.Unlock()
	if !file {
		return errCredentialWithoutFile()
	}
	var target *pageCodec
	if cred != nil {
		if int(pageSize) < minEncryptedPageSize {
			return newError(FeatureNotSupported, "an encrypted database needs a page size of at least 1024")
		}
		if c.spillsPlaintext() {
			return newError(ObjectNotInPrerequisiteState, "cannot encrypt a database through a handle whose scratch files are not encrypted")
		}
		// The new key block's data key, salt and nonce are the next draws of the database's key-entropy
		// stream (a new stream for a plaintext file); the KDF runs before any gate is taken
		// (encrypted.md §12).
		rng := c.env.keyStream()
		if source != nil {
			rng = source.rng
		}
		if target, err = createCodec(cred, kdf, rng); err != nil {
			return err
		}
	}
	// The key derivation can take a second; a cancel during it stops before the rewrite.
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	return db.compact(name, name, &rekeyTarget{codec: target})
}

// ChangeCredential changes the credential that unlocks the encrypted database file name ("main"
// or a file attachment) to cred. Only the small key block is rewritten, not the data, so it is
// quick apart from stretching a passphrase cred; kdf holds the Argon2id parameters for that, and
// the zero value selects the defaults. ctx is checked before ChangeCredential starts and again
// after the passphrase is stretched. When it returns, only cred unlocks the file. If it fails
// partway, the handle must be reopened, and exactly one of the previous and new credentials unlocks
// the file.
//
// It never waits: it fails with SQLSTATE 55006 while a write transaction is open, 42704 for a
// name that is not attached, 25006 for a read-only database, 55000 for an in-memory database or
// a handle that does not own a file shared under LockingAuto, 28P03 for a plaintext file, and
// 22023 for a nil cred or Argon2id parameters out of range. It is not reachable from SQL.
func (db *Database) ChangeCredential(ctx context.Context, name string, cred *Credential, kdf Argon2Params) error {
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	c := db.core
	var readOnly bool
	var service *Database
	if name == "main" {
		readOnly = c.readOnlyMode()
	} else {
		att := c.attachment(name)
		if att == nil || name == "temp" {
			return newError(UndefinedObject, `database "`+name+`" is not attached`)
		}
		service = att.svc
		readOnly = att.mode == attachReadOnly
	}
	if readOnly {
		return newError(ReadOnlySQLTransaction, `cannot change the credential of read-only database "`+name+`"`)
	}
	// A file attachment under the page service changes its credential through its own handle.
	if service != nil {
		return service.ChangeCredential(ctx, "main", cred, kdf)
	}
	st, err := c.withStorage(name)
	if err != nil {
		return err
	}
	var codec *pageCodec
	st.mu.Lock()
	if st.paging != nil {
		codec = st.paging.codec()
	}
	st.mu.Unlock()
	switch {
	case codec == nil && st.path == "":
		return errCredentialWithoutFile()
	case codec == nil:
		return errNotEncrypted()
	}
	// Only the owner of a database the page service shares writes its key block; a page client asks
	// the host to change it there (spec/fileformat/encrypted.md §14).
	if name == "main" && c.handoff != nil && c.pageOwner() == nil {
		return newError(ObjectNotInPrerequisiteState, "only the process that owns the database can change its credential")
	}
	if cred == nil {
		return newError(InvalidParameterValue, "an empty credential")
	}
	// Derive the new wrapping key first: Argon2id takes long enough that nobody should wait for it
	// behind the writer gate (encryption.md §5).
	block, err := codec.rewrap(cred, kdf)
	if err != nil {
		return err
	}
	if err := doneErr(done); err != nil {
		return contextError(ctx, err) // canceled during the key derivation: nothing written
	}
	if !c.writeMu.TryLock() {
		return newError(ObjectInUse, `cannot change the credential of database "`+name+`" while a write transaction is open`)
	}
	defer c.writeMu.Unlock()
	// Detach also takes the gate: the attachment must still be the one the block was derived for.
	if again, err := c.withStorage(name); err != nil {
		return err
	} else if again != st {
		return newError(UndefinedObject, `database "`+name+`" is not attached`)
	}
	return st.writeKeyBlock(block)
}

// compact compacts database lname of this handle, naming it name in errors (an inner handle of a
// service attachment compacts its main under the attachment's name). With rekey it rebuilds the
// database under rekey's codec instead (Rekey).
func (db *Database) compact(lname, name string, rekey *rekeyTarget) error {
	c := db.core
	var readOnly bool
	var service *attachment
	if lname == "main" {
		readOnly = c.readOnlyMode()
	} else {
		att := c.attachment(lname)
		if att == nil || lname == "temp" {
			return newError(UndefinedObject, `database "`+name+`" is not attached`)
		}
		readOnly = att.mode == attachReadOnly
		if att.svc != nil {
			service = att
		}
	}
	if readOnly {
		return newError(ReadOnlySQLTransaction, `cannot compact read-only database "`+name+`"`)
	}
	if service != nil {
		// A service attachment is compacted by its inner handle, under its own gate and watermark
		// (page-service.md §6): only its owner can, and only with no pin from any process.
		if !c.writeMu.TryLock() {
			return newError(ObjectInUse, `cannot compact database "`+name+`" while a write transaction is open`)
		}
		defer c.writeMu.Unlock()
		return service.svc.compact("main", name, rekey)
	}
	if c.pageClient() != nil && lname == "main" {
		// Compaction is an owner operation (page-service.md §6).
		return newError(ObjectInUse, `cannot compact database "`+name+`" while another process has it open`)
	}
	// Compaction never waits for the writer gate (api.md §2.6).
	if !c.writeMu.TryLock() {
		return newError(ObjectInUse, `cannot compact database "`+name+`" while a write transaction is open`)
	}
	defer c.writeMu.Unlock()
	if c.handoff != nil && lname == "main" {
		// The owner's gate is shared with client write transactions (page-service.md §6).
		o := c.pageOwner()
		if o == nil {
			return newError(ObjectInUse, `cannot compact database "`+name+`" while another process has it open`)
		}
		if !o.tryGate() {
			return newError(ObjectInUse, `cannot compact database "`+name+`" while a write transaction is open`)
		}
		defer o.releaseGate()
		if err := c.adoptForeign(o); err != nil {
			return err
		}
	}
	return c.compactLocked(lname, name, rekey)
}

// compactLocked compacts database lname (`main` or an attachment) under the writer gate the caller
// holds (spec/design/api.md §2.6): require presence-exclusive coordination and a drained reader
// watermark, then rewrite the storage at the next version and publish the reloaded root while still
// holding the watermark lock, so no reader pins in between.
func (c *sharedCore) compactLocked(lname, name string, rekey *rekeyTarget) error {
	main := lname == "main"
	st := c.storage
	coord := c.coordinator
	if !main {
		att := c.attachment(lname)
		if att == nil {
			return newError(UndefinedObject, `database "`+name+`" is not attached`)
		}
		st, coord = att.storage, att.coordinator
	}
	if coord != nil {
		if err := coord.checkPID(); err != nil {
			return err
		}
	}
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	if len(c.live) > 0 {
		return newError(ObjectInUse, `cannot compact database "`+name+`" while a reader is open`)
	}
	rt := c.roots.Load()
	prev := rt.committed
	if !main {
		prev = rt.attached[lname]
	}
	var compacted *snapshot
	var err error
	if rekey != nil {
		// A rebuild's scratch domain spills through the handle's scratch target (encryption.md §6).
		compacted, err = st.rekey(prev, prev.txid+1, rekey.codec, c.storage.spill, name)
	} else {
		compacted, err = st.compact(prev, prev.txid+1)
	}
	if err != nil {
		return err
	}
	// Compaction rewrites the file, not its contents: the hook is not told of it
	// (change-notifications.md §2.3).
	c.notifier.advanced(lname, compacted.txid)
	if main {
		c.roots.Store(&roots{committed: compacted, attached: rt.attached})
		if o := c.pageOwner(); o != nil {
			if err := o.compacted(compacted.txid); err != nil {
				return err
			}
		}
	} else {
		attached := make(map[string]*snapshot, len(rt.attached))
		for key, root := range rt.attached {
			attached[key] = root
		}
		attached[lname] = compacted
		c.roots.Store(&roots{committed: rt.committed, attached: attached})
	}
	c.planEpoch.Add(1)
	return nil
}

// committedEngine builds a transient read engine over the latest committed snapshot for catalog
// introspection (the shared-core analogue of Rust's Engine::from_snapshot). Not a session — it pins
// nothing and never writes.
func (db *Database) committedEngine() *engine {
	rt := db.core.roots.Load()
	return &engine{
		committed: rt.committed,
		pageSize:  db.core.pageSize(),
		session:   db.core.newSession(),
	}
}

// toImage serializes the whole committed state to a from-scratch on-disk image (the inverse of
// LoadEngine; spec/fileformat/format.md), used by the byte-level golden round-trip tests and by
// hosts snapshotting an in-memory database to bytes.
func (db *Database) toImage(pageSize uint32, txid uint64) ([]byte, error) {
	return db.core.roots.Load().committed.ToImage(pageSize, txid)
}

// txid is the latest committed transaction id (the on-disk meta txid); equal to Version.
func (db *Database) txid() uint64 { return db.core.roots.Load().committed.txid }

// PageSize returns the database's page size in bytes.
func (db *Database) PageSize() uint32 { return db.core.pageSize() }

// pageHighWater is the on-disk page high-water for a file-backed database; 0 in-memory.
func (db *Database) pageHighWater() uint32 { return db.core.pageCount() }

// Path returns the database file's path, or "" for an in-memory database. For a database
// opened with [OpenRemote] it returns the name given there.
func (db *Database) Path() string { return db.core.path() }

// setSpillDirForTest overrides the host scratch directory for per-core spill tests and the conformance
// harness's forced temp-spill mode (setSpillDirForTooling). Production file hosts install os.TempDir at
// open/create; keeping this a tooling hook keeps the configurable spill-target follow-on out of the
// embedding API. Sessions minted afterwards inherit it.
func (db *Database) setSpillDirForTest(dir string) {
	// A sealed scratch target stays sealed (spec/design/encryption.md §6).
	st := db.core.storage
	encrypt := (st.paging != nil && st.paging.codec() != nil) || (st.spill != nil && spillEncrypts(st.spill))
	st.spill = sealScratch(osSpillHost{dir: dir}, encrypt, db.core.env)
}

// setSpillDirForTooling gives db (and the sessions minted from it afterwards) a spill directory — the
// conformance harness's forced temp-spill mode runs in-memory databases, which otherwise have none
// (spec/design/temp-tables.md §6, spill.md §2). Conformance tooling, never a production setting.
func setSpillDirForTooling(db *Database, dir string) { db.setSpillDirForTest(dir) }

// ReadOnly reports whether the database was opened with OpenOptions.ReadOnly. In-memory
// databases are always writable.
func (db *Database) ReadOnly() bool { return db.core.readOnlyMode() }

// ReadSession opens a READ ONLY session over a consistent snapshot (spec/design/session.md §2.4,
// transactions.md §10). Pins the committed roots now (a lock-free Load) and registers the version in
// the live set; the session serves reads from that snapshot for its life — lock-free, never blocked
// by and never blocking a writer — and a write through it is 25006. The caller must Close it to
// deregister (advancing the watermark), idiomatically `defer s.Close()`. (The old SharedDB.Read().)
func (db *Database) readSession() *Session {
	rt, v, gen, atts := db.core.pinLatestAll() // atomic load+register (transactions.md §8): no load→register gap
	snap := rt.committed
	// Reads never mutate the snapshot (a write is rejected before dispatch), so the engine shares the
	// immutable pinned snapshot directly — no clone. The attached roots are pinned together (§5).
	engine := &engine{committed: snap, pageSize: db.core.pageSize(), path: db.core.storage.path, spill: db.core.storage.spill, session: db.core.newSession()}
	engine.core = db.core
	engine.attachedCommitted = rt.attached
	engine.readOnly = true // the executor rejects writes (25006) / poisons a read-only block
	refresh := db.core.hasSharedCoordinator()
	return &Session{core: db.core, engine: engine, access: accessReadOnly, pinned: true, pinVersion: v, pinGen: gen, pinAtts: atts, roleGen: gen, baseVersion: v, refreshOnNextRead: refresh, planEpoch: db.core.planEpochNow()}
}

// WriteSession opens a READ WRITE session with an eager open write block (spec/design/session.md
// §2.4 — the BEGIN READ WRITE eager-gate form, transactions.md §10). Blocks until no other writer is
// active (CLAUDE.md §3 — single writer), then captures the committed snapshot as a private working
// set. Statements run with full transaction semantics (read-your-writes, failed-block poisoning);
// Commit publishes the working set, Rollback / Close discards it and releases the gate. (The old
// SharedDB.Write().)
func (db *Database) writeSession() *Session {
	if db.core.readOnlyMode() {
		// A read-only file has no writer (api.md §2.1); a "write" session degrades to a pinned
		// read-only one — a write through it is 25006, mirroring PostgreSQL hot standby.
		return db.readSession()
	}
	if err := db.core.acquireWriter(0); err != nil {
		failed := db.readSession()
		failed.pendingErr = err
		return failed
	}
	rt := db.core.roots.Load()
	base := rt.committed
	// committed is the immutable base (the writer mutates only working, which beginTx clones off it).
	engine := &engine{committed: base, pageSize: db.core.pageSize(), path: db.core.storage.path, spill: db.core.storage.spill, session: db.core.newSession()}
	engine.core = db.core
	engine.attachedCommitted = db.core.writerView(rt)
	_, _ = engine.beginTx(true, true)
	return &Session{core: db.core, engine: engine, access: accessReadWrite, gateHeld: true, baseVersion: base.txid, roleGen: db.core.writerGen(), planEpoch: db.core.planEpochNow()}
}

// Session returns a new session configured by opts. A session keeps its state (bindings, time
// zone, privileges, limits, temporary tables, an open transaction) across calls, and sees the
// data every other session of the Database commits. Outside an explicit transaction each
// statement runs in its own transaction. A Session is for one goroutine at a time. Invalid
// options, such as an unknown TimeZone, a negative LockTimeout, or a limit that breaks the
// [Unlimited] rule, fail with SQLSTATE 22023. The caller must Close the session.
func (db *Database) Session(opts SessionOptions) (*Session, error) {
	state, err := newSessionWithOptions(opts, db.core.env)
	if err != nil {
		return nil, err
	}
	if opts.WorkMem == 0 {
		state.workMem = db.core.workMem
	}
	return db.sessionWithState(state), nil
}

// sessionWithState attaches already validated state to the shared database.
func (db *Database) sessionWithState(state sessionState) *Session {
	// A read-only file-backed core mints read-only sessions (a write is 25006); it pins the committed
	// version in the watermark like a read session (atomic load+register, §8). A writable core mints the
	// autocommit lazy-gate one — no persistent pin (each autocommit read pins per statement).
	if db.core.readOnlyMode() {
		rt, v, gen, atts := db.core.pinLatestAll()
		engine := &engine{committed: rt.committed, pageSize: db.core.pageSize(), path: db.core.storage.path, spill: db.core.storage.spill, session: state}
		engine.core = db.core
		engine.attachedCommitted = rt.attached
		engine.readOnly = true // the executor enforces read-only too (rejects BEGIN READ WRITE, poisons a read-only block)
		refresh := db.core.hasSharedCoordinator()
		return &Session{core: db.core, engine: engine, access: accessReadOnly, pinned: true, pinVersion: v, pinGen: gen, pinAtts: atts, roleGen: gen, baseVersion: v, refreshOnNextRead: refresh, planEpoch: db.core.planEpochNow()}
	}
	rt := db.core.roots.Load()
	snap := rt.committed
	engine := &engine{committed: snap, pageSize: db.core.pageSize(), path: db.core.storage.path, spill: db.core.storage.spill, session: state}
	engine.core = db.core
	engine.attachedCommitted = rt.attached
	return &Session{core: db.core, engine: engine, access: accessReadWrite, baseVersion: snap.txid, planEpoch: db.core.planEpochNow()}
}

// --- Bare convenience methods (CLAUDE.md §2 / spec/design/session.md §2.4): each mints a FRESH
// autocommit session, runs the statement, and discards it. Committed data persists through the shared
// core; session-local state (an open block, session bindings, currval, session-local temp tables)
// does NOT carry to the next call — for durable connection state mint an explicit Session. ---

// queryValues is the unexported raw (sql, []Value) -> *Rows seam the bare-handle ergonomic
// Query/Exec/QueryRow (ergonomic.go, spec/design/api.md §11) build on: it runs a statement on a fresh
// autocommit session. A streaming cursor owns its snapshot (streaming.md §5), so it stays valid after
// the transient session is closed; its watermark pin is held by the Rows (released on its Close), not
// by the session. Total: a non-query statement returns a no-column cursor carrying the command tag.
func (db *Database) queryValues(sql string, params []Value) (*Rows, error) {
	s := db.sessionWithState(db.core.newSession())
	defer s.Close()
	return s.queryValues(sql, params)
}

// ExecuteScript runs a script of semicolon-separated statements on a new session, discarding
// any rows; see [Session.ExecuteScript]. The whole script runs as one transaction: either every
// statement takes effect or none does.
func (db *Database) ExecuteScript(ctx context.Context, sql string) (ScriptSummary, error) {
	s := db.sessionWithState(db.core.newSession())
	defer s.Close()
	return s.ExecuteScript(ctx, sql)
}

// Begin starts a transaction on a new session that belongs to the transaction: Commit or
// Rollback ends both. The transaction must be ended; defer Rollback after a successful Begin.
// ctx bounds the wait for the writer slot of a read-write transaction; see [Session.Begin].
func (db *Database) Begin(ctx context.Context, opts TxOptions) (*Transaction, error) {
	s := db.sessionWithState(db.core.newSession())
	tx, err := s.Begin(ctx, opts)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	tx.owned = true
	return tx, nil
}

// BeginFunc runs fn in a transaction on a new session. The transaction commits when fn returns
// nil and rolls back when fn returns an error or panics; see Session.BeginFunc.
func (db *Database) BeginFunc(ctx context.Context, opts TxOptions, fn func(tx *Transaction) error) error {
	s := db.sessionWithState(db.core.newSession())
	defer s.Close()
	return s.BeginFunc(ctx, opts, fn)
}

// Prepare parses sql into a prepared statement that can be run many times, with
// QueryPrepared, ExecPrepared, or QueryRowPrepared on this Database or any of its sessions or
// transactions. The statement is not tied to a session. Syntax errors (SQLSTATE 42601, …) and
// SQL text longer than the default MaxSQLLength (54000) fail here.
func (db *Database) Prepare(sql string) (*PreparedStatement, error) {
	s := db.sessionWithState(db.core.newSession())
	defer s.Close()
	return s.Prepare(sql)
}

// UpgradeCollations records the loaded Unicode version for every collation whose stored version
// differs and returns how many it updated; see [Session.UpgradeCollations].
func (db *Database) UpgradeCollations(ctx context.Context) (int, error) {
	s := db.sessionWithState(db.core.newSession())
	defer s.Close()
	return s.UpgradeCollations(ctx)
}

// Close closes the database, its attached databases, and its file. It makes any SynchronousOff
// commits durable first. When the handle owns a file shared under LockingAuto, Close lets the
// clients' running transactions finish (up to ShutdownGrace) and hands the file on. Close does
// not wait for this handle's own transactions: while any session has a write transaction open
// it fails with SQLSTATE 55006 and closes nothing, so end the transaction and call Close again.
// Calling Close again after it succeeds does nothing and returns nil.
func (db *Database) Close() error {
	c := db.core
	if c.handoff != nil && c.handoff.closed.Load() {
		return nil
	}
	// Probe the gate before touching the service: a held gate is reported without any partial close, so
	// the host can end the transaction and Close again.
	if !c.writeMu.TryLock() {
		return newError(ObjectInUse, "cannot close the database while a write transaction is open")
	}
	c.writeMu.Unlock()
	if c.handoff != nil {
		// A serving owner drains its clients and stops serving while presence EX is still held; a client
		// closes its connection (page-service.md §4.1; README.md §6.5).
		c.closeService()
	}
	c.writeMu.Lock()
	var closeErr error
	if st := c.storage; st.paging != nil {
		closeErr = st.close()
		st.paging = nil
	}
	// A service role may have left no file to close; the idle flusher stops either way.
	c.storage.mu.Lock()
	c.storage.stopIdleFlush()
	c.storage.mu.Unlock()
	// Release any still-attached file databases (an in-memory attachment's close is a no-op), so the
	// host need not detach before Close (attached-databases.md §4). In name order: a relaxed
	// attachment's close flushes its batch (validated-cow.md §4), so the order is the order of I/O.
	c.attachmentsMu.Lock()
	coordinators := make([]*fileCoordinator, 0, len(c.attachments))
	var inners []*Database
	names := make([]string, 0, len(c.attachments))
	for name := range c.attachments {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		att := c.attachments[name]
		if att.svc != nil {
			inners = append(inners, att.svc)
			continue
		}
		if err := att.storage.close(); err != nil && closeErr == nil {
			closeErr = err
		}
		if att.coordinator != nil {
			coordinators = append(coordinators, att.coordinator)
		}
	}
	c.attachments = nil
	c.attachmentCount.Store(0)
	c.serviceAttachCount.Store(0)
	c.attachmentsMu.Unlock()
	c.writeMu.Unlock()
	for _, coordinator := range coordinators {
		coordinator.close()
	}
	// In real-path order, so the frames a close sends are the same in every core.
	sort.Slice(inners, func(i, j int) bool { return inners[i].core.handoff.path < inners[j].core.handoff.path })
	for _, inner := range inners {
		if err := inner.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if c.coordinator != nil {
		c.coordinator.close()
		c.coordinator = nil
	}
	return closeErr
}

// accessMode is the access mode a Session was minted with (spec/design/session.md §2.4/§5.1).
// Distinct from the privilege envelope (§5.3): accessReadOnly is the coarse snapshot read-only mode
// (a write is 25006), the analogue of the old ReadHandle.
type accessMode int

const (
	accessReadWrite accessMode = iota
	accessReadOnly
)

// Session is a connection-like handle to a [Database], created with [Database.Session]. It keeps
// state across calls: session bindings, the time zone, privileges, limits, temporary tables,
// and an open transaction. A Session is not safe for concurrent use; give each goroutine its own.
// Close it when done.
type Session struct {
	core *sharedCore
	// engine is a private executor handle; engine.session is this session's envelope (sessionState).
	engine *engine
	access accessMode
	// gateHeld is whether this session currently holds the single-writer gate.
	gateHeld bool
	// commitWaits is what the commit just published waits for once the writer gate is released: each
	// changed database and the txid the commit gave it (a CommitLocal session only).
	commitWaits []commitWait
	// pinned is whether a watermark pin is registered (a read session, or an open READ ONLY block);
	// pinVersion is the version it registered. Deregistered on Close/end.
	pinned     bool
	pinVersion uint64
	// pinAtts are the pins on file attachments under the page service taken with that pin
	// (pageservice_attach.go), released with it.
	pinAtts []attachPin
	// baseVersion is the committed version the current working set / pin is based on; the published
	// version is baseVersion+1 (the monotonic commit counter, transactions.md §8).
	baseVersion       uint64
	pendingErr        error
	refreshOnNextRead bool
	planEpoch         uint64
	// pinGen is the role generation pinVersion was registered under; roleGen is the page-service role
	// generation the session's open transaction or pinned snapshot began under (README.md §6.5).
	pinGen  uint64
	roleGen uint64
}

// commitWait is one database a CommitLocal commit waits for, and the txid the commit gave it.
type commitWait struct {
	database string
	txid     uint64
}

// queryValues is the unexported raw (sql, []Value) -> *Rows seam this session's ergonomic
// Query/Exec/QueryRow (ergonomic.go, api.md §11) build on. Total: a non-query statement
// (CREATE/INSERT/…) returns a cursor with no output columns carrying the command tag
// (RowsAffected/Cost) — Exec is just this drained-and-discarded.
func (s *Session) queryValues(sql string, params []Value) (*Rows, error) {
	if s.pendingErr != nil {
		return nil, s.pendingErr
	}
	stmt, err := s.engine.parse(sql)
	if err != nil {
		// A parse error (42601 / the 54000 input-size limit) is a statement error: inside an open block it
		// aborts the block like an execution error (transactions.md §6 — PostgreSQL aborts on ANY error).
		s.engine.failOpenBlock()
		return nil, err
	}
	return s.queryStmt(stmt, params, nil, nil) // one-shot: no cross-call plan cache (still plans once)
}

// queryStmt routes an already-parsed query AST through the session's lazy lanes — the autocommit
// re-pin, the plan-once scan (streaming/buffered) then deferred cursors, and the reader-liveness
// watermark pin — falling back to the materialized dispatch for a shape no lazy lane covers (a write,
// a data-modifying WITH). Shared by Query (parse-then-route, sc nil) and a prepared query
// (the *Prepared methods pass the statement's stmtCache), so a prepared query streams and pins its
// snapshot exactly like an ad-hoc one but reuses its cached plan across executes.
func (s *Session) queryStmt(stmt statement, params []Value, sc *stmtCache, ic *insertStmtCache) (rows *Rows, err error) {
	rows, err = s.queryStmtRouted(stmt, params, sc, ic)
	// The statement's begin may have observed other processes' commits (change-notifications.md
	// §2.2), and an autocommit write queued its own. A hook that panics does not leak the cursor's pin.
	delivered := false
	defer func() {
		if !delivered && rows != nil {
			_ = rows.Close()
		}
	}()
	s.deliverCommitEvents()
	delivered = true
	return rows, err
}

// queryStmtRouted is queryStmt's routing, before it delivers queued commit events.
func (s *Session) queryStmtRouted(stmt statement, params []Value, sc *stmtCache, ic *insertStmtCache) (*Rows, error) {
	if s.pendingErr != nil {
		return nil, s.pendingErr
	}
	if stmt.Rollback == nil {
		if err := s.staleRole(); err != nil {
			return nil, err
		}
	}
	if s.access == accessReadOnly && s.engine.session.tx == nil && !s.engine.queryIsWrite(stmt, sc) {
		if err := s.refreshInitialRead(); err != nil {
			return nil, err
		}
	}
	// Route the read before building the streaming cursor (spec/design/streaming.md §4): an autocommit
	// (non-block, writable access) read re-pins the latest committed so the snapshot is current
	// (PG-faithful); a read-only session uses its existing pin, and an open block uses its working set.
	// The re-pin is ATOMIC (load committed + register the watermark pin under one liveMu, §8): the read's
	// version can then never be reclaimed in a load→register gap. The pin is PROVISIONAL — a cursor adopts
	// it (its Close deregisters), else the defer releases it (a materialized dispatch / an error return),
	// so a read that pins no long-lived snapshot leaks nothing.
	autoPin := false
	var autoPinVer, autoPinGen uint64
	var autoPinAtts []attachPin
	if s.access != accessReadOnly && s.engine.session.tx == nil && !s.engine.queryIsWrite(stmt, sc) {
		// refreshAndPin: a page client's begin_read (and each service attachment's read begin), then the
		// atomic load+register.
		rt, v, gen, atts, err := s.core.refreshAndPinAll()
		if err != nil {
			return nil, err
		}
		s.baseVersion = v
		s.engine.committed = rt.committed
		s.engine.attachedCommitted = rt.attached
		autoPinVer, autoPinGen, autoPinAtts = v, gen, atts
		autoPin = true
		defer func() {
			if autoPin { // no cursor adopted the provisional pin — release it
				s.core.deregisterPin(autoPinGen, autoPinVer)
				releaseAttachPins(autoPinAtts)
			}
		}()
	}
	// After the refresh: a reload it adopted invalidates cached plans.
	if epoch := s.core.planEpochNow(); epoch != s.planEpoch {
		if sc != nil {
			sc.p.Store(nil)
			sc.with.Store(nil)
		}
		if ic != nil {
			ic.p.Store(nil)
		}
		s.planEpoch = epoch
	}
	// A read served by a lazy lane never reaches the materialized dispatch, so enforce the read-path
	// admission gates (failed-block 25P02 / lifetime 54P02 / privilege 42501) here — after refreshing so
	// privilege resolution sees the snapshot the read will use. Reads only: transaction control must
	// still work in a failed block, and a write is gated inside dispatch when it falls through below
	// (executor.go gateReadLanes — the safe-total-Query contract, CLAUDE.md §13).
	if stmt.Begin == nil && stmt.Commit == nil && stmt.Rollback == nil && stmt.Savepoint == nil && !s.engine.queryIsWrite(stmt, sc) {
		if err := s.engine.gateReadLanes(stmt); err != nil {
			return nil, s.engine.poisonOnLaneErr(err)
		}
	}
	// pin registers the cursor's snapshot version in the reader-liveness watermark (streaming.md §5);
	// the deregister runs on cursor Close (Go has no destructor), advancing oldestLiveTxid.
	pin := func(rows *Rows) *Rows {
		version := s.baseVersion
		var gen uint64
		var atts []attachPin
		if autoPin {
			// The autocommit read's provisional pin (registered atomically above) transfers to this cursor;
			// its Close deregisters it, so the defer must not (autoPin cleared).
			version, gen, atts = autoPinVer, autoPinGen, autoPinAtts
			autoPin = false
		} else {
			atts = s.core.cursorAttachPins(s.pinAtts, s.gateHeld)
			// A read-only session / open read-only block already holds its snapshot pin (registered
			// atomically at mint / begin), so this per-cursor pin is on an already-protected version.
			s.core.liveMu.Lock()
			gen = s.core.liveGen
			s.core.live[version]++
			s.core.liveMu.Unlock()
		}
		// A live streaming cursor also blocks within-session temp compaction: it faults its pinned temp
		// tree lazily, so a temp commit must not reclaim a page it may still read (temp-tables.md §6). The
		// counter is on the session's engine (single-threaded per session, like the write path it gates).
		s.engine.openStreams++
		rows.attachPin(func() {
			s.engine.openStreams--
			s.core.deregisterPin(gen, version)
			releaseAttachPins(atts)
		})
		// A drain-time fault inside an open block aborts it (the open-time lane errors are poisoned at the
		// returns below); a no-op for an autocommit read.
		return s.engine.attachBlockPoison(rows)
	}
	// A single-table no-blocking-op read streams (S3); a blocking read uses the lazy buffered cursor
	// (S4). One plan-once lane serves both; a prepared statement reuses its cached plan (sc). Both are
	// live readers and pin their snapshot in the watermark.
	if rows, ok, err := s.engine.tryScanQuery(stmt, params, sc); err != nil {
		return nil, s.engine.poisonOnLaneErr(err)
	} else if ok {
		return pin(rows), nil
	}
	// A top-level set operation / pure-query WITH is served by a lazy DEFERRED cursor (streaming.md §7):
	// it defers the whole run to the first pull and yields the result one row at a time; it is a live
	// reader too and pins its snapshot in the watermark.
	if rows, ok, err := s.engine.tryDeferredQuery(stmt, params, sc); err != nil {
		return nil, s.engine.poisonOnLaneErr(err)
	} else if ok {
		return pin(rows), nil
	}
	// The dispatch fall-through handles transaction control (BEGIN/COMMIT/ROLLBACK — a nested BEGIN's
	// 25001 must NOT poison the block) and self-poisons on a regular statement error (ExecuteStmtParams),
	// so its nuanced poisoning is left intact — only the lazy-lane reads above, which bypass it, are
	// poisoned here.
	out, err := s.dispatch(stmt, params, ic)
	if err != nil {
		return nil, err
	}
	return rowsFromOutcome(out, s.engine.session.queryAccount()), nil
}

func (s *Session) refreshInitialRead() error {
	if !s.refreshOnNextRead {
		return nil
	}
	// Pin the new version before releasing the old one: a page client's owner pin on a version lives
	// only while some local reader pins it (spec/pageservice/README.md §6.3).
	rt, v, gen, atts, err := s.core.refreshAndPinAll()
	if err != nil {
		return err
	}
	if s.pinned {
		s.core.deregisterPin(s.pinGen, s.pinVersion)
		releaseAttachPins(s.pinAtts)
	}
	s.pinAtts = atts
	s.baseVersion = v
	s.pinVersion = v
	s.pinGen, s.roleGen = gen, gen
	s.pinned = true
	s.engine.committed = rt.committed
	s.engine.attachedCommitted = rt.attached
	s.refreshOnNextRead = false
	return nil
}

// Prepare parses sql into a prepared statement that can be run many times, with
// QueryPrepared, ExecPrepared, or QueryRowPrepared on any session, transaction, or the Database
// itself. The statement is not tied to this session: each run sees the privileges, data, and
// temporary tables of the handle that runs it. Syntax errors (SQLSTATE 42601, …) and SQL text
// longer than the session's MaxSQLLength (54000) fail here.
func (s *Session) Prepare(sql string) (*PreparedStatement, error) {
	stmt, err := s.engine.parse(sql)
	if err != nil {
		s.engine.failOpenBlock() // a parse error inside an open block aborts it (transactions.md §6)
		return nil, err
	}
	return &PreparedStatement{ast: stmt, sc: stmtCache{astRead: !stmtIsWrite(stmt)}}, nil
}

// dispatch is the lazy-gate dispatch (spec/design/session.md §2.4). A read-only session rejects
// writes (25006) and reads its pin; BEGIN/COMMIT/ROLLBACK open/end an explicit block (eager gate for
// a writable block); a statement inside an open block runs against the working set; an autocommit
// read pins the latest committed for that statement; an autocommit write takes the gate, publishes,
// and releases it.
func (s *Session) dispatch(stmt statement, params []Value, ic *insertStmtCache) (outcome, error) {
	if s.access == accessReadOnly {
		// Every read-only session sets engine.readOnly, so the executor enforces it (PostgreSQL
		// hot-standby — api.md §2.1): an autocommit write / an in-block write / an explicit BEGIN READ
		// WRITE all fail 25006, and an in-block write poisons the block (25P02 thereafter, §6). No gate
		// / publish is needed for a read-only session.
		return s.engine.executeStmtParamsCached(stmt, params, ic)
	}
	switch {
	case stmt.Begin != nil:
		return s.beginBlock(stmt.Begin.Writable, stmt.Begin.ModeSet)
	case stmt.Commit != nil:
		return s.endBlock(true)
	case stmt.Rollback != nil:
		return s.endBlock(false)
	}
	if s.engine.session.tx != nil {
		// Inside an open block (an eager write session, or this session after BEGIN): run on the
		// working set. The gate is already held for a writable block.
		return s.engine.executeStmtParamsCached(stmt, params, ic)
	}
	if !s.engine.stmtIsWriteWithViews(stmt) {
		// Autocommit read: the snapshot was already pinned + committed set upstream (queryStmt's atomic
		// autocommit-read pin for a writable session; the mint pin for a read-only session), and that pin
		// is held across this synchronous materialize (transactions.md §8) — so the read's version is
		// visible to the reclamation watermark for the whole fault. Re-loading committed here would both
		// double-work and (on a read-only session) break snapshot stability, so we run on the pinned base.
		return s.engine.executeStmtParamsCached(stmt, params, ic)
	}
	// Autocommit write — the lazy gate (§2.4): take it, capture the latest committed as the working
	// base, run, publish at the next version on success, release.
	if err := s.core.acquireWriterCancel(s.engine.session.lockTimeoutMs, s.engine.session.cancel); err != nil {
		return outcome{}, err
	}
	if err := s.checkLocalCommit(); err != nil {
		return outcome{}, err
	}
	s.gateHeld = true
	s.refreshCommitted()
	out, err := s.engine.executeStmtParamsCached(stmt, params, ic)
	if err == nil {
		// A persist I/O failure surfaces as the statement's error and publishes nothing.
		err = s.publish()
	}
	s.core.releaseWriter()
	s.gateHeld = false
	s.deliverCommitEvents()
	return out, s.commitWait(err)
}

// beginBlock opens an explicit transaction block (spec/design/session.md §2.4). A writable block
// acquires the writer gate eagerly (the BEGIN READ WRITE form) and bases its working set on the
// latest committed; a READ ONLY block pins its snapshot and registers it in the watermark (like a
// read session) without the gate. writable/modeSet match the engine's beginTx so the access mode
// resolves identically.
func (s *Session) beginBlock(writable, modeSet bool) (outcome, error) {
	// A nested BEGIN (a block is already open) is 25001 — reject it BEFORE touching the gate/pin: a
	// writable nested BEGIN would otherwise re-lock the single-writer mutex from the same goroutine and
	// self-deadlock. beginTx returns the 25001 without mutating state.
	if s.engine.session.tx != nil {
		return s.engine.beginTx(writable, modeSet)
	}
	rw := writable
	if !modeSet {
		rw = true // the session(opts) engine is not read-only ⇒ a bare BEGIN defaults READ WRITE
	}
	if rw {
		if err := s.core.acquireWriterCancel(s.engine.session.lockTimeoutMs, s.engine.session.cancel); err != nil {
			return outcome{}, err
		}
		if err := s.checkLocalCommit(); err != nil {
			return outcome{}, err
		}
		s.gateHeld = true
		s.roleGen = s.core.writerGen()
		s.refreshCommitted()
	} else {
		// A READ ONLY block pins its snapshot atomically (load+register under one lock, §8), so the
		// version it reads can never be reclaimed in a load→register gap.
		rt, v, gen, atts, err := s.core.refreshAndPinAll()
		if err != nil {
			return outcome{}, err
		}
		s.baseVersion = v
		s.engine.committed = rt.committed
		s.engine.attachedCommitted = rt.attached
		s.pinned = true
		s.pinAtts = atts
		s.pinVersion = v
		s.pinGen, s.roleGen = gen, gen
	}
	out, err := s.engine.beginTx(writable, modeSet)
	if err != nil && s.gateHeld {
		// beginTx rejected (e.g. BEGIN READ WRITE on a read-only session → 25006): release the writer
		// gate this begin eagerly acquired so the session is not left holding it (the read-only branch
		// acquires no gate and beginTx does not error there).
		s.core.releaseWriter()
		s.gateHeld = false
	}
	if err == nil {
		// The begin may have observed other processes' commits (change-notifications.md §2.2); a
		// writable block keeps them queued until it ends.
		s.deliverCommitEvents()
	}
	return out, err
}

// endBlock ends the open block (spec/design/session.md §2.4). Commit: a clean writable block
// publishes its working set at the next version; a failed/read-only block publishes nothing (a failed
// COMMIT is a ROLLBACK, PostgreSQL). Either way the gate is released and any pin deregistered.
func (s *Session) endBlock(commit bool) (outcome, error) {
	var out outcome
	var err error
	if commit && s.engine.session.tx != nil {
		if stale := s.staleRole(); stale != nil {
			// The block began under a page-service role that has since changed: COMMIT fails and ends it.
			_, _ = s.engine.rollbackTx()
			s.finishBlock()
			return outcome{}, stale
		}
	}
	if commit {
		failed := s.engine.session.tx != nil && s.engine.session.tx.failed
		out, err = s.engine.commitTx() // inner in-memory swap: committed := working
		if err == nil && !failed && s.gateHeld {
			// A clean writable block: persist + publish. A persist failure surfaces here and stores nothing.
			err = s.publish()
		} else {
			s.engine.stagedAttachments = nil
		}
	} else {
		out, err = s.engine.rollbackTx()
	}
	s.finishBlock()
	s.deliverCommitEvents()
	return out, s.commitWait(err)
}

// finishBlock releases the writer gate (if held) and deregisters the watermark pin (if registered) —
// the shared-core bookkeeping common to ending a block, closing, and an un-ended session.
func (s *Session) finishBlock() {
	if s.gateHeld {
		s.core.releaseWriter()
		s.gateHeld = false
	}
	if s.pinned {
		s.core.deregisterPin(s.pinGen, s.pinVersion)
		releaseAttachPins(s.pinAtts)
		s.pinned, s.pinAtts = false, nil
	}
}

// staleRole fails a statement of a transaction (or a read-only session's pinned snapshot) that began
// under a page-service role the handle no longer has (README.md §6.5).
func (s *Session) staleRole() error {
	if !s.core.hasSharedCoordinator() {
		return nil
	}
	open := s.engine.session.tx != nil || (s.access == accessReadOnly && s.pinned && !s.refreshOnNextRead)
	if !open {
		return nil
	}
	if s.core.handoff != nil {
		r := s.core.role.Load()
		if s.roleGen != r.gen || (r.client != nil && r.client.brokenErr() != nil) {
			return errStaleRole()
		}
	}
	// A file attachment under the page service changes role on its own (pageservice_attach.go).
	if s.gateHeld {
		return s.core.writerStale()
	}
	if s.pinned {
		return attachPinsStale(s.pinAtts)
	}
	return nil
}

// writerGen is the role generation the current writer took its gate under (0 when not under the page
// service). Caller holds writeMu.
func (c *sharedCore) writerGen() uint64 {
	if c.writerRole != nil {
		return c.writerRole.gen
	}
	return 0
}

// refreshCommitted re-pins the latest committed root as this session's base (spec/design/session.md
// §2.4): the autocommit read/write path always works against the newest committed state.
func (s *Session) refreshCommitted() {
	rt := s.core.roots.Load()
	s.baseVersion = rt.committed.txid
	s.engine.committed = rt.committed
	s.engine.attachedCommitted = s.core.writerView(rt) // the latest attached roots together (§5)
	s.core.observeCommits(rt.committed.txid, s.engine.attachedCommitted)
}

// publish stores the engine's committed root into the shared cell at the next version (the §3 commit
// window — a single atomic Store, transactions.md §2). Called after a clean autocommit write or an
// explicit COMMIT of a writable block, under the writer gate.
//
// The new snapshot is persisted durably first (sharedCore.persist — packs into the byte store on
// any host, bplus-reshape.md B3) and the root is stored only on success, so a persist I/O failure
// leaves the shared committed state (and this session's version) unchanged and surfaces the error.
func (s *Session) publish() error {
	// Taken first, so any failure below drops the staged attachment commits unadopted.
	staged := s.engine.stagedAttachments
	s.engine.stagedAttachments = nil
	// Only changed domains publish (transactions.md §2.1). Consume the changes the preceding commit
	// reported, so no later publish can reuse them; an unchanged commit writes nothing and keeps main's
	// version.
	changes := s.engine.commitChanges
	s.engine.commitChanges = commitChangeSet{}
	if !changes.main && !changes.attached {
		return nil
	}
	if err := s.core.checkCoordinatorPIDs(); err != nil {
		return err
	}
	snap := s.engine.committed
	// Main's table set: a page client sends it with the commit, a serving owner to its watchers.
	var mainSummary *pendingEvent
	for i := range changes.events {
		if changes.events[i].database == "main" {
			mainSummary = &changes.events[i]
			break
		}
	}
	if changes.main {
		snap.txid = s.baseVersion + 1 // main-domain version and reclamation watermark
		s.core.stageCommitSummary(snap.txid, mainSummary)
		if err := s.core.persist(snap, s.engine.commitStagesRows); err != nil {
			return err // durable before publish; nothing is stored on failure
		}
		if afterPersistHook != nil { // test seam (nil in production): the persist→publish window, where a
			afterPersistHook() // reader can still pin the prior committed version — the reuse-gate race point (§8).
		}
		// The post-commit residency flip (bplus-reshape.md B4): the persist above assigned page ids to
		// every dirty node it wrote, so the committed tree can shed its leaf payloads — clean leaves
		// demote to OnDisk references faulted back through the pool on next touch. The session's own
		// committed base (the same snapshot pointer) takes the flipped shape too, so a long-lived
		// writer sheds residency as well (read-your-writes for the NEXT statement re-faults — one read
		// path).
		snap.demoteCleanLeaves()
		s.engine.committed = snap
		s.baseVersion++
	}
	// Durable: queue the commit's events before its roots are visible (change-notifications.md §4), so
	// no begin observes this commit as another process's.
	s.queueCommitEvents(changes.events, snap.txid)
	// The N-root commit (attached-databases.md §5): publish the new main root TOGETHER with the current
	// attached roots in one atomic Store, so a reader pins a consistent cross-database snapshot. commitTx
	// already adopted each dirtied attachment's working root into engine.attachedCommitted (and staged its
	// pages into the attachment's in-RAM store, adopted just after the Store); an unchanged attachment carries its prior root through
	// unchanged. A nil map (nothing attached) is byte-for-byte the pre-attachment single-root publish.
	// The Store takes liveMu — the same lock pinLatest registers under (transactions.md §8) — so a reader
	// pins EITHER the old committed (and is counted at that version) OR the new one, never a version the
	// reclamation watermark could miss.
	s.core.liveMu.Lock()
	// A page client's reader may already have adopted this version, or the owner's maintenance commit
	// after it, through begin_read; never move the roots back.
	var r *serviceRole
	if s.core.handoff != nil {
		r = s.core.writerRole
		if s.core.role.Load() != r {
			// A lost acknowledgement resolved as committed under a new role (README.md §6.5): that role's
			// committed state already holds the commit, so this copy of it is not published.
			s.engine.committed = s.core.roots.Load().committed
			s.core.liveMu.Unlock()
			s.noteCommitWait(changes.main, changes.attached)
			return nil
		}
	}
	if r == nil || r.client == nil || snap.txid > s.core.roots.Load().committed.txid {
		s.core.roots.Store(&roots{committed: snap, attached: s.engine.attachedCommitted})
	}
	var queued []*psServerConn
	if changes.main && r != nil && r.owner != nil {
		// The page service publishes the same version with its meta and written pages (README.md §4),
		// and queues its notice on every watcher (§3.8).
		st := s.core.storage
		r.owner.published(snap.txid, st.lastMeta, st.lastWritten)
		if mainSummary != nil {
			queued = r.owner.notify(snap.txid, wireSummary(*mainSummary), 0)
		}
	}
	s.core.liveMu.Unlock()
	s.core.writeNoticesInline(queued)
	if changes.main && r != nil && r.client != nil {
		// A page client adopts its own commit: the owner published exactly this version, and no other
		// commit came between its base and it (README.md §6.4).
		s.core.clientAdoptOwnCommit(r.client, snap.txid, s.core.storage.lastMeta)
	}
	s.core.adoptAttachments(staged, s.engine.attachedCommitted)
	s.noteCommitWait(changes.main, changes.attached)
	return nil
}

// noteCommitWait records what a CommitLocal commit waits for once it has released the writer gate
// (validated-cow.md §4.2): the txid it gave each database it changed. A transaction changes at most one
// file database, so naming every attachment costs one floor read each. In name order, so the waits run
// in the same order every time.
func (s *Session) noteCommitWait(main, attached bool) {
	if s.engine.session.commitDurability != CommitLocal {
		return
	}
	if main {
		s.commitWaits = append(s.commitWaits, commitWait{database: "main", txid: s.baseVersion})
	}
	if attached {
		names := make([]string, 0, len(s.engine.attachedCommitted))
		for name := range s.engine.attachedCommitted {
			if name != "temp" {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			s.commitWaits = append(s.commitWaits, commitWait{database: name, txid: s.engine.attachedCommitted[name].txid})
		}
	}
}

// checkLocalCommit refuses a write whose CommitLocal commit could not learn when it is durable; the
// writer gate just taken is released.
func (s *Session) checkLocalCommit() error {
	if s.engine.session.commitDurability != CommitLocal {
		return nil
	}
	if err := s.core.checkLocalCommit(); err != nil {
		s.core.releaseWriter()
		return err
	}
	return nil
}

// commitWait runs after a commit released the writer gate: it waits until the commit is durable, when
// the session asks for that (validated-cow.md §4.2). err is the commit's own outcome; a failed commit
// published nothing and waits for nothing. A failed barrier turns the commit's success into 58030: the
// commit was published and may not have survived. The wait has no timeout and is not cancellable
// (api.md §2.11).
func (s *Session) commitWait(err error) error {
	waits := s.commitWaits
	s.commitWaits = nil
	if err != nil {
		return err
	}
	for _, w := range waits {
		if werr := s.core.waitCommitFloor(w.database, w.txid); werr != nil {
			const published = "the commit was published, but it may not be durable: "
			var ee *EngineError
			if errors.As(werr, &ee) {
				return newError(ee.State, published+ee.Message)
			}
			return newError(IOError, published+werr.Error())
		}
	}
	return nil
}

// queueCommitEvents queues a durable commit's events with their txids: main's is mainTxid, an
// attachment's its new committed root's (change-notifications.md §4).
func (s *Session) queueCommitEvents(events []pendingEvent, mainTxid uint64) {
	if len(events) == 0 {
		return
	}
	txids := make([]uint64, len(events))
	for i, event := range events {
		if event.database == "main" {
			txids[i] = mainTxid
		} else if att := s.engine.attachedCommitted[event.database]; att != nil {
			txids[i] = att.txid
		}
	}
	s.core.notifier.committed(events, txids)
}

// deliverCommitEvents delivers queued commit events (change-notifications.md §2.3), unless this
// session holds the writer gate: a hook that writes would wait on it. They are delivered when the
// block ends.
func (s *Session) deliverCommitEvents() {
	if !s.gateHeld {
		s.core.notifier.deliver()
	}
}

// commitBlock commits an open write block / write session (publish + release the gate, §2.4). With no open
// block this is a lenient no-op (PostgreSQL). The session stays usable (autocommit) afterward.
func (s *Session) commitBlock() error {
	if s.engine.session.tx != nil {
		_, err := s.endBlock(true)
		return err
	}
	return nil
}

// rollbackBlock rolls back an open write block / write session (discard the working set + release the
// gate, §2.4). With no open block this is a no-op success.
func (s *Session) rollbackBlock() error {
	if s.engine.session.tx != nil {
		_, err := s.endBlock(false)
		return err
	}
	return nil
}

// Close rolls back any open transaction, drops the session's temporary tables, and releases the
// snapshot it holds. It returns the rollback's error, if any. Calling Close again does nothing.
// The caller must Close every session, typically with defer s.Close().
func (s *Session) Close() error {
	var err error
	if s.engine.session.tx != nil {
		_, err = s.endBlock(false)
	} else {
		s.finishBlock()
	}
	s.engine.session.bindings = nil // open cursors have their own reference
	s.engine.releaseTempDomain()    // session-local temp tables (and any scratch file) go with the session
	return err
}

// beginBlockCtx opens an explicit transaction block on this session (spec/design/session.md §2.2 — the
// host-API spelling of SQL BEGIN). writable true is READ WRITE (eager gate, the BEGIN READ WRITE
// form); false is READ ONLY (pins + registers in the watermark, no gate). Statements then run on the
// session until Commit/Rollback. A nested beginBlockCtx (a block is already open) is 25001.
// ctx controls this begin operation only; cancellation after return does not
// automatically roll back the transaction. Statements take their own contexts.
func (s *Session) beginBlockCtx(ctx context.Context, writable bool) error {
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	defer s.engine.restoreCancel(s.engine.armCancel(done))
	_, err := s.beginBlock(writable, true)
	return contextError(ctx, err)
}

// Begin starts a transaction on the session. While it is open, statements the session runs
// directly also run inside it. The transaction must be ended with Commit or Rollback; defer
// Rollback after a successful Begin. ctx bounds the wait for the writer slot of a read-write
// transaction; each statement takes its own context. Beginning while a transaction is open
// fails with SQLSTATE 25001.
func (s *Session) Begin(ctx context.Context, opts TxOptions) (*Transaction, error) {
	writable, err := opts.writable()
	if err != nil {
		return nil, err
	}
	if err := s.beginBlockCtx(ctx, writable); err != nil {
		return nil, err
	}
	return &Transaction{db: s.engine, sess: s}, nil
}

// BeginFunc runs fn in a transaction on the session. The transaction commits when fn returns
// nil and rolls back when fn returns an error or panics. If fn swallows a statement error, the
// transaction is rolled back and BeginFunc returns SQLSTATE 25P02. Calling Commit or Rollback
// on tx inside fn fails with SQLSTATE 2D000. ctx bounds the wait for the writer slot and is
// checked before commit; pass it to the statements in fn to cancel them too.
func (s *Session) BeginFunc(ctx context.Context, opts TxOptions, fn func(tx *Transaction) error) error {
	writable, err := opts.writable()
	if err != nil {
		return err
	}
	return s.withBlock(ctx, writable, fn)
}

func (s *Session) withBlock(ctx context.Context, writable bool, fn func(tx *Transaction) error) error {
	if err := s.beginBlockCtx(ctx, writable); err != nil {
		return err
	}
	// End the block on every exit, including panic and runtime.Goexit. After a
	// successful commit or an explicit rollback this is an idempotent no-op.
	defer s.rollbackBlock()
	// scoped: the session ends the block (publishing through the shared core / releasing the gate), so
	// the Transaction's own Commit/Rollback — and SQL COMMIT/ROLLBACK through it — are 2D000 (api.md
	// §2.2): the callback's writes are never discarded by ending the block early.
	tx := &Transaction{db: s.engine, done: true, scoped: true}
	if err := fn(tx); err != nil {
		_, _ = s.endBlock(false)
		return err
	}
	return s.finishCallerBlock(ctx)
}

// finishCallerBlock commits the host-opened block (Transaction.Commit, the BeginFunc return): a
// canceled ctx rolls back instead, and a block a statement failed rolls back with 25P02 — the host
// API reports that, so writes are never discarded behind a nil return (transactions.md §6, where SQL
// COMMIT of a failed block is a silent ROLLBACK). A block already ended underneath is a no-op.
func (s *Session) finishCallerBlock(ctx context.Context) error {
	cur := s.engine.session.tx
	if cur == nil {
		return nil
	}
	if err := doneErr(contextDone(ctx)); err != nil {
		_, _ = s.endBlock(false)
		return contextError(ctx, err)
	}
	if cur.failed {
		_, _ = s.endBlock(false)
		return newError(InFailedSQLTransaction,
			"current transaction is aborted, commands ignored until end of transaction block")
	}
	_, err := s.endBlock(true)
	return err
}

// ExecuteScript runs a script of semicolon-separated statements on the session, in order,
// discarding any rows, and returns totals in a [ScriptSummary]. Outside a transaction the whole
// script runs as one transaction: either every statement takes effect or none does. Inside a
// transaction the script joins it. Transaction control statements (BEGIN, COMMIT, …) in the
// script fail with SQLSTATE 0A000. ctx bounds the wait for the writer slot and cancels the
// running statement, and is checked again before the commit.
func (s *Session) ExecuteScript(ctx context.Context, sql string) (summary ScriptSummary, err error) {
	defer func() { err = contextError(ctx, err) }()
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		s.engine.failOpenBlock()
		return ScriptSummary{}, err
	}
	defer s.engine.restoreCancel(s.engine.armCancel(done))
	ownsWrapper := s.engine.session.tx == nil
	if !ownsWrapper {
		if err := s.staleRole(); err != nil {
			return ScriptSummary{}, err
		}
	}
	if ownsWrapper {
		if _, err := s.beginBlock(true, true); err != nil {
			return ScriptSummary{}, err
		}
		defer s.rollbackBlock()
	}
	summary, err = s.engine.runScriptBody(sql)
	if err == nil {
		err = doneErr(done)
	}
	if err != nil {
		s.engine.failOpenBlock()
		if ownsWrapper {
			_, _ = s.endBlock(false)
		}
		return ScriptSummary{}, err
	}
	if ownsWrapper {
		if _, cerr := s.endBlock(true); cerr != nil {
			return ScriptSummary{}, cerr
		}
	}
	return summary, nil
}

// Version returns the committed version of the database that the session currently sees: the
// version its open read-only snapshot was taken at, or otherwise the latest version it has
// observed.
func (s *Session) Version() uint64 { return s.baseVersion }

// Status reports the session's transaction status: TxIdle outside a transaction, TxOpen inside
// one, or TxFailed inside one that a failed statement aborted.
func (s *Session) Status() TxStatus { return txStatusOf(s.engine.session.tx) }

// InTransaction reports whether a transaction is open on the session.
func (s *Session) InTransaction() bool { return s.engine.session.tx != nil }

// --- Catalog / storage introspection (spec/design/api.md §6). Catalog reads delegate to the
// session's engine (its visible snapshot — the open block's working set if any, else the pinned
// committed); file-storage reads go through the shared core (the authoritative state, reflecting every
// committed write). The *catTable / *compositeType returns are the doc-hidden introspection types. ---

// toImage serializes the session's committed view to a from-scratch on-disk image (byte-level golden
// round-trip, CLAUDE.md §8).
func (s *Session) toImage(pageSize uint32, txid uint64) ([]byte, error) {
	return s.engine.toImage(pageSize, txid)
}

// txid is the backing database's latest committed transaction id (the on-disk meta txid) — the shared
// committed cell, not the session's pinned base.
func (s *Session) txid() uint64 { return s.core.roots.Load().committed.txid }

// oldestLiveTxid is the oldest still-live snapshot version (the reclamation watermark, §8).
func (s *Session) oldestLiveTxid() uint64 {
	oldest := s.core.roots.Load().committed.txid
	s.core.liveMu.Lock()
	defer s.core.liveMu.Unlock()
	for v := range s.core.live {
		if v < oldest {
			oldest = v
		}
	}
	return oldest
}

// PageSize returns the database's page size in bytes.
func (s *Session) PageSize() uint32 { return s.core.pageSize() }

// pageHighWater is the backing file's on-disk page high-water (0 in-memory) — the shared storage state,
// reflecting every committed write.
func (s *Session) pageHighWater() uint32 { return s.core.pageCount() }

// Path returns the database file's path, or "" for an in-memory database.
func (s *Session) Path() string { return s.core.path() }

// ReadOnly reports whether the database was opened with OpenOptions.ReadOnly.
func (s *Session) ReadOnly() bool { return s.core.readOnlyMode() }

// DefaultCollation returns the name of the collation that new text columns use by default.
func (s *Session) DefaultCollation() string { return s.engine.DefaultCollation() }

// Collations returns the collations the database's schema uses (a column's COLLATE or the default
// collation), sorted by name, each with its version verdict. The built-in C collation is not
// listed; LoadedCollations lists what the Environment provides.
func (s *Session) Collations() []CollationInfo { return s.engine.Collations() }

// LoadedCollations returns the collations loaded into the session's Environment, sorted by name.
func (s *Session) LoadedCollations() []CollationInfo { return s.engine.LoadedCollations() }

// LoadedTimeZones returns the time zones loaded into the session's Environment, sorted by name.
func (s *Session) LoadedTimeZones() []TimeZoneInfo { return s.engine.LoadedTimeZones() }

// SetDefaultCollation sets the database's default collation for new text columns. name is "C"
// or a collation loaded into the Environment; any other name fails with SQLSTATE 42704. The
// default is stored in the database, so outside a transaction this commits a write and ctx
// bounds the wait for the writer slot. Inside a transaction it takes effect when the transaction
// commits. A read-only session fails with SQLSTATE 25006.
func (s *Session) SetDefaultCollation(ctx context.Context, name string) error {
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		return contextError(ctx, err)
	}
	if s.access == accessReadOnly {
		return newError(ReadOnlySQLTransaction, "cannot set the default collation on a read-only session")
	}
	if s.engine.session.tx != nil {
		return s.engine.SetDefaultCollation(name) // part of the open block; publishes on its commit
	}
	if err := s.core.acquireWriterCancel(s.engine.session.lockTimeoutMs, done); err != nil {
		return contextError(ctx, err)
	}
	if err := s.checkLocalCommit(); err != nil {
		return err
	}
	s.gateHeld = true
	s.refreshCommitted()
	err := s.engine.SetDefaultCollation(name)
	if err == nil {
		s.engine.commitStagesRows = false // a catalog-only change stages no record version (memory.md §8.3)
		err = s.publish()
	}
	s.core.releaseWriter()
	s.gateHeld = false
	s.deliverCommitEvents()
	return s.commitWait(err)
}

// --- The relocated envelope (spec/design/session.md §3): each setter/getter delegates to the
// private engine's sessionState. ---

// maxCostRaw / SetMaxCost — the per-statement execution-cost ceiling (0 ⇒ unlimited).
func (s *Session) maxCostRaw() int64         { return s.engine.session.maxCost }
func (s *Session) setMaxCostRaw(limit int64) { s.engine.session.maxCost = limit }

// lifetimeMaxCostRaw / SetLifetimeMaxCost — the per-session cumulative cost budget (0 ⇒ unlimited, §5.4).
func (s *Session) lifetimeMaxCostRaw() int64         { return s.engine.session.lifetimeMaxCost }
func (s *Session) setLifetimeMaxCostRaw(limit int64) { s.engine.session.lifetimeMaxCost = limit }

// LifetimeCost returns the total execution cost of every statement the session has run, the
// amount that LifetimeMaxCost limits.
func (s *Session) LifetimeCost() int64 { return *s.engine.session.lifetimeTotal }

// maxSQLLengthRaw / SetMaxSQLLength — the input-SQL byte limit (0 ⇒ unlimited).
func (s *Session) maxSQLLengthRaw() int     { return s.engine.session.maxSQLLength }
func (s *Session) setMaxSQLLengthRaw(b int) { s.engine.session.maxSQLLength = b }

// LockTimeout returns how long the session waits for the writer slot before failing with
// SQLSTATE 55P03. Zero means it waits without limit.
func (s *Session) LockTimeout() time.Duration { return millisDuration(s.engine.session.lockTimeoutMs) }

// SetLockTimeout sets how long the session waits for the writer slot, at the start of a
// read-write transaction or an autocommit write, before failing with SQLSTATE 55P03. Zero waits
// without limit. A negative timeout fails with SQLSTATE 22023 and leaves the setting unchanged.
// Positive fractions of a millisecond round up.
func (s *Session) SetLockTimeout(timeout time.Duration) error {
	if err := validateDuration("LockTimeout", timeout); err != nil {
		return err
	}
	s.engine.session.lockTimeoutMs = durationMillis(timeout)
	return nil
}

// CommitDurability reports whether the session's commits wait until they are durable.
func (s *Session) CommitDurability() CommitDurability { return s.engine.session.commitDurability }

// SetCommitDurability sets whether the session's commits wait until they are durable in their own
// file, from the next commit on. With [CommitLocal] a commit under SynchronousOff is published,
// releases the writer slot, and returns once a flush it shares with the other waiting commits has
// made it durable. Such a commit can fail with SQLSTATE 58030 after it was published: the commit
// was visible and may or may not have survived, and the database must be reopened.
func (s *Session) SetCommitDurability(durability CommitDurability) {
	s.engine.session.commitDurability = durability
}

// workMemRaw / SetWorkMem — the work-memory budget in bytes (0 ⇒ unlimited).
func (s *Session) workMemRaw() int     { return s.engine.session.workMem }
func (s *Session) setWorkMemRaw(b int) { s.engine.session.workMem = b }

// SetDefaultPrivileges replaces the set of privileges the session holds on every table, like
// GRANT … ON ALL TABLES. A statement that needs a privilege the session lacks fails with
// SQLSTATE 42501. Per-object Grant and Revoke still apply on top.
func (s *Session) SetDefaultPrivileges(privs PrivilegeSet) {
	s.engine.session.privileges.setDefaultTable(privs)
}

// Grant gives the session privs on object, a table, view, or function named exactly as stored
// in the catalog, in addition to the default set. A Revoke on the same object takes precedence.
func (s *Session) Grant(privs PrivilegeSet, object string) {
	s.engine.session.privileges.grantObject(privs, object)
}

// Revoke takes privs on object away from the session. A revoke takes precedence over both the
// default set and any Grant.
func (s *Session) Revoke(privs PrivilegeSet, object string) {
	s.engine.session.privileges.revokeObject(privs, object)
}

// Privileges returns the session's current privilege settings for inspection. Change them with
// SetDefaultPrivileges, Grant, Revoke, and ResetPrivileges.
func (s *Session) Privileges() *Privileges { return &s.engine.session.privileges }

// AllowDDL reports whether the session may run DDL (CREATE, ALTER, DROP, …) on persistent
// objects. It is true by default.
func (s *Session) AllowDDL() bool { return s.engine.session.allowDDL }

// SetAllowDDL sets whether the session may run DDL on persistent objects; while it is false such
// a statement fails with SQLSTATE 42501. DDL on temporary objects is governed separately by
// SetAllowTempDDL.
func (s *Session) SetAllowDDL(allow bool) { s.engine.session.allowDDL = allow }

// SetTimeZone sets the session's time zone, which governs how timestamptz values are shown and
// how local times convert. zone is "UTC", a fixed offset, or a zone loaded into the Environment;
// an unrecognized zone fails with SQLSTATE 22023.
func (s *Session) SetTimeZone(zone string) error { return s.engine.session.SetTimeZone(zone) }

// Render formats v as PostgreSQL shows it in a query result. It matches [Value.Render], except
// that every timestamptz, including one nested in an array, composite, or range, is shown in the
// session's current time zone (2024-01-15 07:00:00-05) instead of UTC. It fails with SQLSTATE
// 22008 only for an instant at the very edge of jed's range, outside PostgreSQL's. Render is not
// charged to any cost limit.
func (s *Session) Render(v Value) (string, error) { return v.renderIn(s.engine.session.timeZone) }

// Environment returns the Environment of the session's Database.
func (s *Session) Environment() *Environment { return s.engine.session.env }

// ResetPrivileges restores the session's default, fully permissive privileges: every table
// privilege, no per-object grants or revokes, and DDL and temporary DDL allowed.
func (s *Session) ResetPrivileges() { s.engine.ResetPrivileges() }

// SetAllowTempDDL sets whether the session may run DDL on its temporary tables, views, and
// sequences; while it is false such a statement fails with SQLSTATE 42501. It is true by default.
func (s *Session) SetAllowTempDDL(allow bool) { s.engine.session.allowTempDDL = allow }

// AllowHostKernels reports whether CREATE FUNCTION may bind a host kernel (one registered with
// [EnvironmentBuilder.RegisterKernel]) on this session. It defaults to [SessionOptions.AllowDDL]'s
// value.
func (s *Session) AllowHostKernels() bool { return s.engine.session.allowHostKernels }

// SetAllowHostKernels sets whether CREATE FUNCTION may bind a host kernel on this session; while it
// is false such a definition fails with SQLSTATE 42501. A definition binding one of jed's own
// kernels needs only AllowDDL.
func (s *Session) SetAllowHostKernels(allow bool) { s.engine.session.allowHostKernels = allow }

// setTempBuffersRaw — the per-session temp-table RESIDENT budget in bytes (0 ⇒ never spill,
// spec/design/temp-tables.md §6): past it a host with a spill directory moves the temp domain to a
// scratch file whose page cache it bounds. Residency only — never results, cost, or the 54P03 point.
func (s *Session) setTempBuffersRaw(bytes int) { s.engine.session.tempBuffers = bytes }

// setMaxTempStorageBytesRaw — the per-session temp-table storage CEILING in bytes (0 ⇒ unlimited,
// spec/design/temp-tables.md §7); an over-ceiling temp write aborts 54P03.
func (s *Session) setMaxTempStorageBytesRaw(bytes int) { s.engine.session.maxTempStorageBytes = bytes }

// UpgradeCollations adopts the Unicode version loaded into the Environment for every collation
// whose stored version differs, rebuilding the keys and indexes that use it, and returns how many
// collations it updated. Tables that use an out-of-date collation are read-only until then.
// Outside a transaction it commits a write and ctx bounds the wait for the writer slot; inside one
// it takes effect when the transaction commits. A read-only session fails with SQLSTATE 25006.
func (s *Session) UpgradeCollations(ctx context.Context) (int, error) {
	done := contextDone(ctx)
	if err := doneErr(done); err != nil {
		return 0, contextError(ctx, err)
	}
	if s.access == accessReadOnly {
		return 0, newError(ReadOnlySQLTransaction, "cannot upgrade collations on a read-only snapshot")
	}
	if s.engine.session.tx != nil {
		// Inside an open block: run on the working set (the gate is already held for a writable block).
		return s.engine.UpgradeCollations()
	}
	// Autocommit: take the lazy gate, upgrade the latest committed, publish on change (§2.4).
	if err := s.core.acquireWriterCancel(s.engine.session.lockTimeoutMs, done); err != nil {
		return 0, contextError(ctx, err)
	}
	if err := s.checkLocalCommit(); err != nil {
		return 0, err
	}
	s.gateHeld = true
	s.refreshCommitted()
	n, err := s.engine.UpgradeCollations()
	if err == nil && n > 0 {
		// The rebuilt keys are this commit's staged writes: they decide the storage budget's repair
		// exemption and are no longer pending once published (memory.md §7/§8.3).
		s.engine.commitStagesRows = s.engine.committed.stagedBytes() != 0
		s.engine.committed.clearStaged()
		err = s.publish()
	}
	s.core.releaseWriter()
	s.gateHeld = false
	s.deliverCommitEvents()
	return n, s.commitWait(err)
}

// maxScalarBytesRaw is the cumulative scalar-allocation budget per statement.
func (s *Session) maxScalarBytesRaw() int64 { return s.engine.MaxScalarBytes() }

// setMaxScalarBytesRaw sets that budget; non-positive values restore the finite default.
func (s *Session) setMaxScalarBytesRaw(b int64) { s.engine.SetMaxScalarBytes(b) }

// maxQueryMemoryBytesRaw is the live query-memory budget per statement (spec/design/memory.md §2), or
// 0 for unlimited (the default).
func (s *Session) maxQueryMemoryBytesRaw() int64 { return s.engine.MaxQueryMemoryBytes() }

// setMaxQueryMemoryBytesRaw sets the live query-memory budget per statement; non-positive restores the
// default, unlimited. Over-budget fails 54P05. An open cursor keeps the budget it opened with.
func (s *Session) setMaxQueryMemoryBytesRaw(b int64) { s.engine.SetMaxQueryMemoryBytes(b) }
