package jed

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// The engine handle: session/transaction state, snapshot routing, host config, and reference-data
// introspection. This file holds the engine/sessionState/activeTx structs and SessionOptions/TxStatus, the
// constructors (newEngine/newSession), the snapshot routing that resolves a name to the right store —
// main vs session-temp vs attached database (working/tempSnap/attach*Snap, the scoped lkp*/write*
// helpers), the host configuration accessors (cost/work_mem/privileges/vars/timezone/DDL gates), and
// the Environment's loaded-data introspection and UpgradeCollations.

// Engine is the database handle: the last committed Snapshot plus, while a transaction is open,
// the writer's working snapshot (CLAUDE.md §3, transactions.md §2). Reads run against the visible
// snapshot — the open transaction's working if any, else committed; a write mutates working and
// commit swaps committed := working (rollback drops working, since committed was never touched).
// Every write — autocommit included — runs as a transaction, which unifies the two paths.
type engine struct {
	// createdMeta is the meta page of the image create just wrote, held until createVia has adopted
	// that image's catalog tree (file.go); nil otherwise.
	createdMeta []byte
	// planFrames is the parameter-planning frame stack (plan_params.go, estimator.md §6.1).
	planFrames []*planFrame
	// stmtParams, while a WITH runs its data-modifying parts, holds the statement-wide parameter
	// state those parts type into and bind from (plan_params.go, api.md §5).
	stmtParams *stmtParams
	// commitChanges reports the changed domains of the last commit (or host catalog op) to the shared
	// session, whose publish consumes and clears it so it persists only changed domains.
	commitChanges commitChangeSet
	committed     *snapshot
	// dirSynced is whether this single handle has made its file's directory entry durable; the first
	// durable commit after open does it once (storage.syncDirectoryOnce, validated-cow.md §3).
	dirSynced bool
	// explainActual is non-nil only while EXPLAIN ANALYZE executes its inner statement. Execution
	// records exact operator sub-meter snapshots here; ordinary statements pay only this nil check.
	explainActual *actualCostProfile
	// explainMarkOnly makes the uncorrelated pass mark subqueries without running the key-bound
	// ones, for DML EXPLAIN (markUncorrelatedForExplain).
	explainMarkOnly bool
	// attemptInits is the uncorrelated subqueries each open lane attempt ran, innermost attempt last
	// (grammar.md §26, cost.md §6.1). A discarded attempt clears their results, so the row path that
	// replaces it runs each one afresh at its own first use; an accepted one hands them to its
	// enclosing attempt.
	attemptInits [][]*initPlan
	// session is the DEFAULT SESSION (spec/design/session.md §2.1): the per-connection state this
	// handle runs statements through — the open transaction (the Idle/Open/Failed machine, §2.2),
	// the relocated settings (maxCost/maxSQLLength/workMem), the handle's Environment, and the
	// currval/lastval session state. A bare Engine IS committed storage + this one long-lived
	// stateful default session; the convenience methods operate on it. NewSession mints additional
	// independent sessions (run sequentially on this single-threaded handle by swapping in here).
	session sessionState
	// path is the backing file (empty for an in-memory database). Set by the host API
	// Open/Create (spec/design/api.md §2); Commit writes here.
	path string
	// spill is the scratch-file host spill and temp-table spill write to (spillhost.go). File hosts
	// set it independently of path (normally to the OS temp directory), so read-only database
	// directories are never spill targets. Nil for hosts with no spill backing (in-memory / OPFS).
	spill spillHost
	// pageSize is the page size this database serializes with (fixed for the life of a file).
	pageSize uint32
	// pageCount is the on-disk page high-water — the index an incremental commit extends at when the
	// free-list is exhausted (spec/fileformat/format.md). Set from the file's meta on Open, from the
	// initial image on Create; 0 (unused) for an in-memory database.
	pageCount uint32
	// freePages is the free-list (P6.2 + v25): page indices a prior root abandoned, reusable by the
	// next incremental commit (spec/fileformat/format.md *Reclamation*). Read from the persisted chain
	// on Open (v25 — meta offset 28), and returned to within-session by periodic compaction; drawn
	// lowest-first before the file is extended. A page leaves the list only by being allocated into a
	// new committed version, so it is reachable from no live snapshot and reuse is torn-write-safe. nil
	// for a freshly-created file (a from-scratch image leaks nothing).
	freePages []uint32
	// freeChain is the pages the persisted free-list chain occupies, or nil.
	freeChain *freeChain
	// liveAtCompaction is the live (reachable) page count recorded at this handle's last within-session
	// compaction — the cheap periodic trigger basis (v25): a bare-engine file commit re-runs the
	// reclamation walk only once the pages off the free list pass ~2× it, mirroring storage (shared.go). 0 for an
	// in-memory database (no persistence).
	liveAtCompaction uint32
	// live is the live-page accounting of the committed file state (spec/design/memory.md §8.7): read
	// from the meta at open and advanced by every file commit. Zero for an in-memory engine.
	live liveCount
	// freeGenTxid is the version the current freePages list is "as of" — the last compaction's txid, or
	// the committed version at open (every persisted free page is dead at the committed version). It gates
	// reuse under the reader-liveness watermark (transactions.md §8): a page dead at generation G is safe
	// to reuse only once no reader pins a version older than G. A bare single-handle engine has no live
	// registry (oldest_live == committed), so the gate always passes and the byte layout is unchanged.
	freeGenTxid uint64
	// incr is the incremental-reclamation state the load recovered (incr_reclaim.go).
	incr *incrState
	// paging is the shared paging context for a file-backed database (spec/design/pager.md): the open
	// pager (kept for the handle's life) + the bounded leaf buffer pool, shared with every table store
	// so reads fault OnDisk leaves through the one pool. The load reads pages through it and every
	// commit writes through it. nil for an in-memory database (persist is then a no-op); set by
	// Open/Create, dropped by Close.
	paging *sharedPaging
	// readOnly marks a handle opened read-only (spec/design/api.md §2.1, OpenOptions.ReadOnly).
	// A read-only handle behaves like PostgreSQL hot standby: every transaction defaults to READ
	// ONLY, an explicit READ WRITE request and any write statement are 25006, and the file is
	// opened without write access, so it is never written. Always false for an in-memory or
	// normally-opened database.
	readOnly bool
	// tempStorage is the SESSION-LOCAL temp domain's storage identity (temp-tables.md §6): the private
	// in-RAM memoryBlockStore + pager + pinned pool its temp tables ride, with within-session compaction
	// on — migrated to a scratch file with a bounded pool once it outgrows tempBuffers on a host with a
	// spill directory. Created lazily on the first session-local temp DDL (newTempStorage); nil until
	// then, and released (its scratch file closed) when the session closes (releaseTempDomain). Its
	// pageCount is the domain's footprint — the page-based temp ceiling.
	tempStorage *storage
	// openStreams counts this handle's live streaming cursors (Query's pull source, not a materialized
	// result). A streaming cursor pins a snapshot it faults lazily, so while one is open a temp-domain
	// compaction (adoptTemp → maybeCompact) must NOT reclaim pages — it could free one the cursor still
	// faults. Incremented when a streaming Rows opens, decremented on Close (single-threaded per handle).
	openStreams int
	// commitStagesRows is whether the last commitTx staged any record version into main (memory.md
	// §8.3): a commit that stages none — pure deletes and drops — may exceed max_storage_bytes so a full
	// database can be repaired. Read by Session.publish, which persists main after commitTx.
	commitStagesRows bool
	// stagedAttachments is the in-memory attachment commits the last commitTx staged
	// (attached-databases.md §5): their pages are in each attachment's block store, but its page
	// accounting and post-commit compaction are adopted only after main persists and the roots publish.
	// Taken by Session.publish; dropped (publishing nothing) on any failure before it.
	stagedAttachments []stagedCommit
	// core is the shared core this engine's session belongs to (attached-databases.md §5), or nil for a
	// bare/transient engine (a test engine, a snapshotEngine, committedEngine — none of which see
	// attachments). It is the engine's route to the core-owned attachment registry (core.attachments)
	// during a commit persist; the READ view of attachments is the pinned attachedCommitted below.
	core *sharedCore
	// attachedCommitted is the PINNED committed root of every host-attached DATABASE-scoped database
	// (attached-databases.md §5), keyed by exact name — this session's stable read view, snapshot
	// isolated: refreshed from core.roots.attached at each autocommit statement (refreshCommitted) and
	// pinned for the life of an explicit BEGIN block. nil/empty when nothing is attached. Session-local
	// temp is NOT here (it is on sessionState.tempCommitted); this is only the Database-scoped roots.
	attachedCommitted map[string]*snapshot
	// estimatorTouched de-duplicates per-relation revision advances within one top-level statement.
	// A data-modifying CTE may target the same table more than once; P2 advances it exactly once.
	estimatorTouched map[estimatorTouchedRelation]struct{}
	// viewTrace is non-nil only while a view body is planned at CREATE VIEW, view re-validation, or
	// a rename rewrite (spec/design/views.md §5–§8): the FROM items, columns, and `*` expansions the
	// planner binds. nil on every ordinary statement, which then pays one nil check.
	viewTrace *viewTrace
	// viewDepth is how many view references are being expanded inside one another right now
	// (views.md §4.1).
	viewDepth int
	// viewBase is the nesting depth, within the statement, at which the text being planned starts: 0
	// for the statement, else the depth of the view body being expanded (views.md §4.1).
	viewBase int
	// matviewFill is set while a materialized view's fill runs its internal INSERT, or its rename
	// renames the table half (materialized-views.md §3.1, §9): the one writer a materialized view's
	// table half admits.
	matviewFill bool
	// planShape is whether the planner is building a derived body's SHAPE (spec/design/planner.md
	// §3.2): a first plan read only for its output columns and pushability, then discarded and
	// planned again. A shape skips its own bodies' second planning and stage 3, so every derived body
	// is planned at most twice per enclosing planning and nesting depth d costs O(d²), not 2^d.
	planShape bool
	// cteExpansionOff is whether a FROM reference to a CTE inlined at its reference may NOT plan
	// that CTE's body there (spec/design/planner.md §3.4). Set while such a CTE's own definition is
	// planned, so the definition — which runs only if the reference is never expanded — expands
	// nothing, and a chain of such CTEs plans each body a bounded number of times.
	cteExpansionOff bool
	// viewExpansions is how many views the outermost view reference being expanded has expanded so
	// far, itself included (views.md §4.1): at most maxViewExpansions (54001).
	viewExpansions int
	// viewColumns holds the output columns of every view planned during the outermost view expansion
	// in progress, by view name: a view reference inside a shape reads them instead of planning the
	// view body again (planner.md §3.2), so a chain of d views is planned in O(d). Cleared when the
	// outermost expansion ends.
	viewColumns map[string]*valuesPlan
	// unseenFrames are the FROM relations hidden from the derived bodies being planned right now,
	// innermost last (spec/design/error-fields.md §11.8). Read only to build a hint.
	unseenFrames []unseenFrame
	// domainPlans is the statement-scoped cache of column domain check plans (domain.md §3).
	domainPlans domainPlanCache
	// domainPlanDepth is how deeply domain check plans are being built right now.
	domainPlanDepth int
}

type estimatorTouchedRelation struct {
	database string
	table    string
}

// SessionOptions configures a Session made by Database.Session. The zero value is a session
// with every default: unrestricted privileges, DDL allowed, UTC, and the default limits.
//
// The size and count limits follow the Unlimited rule: a positive value is the limit, 0 selects
// the default, Unlimited sets no limit, and any other negative value makes Database.Session fail
// with SQLSTATE 22023. Each limit has a Session setter of the same name.
type SessionOptions struct {
	// MaxCost limits each statement's deterministic execution cost (SQLSTATE 54P01 past it).
	// Default: Unlimited.
	MaxCost int64
	// LifetimeMaxCost limits the session's cumulative execution cost (SQLSTATE 54P02 once it is
	// reached). Default: Unlimited.
	LifetimeMaxCost int64
	// MaxSQLLength limits the bytes of SQL text a statement or script may have (SQLSTATE 54000).
	// Default: DefaultMaxSQLLength.
	MaxSQLLength int
	// MaxScalarBytes limits the bytes of values each statement computes (SQLSTATE 54P04).
	// Default: 64 MiB.
	MaxScalarBytes int64
	// MaxQueryMemoryBytes limits the memory each statement holds at once (SQLSTATE 54P05).
	// Default: Unlimited.
	MaxQueryMemoryBytes int64
	// WorkMem is the memory, in bytes, a sort or other blocking operator holds before it spills
	// to scratch storage. It never changes results or cost. Default: the handle's
	// OpenOptions.WorkMem (256 MiB unless set); Unlimited never spills.
	WorkMem int
	// TempBuffers is the memory, in bytes, the session's temporary tables keep resident before
	// they move to a scratch file. It never changes results or cost. Default: DefaultTempBuffers;
	// Unlimited keeps them resident.
	TempBuffers int
	// MaxTempStorageBytes limits the storage of the session's temporary tables (SQLSTATE 54P03).
	// Default: DefaultMaxTempStorageBytes.
	MaxTempStorageBytes int
	// LockTimeout bounds each wait for the writer slot (SQLSTATE 55P03 when it expires). Zero
	// waits without limit; a negative value is invalid. Positive fractions of a millisecond round
	// up.
	LockTimeout time.Duration
	// DefaultPrivileges is the set of table privileges every table grants the session. nil grants
	// all four; PrivSetEmpty.With(PrivSelect) makes a read-only session. Session.Grant and
	// Session.Revoke adjust single objects.
	DefaultPrivileges *PrivilegeSet
	// AllowDDL permits schema changes to persistent objects (SQLSTATE 42501 when denied).
	// nil allows them.
	AllowDDL *bool
	// AllowTempDDL permits creating and dropping the session's temporary tables. nil follows
	// AllowDDL. AllowDDL: new(false) with AllowTempDDL: new(true) lets an untrusted session use
	// private scratch tables only.
	AllowTempDDL *bool
	// AllowHostKernels permits CREATE FUNCTION … LANGUAGE internal to bind a host kernel (one
	// registered with EnvironmentBuilder.RegisterKernel, named component.name); binding one of
	// jed's own kernels needs AllowDDL alone (SQLSTATE 42501 when denied). nil follows AllowDDL.
	AllowHostKernels *bool
	// TimeZone is the session time zone: UTC, a fixed offset such as "+05:30", or a named zone
	// the database's Environment loads. "" selects UTC. Anything else makes Database.Session fail
	// with SQLSTATE 22023.
	TimeZone string
}

// TxStatus is a session's transaction state, as reported by [Session.Status]. It matches
// PostgreSQL's idle, in-transaction and failed-transaction connection states.
type TxStatus int

// The transaction states.
const (
	// TxIdle means no transaction is open; each statement runs in its own transaction
	// (autocommit).
	TxIdle TxStatus = iota
	// TxOpen means a transaction is open and no statement in it has failed.
	TxOpen
	// TxFailed means a statement failed inside the open transaction. Until the transaction ends,
	// every statement except COMMIT and ROLLBACK fails with SQLSTATE 25P02; either one ends it
	// and discards its changes.
	TxFailed
)

// String returns "Idle", "Open" or "Failed".
func (s TxStatus) String() string {
	switch s {
	case TxOpen:
		return "Open"
	case TxFailed:
		return "Failed"
	default:
		return "Idle"
	}
}

func txStatusOf(tx *activeTx) TxStatus {
	switch {
	case tx == nil:
		return TxIdle
	case tx.failed:
		return TxFailed
	default:
		return TxOpen
	}
}

// sessionState is the per-connection SESSION envelope (spec/design/session.md §2.1/§2.4): the
// configured, stateful context a host runs statements through, un-fused from the committed storage on
// Engine. It owns the open transaction (the Idle/Open/Failed machine), the relocated handle settings,
// the handle's Environment, and the currval/lastval session state. An Engine holds one as its default
// session; the host-facing Session (shared.go) wraps an Engine and exposes this envelope, delegating
// its setters/getters here. (Pre-§2.4 this type was the exported `Session`; the convergence renamed
// it and made the per-caller handle the public `Session`.)
type sessionState struct {
	// tx is the open transaction, or nil under autocommit (transactions.md §4.1); a single-statement
	// autocommit write opens one implicitly for its duration. The Idle/Open/Failed status (session.md
	// §2.2) is derived from this (txStatusOf).
	tx *activeTx
	// maxCost is the execution-cost ceiling (CLAUDE.md §13; spec/design/api.md §8), or 0 for
	// unlimited. Bounds every statement run on this session: its Meter aborts 54P01 the instant
	// accrued cost reaches it. The primary guard for untrusted queries.
	maxCost int64
	// All meters and frozen cursors of one statement share this allocation account.
	scalarBytes    *int64
	maxScalarBytes int64
	// stmtRng is the current statement's one StmtRng (entropy.md §5 "One StmtRng per statement"):
	// the once-resolved statement clock and the uuidv7 counter, shared by every evaluation the
	// statement makes. Replaced (never mutated in place) at each statement start like scalarBytes, so
	// a frozen cursor's session copy keeps its own statement's across later statements.
	stmtRng *stmtRng
	// txClock is the current transaction's clock cell (entropy.md §1, transactions.md §7): the
	// transaction clock the now() family reads, which each StmtRng refers to. Transaction state: a
	// fresh cell when an explicit block begins (beginTx) and, outside one, at each statement start
	// (the autocommit statement's own transaction); savepoints never touch it. Replaced, never reset
	// in place, so a cursor's StmtRng keeps its transaction's cell after the transaction ends.
	txClock *txClock
	// queryBytes is the current statement's live query-memory total and maxQueryMemoryBytes its
	// budget (<= 0 ⇒ unlimited), replaced at each statement start like scalarBytes
	// (spec/design/memory.md §2). A frozen cursor's session copy keeps its statement's account.
	queryBytes          *int64
	maxQueryMemoryBytes int64
	// queryFloor is the pending-write balance the current statement's account opened with (memory.md §7).
	queryFloor *int64
	// fkActionDepth bounds recursive generated referential-action statements (§6.6).
	fkActionDepth int
	// fkDeferredChecks holds foreign-key checks until the outermost generated referential-action
	// closure reaches its fixed point (§6.6) or, inside a data-modifying WITH, until the whole
	// statement has run (writable-cte.md §7). It is empty between statements.
	fkDeferredChecks []fkDeferredCheck
	// fkStatementDefer is set while a data-modifying WITH runs its sub-statements: every
	// foreign-key check is then queued in fkDeferredChecks and settled against the end state of the
	// whole statement, PostgreSQL's end-of-statement RI-trigger timing (writable-cte.md §7).
	fkStatementDefer bool
	// lifetimeMaxCost is the per-session cumulative cost budget (spec/design/session.md §5.4), or 0
	// for unlimited. Bounds the whole session: the instant lifetimeTotal reaches it the in-flight
	// statement aborts 54P02, and once spent every further statement is rejected 54P02 at admission.
	// Sibling to maxCost (one statement).
	lifetimeMaxCost int64
	// lifetimeTotal points at the session's running CUMULATIVE execution cost (spec/design/session.md
	// §5.4) — the gauge LifetimeCost reads and the 54P02 budget bounds. A *int64 (heap) shared with
	// every statement Meter, which live-charges into it, so partial cost of an aborted statement
	// counts; a pointer so the activate() VALUE swap of the session keeps the same counter. SESSION
	// state, not snapshot state: it does NOT roll back when a transaction rolls back.
	lifetimeTotal *int64
	// lane is the session's aggregate-lane tooling (batch.go): the counters the tests read and
	// the switch that turns the ceiling attempt off. Shared by pointer like lifetimeTotal.
	lane *laneTooling
	// cancel is the per-statement cancellation channel the ergonomic API arms for one statement
	// (spec/design/api.md §11.4): nil unless a host cancellation handle (Go context.Context, …) is
	// active. newMeter copies it into the statement's meter, whose execution loops sample it at bounded
	// intervals, so a flipped handle aborts a long-running statement (57014) — not only at the
	// cursor boundary. Set/cleared by engine.armCancel around a single statement (ergonomic.go); a
	// cached context Done channel check on the hot path.
	cancel <-chan struct{}
	// maxSQLLength is the maximum input SQL length in bytes (CLAUDE.md §13; cost.md §7); 0 =
	// unlimited; default DefaultMaxSQLLength (1 MiB). Over-limit input is rejected 54000 at parse,
	// before lexing.
	maxSQLLength int
	// lockTimeoutMs bounds the shared cross-process writer gate; zero waits indefinitely.
	lockTimeoutMs uint64
	// workMem is the work-memory budget in bytes (spec/design/spill.md §2): the memory a blocking
	// operator (the ORDER BY external merge sort) holds before it spills. 0 = unlimited; default
	// DefaultWorkMem. Never changes what a query observes (spill.md §6); an in-memory database
	// ignores it.
	workMem int
	// env is the handle's Environment (spec/design/environment.md): the loaded collation/property/zone
	// data, the host functions, and the random + clock sources the uuid generators / clock functions
	// read. Shared by every session, temp domain, and attachment of the handle; never nil.
	env *Environment
	// sessionSeq is the SESSION currval state (sequences.md §6): the last value nextval/setval(…,true)
	// produced IN THIS SESSION for each sequence (exact name). NOT in the snapshot, NOT persisted.
	sessionSeq map[string]int64
	// sessionLastName is the SESSION lastval state (sequences.md §6): the exact name of the
	// sequence the most recent nextval (of any sequence) ran on — "" before the first nextval.
	sessionLastName string
	// pendingSeq is the per-STATEMENT running sequence advances (sequences.md §4); flushed into the
	// working snapshot on success, discarded on error (the transactional rollback of the advance, §5).
	pendingSeq map[string]*sequenceDef
	// pendingCurrval is the per-STATEMENT running currval updates → flushed into sessionSeq on success.
	pendingCurrval map[string]int64
	// pendingLastName is the per-STATEMENT running lastval update → flushed into sessionLastName.
	pendingLastName string
	// privileges is the authorization envelope (spec/design/session.md §5.3): the GRANT/REVOKE-style
	// per-object privilege model the host configures and the engine enforces (42501) at name
	// resolution. A fresh session is fully permissive (every table privilege, every function EXECUTE).
	privileges Privileges
	// allowDDL governs whether PERSISTENT DDL (CREATE/DROP/ALTER of persistent relations) is permitted
	// on this session (§5.3); a denied schema change is 42501. Default on. Its scope narrows with
	// temporary tables (temp-tables.md §5): allowTempDDL is the temp-scoped sibling gate.
	allowDDL bool
	// allowTempDDL governs whether session-local TEMPORARY-table DDL is permitted
	// (spec/design/temp-tables.md §5); a denied temp DDL is 42501. Resolved at session creation from
	// SessionOptions.AllowTempDDL (defaulting to allowDDL's value when unset).
	allowTempDDL bool
	// allowHostKernels governs whether a function definition may bind a host kernel
	// (builtin-registration.md D12 item 5, session.md §5.3); resolved at session creation from
	// SessionOptions.AllowHostKernels, defaulting to allowDDL's value when unset.
	allowHostKernels bool
	// tempBuffers is the per-session temp-table RESIDENT budget in BYTES (temp-tables.md §6); 0 ⇒
	// never spill.
	tempBuffers int
	// maxTempStorageBytes is the per-session temp-table storage CEILING in BYTES (temp-tables.md §7);
	// 0 ⇒ unlimited. An over-ceiling temp write aborts 54P03.
	maxTempStorageBytes int
	// tempCommitted is the session-local temporary-table catalog + stores (spec/design/temp-tables.md
	// §2): a Snapshot holding only this session's temp tables, their stores, and their (UNIQUE) index
	// stores. NEVER serialized — only Engine.committed is written to the file, so a temp table makes
	// ZERO file writes. Private to this Session (it carries across the additional-session swap and is
	// invisible to other sessions), and dropped wholesale when the session is. Transactional like the
	// main snapshot: an open transaction clones it into activeTx.tempWorking, which a successful COMMIT
	// adopts back here and a ROLLBACK discards.
	tempCommitted *snapshot
	// vars are the session variables (spec/design/session.md §6.1): PostgreSQL's GUC model scoped to
	// the session — a string→string map (PG GUCs are all text) the host sets (SetVar/ResetVar) and SQL
	// reads with current_setting. Custom (dotted) names only in v1. SESSION state, not snapshot state:
	// it does NOT roll back with a transaction (PG SET SESSION). The map is a reference type, so the
	// activate() value swap keeps each session's own map (like the privilege envelope).
	vars map[string]string
	// timeZone is the resolved session time zone (spec/design/session.md §6.2, timezones.md §9.4): the
	// zone a timestamptz is decomposed in by date_trunc / EXTRACT / the cross-family casts. Resolved
	// once (from SessionOptions.TimeZone at mint, or SetTimeZone) to a cheap zoneRef (UTC = Fixed 0);
	// the evaluator reads it via the active session. SESSION state (no storage effect).
	timeZone zoneRef
	// readPin is the read pin for a data-modifying WITH statement (spec/design/writable-cte.md §2):
	// the single pre-statement snapshot of every database domain (main, session-local temp, each host
	// attachment) that every sub-statement reads, so the data-modifying CTEs and the primary cannot
	// observe each other's table writes (their writes still accumulate into the transaction's working
	// sets). Set by the writable-CTE orchestrator before the first sub-statement runs and cleared when
	// it finishes (success or error); nil for every other statement, where reads fall through to the
	// working/committed snapshots as usual (readSnap, tempSnap, attachReadSnap).
	readPin *readPin
}

// requireCustomVarName validates + canonicalizes a session-variable name (spec/design/session.md
// §6.1). A variable must be namespaced like a PostgreSQL custom GUC — a dotted name (myapp.tenant);
// a non-dotted name would be a built-in setting, and v1 exposes none through this map (the time_zone
// built-in is a separate slice), so it is 42704. Returns the case-folded (lowercase, PG GUC names are
// case-insensitive) map key.
func requireCustomVarName(name string) (string, error) {
	if strings.Contains(name, ".") {
		return strings.ToLower(name), nil
	}
	return "", newError(UndefinedObject, "unrecognized configuration parameter: "+name)
}

// newSession builds a fresh default session over env: no open transaction, default settings, empty
// state.
func newSession(env *Environment) sessionState {
	s, err := newSessionWithOptions(SessionOptions{}, env)
	if err != nil {
		panic(err) // The default settings are always valid.
	}
	return s
}

// newSessionWithOptions builds a session configured from opts (spec/design/session.md §2.1). A zero
// MaxSQLLength or WorkMem takes its default; the rest of the per-connection state starts empty. env
// is the handle's Environment (never nil).
func newSessionWithOptions(opts SessionOptions, env *Environment) (sessionState, error) {
	if err := validateDuration("LockTimeout", opts.LockTimeout); err != nil {
		return sessionState{}, err
	}
	tzName := opts.TimeZone
	if tzName == "" {
		tzName = "UTC"
	}
	zr, ok := env.resolveZone(tzName)
	if !ok {
		return sessionState{}, newError(InvalidParameterValue, fmt.Sprintf("time zone %q not recognized", tzName))
	}
	opts, err := opts.sessionLimits()
	if err != nil {
		return sessionState{}, err
	}
	s := sessionState{
		maxCost:             opts.MaxCost,
		maxScalarBytes:      opts.MaxScalarBytes,
		maxQueryMemoryBytes: opts.MaxQueryMemoryBytes,
		lifetimeMaxCost:     opts.LifetimeMaxCost,
		lifetimeTotal:       new(int64),
		lane:                new(laneTooling),
		maxSQLLength:        opts.MaxSQLLength,
		lockTimeoutMs:       durationMillis(opts.LockTimeout),
		workMem:             opts.WorkMem,
		privileges:          newPrivileges(),
		allowDDL:            true,
		tempBuffers:         opts.TempBuffers,
		maxTempStorageBytes: opts.MaxTempStorageBytes,
		tempCommitted:       newSnapshot(env),
		vars:                map[string]string{},
		env:                 env,
	}
	if opts.DefaultPrivileges != nil {
		s.privileges.setDefaultTable(*opts.DefaultPrivileges)
	}
	if opts.AllowDDL != nil {
		s.allowDDL = *opts.AllowDDL
	}
	// Back-compat default-inheritance (temp-tables.md §5): an unset AllowTempDDL takes allowDDL's value
	// (resolved above), so a session configured before temp tables existed behaves exactly as it did
	// (one gate governing all DDL).
	s.allowTempDDL = s.allowDDL
	if opts.AllowTempDDL != nil {
		s.allowTempDDL = *opts.AllowTempDDL
	}
	s.allowHostKernels = s.allowDDL
	if opts.AllowHostKernels != nil {
		s.allowHostKernels = *opts.AllowHostKernels
	}
	s.timeZone = zr
	return s, nil
}

// SetTimeZone sets the session time zone (spec/design/session.md §6.2, timezones.md §9.4): the zone a
// timestamptz is decomposed in. Accepts UTC, a fixed ±HH:MM offset, or a named IANA zone a loaded JTZ
// bundle provides; a name no bundle provides (and not a built-in) is 22023, the value unchanged.
func (s *sessionState) SetTimeZone(zone string) error {
	zr, ok := s.env.resolveZone(zone)
	if !ok {
		return newError(InvalidParameterValue, fmt.Sprintf("time zone %q not recognized", zone))
	}
	s.timeZone = zr
	return nil
}

// activeTx is an open transaction (spec/design/transactions.md §4.2). writable is the access mode
// (READ WRITE vs READ ONLY — a write in a READ ONLY block is 25006); failed marks an aborted block
// (every later statement but COMMIT/ROLLBACK is 25P02 — §6). working is the transaction's snapshot:
// a writable tx mutates it in place and publishes it at commit; a read-only tx reads it unchanged
// (read-your-snapshot, §4.3). committed is untouched until commit, so ROLLBACK just drops this.
type activeTx struct {
	writable bool
	failed   bool
	working  *snapshot
	// savedSessionSeq / savedSessionLastName capture the handle's currval/lastval session state
	// (spec/design/sequences.md §6) when this transaction opened. A nextval/setval inside the block
	// updates the handle's session state per-statement (so an in-block currval sees its own
	// advance), but those updates must ROLL BACK with the transaction (§5) — so ROLLBACK (and a
	// failed/read-only COMMIT) restores these, while a successful COMMIT keeps the advanced state.
	savedSessionSeq      map[string]int64
	savedSessionLastName string
	// tempWorking is the transaction's working copy of the session's temp-table snapshot
	// (spec/design/temp-tables.md §5): cloned from Session.tempCommitted at tx open (cheap — persistent
	// stores clone O(1)), mutated by temp DDL/DML, adopted back into tempCommitted on a successful COMMIT
	// and discarded on ROLLBACK. The temp analogue of working, kept SEPARATE so it is never serialized.
	tempWorking *snapshot
	// mainDirty is whether this transaction mutated the MAIN (persistent) snapshot — set by
	// (*Engine).workingMut. Drives the commit's persist decision so a transaction that touched ONLY
	// temp tables makes zero file writes (temp-tables.md §2).
	mainDirty bool
	// tempDirty is whether this transaction mutated the SESSION-LOCAL TEMP snapshot — set by the temp
	// write funnels. With mainDirty it decides whether COMMIT persists the main image (a pure-temp
	// commit skips it; unchanged domains are refined by snapshot.changedSince).
	tempDirty bool
	// attachWorking is the transaction's working copy of a host-attached database's snapshot
	// (attached-databases.md §5), keyed by exact attachment name — the attachment analogue of
	// tempWorking. Cloned lazily from engine.attachedCommitted[name] on the first write to that
	// attachment (attachWriteSnap), so a read-only cross-attachment query allocates nothing here.
	// Adopted into engine.attachedCommitted + persisted+published on a successful COMMIT, discarded on
	// ROLLBACK. nil until an attachment is written.
	attachWorking map[string]*snapshot
	// attachDirty records which attachments this transaction mutated (exact name → true), the
	// per-attachment analogue of mainDirty/tempDirty — the set the commit persists + publishes.
	attachDirty map[string]bool
	// savepoints is the block's savepoint stack, oldest first (spec/design/transactions.md §11).
	// SAVEPOINT pushes a frame, RELEASE truncates to below the newest frame of that name, ROLLBACK TO
	// restores the newest frame of that name and truncates to just above it.
	savepoints []*savepointFrame
}

// savepointFrame is one savepoint's marked state (spec/design/transactions.md §11): every piece of
// the open transaction a statement can change, captured at SAVEPOINT. The snapshots are clones —
// O(1) per store, sharing every unchanged node with working, and cloning freezes working's mutation
// generation so later writes path-copy rather than touch the frame. Restoring the snapshots restores
// the table/index roots, the catalog (DDL), sequences, statistics and estimator revisions, temp
// tables, attachment writes, and the staged pending-write bytes (memory.md §7) at once.
type savepointFrame struct {
	name            string
	working         *snapshot
	tempWorking     *snapshot
	attachWorking   map[string]*snapshot
	mainDirty       bool
	tempDirty       bool
	attachDirty     map[string]bool
	sessionSeq      map[string]int64
	sessionLastName string
}

// NewEngine builds an empty in-memory database over a fresh empty Environment.
func newEngine() *engine {
	return withPageSize(DefaultPageSize)
}

// WithPageSize returns an in-memory handle that serializes at pageSize. The page-backed B-tree's
// fan-out tracks the page size (spec/fileformat/format.md), so the in-memory tree must be built at
// the size it will serialize to — this builds fixtures / tests a non-default page size; a normal
// in-memory database uses NewEngine (the default page size).
func withPageSize(pageSize uint32) *engine {
	db := newEngineIn(NewEnvironment())
	db.pageSize = pageSize
	return db
}

// newEngineIn builds an empty in-memory database whose handle uses env.
func newEngineIn(env *Environment) *engine {
	return &engine{committed: newSnapshot(env), pageSize: DefaultPageSize, session: newSession(env)}
}

// inputZone is the session zone as a text-input context (timezones.md §9.3): every parse of an
// offset-less timestamptz string — literal, assignment, bound parameter, container text — reads it.
func (db *engine) inputZone() *inputZone {
	return &inputZone{zone: db.session.timeZone, prop: db.session.env.propertyTable(), db: db}
}

// meteredInputZone is inputZone for a store under meter m: a host typmod_apply call it makes charges
// m (host-types.md §2.5).
func (db *engine) meteredInputZone(m *costMeter) *inputZone {
	iz := db.inputZone()
	iz.meter = m
	return iz
}

// readSnap is the snapshot a read sees: the read pin if one is set (a data-modifying WITH statement
// pins the pre-statement snapshot so every sub-statement reads it — writable-cte.md §2), else the
// open transaction's working (read-your-writes for a writable tx; the pinned snapshot for a
// read-only tx), else the committed snapshot.
func (db *engine) readSnap() *snapshot {
	if db.session.readPin != nil {
		return db.session.readPin.main
	}
	return db.mainUnpinnedSnap()
}

// readPin is a writable-CTE read pin (spec/design/writable-cte.md §2): the pre-statement snapshot of
// each database domain a statement can read. A statement cannot attach or detach a database, so the
// attachment set is fixed for the pin's lifetime.
type readPin struct {
	main     *snapshot
	temp     *snapshot
	attached map[string]*snapshot
}

// captureReadPin captures the writable-CTE read pin: the current read snapshot of main, the
// session-local temp domain, and every host attachment.
func (db *engine) captureReadPin() *readPin {
	attached := make(map[string]*snapshot, len(db.attachedCommitted))
	for name := range db.attachedCommitted {
		attached[name] = db.attachUnpinnedSnap(name).clone()
	}
	return &readPin{
		main:     db.mainUnpinnedSnap().clone(),
		temp:     db.tempUnpinnedSnap().clone(),
		attached: attached,
	}
}

// mainUnpinnedSnap is the main snapshot ignoring any writable-CTE read pin: the open transaction's
// working, else the committed snapshot. Foreign-key checks read it (and its temp analogue) so they see
// the statement's end state rather than the pre-statement pin (writable-cte.md §2).
func (db *engine) mainUnpinnedSnap() *snapshot {
	if db.session.tx != nil {
		return db.session.tx.working
	}
	return db.committed
}

// columnCollations resolves each column's frozen collation (Column.Collation, the name) to its
// baked table, indexed by column ordinal — nil for a C / non-text column (the fast path). The key
// encoders (§2.12) consult colls[ci] to pick a text column's key form.
func (db *engine) ensureCollationsWritable(columns []catColumn) error {
	// Refuse a WRITE that would maintain a collated B-tree under a version-skewed collation (the
	// slice-2d verdict, spec/design/collation.md §12/§14): if any of columns carries a collation the
	// file pinned to a different (unicode, cldr) than the loaded bundle provides, an
	// insert/update/delete/index-build would mix two orderings in one tree and corrupt it, so the
	// whole table is read-only until the host operation upgrade_collations
	// rebuilds + re-pins it (SQL REINDEX refuses a skewed table). XX002,
	// naming the collation + both versions. Reads never call this — they recompute against the loaded
	// table (the heap-scan fallback, compatibility.md §8). Per-table granularity: one skewed column
	// collation makes the table read-only (finer per-index gating is a follow-on).
	snap := db.readSnap()
	for i := range columns {
		if columns[i].Collation == "" {
			continue
		}
		if fu, fc, lu, lc, skewed := snap.collationSkew(columns[i].Collation); skewed {
			return newError(CollationVersionMismatch, fmt.Sprintf(
				"collation %q version mismatch: this database's keys were built under %s/%s but the "+
					"loaded bundle is %s/%s; tables using it are read-only until the host operation "+
					"upgrade_collations rebuilds them",
				columns[i].Collation, fu, fc, lu, lc,
			))
		}
	}
	return nil
}

func (db *engine) columnCollations(columns []catColumn) []*compiledCollation {
	snap := db.readSnap()
	out := make([]*compiledCollation, len(columns))
	for i := range columns {
		if columns[i].Collation != "" {
			out[i] = snap.resolveCollation(columns[i].Collation)
		}
	}
	return out
}

// relationSnap is the relation-owning read snapshot for planner/ANALYZE metadata. A bare name uses
// the same temp-first rule as lkpTableScoped/lkpStoreScoped.
func (db *engine) relationSnap(scope *string, table string) *snapshot {
	if scope != nil {
		return db.snapForScope(*scope)
	}
	if _, ok := db.tempSnap().table(table); ok {
		return db.tempSnap()
	}
	return db.readSnap()
}

func (db *engine) columnCollationsScoped(scope *string, table string, columns []catColumn) []*compiledCollation {
	snap := db.relationSnap(scope, table)
	out := make([]*compiledCollation, len(columns))
	for i := range columns {
		if columns[i].Collation != "" {
			out[i] = snap.resolveCollation(columns[i].Collation)
		}
	}
	return out
}

func (db *engine) columnStatisticsScoped(scope *string, table string, column int) *columnStatistics {
	snap := db.relationSnap(scope, table)
	definition := snap.tables[table]
	if definition == nil || column < 0 || column >= len(definition.Columns) {
		return nil
	}
	if name := definition.Columns[column].Collation; name != "" {
		if _, _, _, _, skewed := snap.collationSkew(name); skewed {
			return nil
		}
	}
	if definition.Columns[column].Type.customKeyUnavailable() {
		return nil // its persisted values carry no keys (host-types.md §9)
	}
	return snap.columnStatistics(table, column)
}

// collatedTextKey is the order-preserving key body for a text value (encoding.md §2.12): the
// collation's UCA sort key when coll is non-nil (a non-C collated column), else the C
// text-terminated-escape body (§2.4). The sort key can fail (0A000) on a code point the collation
// does not map — propagated, so a collated INSERT of an unmapped string aborts the write.
func collatedTextKey(coll *compiledCollation, s string) ([]byte, error) {
	if coll != nil {
		return sortKey(coll, s)
	}
	return encodeTerminated([]byte(s)), nil
}

// tempDomainPaging returns the MemoryBlockStore paging context for the session-local temp domain
// (temp-tables.md §6), lazily creating the domain's storage identity (newTempStorage — a private
// in-RAM store + pinned pool with within-session compaction on) on first use.
func (db *engine) tempDomainPaging() *sharedPaging {
	if db.tempStorage == nil {
		db.tempStorage = newTempStorage(db.pageSize)
	}
	return db.tempStorage.paging
}

// releaseTempDomain drops the session-local temp domain when its session closes (temp-tables.md §4/§6):
// the temp tables go with the session, and the domain's store is closed — for a spilled domain that
// closes (and, where it could not be unlinked while open, removes) its scratch file; an in-RAM store's
// close is a no-op. A streaming cursor still open over the domain faults through its store, so then the
// store is left to the garbage collector (an os.File closes its descriptor when collected, and the
// scratch file is already unlinked on Unix). Idempotent.
func (db *engine) releaseTempDomain() {
	if db.tempStorage == nil {
		return
	}
	if db.openStreams == 0 {
		_ = db.tempStorage.paging.close()
	}
	db.tempStorage = nil
	db.session.tempCommitted = newSnapshot(db.session.env)
}

// working is the snapshot a write mutates — the open transaction's working. A write only ever runs
// with a transaction open (autocommit opens one implicitly), so tx is non-nil here.
func (db *engine) working() *snapshot {
	// Mark the main image dirty so the commit knows to persist it; a temp-only transaction never
	// reaches here (it writes via the temp funnels) and so makes zero file writes (temp-tables.md §2).
	db.session.tx.mainDirty = true
	return db.session.tx.working
}

// tempSnap is the session's temp-table snapshot for READS (spec/design/temp-tables.md §2): the temp
// half of the writable-CTE read pin if one is set (writable-cte.md §2), else the open transaction's
// tempWorking, else the session's committed temp state. The temp analogue of readSnap.
func (db *engine) tempSnap() *snapshot {
	if db.session.readPin != nil {
		return db.session.readPin.temp
	}
	return db.tempUnpinnedSnap()
}

// tempUnpinnedSnap is the temp snapshot ignoring any writable-CTE read pin — the temp analogue of
// mainUnpinnedSnap.
func (db *engine) tempUnpinnedSnap() *snapshot {
	if db.session.tx != nil {
		return db.session.tx.tempWorking
	}
	return db.session.tempCommitted
}

// isTempTable reports whether name resolves to a SESSION-LOCAL temporary table in the visible temp
// snapshot (spec/design/temp-tables.md §3). Preclude-overlaps guarantees a name is temp XOR
// persistent, so this is the routing predicate the table/store funnels use.
func (db *engine) isTempTable(name string) bool {
	_, ok := db.tempSnap().table(name)
	return ok
}

// stampDatabase stamps DatabaseName on an error a statement targeting qualifier.table raised
// (spec/design/error-fields.md §12): the database holding the error's TableName — the qualifier when
// the statement named one, else `temp` for a session-local temporary table and `main` otherwise (a
// bare name reaches only those two, attached-databases.md §3). An error with no TableName, or one
// whose database an inner site already named, passes through.
func (db *engine) stampDatabase(qualifier *string, err error) error {
	var e *EngineError
	if !errors.As(err, &e) || e.TableName == "" || e.DatabaseName != "" {
		return err
	}
	switch {
	case qualifier != nil:
		e.DatabaseName = *qualifier
	case db.isTempTable(e.TableName):
		e.DatabaseName = "temp"
	default:
		e.DatabaseName = "main"
	}
	return err
}

// checkTableQualifier validates an optional database qualifier on a table reference against the
// implicit scope (spec/design/attached-databases.md §3, Slice 1a). A qualified name reaches a specific
// database: `main` (the file / persistent database) or `temp` (the session-local domain) — the two
// reserved implicit qualifiers this slice recognizes; a host-attached database arrives in Slice 1b, so
// any other qualifier is 42P01 "database … is not attached". Because jed precludes overlaps (a name is
// temp XOR persistent within a session, §3), a valid qualifier resolves to the SAME store the bare name
// would, so this is a VALIDATION GATE, not a routing change: it asserts the named relation lives in the
// claimed database (else 42P01), and the downstream temp-first funnel then resolves it to the matching
// scope. A nil qualifier (a bare, implicit-scope name) always passes. The qualifier is matched
// by exact name (unquoted identifiers fold to lower case).
func (db *engine) checkTableQualifier(qualifier *string, name string) error {
	if qualifier == nil {
		return nil
	}
	switch *qualifier {
	case "temp":
		if !db.isTempTable(name) {
			return newError(UndefinedTable, `relation "temp.`+name+`" does not exist`)
		}
	case "main":
		if _, ok := db.readSnap().table(name); !ok {
			return newError(UndefinedTable, `relation "main.`+name+`" does not exist`)
		}
	default:
		snap := db.attachReadSnap(*qualifier)
		if snap == nil {
			return newError(UndefinedTable, `database "`+*qualifier+`" is not attached`)
		}
		if _, ok := snap.table(name); !ok {
			return newError(UndefinedTable, `relation "`+*qualifier+`.`+name+`" does not exist`)
		}
	}
	return nil
}

// checkAttachmentWritable rejects a WRITE (DML or DDL) targeting a READ-ONLY host attachment with 25006
// (attached-databases.md §4), before any I/O. A nil scope, or `main`/`temp` (never read-only via a
// qualifier — the read-only handle path is separate), or a read-write attachment passes. Unknown
// attachments are caught by the qualifier gate, so this only inspects the attachment's mode.
func (db *engine) checkAttachmentWritable(scope *string) error {
	if scope == nil || db.core == nil {
		return nil
	}
	name := *scope
	if name == "main" || name == "temp" {
		return nil
	}
	if att := db.core.attachment(name); att != nil && att.mode == attachReadOnly {
		return newError(ReadOnlySQLTransaction,
			`cannot write to read-only database "`+*scope+`"`)
	}
	return nil
}

// isReservedScope reports whether a database qualifier names one of the two implicit reserved scopes
// `main` / `temp` (attached-databases.md §3), which resolve to the SAME store the bare name would — so
// a qualified reference to one keeps every existing fast path. A nil qualifier (a bare implicit-scope
// name) counts as reserved for routing: it too keeps the temp-first funnels.
func isReservedScope(q *string) bool {
	if q == nil {
		return true
	}
	switch *q {
	case "main", "temp":
		return true
	}
	return false
}

// isAttachmentScope reports whether a database qualifier names a HOST-ATTACHED database (not nil, not
// reserved main/temp) — the case that routes to the attachment registry rather than the implicit
// temp-first funnels, and the case that gates off index-bound pushdown / cross-scope catalog lookups
// this slice (attached-databases.md §8).
func isAttachmentScope(q *string) bool { return !isReservedScope(q) }

// isAttachment reports whether this relation targets a host-attached database (attached-databases.md
// §3) rather than the implicit main/temp scope. Index/PK/GiST/GIN bound pushdown is gated off for
// attachment relations this slice: the bounded-scan exec path resolves index stores through the
// UNSCOPED lkpIndexStore funnel, so an attachment relation must full-scan (correct, perf-only — index
// acceleration for attachments is a Slice 1b perf follow-on). A full scan reads the scoped store.
func (rel scopeRel) isAttachment() bool { return isAttachmentScope(rel.db) }

// attachReadSnap returns the READ snapshot of a host-attached database (attached-databases.md §5) — the
// transaction's working clone if this tx wrote it, else the pinned committed root (attachedCommitted).
// nil when no attachment is named `name` (the caller raises 42P01). name is the exact name.
func (db *engine) attachReadSnap(name string) *snapshot {
	if db.session.readPin != nil {
		return db.session.readPin.attached[name]
	}
	return db.attachUnpinnedSnap(name)
}

// attachUnpinnedSnap is an attachment's READ snapshot ignoring any writable-CTE read pin.
func (db *engine) attachUnpinnedSnap(name string) *snapshot {
	if db.session.tx != nil {
		if ws := db.session.tx.attachWorking[name]; ws != nil {
			return ws
		}
	}
	return db.attachedCommitted[name]
}

// attachWriteSnap returns the WRITE snapshot of a host-attached database, cloning the pinned committed
// root into the transaction's per-attachment working set on first write and marking it dirty (the
// attachment analogue of working()/tempWorking). Returns nil if the attachment is unknown (unreachable
// after the qualifier gate). name is the exact name.
func (db *engine) attachWriteSnap(name string) *snapshot {
	tx := db.session.tx
	if tx.attachWorking == nil {
		tx.attachWorking = make(map[string]*snapshot)
		tx.attachDirty = make(map[string]bool)
	}
	if ws := tx.attachWorking[name]; ws != nil {
		tx.attachDirty[name] = true
		return ws
	}
	base := db.attachedCommitted[name]
	if base == nil {
		return nil
	}
	ws := base.clone()
	tx.attachWorking[name] = ws
	tx.attachDirty[name] = true
	return ws
}

// attachPageSize is the page size of a host attachment's OWN page space (attached-databases.md §2) —
// used to build its NEW stores (CREATE TABLE / CREATE INDEX) at the size its commit serializes to. A
// FILE attachment carries its own page size, baked into the file, which may differ from main's; an
// in-memory attachment matches main. The attachment is known to exist (the qualifier gate passed).
func (db *engine) attachPageSize(name string) uint32 {
	return db.core.attachment(name).storage.pageSize
}

// attachReadView returns the current READ view of every attached database — the transaction's working
// clone where this tx wrote it, else the pinned committed root — as one frozen map. Used to freeze a
// snapshotEngine's attachment view (whose own tx is nil, so it reads straight from this map). Returns
// attachedCommitted directly when no attachment has been written this tx (the common case, no alloc).
func (db *engine) attachReadView() map[string]*snapshot {
	tx := db.session.tx
	if tx == nil || len(tx.attachWorking) == 0 {
		return db.attachedCommitted
	}
	view := make(map[string]*snapshot, len(db.attachedCommitted)+len(tx.attachWorking))
	for k, v := range db.attachedCommitted {
		view[k] = v
	}
	for k, v := range tx.attachWorking {
		view[k] = v
	}
	return view
}

// snapForScope returns the READ snapshot for an explicit database qualifier (attached-databases.md §3):
// `main` / `temp` / a host attachment. Used only when scope != nil; a nil scope keeps the bare
// temp-first funnels (a name is temp XOR persistent). nil for an unknown attachment (the qualifier gate
// already raised 42P01, so unreachable in practice).
//
// This funnel IS where Slice 1c's "temp is an implicit in-memory attachment" reframe is realized
// (attached-databases.md §6): `temp`, `main`, and every host attachment resolve through one
// scoped-routing path, so a temp table is a citizen of the same mechanism an attachment is. What stays
// deliberately distinct is temp's *lifecycle* — it is SESSION-SCOPED (tempSnap reads session-private
// state; commit lands on session.tempCommitted with no cross-session roots publish; its reclamation
// watermark is db.openStreams, not the Database-wide live registry). That divergence is correct, not a
// gap: relocating temp into the Database-scoped attachment registry would re-share it across sessions
// (what Slice 0 removed). So temp routes like an attachment here but keeps its own home.
func (db *engine) snapForScope(scope string) *snapshot {
	switch scope {
	case "temp":
		return db.tempSnap()
	case "main":
		return db.readSnap()
	default:
		return db.attachReadSnap(scope)
	}
}

// lkpTableScoped resolves a table's catalog entry honoring an explicit database qualifier
// (attached-databases.md §3); a nil scope keeps the bare temp-first walk.
func (db *engine) lkpTableScoped(scope *string, name string) (*catTable, bool) {
	if scope == nil {
		return db.lkpTable(name)
	}
	snap := db.snapForScope(*scope)
	if snap == nil {
		return nil, false
	}
	return snap.table(name)
}

// lkpStoreScoped resolves a table's READ store honoring an explicit database qualifier; nil scope keeps
// the bare temp-first funnel.
func (db *engine) lkpStoreScoped(scope *string, name string) *tableStore {
	if scope == nil {
		return db.lkpStore(name)
	}
	snap := db.snapForScope(*scope)
	if snap == nil {
		return nil
	}
	return snap.store(name)
}

// writeStoreScoped resolves a table's WRITE store honoring an explicit database qualifier, marking the
// right domain dirty (main / temp / the attachment); nil scope keeps the bare temp-first funnel.
func (db *engine) writeStoreScoped(scope *string, name string) *tableStore {
	net := db.session.netStaging()
	store := db.writeStoreScopedRaw(scope, name)
	store.setNetStaging(net)
	return store
}

func (db *engine) writeStoreScopedRaw(scope *string, name string) *tableStore {
	if scope == nil {
		return db.writeStore(name)
	}
	switch *scope {
	case "temp":
		db.session.tx.tempDirty = true
		return db.session.tx.tempWorking.store(name)
	case "main":
		return db.working().store(name)
	default:
		ws := db.attachWriteSnap(*scope)
		if ws == nil {
			return nil
		}
		return ws.store(name)
	}
}

// markEstimatorMutation advances the target persistent relation's transactional cache revision once
// for this top-level statement. Temp relations remain uncacheable and need no signature. Calling it
// only after phase-2 DML changed at least one row preserves no-op statements' revision.
func (db *engine) markEstimatorMutation(scope *string, table string) {
	database := "main"
	if scope == nil {
		if db.isTempTable(table) {
			db.session.tx.tempDirty = true
			db.session.tx.tempWorking.markStatisticsStale(table)
			return
		}
	} else {
		database = *scope
		if database == "temp" {
			db.session.tx.tempDirty = true
			db.session.tx.tempWorking.markStatisticsStale(table)
			return
		}
	}
	key := estimatorTouchedRelation{database: database, table: table}
	if db.estimatorTouched == nil {
		db.estimatorTouched = make(map[estimatorTouchedRelation]struct{})
	}
	if _, seen := db.estimatorTouched[key]; seen {
		return
	}
	db.estimatorTouched[key] = struct{}{}
	if database == "main" {
		snap := db.working()
		snap.bumpEstimatorRevision(table)
		snap.markStatisticsStale(table)
		return
	}
	if snap := db.attachWriteSnap(database); snap != nil {
		snap.bumpEstimatorRevision(table)
		snap.markStatisticsStale(table)
	}
}

// lkpIndexStoreScoped / writeIndexStoreScoped are the index-store analogues of lkpStoreScoped /
// writeStoreScoped: an index belongs to the same database as its table, so the DML target's scope
// routes them. nil scope keeps the bare temp-first funnel.
func (db *engine) lkpIndexStoreScoped(scope *string, nameKey string) *tableStore {
	if scope == nil {
		return db.lkpIndexStore(nameKey)
	}
	snap := db.snapForScope(*scope)
	if snap == nil {
		return nil
	}
	return snap.indexStore(nameKey)
}

func (db *engine) writeIndexStoreScoped(scope *string, nameKey string) *tableStore {
	net := db.session.netStaging()
	store := db.writeIndexStoreScopedRaw(scope, nameKey)
	store.setNetStaging(net)
	return store
}

func (db *engine) writeIndexStoreScopedRaw(scope *string, nameKey string) *tableStore {
	if scope == nil {
		return db.writeIndexStore(nameKey)
	}
	switch *scope {
	case "temp":
		db.session.tx.tempDirty = true
		return db.session.tx.tempWorking.indexStore(nameKey)
	case "main":
		return db.working().indexStore(nameKey)
	default:
		ws := db.attachWriteSnap(*scope)
		if ws == nil {
			return nil
		}
		return ws.indexStore(nameKey)
	}
}

// compositeDependentAny is the DROP TYPE … RESTRICT dependency check across every visible scope
// (spec/design/temp-tables.md §8): the main image (tables + composite fields), then the visible
// session-local temp snapshot (its tables). A composite type is always persistent, but a TEMP table
// column may reference it, so dropping the type while such a temp table exists is 2BP01 — matching the
// persistent case (PostgreSQL blocks the drop). A session sees only its own session-local temp tables
// (another session's private temp table is invisible by design — and its resolved ColType is
// self-contained, so it keeps working regardless).
func (db *engine) compositeDependentAny(name string) (string, bool) {
	if dep, ok := db.readSnap().compositeDependent(name); ok {
		return dep, true
	}
	return db.tempSnap().compositeDependent(name)
}

// isTempIndex reports whether name is a secondary index on a SESSION-LOCAL temp table
// (spec/design/temp-tables.md §8) — the index analogue of isTempTable, used to gate (allowTempDDL)
// and route a DROP INDEX of a temp index. Preclude-overlaps keeps an index name in one scope.
func (db *engine) isTempIndex(name string) bool {
	_, _, ok := db.tempSnap().findIndex(name)
	return ok
}

// sequence resolves a sequence by name along the resolution walk session-local → persistent
// (spec/design/sequences.md + temp-tables.md §8). Preclude-overlaps keeps a name in at most one scope
// (the shared relation namespace), so this is just "where the sequence lives". Every sequence READ
// (nextval/currval/setval resolution, DROP/ALTER SEQUENCE) goes through here, so a serial/IDENTITY
// column's OWNED temp sequence resolves exactly like a persistent one.
func (db *engine) sequence(name string) *sequenceDef {
	if s := db.tempSnap().sequence(name); s != nil {
		return s
	}
	return db.readSnap().sequence(name)
}

// isTempSequence reports whether name is a sequence in the SESSION-LOCAL temp snapshot
// (temp-tables.md §8) — the sequence analogue of isTempTable. A temp sequence only ever arises from a
// serial/IDENTITY temp column (standalone CREATE SEQUENCE is always persistent), so it is always owned.
func (db *engine) isTempSequence(name string) bool {
	return db.tempSnap().sequence(name) != nil
}

// anyTempSequence reports whether any name in a DROP SEQUENCE list is a session-local temp sequence —
// the gate classifier for a temp DROP SEQUENCE (§5/§8).
func (db *engine) anyTempSequence(names []string) bool {
	for _, n := range names {
		if db.isTempSequence(n) {
			return true
		}
	}
	return false
}

// anyTempTable reports whether any name in a multi-table DROP TABLE resolves to a session-local temp
// table — the DDL capability gate's classification of a mixed list (temp-tables.md §5): if any target
// is temp-scoped the whole statement is gated by the temp-DDL grant.
func (db *engine) anyTempTable(names []string) bool {
	for _, n := range names {
		if db.isTempTable(n) {
			return true
		}
	}
	return false
}

// putSequenceRouted stages a sequence def into whichever scope currently owns its name (flagging the
// matching dirty bit): session-local temp, else the main working set. A serial/IDENTITY temp column's
// owned sequence advances (nextval flush) into its temp snapshot — like the table's rows, zero file
// writes (temp-tables.md §2); a brand-new persistent sequence is absent from the temp scope and lands
// in the main image.
func (db *engine) putSequenceRouted(def *sequenceDef) {
	if db.isTempSequence(def.Name) {
		db.session.tx.tempDirty = true
		db.session.tx.tempWorking.putSequence(def)
	} else {
		db.working().putSequence(def)
	}
}

// removeSequenceRouted removes a sequence from whichever scope owns its name (the routed analogue of
// putSequenceRouted). Used by DROP SEQUENCE and DROP TABLE's owned-sequence auto-drop.
func (db *engine) removeSequenceRouted(name string) {
	key := name
	if db.isTempSequence(name) {
		db.session.tx.tempDirty = true
		db.session.tx.tempWorking.removeSequence(key)
	} else {
		db.working().removeSequence(key)
	}
}

// setColumnDefaultExprRouted rewrites a column's stored DEFAULT expression in whichever scope owns the
// table — the routed analogue used by ALTER SEQUENCE … RENAME of an owned sequence (temp-tables.md §8),
// so a renamed owned TEMP sequence's nextval default is rewritten in the temp snapshot.
func (db *engine) setColumnDefaultExprRouted(tableKey string, column int, de *defaultExprDef) {
	if db.isTempTable(tableKey) {
		db.session.tx.tempDirty = true
		db.session.tx.tempWorking.setColumnDefaultExpr(tableKey, column, de)
	} else {
		db.working().setColumnDefaultExpr(tableKey, column, de)
	}
}

// lkpTable resolves a table by name along the resolution walk session-local → persistent
// (temp-tables.md §3). Preclude-overlaps keeps a name in at most one scope, so this is just "where it lives".
func (db *engine) lkpTable(name string) (*catTable, bool) {
	if t, ok := db.tempSnap().table(name); ok {
		return t, true
	}
	return db.readSnap().table(name)
}

// lkpStore returns a table's store for READS, routing by the resolution walk (session-local temp →
// visible main snapshot — temp-tables.md §2). No dirty flag — reads never persist.
func (db *engine) lkpStore(name string) *tableStore {
	if db.isTempTable(name) {
		return db.tempSnap().store(name)
	}
	return db.readSnap().store(name)
}

// writeStore returns a table's store for MUTATION, routing a session-local temp write to tempWorking
// (flagging tempDirty) and a persistent write to working (which flags mainDirty) — so a pure-temp
// transaction leaves the main image untouched (temp-tables.md §2).
func (db *engine) writeStore(name string) *tableStore {
	net := db.session.netStaging()
	var store *tableStore
	if db.isTempTable(name) {
		db.session.tx.tempDirty = true
		store = db.session.tx.tempWorking.store(name)
	} else {
		store = db.working().store(name)
	}
	store.setNetStaging(net)
	return store
}

// lkpIndexStore returns a secondary index's store for READS, walking session-local → main
// (temp-tables.md §8).
func (db *engine) lkpIndexStore(nameKey string) *tableStore {
	if db.tempSnap().hasIndexStore(nameKey) {
		return db.tempSnap().indexStore(nameKey)
	}
	return db.readSnap().indexStore(nameKey)
}

// lkpGistTree returns the resident GiST R-tree of the named index for the planner gather and the
// exclusion probe (gist.md §5/§7), routed like lkpIndexStore: a temp table's index keeps its tree on
// the session temp snapshot (gist.md §4.2).
func (db *engine) lkpGistTree(nameKey string) *gistTree {
	if db.tempSnap().hasIndexStore(nameKey) {
		return db.tempSnap().gistTreeFor(nameKey)
	}
	return db.readSnap().gistTreeFor(nameKey)
}

// writeIndexStore returns a secondary index's store for MUTATION, walking session-local → main
// (flagging the matching dirty bit).
func (db *engine) writeIndexStore(nameKey string) *tableStore {
	net := db.session.netStaging()
	var store *tableStore
	if db.tempSnap().hasIndexStore(nameKey) {
		db.session.tx.tempDirty = true
		store = db.session.tx.tempWorking.indexStore(nameKey)
	} else {
		store = db.working().indexStore(nameKey)
	}
	store.setNetStaging(net)
	return store
}

// InTransaction reports whether an explicit transaction block is currently open
// (spec/design/transactions.md §4.2). False under autocommit. Used by the host Transaction surface.
func (db *engine) InTransaction() bool { return db.session.tx != nil }

// txid is the monotonic commit counter (spec/design/api.md §2): the committed snapshot's version.
func (db *engine) txid() uint64 { return db.committed.txid }

// OldestLiveTxid is the oldest still-live snapshot's txid (spec/design/transactions.md §8) — the
// Phase-6 free-list reclamation gate. Single-handle (P5.3a) it is trivially the committed txid; the
// P5.3b shared read snapshots make it meaningful.
func (db *engine) OldestLiveTxid() uint64 { return db.committed.txid }

// PageSize is the page size this database serializes with (spec/design/api.md §2).
func (db *engine) PageSize() uint32 { return db.pageSize }

// pageHighWater is the committed logical page high-water — the number of pages the on-disk image
// references (the count the meta records, format.md), the size an incremental commit extends at
// (spec/fileformat/format.md *Reclamation*). It is not the physical file length, which the chunked
// preallocation (pager.go, spec/design/pager.md §7) runs ahead of with trailing zero slack. 0 for a
// fresh in-memory database.
func (db *engine) pageHighWater() uint32 { return db.pageCount }

// Path is the backing file path, or "" for an in-memory database.
func (db *engine) Path() string { return db.path }

// SetMaxCost sets the execution-cost ceiling for statements run on this handle (CLAUDE.md §13;
// spec/design/api.md §8). A positive limit bounds every subsequent statement: it aborts with
// 54P01 the instant accrued cost reaches limit (spec/design/cost.md §6). limit <= 0 (the default)
// is unlimited. The primary guard for safely evaluating untrusted, user-supplied queries; a handle
// setting, not stored in the file.
func (db *engine) SetMaxCost(limit int64) { db.session.maxCost = limit }

// SetLifetimeMaxCost sets the PER-SESSION cumulative cost budget on the default session
// (spec/design/session.md §5.4); limit <= 0 (the default) is unlimited. Where max_cost bounds one
// statement (54P01), this bounds the whole session: the instant the session's running cumulative
// cost reaches limit the in-flight statement aborts 54P02, and once spent every further statement is
// rejected 54P02 at admission. The multi-tenant / untrusted-host gate atop max_cost; a handle
// setting, not stored in the file.
func (db *engine) SetLifetimeMaxCost(limit int64) { db.session.lifetimeMaxCost = limit }

// LifetimeMaxCost is the default session's per-session cumulative cost budget (0 ⇒ unlimited).
func (db *engine) LifetimeMaxCost() int64 { return db.session.lifetimeMaxCost }

// LifetimeCost is the default session's running CUMULATIVE execution cost so far
// (spec/design/session.md §5.4) — the gauge the lifetime_max_cost budget bounds. Tracked even when
// unlimited; survives a transaction rollback (session state, not snapshot state).
func (db *engine) LifetimeCost() int64 { return *db.session.lifetimeTotal }

// SetDefaultPrivileges replaces the default session's default table-privilege set — the
// GRANT … ON ALL TABLES default (spec/design/session.md §5.3). PrivSetEmpty.With(PrivSelect) makes
// the session read-only (a write resolves to 42501). A handle setting, not stored in the file.
func (db *engine) SetDefaultPrivileges(privs PrivilegeSet) {
	db.session.privileges.setDefaultTable(privs)
}

// Grant grants privs on a specific object (table or function) on the default session, beyond the
// default (§5.3).
func (db *engine) Grant(privs PrivilegeSet, object string) {
	db.session.privileges.grantObject(privs, object)
}

// Revoke revokes privs from a specific object on the default session (revoke wins over grant and the
// default, §5.3).
func (db *engine) Revoke(privs PrivilegeSet, object string) {
	db.session.privileges.revokeObject(privs, object)
}

// ResetPrivileges resets the default session's authorization envelope to fully permissive — every
// table privilege, no per-object delta, DDL allowed (§5.3). The conformance harness calls this before
// each record so a # default_privileges: / # grant: / # revoke: / # allow_ddl: directive never leaks
// past the record it decorates.
func (db *engine) ResetPrivileges() {
	db.session.privileges = newPrivileges()
	db.session.allowDDL = true
	// The temp-DDL gate is part of the authorization envelope (temp-tables.md §5); reset it with the
	// rest so a # allow_temp_ddl: directive never leaks past its record. Default-inherit allowDDL=true.
	db.session.allowTempDDL = true
	db.session.allowHostKernels = true
}

// Privileges is read-only access to the default session's authorization envelope (§5.3).
func (db *engine) Privileges() *Privileges { return &db.session.privileges }

// SetAllowDDL sets whether DDL is permitted on the default session (§5.3); a denied schema change is
// 42501.
func (db *engine) SetAllowDDL(allow bool) { db.session.allowDDL = allow }

// AllowDDL reports whether DDL is permitted on the default session.
func (db *engine) AllowDDL() bool { return db.session.allowDDL }

// SetAllowTempDDL sets whether session-local temporary-table DDL is permitted on the default session
// (spec/design/temp-tables.md §5) — the temp-scoped split of AllowDDL; a denied temp DDL is 42501.
func (db *engine) SetAllowTempDDL(allow bool) { db.session.allowTempDDL = allow }

// AllowTempDDL reports whether session-local temporary-table DDL is permitted on the default session.
func (db *engine) AllowTempDDL() bool { return db.session.allowTempDDL }

// SetAllowHostKernels sets whether a function definition may bind a host kernel on the default
// session (builtin-registration.md D12 item 5).
func (db *engine) SetAllowHostKernels(allow bool) { db.session.allowHostKernels = allow }

// SetTempBuffers sets the default session's temp-table RESIDENT budget in BYTES
// (spec/design/temp-tables.md §6); 0 ⇒ never spill. Past it a file host moves the temp domain to a
// scratch file whose page cache it bounds. A handle setting, not stored in the file; it never changes
// results or cost.
func (db *engine) SetTempBuffers(bytes int) { db.session.tempBuffers = bytes }

// TempBuffers reports the default session's temp-table resident budget (0 ⇒ never spill).
func (db *engine) TempBuffers() int { return db.session.tempBuffers }

// SetMaxTempStorageBytes sets the default session's temp-table storage CEILING in BYTES
// (spec/design/temp-tables.md §7); 0 ⇒ unlimited. An over-ceiling temp write aborts 54P03. A handle
// setting, not stored in the file.
func (db *engine) SetMaxTempStorageBytes(bytes int) { db.session.maxTempStorageBytes = bytes }

// MaxTempStorageBytes reports the default session's temp-table storage ceiling (0 ⇒ unlimited).
func (db *engine) MaxTempStorageBytes() int { return db.session.maxTempStorageBytes }

// SetVar sets a session variable on the default session (spec/design/session.md §6.1). Custom
// variables must be namespaced (a dotted name); a non-dotted name is 42704. Read it back in SQL with
// current_setting('name'[, missing_ok]).
func (db *engine) SetVar(name, value string) error { return db.session.SetVar(name, value) }

// ResetVar clears a session variable on the default session (§6.1); a non-dotted name is 42704.
func (db *engine) ResetVar(name string) error { return db.session.ResetVar(name) }

// Var reads a session variable's value on the default session (§6.1); ok is false if it is not set.
func (db *engine) Var(name string) (string, bool) { return db.session.Var(name) }

// ResetVars clears every session variable on the default session (§6.1) — PostgreSQL's RESET ALL for
// the variable map (also the conformance harness # set: reset hook).
func (db *engine) ResetVars() { db.session.ResetVars() }

// SetTimeZone sets the time zone on the default session (spec/design/session.md §6.2, timezones.md
// §9.4): the zone a timestamptz is decomposed in by date_trunc / EXTRACT / the cross-family casts.
// Accepts UTC, a fixed ±HH:MM offset, or a named IANA zone a loaded JTZ bundle provides; else 22023.
func (db *engine) SetTimeZone(zone string) error { return db.session.SetTimeZone(zone) }

// SetMaxSQLLength sets the maximum input SQL length, in bytes, accepted on this handle (CLAUDE.md
// §13; spec/design/api.md §8). A statement whose text exceeds bytes is rejected with 54000 at
// parse entry, before lexing — the §13 input-size gate (cost.md §7). 0 is unlimited (a trusted
// caller's opt-out); the default is DefaultMaxSQLLength (1 MiB). A handle setting, not stored in
// the file (mirrors SetMaxCost).
func (db *engine) SetMaxSQLLength(bytes int) { db.session.maxSQLLength = bytes }

// MaxSQLLength is the current input-SQL byte limit (0 = unlimited). See SetMaxSQLLength.
func (db *engine) MaxSQLLength() int { return db.session.maxSQLLength }

// parse parses one statement from sql, first enforcing this handle's maxSQLLength input-size limit
// (CLAUDE.md §13; spec/design/api.md §8, cost.md §7). The §13 input-size gate: an over-limit
// statement is rejected with 54000 before lexing, so unbounded untrusted input cannot exhaust
// parse memory/CPU (the cost meter cannot catch this — parsing precedes metering). maxSQLLength
// == 0 is unlimited. Every handle-bound parse path routes through here (queryValues/Exec/
// Prepare/the session handles), so the per-handle limit has no hole. The byte length is
// len(sql) (Go strings are UTF-8).
func (db *engine) parse(sql string) (statement, error) {
	if db.session.maxSQLLength > 0 && len(sql) > db.session.maxSQLLength {
		return statement{}, newError(ProgramLimitExceeded, fmt.Sprintf("SQL statement exceeds the maximum length of %d bytes", db.session.maxSQLLength))
	}
	return parseSQL(sql)
}

// MaxCost is the current execution-cost ceiling (0 ⇒ unlimited). See SetMaxCost.
func (db *engine) MaxCost() int64 { return db.session.maxCost }

// SetWorkMem sets the work-memory budget (in bytes) for blocking operators run on this handle
// (spec/design/spill.md §3, api.md §2.1): the ORDER BY external merge sort holds at most roughly
// this many bytes of rows resident before it spills sorted runs to disk. 0 is unlimited (never
// spill). It never changes what a query observes (results + cost are invariant — spill.md §6), only
// when an operator spills; an in-memory database ignores it. A handle setting, not stored in the
// file (mirrors SetMaxCost).
func (db *engine) SetWorkMem(bytes int) { db.session.workMem = bytes }

// WorkMem is the current work-memory budget in bytes (0 ⇒ unlimited). See SetWorkMem.
func (db *engine) WorkMem() int { return db.session.workMem }

// Status reports the DEFAULT session's transaction status (Idle/Open/Failed, spec/design/session.md
// §2.2) — the explicit three-state machine the convenience methods drive.
func (db *engine) Status() TxStatus { return txStatusOf(db.session.tx) }

// Status reports this session's transaction status (Idle/Open/Failed, session.md §2.2).
func (s *sessionState) Status() TxStatus { return txStatusOf(s.tx) }

// InTransaction reports whether an explicit transaction block is open on this session.
func (s *sessionState) InTransaction() bool { return s.tx != nil }

// MaxCost / SetMaxCost — the per-statement execution-cost ceiling (0 ⇒ unlimited).
func (s *sessionState) MaxCost() int64         { return s.maxCost }
func (s *sessionState) SetMaxCost(limit int64) { s.maxCost = limit }

// LifetimeMaxCost / SetLifetimeMaxCost — the per-session cumulative cost budget (0 ⇒ unlimited,
// spec/design/session.md §5.4). Bounds the whole session: a statement aborts 54P02 the instant the
// session's cumulative cost reaches limit, and once spent every further statement is rejected 54P02
// at admission.
func (s *sessionState) LifetimeMaxCost() int64         { return s.lifetimeMaxCost }
func (s *sessionState) SetLifetimeMaxCost(limit int64) { s.lifetimeMaxCost = limit }

// LifetimeCost is the session's running CUMULATIVE execution cost so far (spec/design/session.md
// §5.4) — the gauge the lifetime_max_cost budget bounds. Tracked even when unlimited; survives a
// transaction rollback (session state, not snapshot state).
func (s *sessionState) LifetimeCost() int64 { return *s.lifetimeTotal }

// newMeter builds the Meter for a statement run on this session: the per-statement max_cost ceiling
// (54P01) plus a handle to the session's cumulative total + budget (54P02). Every statement's meter
// is minted here, so all execution cost live-charges into the cumulative.
func (s *sessionState) newMeter() *costMeter {
	if s.scalarBytes == nil {
		s.scalarBytes = new(int64)
	}
	return &costMeter{scalarBytes: s.scalarBytes, scalarLimit: s.maxScalarBytes, query: s.queryAccount(), Limit: s.maxCost, lifetimeTotal: s.lifetimeTotal, lifetimeLimit: s.lifetimeMaxCost, cancel: s.cancel}
}

// MaxSQLLength / SetMaxSQLLength — the input-SQL byte limit (0 ⇒ unlimited).
func (s *sessionState) MaxSQLLength() int     { return s.maxSQLLength }
func (s *sessionState) SetMaxSQLLength(b int) { s.maxSQLLength = b }

// WorkMem / SetWorkMem — the work-memory budget in bytes (0 ⇒ unlimited).
func (s *sessionState) WorkMem() int     { return s.workMem }
func (s *sessionState) SetWorkMem(b int) { s.workMem = b }

// SetDefaultPrivileges replaces the default table-privilege set — the GRANT … ON ALL TABLES default
// (§5.3). A read-only session is PrivSetEmpty.With(PrivSelect).
func (s *sessionState) SetDefaultPrivileges(privs PrivilegeSet) { s.privileges.setDefaultTable(privs) }

// Grant grants privs on a specific object (table or function), beyond the default (§5.3).
func (s *sessionState) Grant(privs PrivilegeSet, object string) {
	s.privileges.grantObject(privs, object)
}

// Revoke revokes privs from a specific object (revoke wins over grant and the default, §5.3).
func (s *sessionState) Revoke(privs PrivilegeSet, object string) {
	s.privileges.revokeObject(privs, object)
}

// Privileges is read-only access to this session's authorization envelope (§5.3).
func (s *sessionState) Privileges() *Privileges { return &s.privileges }

// AllowDDL / SetAllowDDL — whether DDL is permitted on this session (§5.3); a denied change is 42501.
func (s *sessionState) AllowDDL() bool         { return s.allowDDL }
func (s *sessionState) SetAllowDDL(allow bool) { s.allowDDL = allow }

// AllowTempDDL / SetAllowTempDDL — whether session-local temporary-table DDL is permitted on this
// session (spec/design/temp-tables.md §5); a denied temp DDL is 42501.
func (s *sessionState) AllowTempDDL() bool         { return s.allowTempDDL }
func (s *sessionState) SetAllowTempDDL(allow bool) { s.allowTempDDL = allow }

// TempBuffers / SetTempBuffers — the per-session temp-table RESIDENT budget in BYTES
// (spec/design/temp-tables.md §6); 0 ⇒ never spill.
func (s *sessionState) TempBuffers() int         { return s.tempBuffers }
func (s *sessionState) SetTempBuffers(bytes int) { s.tempBuffers = bytes }

// MaxTempStorageBytes / SetMaxTempStorageBytes — the per-session temp-table storage CEILING in BYTES
// (spec/design/temp-tables.md §7); 0 ⇒ unlimited. An over-ceiling temp write aborts 54P03.
func (s *sessionState) MaxTempStorageBytes() int         { return s.maxTempStorageBytes }
func (s *sessionState) SetMaxTempStorageBytes(bytes int) { s.maxTempStorageBytes = bytes }

// SetVar sets a session variable (spec/design/session.md §6.1) — PostgreSQL's GUC model, scoped to
// the session. Custom variables must be namespaced (a dotted name like myapp.tenant); a non-dotted
// name is 42704 (no built-in setting is reachable through this map in v1 — the time_zone built-in is
// its own slice). The name is case-insensitive (folded to lowercase, PG); the value is text. Session
// state, not snapshot state — it does NOT roll back with a transaction.
func (s *sessionState) SetVar(name, value string) error {
	key, err := requireCustomVarName(name)
	if err != nil {
		return err
	}
	if s.vars == nil {
		s.vars = map[string]string{}
	}
	s.vars[key] = value
	return nil
}

// ResetVar clears a session variable (§6.1). A non-dotted name is 42704 (as for SetVar); an unset
// name is a no-op success (PG RESET of an unset custom variable).
func (s *sessionState) ResetVar(name string) error {
	key, err := requireCustomVarName(name)
	if err != nil {
		return err
	}
	delete(s.vars, key)
	return nil
}

// Var reads a session variable's value (§6.1); ok is false if it is not set. The host getter never
// errors — it is the SQL current_setting read that raises 42704 on an unset name.
func (s *sessionState) Var(name string) (string, bool) {
	v, ok := s.vars[strings.ToLower(name)]
	return v, ok
}

// ResetVars clears every session variable (§6.1) — PostgreSQL's RESET ALL for the variable map (also
// the per-record reset hook the conformance harness's # set: directive uses).
func (s *sessionState) ResetVars() { s.vars = map[string]string{} }

// ReadOnly reports whether this handle was opened read-only (spec/design/api.md §2.1): every
// transaction defaults to READ ONLY, writes are 25006, and the file is never written.
func (db *engine) ReadOnly() bool { return db.readOnly }

// Table looks up a table definition by name (exact name) in the visible snapshot.
func (db *engine) table(name string) (*catTable, bool) {
	return db.readSnap().table(name)
}

// CompositeType looks up a composite type definition by name (exact name) in the visible
// snapshot (spec/design/composite.md); nil if absent.
func (db *engine) compositeType(name string) *compositeType {
	return db.readSnap().compositeType(name)
}

// putTable registers a new table and its empty store in the working snapshot (DDL is
// transactional — transactions.md §4.5).
func (db *engine) putTable(t *catTable) {
	db.working().putTable(t, db.pageSize)
}

// CollationVerdict reports whether a collation the database uses matches the version loaded into
// its [Environment].
type CollationVerdict int

// The collation verdicts.
const (
	// CollationFull means the loaded collation has the version the database recorded.
	CollationFull CollationVerdict = iota
	// CollationSkewed means the loaded collation has a different Unicode or CLDR version than the
	// database recorded. Reads still work, but writes to tables and indexes that use it fail until
	// the host calls [Session.UpgradeCollations].
	CollationSkewed
)

// CollationInfo describes a collation, as listed by [Session.Collations] and
// [Environment.LoadedCollations].
type CollationInfo struct {
	// Name is the collation's name, as used in COLLATE.
	Name string
	// UnicodeVersion is the Unicode version of the loaded collation data.
	UnicodeVersion string
	// CLDRVersion is the CLDR (locale data) version of the loaded collation data.
	CLDRVersion string
	// ContentHash is a CRC-32 checksum of the collation's compiled sort table. Two collations
	// with the same hash sort identically.
	ContentHash uint32
	// Description is free-form provenance text from the data bundle. It is not part of
	// ContentHash.
	Description string
	// IsDefault reports whether this is the database's default collation for new text columns.
	IsDefault bool
	// Verdict reports whether the loaded data matches the version the database recorded.
	Verdict CollationVerdict
}

// ImportCollation / ExportCollation are GONE (the reference-only pivot, spec/design/collation.md
// §4.2): a collation is provided by a host-loaded bundle and used by name, never loaded into a
// database. There is no runtime path that constructs or bakes a collation table — the only load is
// EnvironmentBuilder.LoadUnicodeData of jed's own pinned bundle bytes.

// LoadedTimeZones introspects the handle Environment's loaded zone set (timezones.md §3.3) — every
// named zone (and alias) a loaded bundle provides, ascending by name. UTC and fixed offsets are built
// in and not listed.
func (db *engine) LoadedTimeZones() []TimeZoneInfo {
	return db.session.env.LoadedTimeZones()
}

// LoadedCollations introspects the handle Environment's loaded collation set (collation.md §4.2) —
// every collation a loaded bundle provides, ascending by name. A property of the environment, not of
// this database; for the collations this database references, use Engine.Collations. IsDefault is
// always false here (that is a per-database property). C is built in and not listed.
func (db *engine) LoadedCollations() []CollationInfo {
	return db.session.env.LoadedCollations()
}

// SetDefaultCollation sets the per-database default collation (db.SetDefaultCollation,
// spec/design/collation.md §1). "C" resets to byte order; any other name must be a LOADED collation
// (else 42704). Persisted as the is_default flag on that collation's reference entry at the next
// commit (the entry is emitted because the default references it — §5).
// UpgradeCollations adopts a newly-loaded Unicode version for this database's skewed collations
// (the REINDEX / COLLATION UPGRADE migration, spec/design/collation.md §12). A privileged host op
// like SetDefaultCollation — NOT SQL-reachable, so an untrusted query can never trigger it
// (CLAUDE.md §13). For every collation whose file pin differs from the loaded bundle (Skewed) it
// rebuilds the collated keys (PK + indexes) under the loaded table and re-pins the stamp, clearing
// the skew so the affected tables are read-write again and regain collated-index pushdown.
// Whole-database + atomic (the rebuild stages in a snapshot clone swapped in only on success);
// idempotent (no skew ⇒ a no-op returning 0). Persisted by the next explicit Commit. Returns the
// number of collations re-pinned.
func (db *engine) UpgradeCollations() (int, error) {
	base, err := db.hostWriteBase()
	if err != nil {
		return 0, err
	}
	work := base.clone()
	n, err := work.upgradeCollations(db.pageSize)
	if err != nil {
		return 0, err
	}
	db.adoptHostWrite(work, n > 0)
	return n, nil
}

func (db *engine) SetDefaultCollation(name string) error {
	base, err := db.hostWriteBase()
	if err != nil {
		return err
	}
	if name != "C" && base.resolveCollation(name) == nil {
		return newError(UndefinedObject, fmt.Sprintf("collation %q does not exist", name))
	}
	value := name
	if value == "C" {
		value = ""
	}
	if base.defaultCollation == value {
		db.adoptHostWrite(nil, false)
		return nil
	}
	work := base.clone()
	work.defaultCollation = value
	db.adoptHostWrite(work, true)
	return nil
}

// hostWriteBase is the snapshot a host catalog op (SetDefaultCollation / UpgradeCollations) writes
// on: the open block's working set, else committed. Inside a block the op obeys the block's write
// rules — 25P02 when aborted, 25006 when READ ONLY — rather than staging a change COMMIT discards.
func (db *engine) hostWriteBase() (*snapshot, error) {
	tx := db.session.tx
	if tx == nil {
		return db.committed, nil
	}
	if tx.failed {
		return nil, newError(InFailedSQLTransaction,
			"current transaction is aborted, commands ignored until end of transaction block")
	}
	if !tx.writable {
		return nil, newError(ReadOnlySQLTransaction, "cannot change collations in a read-only transaction")
	}
	return tx.working, nil
}

// adoptHostWrite installs a host catalog op's result: staged into the open block (published at its
// COMMIT), or — outside a block — swapped in as committed and reported to the session's publish.
func (db *engine) adoptHostWrite(work *snapshot, changed bool) {
	if db.session.tx != nil {
		if changed {
			db.session.tx.working = work
			db.session.tx.mainDirty = true
		}
		return
	}
	db.commitChanges = commitChangeSet{main: changed}
	if changed && db.core != nil && db.core.wantsTableSets() {
		db.commitChanges.events = []pendingEvent{work.pendingEvent("main", db.committed)}
	}
	if changed {
		work.freezeMutationGenerations()
		db.committed = work
	}
}

// DefaultCollation returns the per-database default collation name — "C" unless SetDefaultCollation
// moved it (db.DefaultCollation, spec/design/collation.md §1).
func (db *engine) DefaultCollation() string {
	if name := db.readSnap().defaultCollation; name != "" {
		return name
	}
	return "C"
}

// Collations introspects the collations THIS DATABASE references (db.Collations,
// spec/design/collation.md §4.2) — every collation its schema uses (a column's COLLATE, or the
// per-database default), in ascending name order. This is the per-file view; for the Environment's
// LOADED set, use Engine.LoadedCollations. C is built in and not listed.
func (db *engine) Collations() []CollationInfo {
	// referencedCollations resolves each referenced name (from a loaded bundle).
	colls, err := db.committed.referencedCollations()
	if err != nil {
		return nil
	}
	out := make([]CollationInfo, len(colls))
	for i, c := range colls {
		verdict := CollationFull
		// The slice-2d verdict: Skewed when the file's pin differs from the loaded bundle's version
		// (the object is read-only), else Full (collation.md §12).
		if _, _, _, _, skewed := db.committed.collationSkew(c.Name); skewed {
			verdict = CollationSkewed
		}
		out[i] = CollationInfo{
			Name:           c.Name,
			UnicodeVersion: c.UnicodeVersion,
			CLDRVersion:    c.CldrVersion,
			ContentHash:    crc32IEEE(serializeTable(c)),
			Description:    c.Description,
			IsDefault:      db.committed.defaultCollation == c.Name,
			Verdict:        verdict,
		}
	}
	return out
}

// MaxScalarBytes is the finite cumulative scalar-allocation budget per statement (memory.md).
func (s *sessionState) MaxScalarBytes() int64 {
	if s.maxScalarBytes <= 0 {
		return defaultScalarBytes
	}
	return s.maxScalarBytes
}

// SetMaxScalarBytes sets the scalar budget; non-positive values restore the finite default.
func (s *sessionState) SetMaxScalarBytes(bytes int64) { s.maxScalarBytes = bytes }
func (db *engine) MaxScalarBytes() int64              { return db.session.MaxScalarBytes() }
func (db *engine) SetMaxScalarBytes(bytes int64)      { db.session.SetMaxScalarBytes(bytes) }

// MaxQueryMemoryBytes is the live query-memory budget per statement, or 0 for unlimited
// (spec/design/memory.md §2).
func (s *sessionState) MaxQueryMemoryBytes() int64 { return max(s.maxQueryMemoryBytes, 0) }

// SetMaxQueryMemoryBytes sets the live query-memory budget per statement; non-positive restores the
// default, unlimited.
func (s *sessionState) SetMaxQueryMemoryBytes(bytes int64) { s.maxQueryMemoryBytes = bytes }

func (db *engine) MaxQueryMemoryBytes() int64 { return db.session.MaxQueryMemoryBytes() }

func (db *engine) SetMaxQueryMemoryBytes(bytes int64) { db.session.SetMaxQueryMemoryBytes(bytes) }

// queryAccount is the current statement's query-memory account (spec/design/memory.md §2).
func (s *sessionState) queryAccount() queryAccount {
	if s.queryBytes == nil {
		s.queryBytes = new(int64)
	}
	return queryAccount{used: s.queryBytes, limit: s.maxQueryMemoryBytes, floor: s.queryFloor}
}

// resetStatementMemory starts a statement's scalar allowance and query-memory account afresh, and
// mints the statement's one StmtRng (entropy.md §5) over its transaction's clock cell: the open
// block's, or — outside a block — a fresh cell for the statement's own transaction (entropy.md §1).
// Under a finite budget the account opens holding the transaction's pending writes, so the
// statement's own reservations must fit beside them (spec/design/memory.md §7).
func (s *sessionState) resetStatementMemory() {
	s.scalarBytes = new(int64)
	if s.tx == nil || s.txClock == nil {
		s.txClock = &txClock{}
	}
	s.stmtRng = newStmtRng(s.txClock)
	s.queryBytes = new(int64)
	s.queryFloor = new(int64)
	if s.maxQueryMemoryBytes > 0 {
		*s.queryFloor = s.pendingWriteBytes()
		*s.queryBytes = *s.queryFloor
	}
}

// netStaging reports whether the session's writes keep the per-key record that makes pending writes
// net (memory.md §7.1): only under a finite query-memory budget, so the default path pays nothing.
func (s *sessionState) netStaging() bool { return s.maxQueryMemoryBytes > 0 }

// pendingWriteBytes is the stored bytes the open transaction's working snapshots (main and attached
// databases) have staged — its pending writes (memory.md §7). Session-local temp tables are bounded by
// maxTempStorageBytes instead. Zero with no open transaction.
func (s *sessionState) pendingWriteBytes() int64 {
	if s.tx == nil {
		return 0
	}
	sum := s.tx.working.stagedBytes()
	for _, ws := range s.tx.attachWorking {
		sum = saturatingCostAdd(sum, ws.stagedBytes())
	}
	return sum
}

// statementRng is the current statement's StmtRng (entropy.md §5), minted at statement start by
// resetStatementMemory. Every evaluation of the statement — each query block, subquery re-execution,
// set-operation arm, write-path default / check / RETURNING, and a DDL statement's per-row work —
// shares it, so the statement clock is read at most once and the uuidv7 counter never restarts. A
// context with no statement (a unit test, a build meter) gets one on first use.
func (s *sessionState) statementRng() *stmtRng {
	if s.stmtRng == nil {
		s.stmtRng = newStmtRng(s.txClock)
	}
	return s.stmtRng
}

// scratchMeter keeps legacy unreported evaluation cost while sharing scalar admission.
func (s *sessionState) scratchMeter() *costMeter {
	if s.scalarBytes == nil {
		s.scalarBytes = new(int64)
	}
	return &costMeter{scalarBytes: s.scalarBytes, scalarLimit: s.maxScalarBytes, query: s.queryAccount(), cancel: s.cancel}
}
