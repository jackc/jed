//! Thread-safe shared database core + the per-caller [`Session`] handle (CLAUDE.md §3,
//! spec/design/session.md §2.4, transactions.md §8/§10).
//!
//! The single-handle [`Engine`] is fast and simple but `!Sync`: its reads borrow `&self`
//! while a write needs `&mut self`, so one `Engine` cannot serve a reader thread and a writer
//! thread at once. Real parallelism — many readers running *concurrently with* an in-flight
//! writer, never blocking it or each other — needs the committed state behind a thread-safe cell
//! that is decoupled from any single thread's handle. That is exactly the §3 model: one committed
//! version published behind a cell, at most one writer (a short, lock-guarded commit window), and
//! readers that pin the committed snapshot and run lock-free against it.
//!
//! Shape (the converged §2.4 design — `SharedDb`/`ReadHandle`/`WriteHandle` folded into two types):
//! - [`Database`] is the shared core: a cheap clonable handle (`Arc<Shared>`); clones share one
//!   [`Shared`] core. It is `Send + Sync`, so every thread holds its own clone, and it mints
//!   [`Session`]s ([`Database::read_session`] / [`Database::write_session`] / [`Database::session`]).
//! - [`Shared`] holds the published committed root — the file `Snapshot` (transactions.md §2) — as
//!   an `Arc<Snapshot>` behind a `RwLock` (so a reader pins it while a writer publishes a new one in
//!   one swap), the single-writer gate (a
//!   `Mutex<bool>` + `Condvar`, so a second writer **blocks**, bbolt semantics), and the
//!   **live-reader registry** — the multiset of pinned snapshot versions whose minimum is the
//!   reclamation watermark (transactions.md §8).
//! - [`Session`] is the unified per-caller handle = the §3 envelope + a private [`Engine`]
//!   (committed snapshot / working set / open transaction) + an access mode (session.md §2.4):
//!     - A **READ ONLY** session ([`Database::read_session`]) pins the committed snapshot at mint
//!       (an `Arc` clone under a momentary read lock), registers its version, and serves reads from
//!       that pinned snapshot for its life — never blocked by, never blocking the writer; a write
//!       through it is `25006`. `close`/`Drop` deregisters, advancing the watermark.
//!     - A **READ WRITE** session ([`Database::write_session`]) acquires the writer gate (blocking
//!       until free), captures the committed snapshot as its working set (an eager open READ WRITE
//!       block — the BEGIN READ WRITE form, §2.4), and on `commit` publishes the working snapshot
//!       into the cell at the next version (the §3 commit window: a single pointer swap). `rollback`
//!       / an un-ended `Drop` discards it and releases the gate.
//!     - A **configured** session ([`Database::session`]) runs **autocommit** with the lazy gate
//!       (§2.4): an autocommit read pins the latest committed for that one statement (no gate); an
//!       autocommit write takes the gate per statement, publishes, releases; `BEGIN`/`COMMIT`/
//!       `ROLLBACK` open and end an explicit block. Its envelope (cost ceilings, privileges, bindings,
//!       time zone, …) comes from the [`SessionOptions`] it was minted with.
//!
//! File-backed sharing (7c) reuses the same publish point plus the §9 persist chokepoint: the
//! shared core now carries the **storage identity** (path / page size / pager+buffer-pool / the
//! mutable page accounting) in [`Storage`], and a writer's publish routes through
//! [`Shared::persist`] — an incremental copy-on-write write of just the dirty pages, exactly the
//! file.rs single-handle recipe, now driven by the shared core under the writer gate. Readers'
//! snapshot isolation comes for free from the persistent (copy-on-write) stores ([`crate::pmap`]):
//! a pinned snapshot shares structure with later versions and is never mutated, so pinning is an
//! `Arc` clone, not a deep copy, and a file-backed reader faults clean pages through the
//! `Mutex`-guarded [`crate::paging::SharedPaging`] concurrently with the committing writer.
//! *Continuous* within-session reclamation (v25) makes the watermark gate **load-bearing**: free-list
//! reuse is gated by `free_gen_txid` (a page dead at the list's generation is reused only once
//! `oldest_live ≥ generation`), and reader pin registration is atomic with the snapshot load
//! (`pin_latest`) with publish under the same lock, so the watermark can never miss a reader
//! mid-registration (transactions.md §8).
//!
//! The host-facing single handle is [`Database`] (the back-compat bridge — §2.1): a `!Send` owned
//! handle = the [`Database`] + one long-lived default [`Session`], whose delegators
//! (`execute`/`query`/`begin`/…/`execute_script`) drive that default session. `new`/`open`/`create`
//! return it. The [`Database`] (the `Send + Sync` core, the old `Database`) is reached via
//! [`Database::core`] for genuine concurrency (it is what crosses threads and mints sessions).

use std::collections::{BTreeMap, HashMap, HashSet};
use std::path::Path;
#[cfg(unix)]
use std::sync::Weak;
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Condvar, Mutex, RwLock};

/// A test-only seam (compiled out of production entirely): fires in [`Session::publish`] AFTER the
/// durable persist but BEFORE the roots swap — the window in which the just-committed version is durable
/// yet not yet published, so a reader that pins here still gets the PRIOR committed version (the
/// reuse-gate fallback-reader race, transactions.md §8). The deterministic pin-registration regression
/// test installs a closure; the fault-injection seam (pager.rs) is the precedent.
#[cfg(test)]
pub(crate) static AFTER_PERSIST_HOOK: Mutex<Option<Box<dyn Fn() + Send>>> = Mutex::new(None);

#[cfg(test)]
thread_local! {
    /// A test-only seam: fires on the committing thread in a page client's `commit_file` once the
    /// owner acknowledged the commit, with the storage lock held and before the commit's list is
    /// installed for good (the adoption-race test, deferred-interior.md §9.11).
    pub(crate) static CLIENT_COMMIT_SYNCED_HOOK: std::cell::RefCell<Option<Box<dyn FnMut()>>> =
        const { std::cell::RefCell::new(None) };
}

#[cfg(any(test, feature = "sim"))]
thread_local! {
    /// A test and simulator seam: fires on the committing thread in a page client's `commit_file`
    /// after its plan, with this commit's remap list installed and before its delta is sent, where
    /// the simulator's `revoke commit` step revokes the write transaction (simulation-testing.md §5,
    /// deferred-interior.md §9.11).
    pub(crate) static CLIENT_COMMIT_PLANNED_HOOK: std::cell::RefCell<Option<Box<dyn FnMut()>>> =
        const { std::cell::RefCell::new(None) };
}

use crate::api::{PreparedStatement, Rows, Transaction};
use crate::ast::Statement;
use crate::cancel::CancellationToken;
use crate::catalog::{CompositeType, Table};
use crate::coordinator::FileCoordinator;
use crate::error::{EngineError, Result, SqlState};
use crate::executor::{
    CachedInsert, CollationInfo, Engine, Outcome, PreparedCache, ScriptSummary, SessionOptions,
    SessionState, Snapshot, TxStatus,
};
use crate::file::{CreateOptions, DatabaseOptions, Locking, MemoryOptions, OpenOptions};
use crate::privileges::{PrivilegeSet, Privileges};
use crate::value::Value;
use std::cell::RefCell;

/// The live-reader registry: a multiset of pinned snapshot versions (transactions.md §8). Each
/// live [`ReadHandle`] contributes one entry for the version it pinned; several readers may pin
/// the same version (hence the refcount). The watermark is the minimum live version — every page
/// belonging to an older version is provably unreachable and reclaimable (the Phase-6 free-list
/// gate). Kept ordered (`BTreeMap`) so the minimum is the first key.
#[derive(Default)]
struct LiveRegistry {
    counts: BTreeMap<u64, usize>,
    /// The page-service role generation these pins belong to (0 when not under the page service,
    /// spec/pageservice/README.md §6.5): a role change starts an empty registry, and a pin of an
    /// older role deregisters as a no-op ([`deregister_in`](Self::deregister_in)).
    generation: u64,
    /// A page-service owner's published meta and invalidation window (spec/pageservice/README.md
    /// §4), kept here so it changes under the same lock as reader pins and the published root.
    #[cfg(unix)]
    service: Option<crate::pageservice::owner::ServiceWindow>,
    /// A page client's owner pins (README.md §6.3): one per version a local reader pins.
    #[cfg(unix)]
    client: Option<crate::pageservice::client::ClientLink>,
}

impl LiveRegistry {
    fn register(&mut self, version: u64) {
        *self.counts.entry(version).or_insert(0) += 1;
    }

    fn deregister(&mut self, version: u64) {
        if let Some(c) = self.counts.get_mut(&version) {
            *c -= 1;
            if *c == 0 {
                self.counts.remove(&version);
                // A page client releases its owner pin when the version's last local reader ends.
                #[cfg(unix)]
                if let Some(link) = &mut self.client {
                    link.release(version);
                }
            }
        }
    }

    /// Drop a pin registered under role generation `generation`: a no-op when the role changed since.
    fn deregister_in(&mut self, generation: u64, version: u64) {
        if generation == self.generation {
            self.deregister(version);
        }
    }

    /// The oldest still-pinned version, or `None` when no reader is live.
    fn oldest(&self) -> Option<u64> {
        self.counts.keys().next().copied()
    }
}

/// A pinned committed snapshot, the attached roots pinned with it, its registered version, and the
/// registry generation the pin belongs to ([`LiveRegistry::generation`]).
type PinnedRoots = (Arc<Snapshot>, HashMap<String, Arc<Snapshot>>, u64, u64);

/// The published committed root (spec/design/transactions.md §2): the file `Snapshot`. Held under one
/// lock so a reader pins it while a concurrent commit swaps in a new one — a published snapshot is
/// immutable, so readers never race. (A wrapper struct rather than a bare `RwLock<Arc<Snapshot>>` so
/// a second published root can be re-added without reshaping the pin discipline.)
struct Roots {
    /// The committed FILE snapshot — what fresh readers (and autocommit reads) see, and what is
    /// (eventually) serialized (the `main` database).
    committed: Arc<Snapshot>,
    /// The published committed root of every host-attached DATABASE-scoped in-memory database
    /// (spec/design/attached-databases.md §5), keyed by exact attachment name. A reader pins the
    /// whole `Roots` under one read lock, so it sees a CONSISTENT cross-database snapshot (main + every
    /// attachment together). Empty when nothing is attached — the common case, byte-for-byte the
    /// pre-attachment behavior. Session-local `temp` is NOT here (it is session-private, held on the
    /// `Engine`/`SessionState`); only DATABASE-scoped roots are published. The N-root commit
    /// (attached-databases.md §5) swaps `committed` + this map together under one write lock.
    attached: HashMap<String, Arc<Snapshot>>,
}

/// An attachment's write disposition (spec/design/attached-databases.md §4). A read-only attachment
/// rejects every write (DML + DDL) with `25006` before any I/O — the natural mode for a reference
/// database — and never competes for the one-durable-writer slot (§5).
#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum AttachMode {
    ReadWrite,
    ReadOnly,
}

/// One host-attached DATABASE-scoped database in a handle's namespace (attached-databases.md §2): a
/// named (storage, published-root) quad reachable by a database qualifier. The mutable storage
/// identity (page accounting, writer-gated) lives here; the immutable committed snapshot lives in
/// [`Roots::attached`] under the same key so a reader pins it lock-free with every other root. An
/// attachment is file-backed (Slice 2 — `storage.path` is `Some`, a `FileBlockStore`, committed durably
/// via [`Storage::commit_durable`]) or in-memory (`storage.path` is `None`, a `MemoryBlockStore`,
/// committed via `stage_temp`). The storage kind is the sole source of the file/memory distinction.
pub(crate) struct Attachment {
    /// Exact qualifier name (the map key).
    #[allow(dead_code)]
    name: String,
    mode: AttachMode,
    /// The block store (file or in-memory) + pager + page accounting; `None` for a service
    /// attachment, whose storage is its inner handle's.
    storage: Option<Storage>,
    /// Independent native coordination for a file attachment; absent for memory or locking=none.
    coordinator: Option<Arc<FileCoordinator>>,
    /// The inner handle of a file attachment under the page service (shared_attach.rs): its own
    /// owner or page-client role over the attached file. Its storage is the attachment's (`storage`
    /// is then `None`). `real_path` is the attached file's resolved path, the writer-gate order key
    /// (page-service.md §5.5).
    svc: Option<Arc<Shared>>,
    real_path: std::path::PathBuf,
}

impl Attachment {
    /// Run `f` on this attachment's storage: its own, or a service attachment's inner handle's.
    fn with_storage<R>(&mut self, f: impl FnOnce(&mut Storage) -> R) -> R {
        match &self.svc {
            Some(inner) => f(&mut inner.storage.lock().expect("storage lock not poisoned")),
            None => f(self
                .storage
                .as_mut()
                .expect("an attachment off the page service owns its storage")),
        }
    }
}

/// Selects the backing for a database attached via [`Database::attach`]
/// (spec/design/attached-databases.md §4). A MEMORY source is a fresh, empty in-memory database
/// (Slice 1b); a FILE source opens an existing single-file jed database on disk (Slice 2). Build one
/// with [`AttachSource::memory`] or [`AttachSource::file`].
#[derive(Clone, Debug)]
pub struct AttachSource {
    /// `false` = in-memory (Slice 1b); `true` = file-backed (Slice 2).
    file: bool,
    /// The file path, when `file` is true.
    path: Option<std::path::PathBuf>,
    locking: Locking,
    file_lock_timeout_ms: u64,
    /// The in-memory attachment's committed-storage limit (memory.md §8.1); `<= 0` is unlimited.
    max_storage_bytes: i64,
    /// The credential of an encrypted file attachment (spec/design/encryption.md §5).
    credential: Option<crate::crypto::Credential>,
}

impl AttachSource {
    /// A source for a fresh, empty in-memory attachment (attached-databases.md §6).
    pub fn memory() -> AttachSource {
        AttachSource {
            file: false,
            path: None,
            locking: Locking::Auto,
            file_lock_timeout_ms: crate::file::DEFAULT_FILE_LOCK_TIMEOUT_MS,
            max_storage_bytes: 0,
            credential: None,
        }
    }

    /// A source for a file-backed attachment: an existing single-file jed database at `path`
    /// (attached-databases.md §4, Slice 2). The file's own page size is honored (each attachment is its
    /// own page space, §2). With `read_only` true it is opened `O_RDONLY` as well as write-rejected
    /// (`25006`); with `read_only` false it is opened `O_RDWR` so DDL/DML can target it (subject to the
    /// one-durable-writer rule, §5).
    pub fn file<P: AsRef<Path>>(path: P) -> AttachSource {
        AttachSource {
            file: true,
            path: Some(path.as_ref().to_path_buf()),
            locking: Locking::Auto,
            file_lock_timeout_ms: crate::file::DEFAULT_FILE_LOCK_TIMEOUT_MS,
            max_storage_bytes: 0,
            credential: None,
        }
    }

    /// Override this file attachment's coordination mode.
    pub fn locking(mut self, locking: Locking) -> AttachSource {
        self.locking = locking;
        self
    }

    /// Override the attach/join deadline in milliseconds (`0` = one immediate attempt).
    pub fn file_lock_timeout_ms(mut self, timeout_ms: u64) -> AttachSource {
        self.file_lock_timeout_ms = timeout_ms;
        self
    }

    /// Limit the attachment's committed storage to `bytes` (spec/design/memory.md §8.1): an in-memory
    /// attachment's page high-water (§8.2), a file attachment's live pages (§8.7). Zero or negative is
    /// unlimited.
    pub fn max_storage_bytes(mut self, bytes: i64) -> AttachSource {
        self.max_storage_bytes = bytes;
        self
    }

    /// Unlock an encrypted file attachment with `credential` (spec/design/encryption.md §5): `28P02`
    /// without one, `28P01` when it does not unwrap the key, `28P03` for a plaintext file, `55000`
    /// for an in-memory source (nothing is at rest) or — until scratch encryption lands — on a handle
    /// that may spill to disk (spec/fileformat/encrypted.md §10).
    pub fn credential(mut self, credential: crate::crypto::Credential) -> AttachSource {
        self.credential = Some(credential);
        self
    }
}

/// A client commit's manifest-overflow chain as the meta tag covers it (encrypted.md §6).
#[cfg(unix)]
fn manifest_chain(delta: &crate::pageservice::delta::Delta) -> Vec<(u32, Vec<u8>)> {
    delta
        .manifest
        .iter()
        .map(|p| (p.index, p.page.clone()))
        .collect()
}

/// What [`Database::rekey`] rewrites a database under: the new codec, or `None` for plaintext.
struct Rekey {
    target: Option<Arc<crate::crypto::PageCodec>>,
}

/// A credential operation on a plaintext file: `28P03` (encryption.md §5).
fn not_encrypted() -> EngineError {
    EngineError::new(
        SqlState::CredentialNotApplicable,
        "the database is not encrypted",
    )
}

/// A credential for an in-memory database: `55000` — nothing is at rest (encryption.md §5).
/// A create's page size: `0` is the default, and the result must be a legal page size (`0A000`
/// otherwise, spec/design/api.md §2.1). Checked before either backing is built.
fn create_page_size(page_size: u32) -> Result<u32> {
    let page_size = if page_size == 0 {
        crate::executor::DEFAULT_PAGE_SIZE
    } else {
        page_size
    };
    crate::format::check_page_size(page_size as usize, false)?;
    Ok(page_size)
}

fn credential_without_file() -> EngineError {
    EngineError::new(
        SqlState::ObjectNotInPrerequisiteState,
        "an in-memory database cannot be encrypted",
    )
}

/// The `54P06` for a commit of database `name` that would exceed its `max_storage_bytes` (memory.md §8.3).
fn storage_limit_error(name: &str, limit: i64) -> EngineError {
    EngineError::new(
        SqlState::StorageLimitExceeded,
        format!("storage of database \"{name}\" exceeded the limit of {limit} bytes"),
    )
}

/// The **storage identity** of a database (spec/design/session.md §2.4; bplus-reshape.md B3): the
/// open pager + leaf buffer pool and the mutable page accounting, shared by every session over the
/// one byte store. Since B3 **every** database has one — a file-backed database over a
/// `FileBlockStore`, an in-memory database over a [`crate::blockstore::MemoryBlockStore`] (with a
/// pinned, unbounded pool — an in-memory database is resident by definition) — so the commit path
/// is one path: `persist` packs dirty pages into the store either way, and the store's `sync` is
/// what durability means for that host (a no-op in memory). The `page_count` / `free_pages` are
/// mutated only under the single-writer gate (so the `Mutex` is uncontended), and `paging` is
/// itself thread-safe ([`crate::paging::SharedPaging`]) so readers fault pages concurrently with
/// the committing writer.
pub(crate) struct Storage {
    /// The page payload size, fixed into the file at creation.
    page_size: u32,
    /// The on-disk high-water (page count) — advances as the file grows; persisted in the meta slot.
    page_count: u32,
    /// The free-list (P6.2 + v25, transactions.md §8): pages dead at the list's generation, reused
    /// lowest-first by the incremental commit allocator. Reuse is gated on the reader-liveness watermark
    /// by `free_gen_txid` — a page is reused only once no reader pins a version older than the generation.
    /// Every commit of a file's owner and of an in-memory or temp domain lists the pages it orphans
    /// here (incremental-reclaim.md §3.2, §10.2); those of the generations not yet merged
    /// (`incr.gens`) are on the list but not reusable.
    free_pages: Vec<u32>,
    /// The shared pager + bounded leaf buffer pool — one per file, shared by every store/snapshot.
    paging: Arc<crate::paging::SharedPaging>,
    /// Opened read-only (api.md §2.1): every session is then read-only and a write is `25006`.
    /// Always `false` for an in-memory database.
    read_only: bool,
    /// The backing file path; `None` for an in-memory database. Surfaced by [`Database::path`].
    path: Option<std::path::PathBuf>,
    /// Host scratch files for spill and temp-table spill ([`crate::spillhost`]); independent of `path`
    /// so read-only database directories never receive spill files. `None` for hosts with no spill
    /// backing.
    spill: Option<Arc<dyn crate::spillhost::SpillHost>>,
    /// Whether this temp domain has spilled from its in-RAM store to a scratch file in the host spill
    /// directory (temp-tables.md §6). Once spilled it stays spilled; its pool is then bounded by
    /// `temp_buffers` instead of pinned. Always `false` for a main or attached domain.
    spilled: bool,
    /// The reachable page count recorded at a file's last free-list rebuild — the trigger basis of a
    /// commit that does not reclaim incrementally (a page client's, [`crate::format::plan_free_list`]);
    /// `0` marks a reclaimable set that is unknown. Unused for an in-memory or temp domain.
    live_at_compaction: u32,
    /// The version the current `free_pages` list is "as of" — the last compaction's txid, or the
    /// committed version at open. It gates within-session reuse under the reader-liveness watermark
    /// (transactions.md §8): a page dead at generation G is safe to reuse only once no live reader pins a
    /// version older than G. `commit_durable` reuses the free-list only when `oldest_live ≥ free_gen_txid`;
    /// otherwise it allocates from the high-water and the free-list waits (still persisted). With no reader
    /// pinning an older version (single-handle, reconstruct-on-open, all readers current) the gate always
    /// passes, so the on-disk byte layout is byte-for-byte unchanged.
    free_gen_txid: u64,
    /// The persisted free list's own chain pages, in chain order (a file-backed domain): the next
    /// commit orphans them (incremental-reclaim.md §3.1).
    free_chain: Vec<u32>,
    /// The incremental-reclamation state ([`crate::incr_reclaim`]): of a file-backed domain, or of an
    /// in-memory or temp domain (incremental-reclaim.md §10). `None` until first used.
    incr: Option<crate::incr_reclaim::IncrState>,
    /// The committed-storage budget (memory.md §8): the in-memory form (Q4a) or the file form (§8.7).
    budget: StorageBudget,
    /// The version of the commit whose catalog root, high-water and free list an in-memory domain's
    /// accounting holds — set where a staged commit is adopted; `None` before its first commit and
    /// after a compaction, when the meta of its image records them. The integrity check compares it
    /// with its pinned version, so it never reads another commit's accounting.
    adopted_txid: Option<u64>,
    /// The live-page accounting of the domain's committed state (memory.md §8.7): persisted in a
    /// file's meta, and kept for an in-memory domain's reclamation (incremental-reclaim.md §10).
    live: crate::format::LiveCount,
    /// The body pages of the empty image a fresh scratch domain (temp, in-memory attachment, rebuild
    /// scratch) was seeded with. Its first snapshot does not adopt that image's catalog tree, so the
    /// first commit lists these pages as orphans; empty afterwards.
    initial: Vec<u32>,
    /// The file host a file-backed domain's compaction goes through ([`crate::filehost`]); `None`
    /// is the OS. Only the deterministic simulator sets another.
    files: Option<Arc<dyn crate::filehost::FileHost>>,
    /// Whether this handle has made the file's directory entry durable ([`Storage::sync_directory_once`]).
    dir_synced: bool,
    /// Set on a page-service owner's main domain: each file commit records its meta page and the
    /// page indices it wrote in `last_commit`, which publication hands to the service window
    /// (spec/pageservice/README.md §4).
    record_commits: bool,
    last_commit: Option<(Vec<u8>, Vec<u32>)>,
    /// Set on a page client's main domain: its file is the owner's, reached through the service
    /// store (page-service.md §4.2), so it never syncs the file's directory.
    service_client: bool,
    /// The handle's synchronous = off (validated-cow.md §4): a file commit defers its barrier to a
    /// flush. Ignored in memory and on a page client's storage, whose commits the owner syncs.
    relaxed: bool,
    /// The in-flight background cap flush, if any; every later storage operation waits for it first
    /// ([`Storage::await_flush`]), so it changes only when the barrier runs, never what is written.
    flushing: Option<std::thread::JoinHandle<Result<()>>>,
    /// Run the cap flush on the committing thread instead (the deterministic simulator).
    inline_flush: bool,
    /// The free list as of the floor — recorded by the first commit of a relaxed batch — the only
    /// pages a pending commit may reuse (validated-cow.md §4 rule 3).
    floor_free: Option<Arc<HashSet<u32>>>,
    /// A page client's view of its owner's batch for the write transaction in progress, from a
    /// relaxed `write_begun` (spec/pageservice/README.md §3.5): the pending set its cumulative
    /// manifest lists, and the only free pages it may reuse while that set is non-empty. Empty
    /// outside a relaxed client's write transaction.
    service_pending: Vec<(u32, u64)>,
    service_reuse: Option<Arc<HashSet<u32>>>,
    /// The time-based flush of a relaxed batch (validated-cow.md §4.1): the handle's
    /// `flush_interval_ms`, its clock, and the batch deadline its commits and idle flusher share.
    deadline: crate::idle_flush::DeadlineFlush,
    /// The local floor this domain reached before its paging was last replaced (compaction, a
    /// rekey, a page-service role change): the floor never moves back (validated-cow.md §4.2).
    floor_base: u64,
    /// On a page-service owner: whether a relaxed page client holds the writer gate, and so plans
    /// against the pending batch. A waiter flush never runs then (validated-cow.md §4.2 rule 2).
    client_planning: Option<ClientPlanning>,
}

/// The in-process writer gate: whether a session holds it, and how many wait for it.
#[derive(Default)]
struct LocalGate {
    active: bool,
    waiting: usize,
}

/// How long a durable wait lets the writers queue drain before it flushes (validated-cow.md §4.2
/// rule 3). A compatibility pin.
const WAITER_DELAY: std::time::Duration = std::time::Duration::from_millis(2);

/// Whether a relaxed page client is planning against its owner's pending batch.
pub(crate) type ClientPlanning = Arc<dyn Fn() -> bool + Send + Sync>;

/// What a waiter flush did (validated-cow.md §4.2).
#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum WaiterFlush {
    /// The floor is the newest generation.
    Flushed,
    /// A relaxed page client is planning against the batch: try again once it ends its write.
    Deferred,
}

/// One cap flush (validated-cow.md §4). A failed barrier may have dropped pending pages from the OS
/// cache ("fsyncgate"), so pages the published snapshot needs could now read stale: the storage is
/// revoked, and every later read, commit, and close fails `58030` until the database is reopened
/// through recovery.
pub(crate) fn cap_flush(paging: &crate::paging::SharedPaging) -> Result<()> {
    let result = paging.pager().flush_pending(true);
    if let Err(e) = &result {
        paging.revoke(EngineError::new(
            SqlState::IoError,
            format!(
                "a deferred durability flush failed; reopen the database: {}",
                e.message
            ),
        ));
    }
    result
}

/// The budget context of one domain's commit (memory.md §8.3, §8.7): its name (for the `54P06`
/// message), its committed snapshot (the one whose pages the commit orphans), and the reader
/// watermark its free-list generations merge under.
pub(crate) struct BudgetCtx<'a> {
    pub(crate) name: &'a str,
    pub(crate) prev: &'a Snapshot,
    /// The handle has no live reader at all: an in-memory attachment's commit may then reuse every
    /// page an earlier commit listed (incremental-reclaim.md §10). Reader versions are main's, and
    /// an attachment-only commit does not advance main's version, so a reader at the current main
    /// version may still hold an older attachment root: only an empty registry proves none does.
    /// Read only where `oldest` is unknown; `false` for a file commit, which does not use it.
    pub(crate) no_readers: bool,
    /// Whether the commit stages any record version; one that stages none and does not grow the
    /// catalog is admitted over the limit (the repair exemption, memory.md §8.3).
    pub(crate) stages_rows: bool,
    /// The reader watermark the commit was gated by, when known (the main domain's commit and its
    /// precheck): it lets older free-list generations be reused under a pinned reader
    /// (incremental-reclaim.md §3.3).
    pub(crate) oldest: Option<u64>,
}

/// The `max_storage_bytes` state of one domain (memory.md §8.1–§8.3, §8.7): the limit, plus the
/// catalog root the last in-memory commit wrote, which the integrity check reads
/// ([`Storage::integrity_generation`]).
#[derive(Default)]
struct StorageBudget {
    /// Positive: the limit in bytes over `page_count × page_size`. Zero or negative: unlimited.
    limit: i64,
    /// The catalog root the last commit wrote; page `0` before the first commit.
    last_cat_root: crate::format::PageRef,
}

impl StorageBudget {
    /// Remember a successful in-memory commit's catalog root.
    fn record(&mut self, staged: &StagedCommit) {
        self.last_cat_root = staged.root;
    }
}

/// An in-memory commit whose pages are written into its block store but whose page accounting is not
/// yet adopted (attached-databases.md §5). The pages occupy only free-list slots and pages past the
/// high-water, none reachable from the published root, so dropping a staged commit leaves the storage
/// exactly as the published root needs it; the next commit re-plans the same pages. Adopting it
/// ([`Storage::adopt_staged`]) advances the high-water, the budget record and the live count, and
/// puts the pages the commit orphaned on the free list — which is sound only once that root is
/// published.
pub(crate) struct StagedCommit {
    /// The attachment the commit belongs to (empty for a temp domain, which adopts in place).
    name: String,
    root: crate::format::PageRef,
    page_count: u32,
    free_remaining: Vec<u32>,
    /// The pages the commit wrote (unioned into the live set of a leak-triggered rebuild).
    written: Vec<u32>,
    /// The commit's reclamation plan ([`crate::incr_reclaim`]).
    mem: crate::incr_reclaim::MemReclaim,
}

impl StagedCommit {
    /// Summarize a written incremental plan and its reclamation plan, taking the plan's remaining
    /// free pages.
    fn new(
        name: String,
        write: &mut crate::format::IncrementalWrite,
        mem: crate::incr_reclaim::MemReclaim,
    ) -> StagedCommit {
        StagedCommit {
            name,
            root: write.root,
            page_count: write.page_count,
            free_remaining: std::mem::take(&mut write.free_remaining),
            written: write.pages.iter().map(|(index, _)| *index).collect(),
            mem,
        }
    }
}

/// How many session-local temp domains have spilled to a scratch file in this process
/// (temp-tables.md §6) — the conformance harness's forced temp-spill mode reports it, so a run that
/// never actually spilled cannot pass silently.
pub static TEMP_SPILLS: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

impl Storage {
    /// A fresh per-domain storage identity for a TEMP snapshot (temp-tables.md §6, bplus-reshape.md): a
    /// private in-RAM `MemoryBlockStore` read/written through the SAME pager + packed-leaf path as an
    /// in-memory database, with a PINNED (unbounded) pool — a temp domain is resident by definition (§5).
    /// Each commit lists its copy-on-write orphans on the in-RAM free list (incremental-reclaim.md
    /// §10), so they are reclaimed rather than leaked (a temp store is never reopened). Seeded with
    /// the empty from-scratch image exactly as an in-memory database, so `page_count` starts past the
    /// meta slots. Zero file writes: this byte store is entirely separate from the main database file.
    pub(crate) fn new_temp(page_size: u32) -> Storage {
        Storage::new_scratch(page_size, None).expect("a fresh temp image always opens")
    }

    /// A rebuild's scratch domain (spec/design/encryption.md §5): a temp domain in the target layout,
    /// sealed under the throwaway `codec` when the target is encrypted.
    fn new_scratch(
        page_size: u32,
        codec: Option<Arc<crate::crypto::PageCodec>>,
    ) -> Result<Storage> {
        let image = Snapshot::default().to_image_sealed(page_size, 0, codec.as_deref())?;
        let page_count = (image.len() / page_size as usize) as u32;
        let store: Box<dyn crate::blockstore::BlockStore> =
            Box::new(crate::blockstore::MemoryBlockStore::new(image));
        let mut pager = crate::pager::Pager::from_store(store)?;
        if codec.is_some() {
            pager.set_encrypted();
        }
        // Pinned/unbounded pool, mirroring an in-memory database (resident by definition).
        let paging = crate::paging::SharedPaging::with_codec(pager, usize::MAX, codec);
        // The domain's first snapshot is built empty, not loaded from this image, so its first commit
        // orphans the image's body pages (the empty catalog tree) rather than finding them by a walk.
        let initial: Vec<u32> = (paging.cap().first_body()..page_count).collect();
        Ok(Storage {
            page_size,
            page_count,
            free_pages: Vec::new(),
            paging,
            read_only: false,
            path: None,
            spill: None,
            spilled: false,
            live_at_compaction: 0,
            free_gen_txid: 0,
            free_chain: Vec::new(),
            incr: None,
            budget: StorageBudget::default(),
            adopted_txid: None,
            live: crate::format::LiveCount {
                live: initial.len() as u32,
            },
            initial,
            files: None,
            dir_synced: false,
            record_commits: false,
            last_commit: None,
            service_client: false,
            relaxed: false,
            flushing: None,
            inline_flush: false,
            floor_free: None,
            floor_base: 0,
            client_planning: None,
            service_pending: Vec::new(),
            service_reuse: None,
            deadline: crate::idle_flush::DeadlineFlush::default(),
        })
    }

    /// The generation `txid` of this domain as the integrity check examines it, with the domain's
    /// paging (spec/design/integrity-check.md §3.1, §5.1); `None` when later commits overwrote its meta
    /// slot. Called under the storage lock, so no commit is writing meanwhile. A file's generation is
    /// what its meta slot records. An in-memory domain's commits write no free list and no live page
    /// count, so its free list is the handle's and its live count is not checked; an in-memory
    /// attachment's commits write no meta at all, so its catalog root is the last commit's.
    pub(crate) fn integrity_generation(
        &self,
        txid: u64,
    ) -> Result<
        Option<(
            crate::format::IntegrityGeneration,
            Arc<crate::paging::SharedPaging>,
        )>,
    > {
        if self.path.is_some() {
            let Some(mut generation) = crate::format::integrity_generation(&self.paging, txid)?
            else {
                return Ok(None);
            };
            // The key block (integrity-check.md §3.1), on the owner only: a page client's reads of
            // pages 2–3 are answered with the owner's held copy. A credential change writes both
            // pages under this storage lock, so the pair read here is before or after it.
            if let Some(codec) = self.paging.codec() {
                let mut pager = self.paging.pager();
                if !pager.trusts_meta() {
                    let (page2, page3) = (pager.read_block(2)?, pager.read_block(3)?);
                    if let Some(page) =
                        crate::crypto::key_block_mismatch(&page2, &page3, &codec.key_block())
                    {
                        generation
                            .findings
                            .push((crate::integrity_kinds::KEY_BLOCK_MISMATCH, page));
                    }
                }
            }
            return Ok(Some((generation, Arc::clone(&self.paging))));
        }
        // In memory (integrity-check.md §2): the catalog root, high-water and free list are the
        // handle's, and there is no live count or manifest to check. They must be the pinned
        // version's: a commit adopted since (or not yet adopted) means pin again.
        let root = match self.adopted_txid {
            Some(adopted) if adopted != txid => return Ok(None),
            Some(_) => self.budget.last_cat_root,
            // No commit adopted yet: the image this domain was created, opened or compacted from
            // records the root in the meta of the pinned version (its other slot may be torn).
            None => {
                let mut pager = self.paging.pager();
                let mut root = None;
                for slot in 0..2 {
                    let block = pager.read_block(slot)?;
                    if let Some(m) = crate::format::parse_meta(&block)
                        && m.txid == txid
                    {
                        root = Some(crate::format::PageRef {
                            page: m.root_page,
                            tag: m.root_tag,
                        });
                    }
                }
                match root {
                    Some(root) => root,
                    None => return Ok(None),
                }
            }
        };
        let generation = crate::format::IntegrityGeneration {
            root,
            page_count: self.page_count,
            live_pages: None,
            free: crate::format::IntegrityFree::List(self.free_pages.clone()),
            protected: HashSet::new(),
            findings: Vec::new(),
            remap: self.paging.remap(),
        };
        Ok(Some((generation, Arc::clone(&self.paging))))
    }

    /// The domain's shared pager (attached to every temp store so its `OnDisk` leaves fault through the
    /// temp pool).
    pub(crate) fn paging(&self) -> &Arc<crate::paging::SharedPaging> {
        &self.paging
    }

    /// The committed page high-water — the page-based temp budget basis (temp-tables.md §7).
    pub(crate) fn page_count(&self) -> u32 {
        self.page_count
    }

    /// Stage a TEMP snapshot's dirty pages into the domain's store (temp-tables.md §6): the SAME
    /// incremental copy-on-write serialize as a file/in-memory commit, but with NO meta slot and NO
    /// sync — a temp domain is never reopened and has no durability barrier — then the residency flip
    /// (clean leaves demote to `OnDisk`). ZERO main-file writes: only the temp byte store is touched.
    /// Assigns page ids on `snap` in place. Staged pages occupy only free-list slots and pages past
    /// the high-water, so the caller stages BEFORE the main persist and adopts
    /// ([`adopt_staged`](Self::adopt_staged)) after it: a failure anywhere in between leaves the temp
    /// store matching its still-committed root.
    ///
    /// Spill-to-disk (temp-tables.md §6): once the domain's page bytes exceed `temp_buffers` (`0` ⇒
    /// never) and the host has a spill directory, the in-RAM store migrates to a scratch file there and
    /// the pool is bounded by `temp_buffers`. Residency only — the page layout, and so results, cost,
    /// and the `54P03` point, are unchanged.
    ///
    /// `prev` is the domain's committed snapshot, whose pages this commit orphans (`None` before the
    /// first commit of a scratch build). `can_merge` is the session's cursor watermark: with no
    /// streaming cursor open over the domain, every listed orphan is reusable
    /// (incremental-reclaim.md §10).
    pub(crate) fn stage_temp(
        &mut self,
        snap: &mut Snapshot,
        prev: Option<&Snapshot>,
        can_merge: bool,
        temp_buffers: usize,
        spill: Option<&Arc<dyn crate::spillhost::SpillHost>>,
    ) -> Result<StagedCommit> {
        // A temp/in-memory store keeps its free-list in RAM (no meta), so it persists no free-list
        // pages.
        if can_merge {
            self.incr_memory();
            self.incr_merge(u64::MAX);
        }
        let staged = self.stage_planned(snap, None, prev, String::new())?;
        let bytes = staged.page_count as u64 * self.page_size as u64;
        if !self.spilled
            && temp_buffers > 0
            && bytes > temp_buffers as u64
            && let Some(spill) = spill
        {
            let store = crate::blockstore::ScratchBlockStore::create(spill.as_ref())?;
            self.paging.pager().migrate_store(Box::new(store))?;
            self.spilled = true;
            TEMP_SPILLS.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        }
        if self.spilled {
            let capacity = if temp_buffers == 0 {
                usize::MAX
            } else {
                crate::paging::cache_budget(temp_buffers)
            };
            self.paging.set_capacity(capacity);
        }
        Ok(staged)
    }

    /// Whether this temp domain has spilled to a scratch file (temp-tables.md §6).
    pub(crate) fn spilled(&self) -> bool {
        self.spilled
    }

    /// The first half of a temp or in-memory attachment commit: write `snap`'s dirty pages into the
    /// in-RAM store and take the residency flip, but adopt none of the page accounting. An in-memory
    /// attachment stages in `commit_tx` and adopts only after main persists and the roots publish
    /// (attached-databases.md §5): adopting first would let a failed main persist leave a free list
    /// computed from an unpublished root, so a later commit could overwrite pages the published root
    /// still references.
    pub(crate) fn stage_in_memory(
        &mut self,
        snap: &mut Snapshot,
        budget: Option<&BudgetCtx<'_>>,
        name: String,
    ) -> Result<StagedCommit> {
        self.incr_merge_budget(budget);
        self.stage_planned(snap, budget, budget.map(|ctx| ctx.prev), name)
    }

    /// [`stage_in_memory`](Self::stage_in_memory) after the generations the reader watermark allows
    /// are merged. `prev` is the domain's committed snapshot (`None` when it has none): the commit
    /// lists the pages it orphans in it.
    fn stage_planned(
        &mut self,
        snap: &mut Snapshot,
        budget: Option<&BudgetCtx<'_>>,
        prev: Option<&Snapshot>,
        name: String,
    ) -> Result<StagedCommit> {
        // The base of the free list is always reusable here: a page reaches it only when no reader
        // pinned a version at which it was live, and a later reader pins a later version
        // (transactions.md §8).
        let mut write = self.plan_in_memory(snap, true, budget)?;
        let mem = match self.incr_plan_memory(&write, prev) {
            Ok(mem) => mem,
            Err(e) => {
                snap.unassign_pages(&write.pages);
                return Err(e);
            }
        };
        {
            let mut pager = self.paging.pager();
            pager.reserve(write.page_count)?;
            for (index, bytes) in &write.pages {
                pager.write_block(*index, bytes)?;
            }
            // No meta write, no sync: never reopened, no durability barrier.
        }
        // Invalidate rewritten pages AFTER the pager guard drops — pool-then-pager order (paging.rs): a
        // no-op unless the plan drew a free page id for a new node.
        for (index, _) in &write.pages {
            self.paging.invalidate(*index);
        }
        let staged = StagedCommit::new(name, &mut write, mem);
        snap.publish_gist_roots(write.gist_roots);
        snap.cat_grew = false; // the commit is planned and written; the fact was its plan's
        snap.demote_clean_leaves();
        Ok(staged)
    }

    /// The second half of [`stage_temp`](Self::stage_temp) / [`stage_in_memory`](Self::stage_in_memory):
    /// adopt a staged commit's page accounting relative to `snap`, its now-committed root. The pages
    /// the commit orphaned join the free list (incremental-reclaim.md §10.2). `can_reclaim` is
    /// whether no reader pins an older version, which the leak-triggered rebuild needs.
    pub(crate) fn adopt_staged(
        &mut self,
        snap: &Snapshot,
        staged: StagedCommit,
        can_reclaim: bool,
    ) -> Result<()> {
        self.page_count = staged.page_count;
        self.adopted_txid = Some(snap.txid);
        self.budget.record(&staged);
        self.incr_adopt_memory(snap, staged, can_reclaim)
    }

    /// Plan an in-memory commit's page allocation under the domain's `max_storage_bytes` limit
    /// (memory.md §8.3), before any page is written. Without a budget context (a temp domain, which
    /// `max_temp_storage_bytes` bounds) or under an unlimited limit this is the plain incremental plan.
    /// The plan reuses only the base of the free list: a page of an unmerged generation may still
    /// be read by a pinned reader. A plan that raises the high-water past the limit fails `54P06`
    /// unless the repair exemption admits it; every dead page is already listed, so there is nothing
    /// to compact (incremental-reclaim.md §10.6).
    fn plan_in_memory(
        &mut self,
        snap: &mut Snapshot,
        reuse: bool,
        budget: Option<&BudgetCtx<'_>>,
    ) -> Result<crate::format::IncrementalWrite> {
        let allowed = self
            .incr_memory()
            .newer()
            .map(|newer| crate::incr_reclaim::exclude_newer(None, &newer, &self.free_pages));
        let write = snap.incremental_image_allowed(
            self.page_size,
            self.page_count,
            &self.free_pages,
            reuse,
            allowed.as_ref(),
            Some(&self.paging),
        )?;
        let Some(ctx) = budget else {
            return Ok(write);
        };
        if self.fits(&write) {
            return Ok(write);
        }
        self.admit_repair(write, ctx)
    }

    /// The repair exemption (memory.md §8.3): copy-on-write needs fresh pages before the ones a
    /// delete frees are dead, so a commit that stages no record version and does not grow the catalog
    /// — pure deletes and drops — is admitted over the limit; anything else fails `54P06`. "Does not
    /// grow the catalog" is that the commit adds no catalog entry and lengthens none (`cat_grew`).
    fn admit_repair(
        &self,
        write: crate::format::IncrementalWrite,
        ctx: &BudgetCtx<'_>,
    ) -> Result<crate::format::IncrementalWrite> {
        if !ctx.stages_rows && !write.cat_grew {
            return Ok(write);
        }
        Err(storage_limit_error(ctx.name, self.budget.limit))
    }

    /// The live-page count a FILE commit of `write` would publish, admitted under the file form of
    /// `max_storage_bytes` (memory.md §8.7) before any page is written. The measure is the live
    /// pages — reachable from the new catalog root — times the page size, so free pages do not
    /// count. A commit is admitted when the domain is
    /// unlimited, when it does not grow the live count, when it fits, or under the repair exemption
    /// (it stages no record version and adds no catalog entry and lengthens none). There is
    /// no forced compaction: reclaiming dead pages cannot lower the measure.
    ///
    /// An incremental commit (incremental-reclaim.md §2) also lists the B-tree and overflow pages
    /// the commit orphans, returned beside the count.
    fn admit_file(
        &self,
        write: &crate::format::IncrementalWrite,
        ctx: &BudgetCtx<'_>,
    ) -> Result<(crate::format::LiveCount, Vec<u32>)> {
        let (live, tree) = if self.incr_on() {
            self.live.after_ids(write, ctx.prev, &self.paging)?
        } else {
            (self.live.after(write, ctx.prev, &self.paging)?, Vec::new())
        };
        let limit = self.budget.limit;
        if limit <= 0
            || live.live <= self.live.live
            || u64::from(live.live) * u64::from(self.page_size) <= limit as u64
            || (!ctx.stages_rows && !write.cat_grew)
        {
            return Ok((live, tree));
        }
        Err(storage_limit_error(ctx.name, limit))
    }

    /// Whether `write` is admitted (memory.md §8.3): an unlimited domain, a commit that does not
    /// raise the high-water (the shrink-and-repair exemption), or one whose new high-water fits.
    fn fits(&self, write: &crate::format::IncrementalWrite) -> bool {
        self.budget.limit <= 0
            || write.page_count <= self.page_count
            || u64::from(write.page_count) * u64::from(self.page_size) <= self.budget.limit as u64
    }

    /// Check a domain's budget ahead of a multi-root commit (memory.md §8.3, §8.7), so a rejection
    /// in a domain committed later publishes no domain's pages: plan (an in-memory domain after the
    /// merge its commit will make; a file with its live-page admission), then release the plan's page
    /// ids. The real commit re-plans the same allocation.
    pub(crate) fn precheck_budget(
        &mut self,
        snap: &Snapshot,
        reuse: bool,
        budget: &BudgetCtx<'_>,
    ) -> Result<()> {
        if self.budget.limit <= 0 {
            return Ok(());
        }
        // The plan edits the snapshot's catalog tree, so it runs on a copy: the copy shares the
        // dirty nodes whose page ids are released below, and the catalog edits go with it. The real
        // commit plans the same edits again.
        let snap = &mut snap.clone();
        if self.path.is_some() {
            self.await_flush()?;
            // Plan as the commit will: a pending relaxed batch reuses only pages free at its floor.
            // A commit past its batch's deadline flushes first and plans without that restriction
            // (validated-cow.md §4.1); the answer is the same, since live pages (memory.md §8.7) do
            // not depend on which page ids a commit takes.
            let allowed = self.floor_free_for(self.batch_open());
            let write = snap.incremental_image_allowed(
                self.page_size,
                self.page_count,
                &self.free_pages,
                reuse,
                allowed.as_deref(),
                Some(&self.paging),
            )?;
            let admitted = self.admit_file(&write, budget);
            snap.unassign_pages(&write.pages);
            return admitted.map(|_| ());
        }
        self.incr_merge_budget(Some(budget));
        let write = self.plan_in_memory(snap, reuse, Some(budget))?;
        snap.unassign_pages(&write.pages);
        Ok(())
    }

    /// Whether the free list holds the page just below the high-water, so a commit that may reuse it
    /// truncates the file (format.md *Trailing truncation*).
    #[cfg(unix)]
    pub(crate) fn ends_free(&self) -> bool {
        self.free_pages.last() == Some(&self.page_count.wrapping_sub(1))
    }

    /// The committed-storage measure: an in-memory domain's logical high-water times the page size
    /// (memory.md §8.2), a file-backed domain's live pages times the page size (§8.7).
    pub(crate) fn storage_bytes(&self) -> i64 {
        let pages = if self.path.is_some() {
            self.live.live
        } else {
            self.page_count
        };
        i64::from(pages) * i64::from(self.page_size)
    }

    /// Wait for an in-flight background cap flush. Its error is the barrier's, which also revoked
    /// the storage, so the next commit fails regardless.
    pub(crate) fn await_flush(&mut self) -> Result<()> {
        let Some(handle) = self.flushing.take() else {
            return Ok(());
        };
        handle.join().unwrap_or_else(|_| {
            Err(EngineError::new(
                SqlState::IoError,
                "a deferred durability flush panicked",
            ))
        })
    }

    /// Make every pending commit durable (validated-cow.md §4): close, detach, ownership release,
    /// and a page client's `begin_write`.
    pub(crate) fn flush(&mut self) -> Result<()> {
        let held = self.deadline.hold();
        let batch = held.as_ref().map(crate::idle_flush::Held::lock);
        self.await_flush()?;
        self.paging.pager().flush_pending(true)?;
        if let Some(mut batch) = batch {
            batch.clear();
        }
        Ok(())
    }

    /// The local floor (validated-cow.md §4.2): the `txid` of the newest generation of this file
    /// domain known durable. Meaningless for an in-memory domain and for a page client's storage,
    /// whose pager records every commit as durable; the caller handles both.
    pub(crate) fn floor_txid(&self) -> u64 {
        self.floor_base.max(self.paging.pager().floor_txid())
    }

    /// Keep the floor across a replacement of the paging: the new image is adopted as an opened
    /// one is, so its own floor starts over.
    pub(crate) fn carry_floor(&mut self) {
        if !self.service_client {
            self.floor_base = self.floor_txid();
        }
    }

    /// A waiter flush (validated-cow.md §4.2): stabilize an adopted generation and make every
    /// pending commit durable, unless a relaxed page client is planning against the batch. A failed
    /// barrier revokes the storage, as a failed cap flush does. A read-only handle runs no barrier.
    pub(crate) fn waiter_flush(&mut self) -> Result<WaiterFlush> {
        let held = self.deadline.hold();
        let batch = held.as_ref().map(crate::idle_flush::Held::lock);
        self.await_flush()?;
        if self.read_only {
            return Ok(WaiterFlush::Flushed);
        }
        if self
            .client_planning
            .as_ref()
            .is_some_and(|planning| planning())
        {
            return Ok(WaiterFlush::Deferred);
        }
        // The floor is a claim about the file a reader of this name opens, so its directory entry
        // must be durable too, as before the first commit.
        self.sync_directory_once();
        let result = self.paging.pager().flush_to_floor();
        if let Err(e) = &result {
            self.paging.revoke(EngineError::new(
                SqlState::IoError,
                format!(
                    "a deferred durability flush failed; reopen the database: {}",
                    e.message
                ),
            ));
        }
        result?;
        if let Some(mut batch) = batch {
            batch.clear();
        }
        Ok(WaiterFlush::Flushed)
    }

    /// Set how a page-service owner's domain learns that a relaxed page client is planning.
    #[cfg(unix)]
    pub(crate) fn set_client_planning(&mut self, planning: Option<ClientPlanning>) {
        self.client_planning = planning;
    }

    /// A relaxed page client's `begin_write` on the owner (validated-cow.md §4.1 rule 4): the
    /// client is about to plan against the pending batch, so a batch past its deadline is flushed
    /// first, as the owner's own commit would (shrinking nothing, like the flush before a
    /// synchronous client).
    #[cfg(unix)]
    pub(crate) fn begin_client_batch(&mut self) -> Result<()> {
        let held = self.deadline.hold();
        let mut batch = held.as_ref().map(crate::idle_flush::Held::lock);
        self.await_flush()?;
        if let Some(batch) = batch.as_mut()
            && self.paging.pager().has_pending()
            && batch.passed(self.deadline.now())
        {
            self.paging.pager().flush_pending(false)?;
            batch.clear();
        }
        Ok(())
    }

    /// A relaxed page client's commit on the owner (validated-cow.md §4.1 rule 4): one that started
    /// a batch sets its deadline from a reading taken now; one that reached the cap ends it.
    #[cfg(unix)]
    fn after_client_commit(&mut self, began_empty: bool, cap_reached: bool) {
        let Some(held) = self.deadline.hold() else {
            return;
        };
        let mut batch = held.lock();
        if cap_reached {
            batch.clear();
        } else if began_empty {
            let now = self.deadline.now();
            let background = (!self.inline_flush).then_some(&self.paging);
            self.deadline
                .after_commit(&held, &mut batch, true, true, now, background);
        }
    }

    /// The writer gate this domain's idle flusher takes first: a page-service owner's, or `None`.
    #[cfg(unix)]
    pub(crate) fn set_flush_gate(&mut self, gate: Option<crate::idle_flush::FlushGate>) {
        self.deadline.set_gate(gate);
    }

    /// End the time-based flush's batch (validated-cow.md §4.1): another flush made it durable, or
    /// the domain's paging is being replaced.
    pub(crate) fn end_timed_batch(&mut self) {
        if let Some(held) = self.deadline.hold() {
            held.lock().clear();
        }
    }

    /// Set the handle's durability mode on this domain: `synchronous = off` (`relaxed`) and its
    /// time-based flush (validated-cow.md §4.1).
    pub(crate) fn set_synchronous(
        &mut self,
        relaxed: bool,
        flush_interval_ms: u64,
        env: &crate::environment::Environment,
    ) {
        self.relaxed = relaxed;
        let gate = self.deadline.take_gate();
        self.deadline = crate::idle_flush::DeadlineFlush::new(flush_interval_ms, env);
        self.deadline.set_gate(gate);
    }

    /// The owner's flush before granting a page client's `begin_write`: like [`flush`](Storage::flush),
    /// but a pending trailing-truncation shrink waits for the owner's next barrier. The Node core runs this
    /// flush on its service worker, outside the engine's pager, so every core leaves the shrink to the
    /// owner and file lengths agree (format.md *Trailing truncation*).
    #[cfg(unix)]
    pub(crate) fn flush_for_client(&mut self) -> Result<()> {
        self.await_flush()?;
        self.paging.pager().flush_pending(false)?;
        self.end_timed_batch();
        Ok(())
    }

    /// End a batch that reached the cap: the flush runs on its own thread (or inline for the
    /// simulator, or where the host has no threads), and the domain's next operation waits for it.
    /// Its failure revokes the storage, so the next commit and close report it; the commit that
    /// reached the cap is already published.
    fn start_cap_flush(&mut self) {
        let paging = Arc::clone(&self.paging);
        if self.inline_flush {
            let _ = cap_flush(&paging);
            return;
        }
        let background = Arc::clone(&paging);
        match std::thread::Builder::new()
            .name("jed-cap-flush".into())
            .spawn(move || cap_flush(&background))
        {
            Ok(handle) => self.flushing = Some(handle),
            Err(_) => {
                let _ = cap_flush(&paging);
            }
        }
    }

    /// The reuse restriction of the commit about to plan (validated-cow.md §4 rule 3). With nothing
    /// pending the floor is the committed generation, so a relaxed domain records the pages free now
    /// — the floor's free list — and allows them all; while a batch is pending only those not yet
    /// consumed may be reused, since a page freed during the batch may still be needed by the floor.
    /// The restriction binds every commit that begins inside a batch, a synchronous = on owner's
    /// included, since its relaxed page clients may have opened one (page-service.md §6).
    fn reuse_allowed(&mut self, pending: bool) -> Option<Arc<HashSet<u32>>> {
        if pending {
            return self.floor_free_for(true);
        }
        if self.relaxed_file() {
            self.record_floor_free();
        }
        None
    }

    /// Record the committed free list as the floor's, for a batch about to start: by the domain's
    /// own first relaxed commit, or by a relaxed page client's (README.md §3.5).
    pub(crate) fn record_floor_free(&mut self) {
        self.floor_free = Some(Arc::new(self.free_pages.iter().copied().collect()));
    }

    /// The restriction a pending batch plans under, without recording a new floor. A page client's
    /// is the reuse list its owner sent.
    pub(crate) fn floor_free_for(&self, pending: bool) -> Option<Arc<HashSet<u32>>> {
        if !pending {
            return None;
        }
        let allowed = if self.service_client {
            &self.service_reuse
        } else {
            &self.floor_free
        };
        Some(allowed.clone().unwrap_or_else(|| Arc::new(HashSet::new())))
    }

    /// The pending set the commit about to plan carries in its manifest: the domain's own, or, on a
    /// page client, its owner's from a relaxed `write_begun`.
    fn batch_entries(&self) -> Vec<(u32, u64)> {
        if self.service_client {
            return self.service_pending.clone();
        }
        self.paging.pager().pending_entries()
    }

    /// Whether the commit about to plan begins inside a batch.
    fn batch_open(&self) -> bool {
        if self.service_client {
            return !self.service_pending.is_empty();
        }
        self.paging.pager().has_pending()
    }

    /// Record the owner's batch a relaxed `write_begun` named (README.md §3.5), or clear it (empty
    /// lists) when the write transaction ends.
    pub(crate) fn set_service_batch(&mut self, pending: Vec<(u32, u64)>, reuse: Vec<u32>) {
        self.service_reuse = (!pending.is_empty()).then(|| Arc::new(reuse.into_iter().collect()));
        self.service_pending = pending;
    }

    /// Whether this domain's commits batch their barrier.
    fn relaxed_file(&self) -> bool {
        self.relaxed && self.path.is_some() && !self.service_client
    }

    /// Whether this domain holds no relaxed commit pending a flush — no pending set, no adopted
    /// generation awaiting stabilization, no failed barrier, no flush in flight — so its published
    /// version is the one it treats as durable (the simulator's floor rule).
    /// Whether this storage holds a non-empty pending set — a relaxed batch not yet flushed
    /// (validated-cow.md §4), inside which a commit may not lower the high-water.
    #[cfg(feature = "sim")]
    pub(crate) fn engine_pending(&self) -> bool {
        self.paging.pager().has_pending()
    }

    #[cfg(feature = "sim")]
    pub(crate) fn engine_flushed(&self) -> bool {
        let pager = self.paging.pager();
        !pager.has_pending()
            && !pager.needs_stabilize()
            && !pager.is_poisoned()
            && self.flushing.is_none()
    }

    /// Make the database file's directory durable before the first durable commit after open
    /// (validated-cow.md §3). A process that crashed between a compaction's or create's rename and its
    /// directory sync leaves the new file in place but its directory entry unsynced; a later power
    /// loss could revert the rename and bring back the older file, losing every commit made since.
    /// Syncing a file never makes its directory entry durable, so the first writer does it once. Best
    /// effort, like every directory sync, and skipped under `fsync=off`.
    fn sync_directory_once(&mut self) {
        if self.dir_synced || self.service_client {
            return;
        }
        let Some(path) = &self.path else {
            return;
        };
        self.dir_synced = true;
        if self.paging.pager().skips_sync() {
            return;
        }
        let os = crate::filehost::OsFileHost;
        let files: &dyn crate::filehost::FileHost = match &self.files {
            Some(files) => files.as_ref(),
            None => &os,
        };
        if let Ok(real) = files.real_path(path)
            && let Some(dir) = real.parent()
        {
            files.sync_dir(dir);
        }
    }

    /// Durably publish `snap` into this storage via an **incremental** copy-on-write commit
    /// (spec/fileformat/format.md; transactions.md §9) — the same recipe [`Shared::persist`] uses for
    /// the MAIN domain, factored out so a host-attached FILE database (attached-databases.md §5, Slice 2)
    /// commits durably through it too: write the dirty pages this commit introduced (reusing free-list
    /// pages first), write the validated meta and sync once. Accounting advances only after the
    /// barrier succeeds. Ephemeral memory stores retain their existing RAM reclamation path.
    /// Runs under the caller's writer gate; reclamation and reuse obey the reader watermark.
    pub(crate) fn commit_durable(
        &mut self,
        snap: &mut Snapshot,
        can_reclaim: bool,
        can_reuse: bool,
        budget: Option<&BudgetCtx<'_>>,
    ) -> Result<()> {
        if self.path.is_some() {
            let ctx = budget.expect("a file commit names its previous snapshot");
            // The batch deadline (validated-cow.md §4.1): held from the clock reading to the
            // publish, so the idle flusher never runs inside a commit. The file's owner times every
            // batch, a synchronous one's included, since its relaxed page clients may open one.
            let held = if self.service_client {
                None
            } else {
                self.deadline.hold()
            };
            let mut batch = held.as_ref().map(crate::idle_flush::Held::lock);
            self.await_flush()?;
            self.paging.pager().check_commit()?;
            let mut pending = self.batch_open();
            // One reading by a relaxed commit, or by any commit that begins inside a batch (rule 1).
            let now =
                (batch.is_some() && (pending || self.relaxed_file())).then(|| self.deadline.now());
            if let (Some(batch), Some(now)) = (batch.as_mut(), now)
                && pending
                && batch.passed(now)
            {
                // Past the deadline: flush the batch before planning (rule 3).
                self.paging.pager().flush_pending(true)?;
                batch.clear();
                pending = false;
            }
            // Fold the free-list generations no reader can observe; the rest stay off this commit's
            // reuse (incremental-reclaim.md §3.3).
            let mut newer = None;
            if self.incr_active() {
                if can_reclaim {
                    self.incr_merge(snap.txid);
                } else if let Some(oldest) = ctx.oldest {
                    self.incr_merge(oldest);
                }
                newer = self.incr.as_ref().and_then(|incr| incr.newer());
            }
            let mut allowed = self.reuse_allowed(pending);
            if let Some(newer) = &newer {
                allowed = Some(Arc::new(crate::incr_reclaim::exclude_newer(
                    allowed.as_deref(),
                    newer,
                    &self.free_pages,
                )));
            }
            // Deferral (deferred-interior.md §9.4): defer interior pages when the plan fits the list,
            // else fold -- write every stale interior fresh and publish an empty list. The decision
            // is a pure function of the committed list, the dirty-node structure, the committed free
            // list and the high-water, taken before allocation.
            let encrypted = self.paging.codec().is_some();
            let ps = self.page_size as usize;
            let defer = crate::format::remap::defer_on(ps, encrypted);
            let committed = self.paging.remap();
            let mut d = None;
            if defer {
                d = crate::format::remap::plan_deferral(
                    snap,
                    Some(ctx.prev),
                    &committed,
                    crate::format::remap::migrate_hint(&self.free_pages, self.page_count),
                    crate::format::remap::capacity(ps, encrypted),
                );
            }
            if d.is_none() {
                snap.unstale(&committed.parents()); // fold: the published list is empty
            }
            // The catalog steps of the plan (format.md *Catalog*, *Commit* step 2; *Deferral* step
            // 5). A relaxed batch is open while its pending set is non-empty, so a relaxed commit
            // must write at least one page, and so must a page client's, whose delta lists at least
            // one (spec/pageservice/README.md §3.5); and a catalog tree node at the migration page
            // is moved.
            let cat = crate::format::CatPlan {
                must_write: self.relaxed_file() || self.service_client,
                migrate: crate::format::remap::migrate_hint(&self.free_pages, self.page_count),
            };
            let mut write = snap.incremental_image_deferred(
                self.page_size,
                self.page_count,
                &self.free_pages,
                can_reuse,
                allowed.as_deref(),
                Some(&self.paging),
                d.as_mut(),
                cat,
            )?;
            if defer && write.remap.is_none() {
                write.remap = Some(Arc::default()); // a folded commit publishes an empty list
            }
            let (live, tree) = self.admit_file(&write, ctx)?;
            if self.incr_on()
                && let Some(incr) = self.incr.as_mut()
            {
                incr.tree = tree;
            }
            let cap_reached = self.commit_file(
                snap,
                write,
                live,
                can_reclaim,
                can_reuse,
                allowed.as_deref(),
            )?;
            if let (Some(held), Some(batch), Some(now)) = (&held, batch.as_mut(), now) {
                let background = (!self.inline_flush).then_some(&self.paging);
                let continues = self.relaxed_file() && !cap_reached;
                self.deadline
                    .after_commit(held, batch, !pending, continues, now, background);
            }
            snap.cat_grew = false; // the commit is done; the fact was its plan's
            Ok(())
        } else {
            self.incr_merge_budget(budget);
            let write = self.plan_in_memory(snap, can_reuse, budget)?;
            self.commit_in_memory(snap, write, budget.map(|ctx| ctx.prev), can_reclaim)?;
            snap.cat_grew = false; // as above
            Ok(())
        }
    }

    /// File commit: write body pages so the reclamation walk can read the new catalog, then
    /// jointly allocate free-list/manifest pages. Publish the validated meta and sync once. Returns
    /// whether the commit reached the relaxed batch cap (a flush follows).
    fn commit_file(
        &mut self,
        snap: &mut Snapshot,
        write: crate::format::IncrementalWrite,
        live: crate::format::LiveCount,
        can_reclaim: bool,
        can_reuse: bool,
        allowed: Option<&HashSet<u32>>,
    ) -> Result<bool> {
        self.sync_directory_once();
        let ps = self.page_size as usize;
        let relaxed = self.relaxed_file();
        // Write the dirty tree + catalog first (unsynced) so the reachability walk can read the new
        // catalog back (the pager writes through — read-your-writes). The guard is released before the
        // walk, which re-locks the pager itself.
        {
            let mut pager = self.paging.pager();
            pager.begin_commit()?;
            pager.write_commit_pages(write.page_count, &write.pages, relaxed)?;
        }
        let pending = self.batch_entries();
        // An incremental commit lists its orphans (incremental-reclaim.md §3.2), holding those a
        // pending batch wrote (§3.4), and rebuilds only on the leak trigger (§3.5).
        let mut incr = None;
        if self.incr_active() {
            let (listed, held) = self
                .incr
                .as_ref()
                .expect("incr_active creates the state")
                .orphans(&self.free_chain, &pending, &write);
            let due = self.incr_due();
            incr = Some((crate::incr_reclaim::IncrPlan { listed, due }, held));
        }
        // Deferral (deferred-interior.md §9): the walks below read interiors from disk, so they need
        // this commit's list; the committed one comes back on any failure (§9.11): a page client's
        // commit the owner refused leaves the handle usable, and its next commit plans its deferral
        // from the resident list, which must not name pages the refused commit wrote.
        let prev_remap = self.paging.remap();
        self.paging
            .set_remap(write.remap.clone().unwrap_or_default());
        let plan = match crate::format::plan_free_list(
            snap,
            &self.paging,
            &write,
            self.live_at_compaction,
            self.free_gen_txid,
            ps,
            crate::format::FreeListPolicy {
                reclaim: can_reclaim,
                reuse: can_reuse,
                // Only the file's owner lowers the high-water, and only against a durable floor: a
                // page client's delta never shrinks it, and a commit inside a relaxed batch may not cut
                // pages the batch has yet to make durable (format.md *Trailing truncation*,
                // validated-cow.md §4).
                truncate: !self.service_client && pending.is_empty(),
            },
            live.live,
            &pending,
            allowed,
            incr.as_ref().map(|(plan, _)| plan),
        ) {
            Ok(plan) => plan,
            Err(e) => {
                self.paging.set_remap(prev_remap);
                return Err(e);
            }
        };
        #[cfg(any(test, feature = "sim"))]
        if self.service_client {
            CLIENT_COMMIT_PLANNED_HOOK.with(|hook| {
                if let Some(hook) = hook.borrow_mut().as_mut() {
                    hook();
                }
            });
        }
        let written = (|| -> Result<(bool, Vec<u8>)> {
            crate::format::verify_live_count(snap, &self.paging, &write, live)?;
            let mut pager = self.paging.pager();
            pager.write_commit_pages(plan.page_count, &plan.auxiliary, relaxed)?;
            // The slot not holding the floor (format.md, *Slot alternation*); a relaxed commit
            // defers its barrier to a flush (validated-cow.md §4).
            let slot = pager.commit_slot();
            let meta = crate::format::seal_meta(&self.paging, slot, &plan.meta, &plan.manifest)?;
            pager.write_commit_meta(slot, &meta, write.page_count.max(plan.page_count), relaxed)?;
            pager.finish_commit(&meta, slot, !relaxed, &plan.dirty);
            // Trailing truncation lowered the high-water: shorten the file once the new meta is
            // durable — now under synchronous = on, at the batch's flush under synchronous = off —
            // keeping one growth step of slack (pager.md §7).
            pager.settle_truncation(plan.page_count, plan.page_count < self.page_count, !relaxed);
            Ok((relaxed && pager.batch_cap_reached(), meta))
        })();
        let (cap_reached, sealed_meta) = match written {
            Ok(written) => written,
            Err(e) => {
                self.paging.set_remap(prev_remap);
                return Err(e);
            }
        };
        // Invalidate rewritten pages AFTER the pager guard drops (pool-then-pager order, paging.rs):
        // evicts a stale pool decode of any free page this commit reused for new content.
        for (index, _) in write.pages.iter().chain(plan.auxiliary.iter()) {
            self.paging.invalidate(*index);
        }
        if self.record_commits {
            let written = write
                .pages
                .iter()
                .chain(plan.auxiliary.iter())
                .map(|(index, _)| *index)
                .collect();
            // The meta as written: an encrypted one is sealed (encrypted.md §6).
            self.last_commit = Some((sealed_meta, written));
        }
        let is_incr = incr.is_some();
        if let Some((incr_plan, held)) = incr {
            let page_count = self.page_count;
            self.incr
                .as_mut()
                .expect("incr_active creates the state")
                .after(
                    snap.txid,
                    &plan,
                    incr_plan.listed,
                    held,
                    &pending,
                    page_count,
                );
        }
        self.page_count = plan.page_count;
        self.free_pages = plan.persisted;
        self.free_chain = plan.chain;
        if self.service_client && self.free_chain.is_empty() {
            // A lone free page is not worth a chain and stays in memory (`serialize_free_list`). A
            // page client may not keep it: its owner reads the free list from the file and would
            // not grant the page (spec/pageservice/README.md §6.4). It is unlisted until the
            // owner's next rebuild.
            self.free_pages.clear();
        }
        self.live_at_compaction = plan.live;
        self.free_gen_txid = plan.generation;
        self.live = live;
        if is_incr && self.incr.as_ref().is_some_and(|incr| incr.unknown_before) {
            // A commit after a foreign one could not orphan that commit's manifest-overflow pages: they stay
            // unlisted until a rebuild.
            let leaked = self.incr_leaked().max(0);
            self.incr
                .as_mut()
                .expect("incr_active creates the state")
                .tolerated = leaked;
        }
        #[cfg(test)]
        if self.service_client {
            CLIENT_COMMIT_SYNCED_HOOK.with(|hook| {
                if let Some(hook) = hook.borrow_mut().as_mut() {
                    hook();
                }
            });
        }
        // Deferral (deferred-interior.md §9): the list this commit published.
        self.paging
            .set_remap(write.remap.clone().unwrap_or_default());
        if cap_reached {
            self.start_cap_flush();
        }
        snap.publish_gist_roots(write.gist_roots);
        Ok(cap_reached)
    }

    /// Whether this file domain's commits reclaim incrementally (incremental-reclaim.md): a file's
    /// owner (or alone process). A page client's commit is planned against its owner's free list and
    /// leaves its orphans unlisted. (An in-memory or temp domain always reclaims incrementally, by
    /// the in-memory form of the rule: [`incr_memory`](Self::incr_memory).)
    fn incr_on(&self) -> bool {
        self.path.is_some() && !self.service_client
    }

    /// [`incr_on`](Self::incr_on), creating an empty (unknown) state when there is none yet.
    pub(crate) fn incr_active(&mut self) -> bool {
        if !self.incr_on() {
            return false;
        }
        if self.incr.is_none() {
            self.incr = Some(crate::incr_reclaim::IncrState::default());
        }
        true
    }

    /// Fold every free-list generation no reader older than `oldest` can observe into the base
    /// generation (incremental-reclaim.md §3.3).
    pub(crate) fn incr_merge(&mut self, oldest: u64) {
        if let Some(incr) = self.incr.as_mut() {
            incr.merge(oldest, &mut self.free_gen_txid);
        }
    }

    /// Whether a free-list generation newer than the base is still unmerged.
    #[cfg(unix)]
    pub(crate) fn incr_unmerged(&self) -> bool {
        self.incr.as_ref().is_some_and(|incr| !incr.gens.is_empty())
    }

    /// The exact count of dead pages no list holds in the committed state
    /// ([`crate::incr_reclaim::IncrState::leaked`]).
    pub(crate) fn incr_leaked(&self) -> i64 {
        self.incr.as_ref().map_or(0, |incr| {
            incr.leaked(
                self.page_count,
                self.paging.cap().first_body(),
                self.free_pages.len(),
                self.free_chain.len(),
                self.live.live,
            )
        })
    }

    /// The incremental mode's rebuild trigger (incremental-reclaim.md §3.5).
    pub(crate) fn incr_due(&self) -> bool {
        crate::incr_reclaim::leak_due(self.incr_leaked(), self.live.live)
    }

    /// The reclamation state of this never-reopened store (an in-memory database or attachment, a
    /// session temp domain in RAM or spilled, a rebuild's scratch domain), which lists each commit's
    /// orphans (incremental-reclaim.md §10); created when there is none yet.
    fn incr_memory(&mut self) -> &mut crate::incr_reclaim::IncrState {
        self.incr
            .get_or_insert_with(crate::incr_reclaim::IncrState::fresh)
    }

    /// Merge the generations an in-memory commit's reader watermark allows: by version where the
    /// domain knows its oldest reader (main); all of them, or none, where it knows only whether the
    /// handle has any live reader (an attachment).
    fn incr_merge_budget(&mut self, budget: Option<&BudgetCtx<'_>>) {
        let Some(ctx) = budget else {
            return;
        };
        self.incr_memory();
        if let Some(oldest) = ctx.oldest {
            self.incr_merge(oldest);
        } else if ctx.no_readers {
            self.incr_merge(u64::MAX);
        }
    }

    /// What the in-memory commit of `write` orphans, computed before any page is written: the tree
    /// and overflow pages of `prev` (the committed snapshot; `None` when the domain has none) outside
    /// the subtrees `write` shares with it, the body pages of a fresh domain's empty image
    /// (`initial`), and, for a store loaded from an image, that image's free-list chain and manifest
    /// pages.
    fn incr_plan_memory(
        &mut self,
        write: &crate::format::IncrementalWrite,
        prev: Option<&Snapshot>,
    ) -> Result<crate::incr_reclaim::MemReclaim> {
        let due = self.incr_due();
        let mut tree = match prev {
            Some(prev) => crate::format::orphaned_tree_page_ids(
                prev,
                &write.kept,
                &write.shared_chains,
                &self.paging,
                self.paging.cap(),
            )?,
            None => Vec::new(),
        };
        tree.extend_from_slice(&self.initial);
        let live = i64::from(self.live.live) + write.pages.len() as i64 - tree.len() as i64;
        let live = u32::try_from(live).map_err(|_| {
            EngineError::new(SqlState::DataCorrupted, "live page count out of range")
        })?;
        let incr = self
            .incr
            .get_or_insert_with(crate::incr_reclaim::IncrState::fresh);
        incr.tree = tree;
        let listed = incr.orphan_pages(&self.free_chain, true, write);
        incr.tree.clear();
        // A healthy store orphans each page once, and none that its free list holds. A store loaded
        // from a corrupt image can do either (a page with two referrers, a free list that names a
        // live page): fail closed here, before anything is written, rather than at adoption.
        if crate::incr_reclaim::repeated(&listed).is_some() {
            return Err(EngineError::new(
                SqlState::DataCorrupted,
                "a page is referenced twice",
            ));
        }
        if crate::incr_reclaim::shared_page(&self.free_pages, &listed).is_some() {
            return Err(EngineError::new(
                SqlState::DataCorrupted,
                "a referenced page is on the free list",
            ));
        }
        Ok(crate::incr_reclaim::MemReclaim {
            live: crate::format::LiveCount { live },
            listed,
            due,
        })
    }

    /// Adopt an in-memory commit's reclamation once its root is committed: the orphans join the free
    /// list as the generation of `snap`'s version, reusable from the next commit under the reader
    /// watermark. A store loaded from an image may hold dead pages no list names; the file's leak
    /// trigger rebuilds the list for them (`can_reclaim`: no reader pins an older version).
    fn incr_adopt_memory(
        &mut self,
        snap: &Snapshot,
        staged: StagedCommit,
        can_reclaim: bool,
    ) -> Result<()> {
        let mem = staged.mem;
        if !mem.listed.is_empty() {
            self.incr_memory().gens.push(crate::incr_reclaim::FreeGen {
                txid: snap.txid,
                pages: mem.listed.clone(),
            });
        }
        self.free_pages = crate::incr_reclaim::merge_sorted(staged.free_remaining, mem.listed);
        self.free_chain.clear();
        let incr = self.incr_memory();
        incr.manifest.clear();
        incr.manifest_count = 0;
        incr.known = true;
        incr.held.clear();
        self.initial.clear();
        self.live = mem.live;
        if mem.due && can_reclaim {
            let reached = self.rebuild_free_list(snap, &staged.written)?;
            let incr = self.incr_memory();
            incr.gens.clear();
            incr.tolerated = 0;
            self.live = crate::format::LiveCount {
                live: reached as u32,
            };
        }
        if crate::incr_reclaim::incr_verify()
            && let Err(broken) = self.incr_check_memory(snap)
        {
            panic!("{broken}");
        }
        Ok(())
    }

    /// Replace the in-RAM free list with every body page below the high-water that `snap` does not
    /// reach (`written`: the pages its commit wrote), and report how many it reaches. The caller has
    /// checked that no reader pins a version older than `snap`'s. Only a store loaded from an image
    /// that carried unlisted dead pages reaches this (incremental-reclaim.md §10.4).
    fn rebuild_free_list(&mut self, snap: &Snapshot, written: &[u32]) -> Result<usize> {
        let mut reached = crate::format::reachable_pages(snap, &self.paging, None)?;
        reached.extend(written.iter().copied());
        self.free_pages = (self.paging.cap().first_body()..self.page_count)
            .filter(|p| !reached.contains(p))
            .collect();
        self.free_chain.clear();
        self.free_gen_txid = snap.txid; // the recomputed list is proven dead at snap.txid (the §8 gate)
        crate::format::RECLAIM_WALKS.with(|w| w.set(w.get() + 1));
        Ok(reached.len())
    }

    /// Check the invariant of an in-memory store after a commit adopted `snap`
    /// (incremental-reclaim.md §10.4): every body page below the high-water is reachable from the
    /// committed root or on the free list, none is both, and the live count is the reachable count. A
    /// store loaded from an image keeps the leaks it began with (`tolerated`) until a rebuild. Run
    /// after every commit under [`crate::incr_reclaim::incr_verify`], and by the simulator on a
    /// session's temp domain (simulation-testing.md §8.3). `Err` says what is broken.
    pub(crate) fn incr_check_memory(&self, snap: &Snapshot) -> std::result::Result<(), String> {
        let Ok(mut reached) = crate::format::reachable_pages(snap, &self.paging, None) else {
            return Ok(()); // an injected read fault: the check cannot run
        };
        // Before its first commit a fresh scratch domain still counts its empty image's pages as live.
        reached.extend(self.initial.iter().copied());
        let free: HashSet<u32> = self.free_pages.iter().copied().collect();
        for p in &self.free_pages {
            if reached.contains(p) {
                return Err(format!(
                    "incremental reclaim: listed page {p} is live at txid {}",
                    snap.txid
                ));
            }
        }
        let leaked: Vec<u32> = (self.paging.cap().first_body()..self.page_count)
            .filter(|p| !reached.contains(p) && !free.contains(p))
            .collect();
        let tolerated = self.incr.as_ref().map_or(0, |incr| incr.tolerated);
        if leaked.len() as i64 != tolerated || reached.len() as u32 != self.live.live {
            return Err(format!(
                "incremental reclaim: in-memory txid {} has {} dead pages unlisted ({tolerated} expected) {:?}; {} reachable, live count {}",
                snap.txid,
                leaked.len(),
                &leaked[..leaked.len().min(20)],
                reached.len(),
                self.live.live
            ));
        }
        Ok(())
    }

    /// The IN-MEMORY branch of [`commit_durable`]: a `MemoryBlockStore` is never reopened, so it keeps
    /// its free-list in RAM and persists NO `page_type 7` pages (writing them would waste memory pages);
    /// the meta write + `sync` are no-ops on the store. The commit lists the pages it orphans in
    /// `prev`, the committed snapshot, on that in-RAM list (incremental-reclaim.md §10).
    fn commit_in_memory(
        &mut self,
        snap: &mut Snapshot,
        mut write: crate::format::IncrementalWrite,
        prev: Option<&Snapshot>,
        can_reclaim: bool,
    ) -> Result<()> {
        let mem = self.incr_plan_memory(&write, prev)?;
        // A memory store is never reopened, so its meta carries no live-page count (memory.md §8.7).
        let meta = crate::format::meta_page(
            crate::format::Cap::plain(self.page_size),
            self.page_size,
            snap.txid,
            write.root,
            write.page_count,
            crate::format::PageRef::NONE,
            0,
        );
        {
            let mut pager = self.paging.pager();
            pager.reserve(write.page_count)?;
            for (index, bytes) in &write.pages {
                pager.write_block(*index, bytes)?;
            }
            pager.sync()?; // a no-op on a MemoryBlockStore
            pager.write_block((snap.txid & 1) as u32, &meta)?;
            pager.sync()?;
        }
        for (index, _) in &write.pages {
            self.paging.invalidate(*index);
        }
        let staged = StagedCommit::new(String::new(), &mut write, mem);
        snap.publish_gist_roots(write.gist_roots);
        self.adopt_staged(snap, staged, can_reclaim)
    }

    /// Replace this domain's storage with the from-scratch image of `snap` at `txid` (host
    /// compaction, spec/design/api.md §2.6) and return the committed snapshot reloaded from it. A
    /// file is rewritten through [`crate::file::compact_file`]; an in-memory domain swaps in a new
    /// `MemoryBlockStore`. The caller holds the writer gate and the reader watermark lock. The image
    /// has no free list and no garbage, so the page accounting restarts from it, and the storage
    /// budget forgets the last commit's pages (none of them is dead now).
    pub(crate) fn compact(&mut self, snap: &Snapshot, txid: u64) -> Result<Snapshot> {
        // The compacted image is durable on its own, which empties any pending batch; only an
        // in-flight background flush of the old file must finish first (validated-cow.md §4).
        self.await_flush()?;
        self.paging.pager().check_commit()?;
        let capacity = self.paging.capacity();
        let paging = match &self.path {
            Some(path) => {
                let os = crate::filehost::OsFileHost;
                let files: &dyn crate::filehost::FileHost = match &self.files {
                    Some(files) => files.as_ref(),
                    None => &os,
                };
                crate::file::compact_file(
                    files,
                    path,
                    snap,
                    self.page_size,
                    txid,
                    &self.paging,
                    capacity,
                )?
            }
            None => {
                let image = snap.to_image(self.page_size, txid)?;
                let store = crate::blockstore::MemoryBlockStore::new(image);
                let pager = crate::pager::Pager::from_store(Box::new(store))?;
                crate::paging::SharedPaging::new(pager, capacity)
            }
        };
        // A file's old pager is already closed and poisoned here, so a failed reload leaves the
        // handle needing a reopen; an in-memory domain keeps its old store untouched.
        let engine = Engine::open_shared_paging(Arc::clone(&paging), &snap.env)?;
        self.end_timed_batch();
        self.carry_floor();
        self.paging = paging;
        self.page_count = engine.page_count;
        self.free_pages = engine.free_pages.clone();
        self.live_at_compaction = engine.live_at_compaction;
        self.free_gen_txid = engine.free_gen_txid;
        self.free_chain = engine.free_chain.clone();
        self.incr = engine.incr.clone();
        self.live = engine.live;
        self.initial.clear(); // the loaded snapshot adopted its image's catalog tree
        self.adopted_txid = None;
        self.budget.last_cat_root = crate::format::PageRef::NONE;
        self.dir_synced = true; // compaction's own directory barrier made the new entry durable
        Ok(engine.committed)
    }

    /// Rotate the data key, or convert between the plaintext and encrypted variants (spec/design/
    /// encryption.md §5): rebuild every tree of `snap` under `target`'s layout in a scratch domain
    /// (its pages written through `spill` once they pass the pool budget, sealed under a throwaway
    /// key when the target is encrypted), then write the from-scratch image under `target`
    /// (`None`: plaintext) and rename it over the file as compaction does. A record or key the
    /// target cannot store, or an image over `max_storage_bytes`, fails before the rename with the
    /// file untouched. The caller holds the writer gate and the reader watermark lock.
    pub(crate) fn rekey(
        &mut self,
        snap: &Snapshot,
        txid: u64,
        target: Option<Arc<crate::crypto::PageCodec>>,
        spill: Option<&Arc<dyn crate::spillhost::SpillHost>>,
        name: &str,
    ) -> Result<Snapshot> {
        self.await_flush()?;
        self.paging.pager().check_commit()?;
        let path = self.path.clone().expect("rekey of a file database");
        let cap = crate::format::Cap::of(self.page_size, target.is_some());
        let scratch = match target {
            Some(_) => Some(crate::crypto::scratch_codec()?),
            None => None,
        };
        let mut build = Storage::new_scratch(self.page_size, scratch)?;
        let capacity = self.paging.capacity();
        // The scratch domain spills past the handle's page-cache budget (bytes), like a temp domain.
        let budget = capacity.max(1 << 20);
        let mut built = snap.emptied(cap, build.paging());
        // The build stages one snapshot again and again; a clone of its last staged state stands for
        // the committed snapshot whose pages the next stage orphans.
        let mut staged_prev: Option<Snapshot> = None;
        snap.rebuild_rows(&mut built, (budget / 4) as i64, &mut |s| {
            let staged = build.stage_temp(s, staged_prev.as_ref(), true, budget, spill)?;
            build.adopt_staged(s, staged, true)?;
            s.clear_staged();
            staged_prev = Some(s.clone());
            Ok(())
        })?;
        let os = crate::filehost::OsFileHost;
        let files: &dyn crate::filehost::FileHost = match &self.files {
            Some(files) => files.as_ref(),
            None => &os,
        };
        let paging = crate::file::rewrite_file(
            files,
            &path,
            &built,
            self.page_size,
            txid,
            &self.paging,
            capacity,
            target,
            Some((name, self.budget.limit)),
        )?;
        let engine = Engine::open_shared_paging(Arc::clone(&paging), &snap.env)?;
        self.end_timed_batch();
        self.carry_floor();
        self.paging = paging;
        self.page_count = engine.page_count;
        self.free_pages = engine.free_pages.clone();
        self.live_at_compaction = engine.live_at_compaction;
        self.free_gen_txid = engine.free_gen_txid;
        self.free_chain = engine.free_chain.clone();
        self.incr = engine.incr.clone();
        self.live = engine.live;
        self.initial.clear(); // the loaded snapshot adopted its image's catalog tree
        self.adopted_txid = None;
        self.budget.last_cat_root = crate::format::PageRef::NONE;
        self.dir_synced = true;
        Ok(engine.committed)
    }

    /// Write a credential change's key block (spec/design/encryption.md §5): a stabilization barrier
    /// (any pending batch flushed, the file synced, and its directory once), then the copy that is
    /// not the selected one, a barrier, the other copy, a barrier. The caller holds the writer gate.
    /// A failure poisons the storage, so the handle must be reopened; recovery then unlocks with
    /// exactly one of the old and new credentials.
    pub(crate) fn write_key_block(&mut self, block: Vec<u8>) -> Result<()> {
        self.flush()?;
        self.paging.pager().check_commit()?;
        let codec = Arc::clone(
            self.paging
                .codec()
                .expect("checked encrypted by the caller"),
        );
        if !codec.follows(&block) {
            return Err(EngineError::new(
                SqlState::ObjectInUse,
                "the credential was changed concurrently",
            ));
        }
        self.sync_directory_once();
        let mut pager = self.paging.pager();
        pager.sync()?;
        let first =
            crate::crypto::unselected_key_page(&pager.read_block(2)?, &pager.read_block(3)?);
        let mut page = vec![0u8; self.page_size as usize];
        page[..block.len()].copy_from_slice(&block);
        pager.write_block(first, &page)?;
        pager.sync()?;
        pager.write_block(5 - first, &page)?;
        pager.sync()?;
        codec.set_key_block(block);
        Ok(())
    }
}

/// The thread-safe core shared by every [`Database`] clone (CLAUDE.md §3). Holds the published
/// committed root, the single-writer gate, the live-reader registry, and (file-backed) the
/// storage identity.
/// What a new session's engine copies from the storage identity: fixed when the database is
/// opened (the spill host is replaced only by a test hook). Kept beside `storage` so minting a
/// session never waits for a commit, which holds the storage lock across its page writes and its
/// durability barrier.
struct EngineFacts {
    page_size: u32,
    path: Option<std::path::PathBuf>,
    spill: Option<Arc<dyn crate::spillhost::SpillHost>>,
    read_only: bool,
}

pub(crate) struct Shared {
    /// The published committed root (the file snapshot). A reader pins it by cloning the `Arc` under a
    /// momentary read lock; a writer publishes a new one under a momentary write lock — the §3 short
    /// commit window. The `RwLock` is held only for the pointer clone/swap, never for query work.
    roots: RwLock<Roots>,
    /// The single-writer gate: `true` while a write transaction is open. A second `write()` waits
    /// on the condvar until the holder commits or rolls back (CLAUDE.md §3 — at most one writer).
    writer_active: Mutex<LocalGate>,
    writer_free: Condvar,
    /// Signalled when the in-process writer gate is released with nobody waiting for it: a
    /// durable wait flushes then (validated-cow.md §4.2 rule 3).
    writer_idle: Condvar,
    /// The waiter delay in microseconds ([`WAITER_DELAY`]); a test lengthens it so that a queue
    /// always drains before the flush, whatever the machine's load.
    waiter_delay_us: AtomicU64,
    /// The live-reader registry (transactions.md §8): pinned versions → the reclamation watermark.
    live: Mutex<LiveRegistry>,
    /// The storage identity (§2.4) — since B3 every core has one (file- or memory-backed). Mutated
    /// only under the writer gate, so the `Mutex` never contends with the publish path.
    storage: Mutex<Storage>,
    /// The storage facts a session reads, outside the storage lock (see [`EngineFacts`]).
    facts: RwLock<EngineFacts>,
    /// The registry of host-attached DATABASE-scoped databases (attached-databases.md §2/§5), keyed by
    /// exact name. Each attachment's MUTABLE storage identity lives here; its immutable published
    /// root lives in [`Roots::attached`] under the same key. Populated by [`Database::attach`] / cleared
    /// by [`Database::detach`] (host-API, §4), both under the writer gate — so the `Mutex` never
    /// contends. Empty when nothing is attached (the common case). Session-local temp is NOT here.
    attachments: Mutex<HashMap<String, Attachment>>,
    attachment_count: AtomicUsize,
    /// Native file coordination. `None` for memory or explicit `locking=none`.
    coordinator: Option<Arc<FileCoordinator>>,
    /// The page-service state that outlives roles (spec/design/page-service.md §4, §8); set only
    /// under the page service ([`Locking::Auto`] on Unix).
    #[cfg(unix)]
    handoff: std::sync::OnceLock<Arc<handoff::ServiceHandoff>>,
    /// The handle's current page-service role — the owner, a page client, or neither between roles
    /// — replaced between transactions by [`handoff`] (README.md §6.5). Innermost lock: it is read
    /// under the registry and the storage, and written only while both are held.
    #[cfg(unix)]
    role: RwLock<Option<Arc<handoff::ServiceRole>>>,
    /// The role the current writer took its gate under (set and cleared under the writer gate).
    #[cfg(unix)]
    writer_role: Mutex<Option<Arc<handoff::ServiceRole>>>,
    /// Advances when a foreign txid is adopted; prepared plans clear lazily when this changes.
    plan_epoch: AtomicU64,
    /// The commit hook, its event queue, and the newest txid reported per database
    /// (change-notifications.md §4).
    pub(crate) notifier: Arc<crate::notify::Notifier>,
    /// Under the deterministic simulator, an owner writes commit notices on the publishing thread
    /// (README.md §3.8) instead of each watcher's writer thread.
    pub(crate) inline_notices: std::sync::atomic::AtomicBool,
    /// The file attachments under the page service (shared_attach.rs). `held_gates` and
    /// `writer_pins` are the current writer's: the gates it took after the in-process writer gate,
    /// in real-path order, and its pins on read-only service attachments (set and cleared under the
    /// writer gate).
    service_attach_count: AtomicUsize,
    held_gates: Mutex<Vec<attach::GateRef>>,
    writer_pins: Mutex<attach::AttachPins>,
    /// The attachment an inner handle serves (unset for a host-facing handle: main).
    name: std::sync::OnceLock<String>,
    /// The handle's environment (spec/design/environment.md), given in the create/open options: the
    /// loaded Unicode and time-zone data, the host functions, and the random and clock sources. Every
    /// minted session, attachment, temp domain, and reload uses it. `Send + Sync`, so the `Send +
    /// Sync` [`Database`] is unaffected.
    env: crate::environment::Environment,
    /// The handle's default work-memory budget in bytes (spec/design/api.md §2.1, spill.md §3), in
    /// the internal form (`0` ⇒ never spill): `OpenOptions::work_mem` as applied to the opened/created
    /// engine, else [`DEFAULT_WORK_MEM`](crate::spill::DEFAULT_WORK_MEM). A handle setting relocated
    /// onto sessions (session.md §8): every session minted from this core starts from it.
    work_mem: usize,
}

impl Shared {
    /// Wait until no writer is active, then claim the in-process writer gate. The wait lasts at
    /// most `timeout_ms` (0: no deadline) and fails `55P03` on expiry (locking.md §7.1).
    fn acquire_local_writer(&self, timeout_ms: u64) -> Result<()> {
        let deadline = (timeout_ms > 0)
            .then(|| std::time::Instant::now() + std::time::Duration::from_millis(timeout_ms));
        let mut gate = self.writer_active.lock().expect("writer lock not poisoned");
        gate.waiting += 1;
        while gate.active {
            let Some(deadline) = deadline else {
                gate = self
                    .writer_free
                    .wait(gate)
                    .expect("writer lock not poisoned");
                continue;
            };
            let now = std::time::Instant::now();
            if now >= deadline {
                gate.waiting -= 1;
                return Err(EngineError::new(
                    SqlState::LockNotAvailable,
                    "could not obtain the database writer lock",
                ));
            }
            gate = self
                .writer_free
                .wait_timeout(gate, deadline - now)
                .expect("writer lock not poisoned")
                .0;
        }
        gate.waiting -= 1;
        gate.active = true;
        Ok(())
    }

    /// Claim the in-process writer gate. Under the page service a writer also takes the owner's gate.
    fn acquire_writer(&self, timeout_ms: u64) -> Result<()> {
        self.acquire_writer_scoped(timeout_ms, true)
    }

    /// Claim the in-process writer gate, then (when `gates` is set) the gates of main and of the
    /// service attachments, in real-path order (page-service.md §5.5). Attach and detach take only
    /// the in-process gate: they change only this handle's registry and never wait for another
    /// process's writer (README.md §6.6).
    fn acquire_writer_scoped(&self, timeout_ms: u64, gates: bool) -> Result<()> {
        self.acquire_local_writer(timeout_ms)?;
        if !self.under_page_service()
            && let Err(error) = self.check_coordinator_pids()
        {
            self.release_local_writer();
            return Err(error);
        }
        if gates
            && (self.under_page_service() || self.service_attach_count.load(Ordering::Acquire) > 0)
        {
            // Under the page service a writer takes the owner's gate — its own, or through
            // begin_write — and an owner then adopts any client commit published since its last
            // transaction (page-service.md §5.5, §7; README.md §6.5).
            if let Err(error) = self.acquire_gates(timeout_ms) {
                self.release_local_writer();
                return Err(error);
            }
        }
        Ok(())
    }

    /// Release the writer gate and wake one waiter: the writer's pins on read-only service
    /// attachments first, then the gates in reverse order, then the in-process gate.
    fn release_writer(&self) {
        let pins =
            std::mem::take(&mut *self.writer_pins.lock().expect("writer pins lock poisoned"));
        drop(pins);
        let held = std::mem::take(&mut *self.held_gates.lock().expect("held gates lock poisoned"));
        self.release_gates(held);
        self.release_local_writer();
    }

    /// Whether main is under the page service.
    fn under_page_service(&self) -> bool {
        #[cfg(unix)]
        if self.handoff.get().is_some() {
            return true;
        }
        false
    }

    /// Whether other processes may commit to this database or one of its attachments, so a read
    /// session refreshes at its first read: true under the page service. A page client's read
    /// begin is its begin_read round trip (README.md §6.3); an owner's adopts any client commit
    /// published since (page-service.md §7).
    fn has_shared_coordinator(&self) -> bool {
        self.under_page_service() || self.service_attach_count.load(Ordering::Acquire) > 0
    }

    fn check_coordinator_pids(&self) -> Result<()> {
        if let Some(coordinator) = &self.coordinator {
            coordinator.check_pid()?;
        }
        if self.attachment_count.load(Ordering::Acquire) == 0 {
            return Ok(());
        }
        for attachment in self
            .attachments
            .lock()
            .expect("attachments lock not poisoned")
            .values()
        {
            if let Some(coordinator) = &attachment.coordinator {
                coordinator.check_pid()?;
            }
        }
        Ok(())
    }

    fn release_local_writer(&self) {
        // Reached from `Drop for Session`, so never panic on a poisoned lock (see `ReaderPin`).
        let mut gate = self
            .writer_active
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        gate.active = false;
        if gate.waiting == 0 {
            self.writer_idle.notify_all();
        }
        self.writer_free.notify_one();
    }

    /// Wait until no session holds or awaits a writer gate of this handle (the in-process gate,
    /// and the owner's gate when this handle serves the page service), or `deadline` passes
    /// (validated-cow.md §4.2 rule 3).
    fn wait_writers_idle(&self, deadline: std::time::Instant) {
        loop {
            {
                let mut gate = self.writer_active.lock().expect("writer lock not poisoned");
                while gate.active || gate.waiting > 0 {
                    let now = std::time::Instant::now();
                    if now >= deadline {
                        return;
                    }
                    gate = self
                        .writer_idle
                        .wait_timeout(gate, deadline - now)
                        .expect("writer lock not poisoned")
                        .0;
                }
            }
            #[cfg(unix)]
            if let Some(owner) = self.service_owner() {
                if !owner.gate.wait_idle(deadline) {
                    return;
                }
                // The owner's gate went idle; a session of this process may have queued meanwhile.
                let gate = self.writer_active.lock().expect("writer lock not poisoned");
                if gate.active || gate.waiting > 0 {
                    continue;
                }
            }
            return;
        }
    }

    /// Replace the waiter delay.
    #[cfg(test)]
    pub(crate) fn set_waiter_delay(&self, delay: std::time::Duration) {
        self.waiter_delay_us
            .store(delay.as_micros() as u64, Ordering::Relaxed);
    }

    /// How many sessions wait for the in-process writer gate.
    #[cfg(test)]
    pub(crate) fn writers_waiting(&self) -> usize {
        self.writer_active
            .lock()
            .expect("writer lock not poisoned")
            .waiting
    }

    /// The local floor of `database` (validated-cow.md §4.2): `None` for an in-memory database,
    /// which has no barrier. A page client cannot see its owner's floor (`0A000`).
    fn local_floor(&self, database: &str) -> Result<Option<u64>> {
        self.with_storage(database, |st| {
            if st.path.is_none() {
                return Ok(None);
            }
            if st.service_client {
                return Err(EngineError::new(
                    SqlState::FeatureNotSupported,
                    "feature not supported: the durable floor of a database reached as a page client",
                ));
            }
            if st.paging.pager().is_poisoned() {
                return Err(EngineError::new(
                    SqlState::IoError,
                    "a durability barrier failed; reopen the database",
                ));
            }
            Ok(Some(st.floor_txid()))
        })
    }

    /// Wait until the local floor of `database` reaches `target`, running a waiter flush if it has
    /// not (validated-cow.md §4.2). A `target` of `None` is the newest generation in the file,
    /// whatever this handle has adopted of it: an explicit flush. `drain` first lets the writers
    /// queue empty, for at most the waiter delay (rule 3). Returns whether the floor was reached by
    /// `deadline` (`None`: no deadline). A failed flush is `58030` and revokes the storage.
    pub(crate) fn wait_floor(
        &self,
        database: &str,
        target: Option<u64>,
        drain: bool,
        deadline: Option<std::time::Instant>,
    ) -> Result<bool> {
        let reached = |floor: Option<u64>| match (floor, target) {
            (None, _) => true, // in memory: no barrier
            (Some(floor), Some(txid)) => floor >= txid,
            (Some(_), None) => false,
        };
        if reached(self.local_floor(database)?) {
            return Ok(true);
        }
        // A file attachment under the page service is its own handle, with its own gates.
        let inner = (database != "main")
            .then(|| {
                self.service_attachments()
                    .into_iter()
                    .find(|att| att.name == database)
            })
            .flatten()
            .map(|att| att.inner);
        let domain = inner.as_deref().unwrap_or(self);
        if drain {
            let delay =
                std::time::Duration::from_micros(self.waiter_delay_us.load(Ordering::Relaxed));
            let limit = std::time::Instant::now() + delay;
            domain.wait_writers_idle(deadline.map_or(limit, |d| d.min(limit)));
        }
        loop {
            let (outcome, read_only) = self.with_storage(database, |st| {
                if target.is_some_and(|txid| st.floor_txid() >= txid) {
                    // Another waiter's barrier, or a cap or idle flush, already covered it.
                    return Ok((WaiterFlush::Flushed, st.read_only));
                }
                Ok((st.waiter_flush()?, st.read_only))
            })?;
            if outcome == WaiterFlush::Flushed {
                if target.is_none() || reached(self.local_floor(database)?) {
                    return Ok(true);
                }
                // A waiter flush ends with the newest generation as the floor, so only a handle
                // that runs no barrier gets here: its floor does not move, and waiting is no use.
                let _ = read_only;
                return Err(EngineError::new(
                    SqlState::ReadOnlySqlTransaction,
                    format!(
                        "cannot make commit {} of read-only database \"{database}\" durable",
                        target.unwrap_or(0)
                    ),
                ));
            }
            // A relaxed page client is planning against the batch (rule 2): wait for the owner's
            // gate to change hands, then try again.
            let now = std::time::Instant::now();
            if deadline.is_some_and(|d| now >= d) {
                return Ok(false);
            }
            let retry = now + std::time::Duration::from_millis(50);
            let until = deadline.map_or(retry, |d| d.min(retry));
            #[cfg(unix)]
            match domain.service_owner() {
                Some(owner) => {
                    owner.gate.wait_idle(until);
                }
                None => std::thread::sleep(until.saturating_duration_since(now)),
            }
            #[cfg(not(unix))]
            std::thread::sleep(until.saturating_duration_since(now));
        }
    }

    /// A `local` commit's wait for `database` (validated-cow.md §4.2). An in-memory database has no
    /// barrier, and a page client reaches here only under `synchronous = on`, where its commit
    /// returned after its owner's barrier.
    fn wait_commit_floor(&self, database: &str, txid: u64) -> Result<()> {
        let waits =
            self.with_storage(database, |st| Ok(st.path.is_some() && !st.service_client))?;
        if waits {
            self.wait_floor(database, Some(txid), true, None)?;
        }
        Ok(())
    }

    /// Refuse a write by a `commit_durability = local` session that could not learn when its commit
    /// is durable (validated-cow.md §4.2): a relaxed page client of main or of an attached file.
    /// Called holding the writer gates, so the roles cannot change under the transaction.
    fn check_local_commit(&self) -> Result<()> {
        let relaxed_client = |core: &Shared| {
            let st = core.storage.lock().expect("storage lock not poisoned");
            st.service_client && st.relaxed
        };
        let blocked = relaxed_client(self)
            || self
                .service_attachments()
                .iter()
                .any(|att| att.mode != AttachMode::ReadOnly && relaxed_client(&att.inner));
        if blocked {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "feature not supported: commit_durability = local on a page client with synchronous = off",
            ));
        }
        Ok(())
    }

    /// Bring a transaction begin up to date with other processes: a page-service owner adopts its
    /// page clients' commits (page-service.md §7). A page client refreshes only where a read pins
    /// its snapshot ([`refresh_and_pin`](Self::refresh_and_pin)): its begin_read takes an owner pin
    /// that the reader that follows must register (README.md §6.3).
    fn refresh_shared(&self) -> Result<()> {
        #[cfg(unix)]
        if self.handoff.get().is_some() {
            return match self.service_owner() {
                Some(owner) => self.adopt_foreign(&owner),
                None => Ok(()),
            };
        }
        Ok(())
    }

    /// A read begin that pins its snapshot (locking.md §5.1): refresh from the other processes, then
    /// pin the latest committed roots like [`pin_latest`](Self::pin_latest). A page client's
    /// begin_read and the local pin that keeps its owner pin happen under one registry lock, so the
    /// owner pin can never be released in between (spec/pageservice/README.md §6.3).
    fn refresh_and_pin(&self) -> Result<PinnedRoots> {
        #[cfg(unix)]
        if self.handoff.get().is_some() {
            return self.begin_service_read();
        }
        self.refresh_shared()?;
        Ok(self.pin_latest())
    }

    /// Pin the published snapshot for a page-service connection (README.md §3.2): the pin, the
    /// snapshot, its meta page, and the invalidation list are read under the registry lock, which
    /// publication also takes, so they are consistent. `None` when this core does not serve.
    #[cfg(unix)]
    pub(crate) fn page_service_begin_read(
        &self,
        pins: &mut crate::pageservice::owner::ConnPins,
        incarnation: &crate::pageservice::codec::Id16,
        last_txid: u64,
    ) -> Option<crate::pageservice::codec::ReadBegun> {
        let mut live = self.live.lock().expect("live lock not poisoned");
        let window = live.service.as_ref()?;
        let txid = window.txid();
        let (invalidate, indices) = window.invalidation(incarnation, last_txid, txid);
        let begun = crate::pageservice::codec::ReadBegun {
            incarnation: window.incarnation(),
            txid,
            invalidate,
            indices,
            meta: window.meta().to_vec(),
        };
        live.register(txid);
        *pins.entry(txid).or_insert(0) += 1;
        Some(begun)
    }

    /// Pin the published snapshot for a client write transaction that holds the writer gate
    /// (README.md §3.5): the write pin, the cache answer, and the reuse grant — every pin on the
    /// database, the write pin included, is at or after the free list's generation
    /// (page-service.md §6) — with the owner state its delta is checked against. A `relaxed`
    /// client is also told the owner's pending set and, inside a batch, the floor-free pages the
    /// grant narrows to.
    #[cfg(unix)]
    pub(crate) fn page_service_begin_write(
        &self,
        pins: &mut crate::pageservice::owner::ConnPins,
        incarnation: &crate::pageservice::codec::Id16,
        last_txid: u64,
        relaxed: bool,
    ) -> Option<(
        crate::pageservice::codec::WriteBegun,
        crate::pageservice::delta::DeltaBase,
    )> {
        // The gate is held, so the page accounting matches the published version.
        let (page_size, page_count, free_pages, free_gen_txid, encrypted, pending, floor) = {
            let mut st = self.storage.lock().expect("storage lock not poisoned");
            let pending = if relaxed {
                st.paging.pager().pending_entries()
            } else {
                Vec::new()
            };
            let floor = st.floor_free_for(!pending.is_empty());
            if relaxed && pending.is_empty() {
                // The client's commit may start a batch: the committed free list is the floor's
                // (validated-cow.md §4 rule 3).
                st.record_floor_free();
            }
            (
                st.page_size,
                st.page_count,
                st.free_pages.clone(),
                st.free_gen_txid,
                st.paging.codec().is_some(),
                pending,
                floor,
            )
        };
        let mut live = self.live.lock().expect("live lock not poisoned");
        let window = live.service.as_ref()?;
        let txid = window.txid();
        let (invalidate, indices) = window.invalidation(incarnation, last_txid, txid);
        let window_incarnation = window.incarnation();
        let meta = window.meta().to_vec();
        live.register(txid);
        *pins.entry(txid).or_insert(0) += 1;
        // Later pins are on this snapshot or newer, so they cannot void the grant.
        let oldest = live.oldest().map_or(txid, |oldest| oldest.min(txid));
        let mut grant = oldest >= free_gen_txid;
        drop(live);
        {
            // A client reuses only listed pages no reader can observe; it cannot tell the free-list
            // generations apart, so any unmerged generation withholds the grant
            // (incremental-reclaim.md §3.3).
            let mut st = self.storage.lock().expect("storage lock not poisoned");
            if st.incr_active() {
                st.incr_merge(oldest);
                if st.incr_unmerged() {
                    grant = false;
                }
            }
        }
        let mut reuse = Vec::new();
        let granted = match floor {
            // Inside a batch the grant narrows to the committed free pages that were free at the
            // floor (validated-cow.md §4 rule 3), the lowest MAX_REUSE_PAGES of them.
            Some(floor) => {
                if grant {
                    reuse = free_pages
                        .into_iter()
                        .filter(|page| floor.contains(page))
                        .collect();
                    reuse.sort_unstable();
                    reuse.truncate(crate::pageservice::codec::MAX_REUSE_PAGES);
                }
                Some(reuse.iter().copied().collect())
            }
            None => grant.then(|| free_pages.into_iter().collect()),
        };
        let check = crate::pageservice::delta::DeltaBase {
            committed_txid: txid,
            page_size,
            page_count,
            granted,
            pending: pending.iter().copied().collect(),
            encrypted,
        };
        Some((
            crate::pageservice::codec::WriteBegun {
                incarnation: window_incarnation,
                txid,
                invalidate,
                indices,
                reuse_grant: grant,
                meta,
                pending,
                reuse,
            },
            check,
        ))
    }

    /// Write validated delta pages through the owner's pager, beginning the commit at the first
    /// write (README.md §3.5). A failure poisons the pager; the caller stops serving.
    #[cfg(unix)]
    pub(crate) fn page_service_write_delta(
        &self,
        started: &mut bool,
        page_count: u32,
        pages: &[crate::pageservice::codec::IndexedPage],
    ) -> Result<()> {
        let st = self.storage.lock().expect("storage lock not poisoned");
        {
            let mut pager = st.paging.pager();
            if !*started {
                pager.begin_commit()?;
                *started = true;
                pager.reserve(page_count)?;
            }
            for page in pages {
                pager.write_block(page.index, &page.page)?;
            }
        }
        // Invalidate rewritten pages AFTER the pager guard drops (pool-then-pager order, paging.rs).
        for page in pages {
            st.paging.invalidate(page.index);
        }
        Ok(())
    }

    /// The owner's batch at a client's `begin_write` (README.md §3.5): a synchronous client plans
    /// against a durable floor, so the pending set is flushed first; a `relaxed` one is told the
    /// pending set instead, once any cap flush in progress has finished.
    #[cfg(unix)]
    pub(crate) fn page_service_flush(&self, relaxed: bool) -> Result<()> {
        let mut st = self.storage.lock().expect("storage lock not poisoned");
        if relaxed {
            st.begin_client_batch()
        } else {
            st.flush_for_client()
        }
    }

    /// End a batch a relaxed client commit brought to the cap (README.md §3.5): the flush runs at
    /// once, before any maintenance commit, and shrinks nothing — a shrink an owner commit deferred
    /// waits for the owner's own next barrier. A failed barrier revokes the storage, as a local cap
    /// flush does (validated-cow.md §4); the caller stops serving. Called holding the gate.
    #[cfg(unix)]
    pub(crate) fn page_service_cap_flush(&self) -> Result<()> {
        let st = self.storage.lock().expect("storage lock not poisoned");
        let result = st.paging.pager().flush_pending(false);
        if let Err(e) = &result {
            st.paging.revoke(EngineError::new(
                SqlState::IoError,
                format!(
                    "a deferred durability flush failed; reopen the database: {}",
                    e.message
                ),
            ));
        }
        result
    }

    /// End an owner-pager commit a client delta began but will never finish (an abort, a rejected
    /// delta, a revocation, or EOF): its pages are unreachable orphans.
    #[cfg(unix)]
    pub(crate) fn page_service_abandon_commit(&self) {
        let paging = self
            .storage
            .lock()
            .expect("storage lock not poisoned")
            .paging
            .clone();
        paging.pager().abandon_commit();
    }

    /// A client commit's point of no return (README.md §3.5, §6.4): write the meta slot, run the
    /// single durable barrier (a `relaxed` commit joins the owner's batch instead), then record the
    /// new page count and free list (read from the committed free-list chain). Returns whether a
    /// relaxed commit brought the batch to its cap. The caller holds the owner's commit lock; a
    /// failure poisons the owner, which stops serving.
    #[cfg(unix)]
    pub(crate) fn page_service_commit_delta(
        &self,
        delta: &mut crate::pageservice::delta::Delta,
        relaxed: bool,
    ) -> Result<bool> {
        let mut st = self.storage.lock().expect("storage lock not poisoned");
        let began_empty;
        let cap_reached = {
            let mut pager = st.paging.pager();
            // The slot not holding the floor (README.md §3.5). A synchronous client's commit keeps
            // its own barrier (the begin_write flush left nothing pending); a relaxed one joins the
            // batch.
            let slot = pager.commit_slot();
            began_empty = !pager.has_pending();
            // A client cannot know that slot, so an encrypted meta, already checked against the
            // database key, is resealed for it (spec/fileformat/encrypted.md §14).
            if let Some(codec) = st.paging.codec() {
                let chain = manifest_chain(delta);
                codec.seal_meta(slot, &mut delta.meta, &chain)?;
            }
            pager.write_block(slot, &delta.meta)?;
            if !relaxed {
                pager.sync()?;
            }
            pager.finish_commit(&delta.meta, slot, !relaxed, &delta.own());
            pager.note_client_commit(delta.page_count);
            // The owner validated this commit's dependencies itself, so its reload need not
            // re-read them.
            pager.cache_validation(&delta.meta, Arc::new(delta.protected.clone()));
            relaxed && pager.batch_cap_reached()
        };
        let parsed = crate::format::parse_meta(&delta.meta);
        let free_tag = parsed
            .as_ref()
            .map_or(crate::crypto::NO_TAG, |m| m.free_list_tag);
        let manifest_pages = parsed.as_ref().map_or(0, |m| m.manifest_pages);
        let (free, chain) = crate::format::read_free_list_chain(
            &st.paging,
            crate::format::PageRef {
                page: delta.free_list_head,
                tag: free_tag,
            },
            delta.page_count,
            &delta.protected,
        )?;
        st.page_count = delta.page_count;
        // The client's commit was not planned here: its listed pages keep their generations, and
        // the new state's manifest-overflow pages are unknown (incremental-reclaim.md §3.5).
        if let Some(incr) = st.incr.as_mut() {
            incr.foreign(&free, manifest_pages);
        }
        st.free_pages = free;
        st.free_chain = chain;
        if relaxed {
            st.after_client_commit(began_empty, cap_reached);
        }
        Ok(cap_reached)
    }

    /// Check a client commit's meta against the database key before any page is written
    /// (spec/fileformat/encrypted.md §14): an encrypted meta must authenticate under one of the two
    /// slot indices, or the delta is a client bug (`08P01`) rather than `XX001` at the next open.
    #[cfg(unix)]
    pub(crate) fn page_service_check_meta(
        &self,
        delta: &crate::pageservice::delta::Delta,
    ) -> Result<()> {
        let st = self.storage.lock().expect("storage lock not poisoned");
        let Some(codec) = st.paging.codec() else {
            return Ok(());
        };
        let chain = manifest_chain(delta);
        if codec.verify_meta(0, &delta.meta, &chain).is_ok()
            || codec.verify_meta(1, &delta.meta, &chain).is_ok()
        {
            return Ok(());
        }
        Err(EngineError::new(
            SqlState::ProtocolViolation,
            "invalid commit delta: the meta does not authenticate under the database key",
        ))
    }

    /// The owner's held key-block copy as a whole page, or `None` for a plaintext database
    /// (spec/fileformat/encrypted.md §5): what a client's read of page 2 or 3 is answered with. The
    /// caller holds a pin, so no compaction or rekey is replacing the paging context.
    #[cfg(unix)]
    pub(crate) fn page_service_key_block_page(&self) -> Option<Vec<u8>> {
        let st = self.storage.lock().expect("storage lock not poisoned");
        let codec = st.paging.codec()?;
        Some(codec.key_block_page(st.page_size as usize))
    }

    /// Publish a client commit under the registry lock (README.md §6.4): release the connection's
    /// write pin on `base`, record the commit's meta, written indices, and resolution pair in the
    /// service window, and mark it for the owner's roots to adopt (`foreign`).
    ///
    /// The commit's table set (`summary`, from its `commit_end`) becomes the owner's own hook event
    /// and a notice queued on every watcher but the committer, connection `committer`
    /// (change-notifications.md §2.2): both before any begin can pin the commit.
    #[cfg(unix)]
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn page_service_publish_commit(
        &self,
        pins: &mut crate::pageservice::owner::ConnPins,
        base: u64,
        txid: u64,
        meta: Vec<u8>,
        written: Vec<u32>,
        foreign: &AtomicU64,
        summary: &crate::pageservice::codec::CommitEnd,
        committer: u64,
    ) -> crate::pageservice::owner::QueuedNotices {
        use crate::pageservice::codec::{COMMIT_FLAG_SCHEMA_CHANGED, COMMIT_FLAG_TABLES_UNKNOWN};
        let mut live = self.live.lock().expect("live lock not poisoned");
        unpin_connection(&mut live, pins, base);
        let mut notices = crate::pageservice::owner::QueuedNotices::none();
        if let Some(window) = live.service.as_mut() {
            window.published(txid, meta, written);
            notices = window.notify(txid, summary, committer);
        }
        let tables =
            (summary.flags & COMMIT_FLAG_TABLES_UNKNOWN == 0).then(|| summary.tables.clone());
        self.notifier.foreign(
            "main",
            txid,
            tables,
            summary.flags & COMMIT_FLAG_SCHEMA_CHANGED != 0,
        );
        foreign.store(txid, Ordering::Release);
        notices
    }

    /// Run `f` on the serving owner's service window under the registry lock; `None` when this
    /// handle does not serve.
    #[cfg(unix)]
    pub(crate) fn page_service_window<R>(
        &self,
        f: impl FnOnce(&mut crate::pageservice::owner::ServiceWindow) -> R,
    ) -> Option<R> {
        let mut live = self.live.lock().expect("live lock not poisoned");
        live.service.as_mut().map(f)
    }

    /// Whether an owner writes commit notices on the publishing thread (the simulator).
    pub(crate) fn inline_notices(&self) -> bool {
        self.inline_notices.load(Ordering::Acquire)
    }

    /// Deliver queued commit events on a thread of their own (change-notifications.md §2.3): the
    /// events no call is there to deliver.
    pub(crate) fn deliver_commit_events_async(&self) {
        self.notifier.deliver_async();
    }

    /// Whether a commit computes its table sets: a hook wants them, a page client sends them in
    /// `commit_end`, a serving owner sends them to watchers (change-notifications.md §4).
    pub(crate) fn wants_table_sets(&self) -> bool {
        self.notifier.on() || self.has_shared_coordinator()
    }

    /// Hand main's table set for the commit of `txid` to the page client's connection, which sends
    /// it in `commit_end` (README.md §3.5). A commit with no staged set sends it unknown.
    pub(crate) fn stage_commit_summary(
        &self,
        txid: u64,
        summary: Option<&crate::notify::PendingEvent>,
    ) {
        #[cfg(unix)]
        if let Some(conn) = self.page_client() {
            conn.stage_commit_summary(txid, summary.cloned());
        }
        #[cfg(not(unix))]
        let _ = (txid, summary);
    }

    /// Answer `commit_status` from the resolution window (page-service.md §8.4).
    #[cfg(unix)]
    pub(crate) fn page_service_resolve(&self, txid: u64, digest: u64) -> u8 {
        let live = self.live.lock().expect("live lock not poisoned");
        live.service
            .as_ref()
            .map_or(crate::pageservice::codec::COMMIT_STATUS_UNKNOWN, |window| {
                window.resolve(txid, digest)
            })
    }

    /// Bring the owner's committed roots up to the newest client commit (page-service.md §7): its
    /// catalog is loaded here, at an owner transaction begin, never in the commit path. A failure (a
    /// collation this owner's environment lacks, say) fails only the transaction that needed it.
    #[cfg(unix)]
    pub(crate) fn adopt_foreign(
        &self,
        owner: &crate::pageservice::owner::PageServiceOwner,
    ) -> Result<()> {
        if owner.foreign.load(Ordering::Acquire) <= self.committed_version()
            || !self.is_owner(owner)
        {
            return Ok(());
        }
        let _commit = owner.commit_lock.lock().expect("commit lock poisoned");
        if owner.foreign.load(Ordering::Acquire) <= self.committed_version() {
            return Ok(());
        }
        let paging = self
            .storage
            .lock()
            .expect("storage lock not poisoned")
            .paging
            .clone();
        let engine = Engine::open_shared_paging(paging, &self.env)?;
        self.storage.lock().expect("storage lock not poisoned").live = engine.live;
        {
            let _live = self.live.lock().expect("live lock not poisoned");
            let mut roots = self.roots.write().expect("roots lock not poisoned");
            if self.is_owner(owner) && engine.committed.txid > roots.committed.txid {
                roots.committed = Arc::new(engine.committed);
            }
        }
        self.plan_epoch.fetch_add(1, Ordering::Release);
        Ok(())
    }

    /// The owner-only free-list rebuild after a client commit (page-service.md §6): a client commit
    /// never walks the database, so when the pages off the free list pass the reclamation threshold and no pin
    /// holds back reclamation, the owner commits the unchanged snapshot at the next txid with
    /// in-commit reclamation. A client commit never lowers the high-water either, so the owner also
    /// commits when the free list ends at the high-water, and that commit truncates it (format.md
    /// *Trailing truncation*). Called holding the gate, after the catalog adoption.
    #[cfg(unix)]
    pub(crate) fn maintenance_commit(&self, owner: &crate::pageservice::owner::PageServiceOwner) {
        let Some(role) = self.current_role() else {
            return;
        };
        if !role
            .owner
            .as_deref()
            .is_some_and(|o| std::ptr::eq(o, owner))
        {
            return;
        }
        let (committed, attached) = self.pin_roots();
        let new_txid = committed.txid + 1;
        if self.oldest_live_version(new_txid) != new_txid {
            return;
        }
        let mut st = self.storage.lock().expect("storage lock not poisoned");
        // The role is checked under the storage lock, which a role change holds (README.md §6.5).
        if !self.role_is(&role) {
            return;
        }
        // An incremental owner uses the leak trigger (incremental-reclaim.md §3.5).
        let due = if st.incr_active() {
            st.incr_due()
        } else {
            crate::format::reclaim_due(st.page_count, st.free_pages.len(), st.live_at_compaction)
        };
        if !(st.live_at_compaction == 0 || due || st.ends_free()) {
            return;
        }
        let mut snap = (*committed).clone();
        snap.txid = new_txid;
        let budget = BudgetCtx {
            name: self.domain_name(),
            prev: &committed,
            no_readers: false,
            stages_rows: false,
            oldest: None,
        };
        if st
            .commit_durable(&mut snap, true, true, Some(&budget))
            .is_err()
        {
            let reopen = st.paging.pager().commit_requires_reopen();
            drop(st);
            if reopen {
                owner.stop_serving();
            }
            return;
        }
        drop(st);
        snap.demote_clean_leaves();
        // Not a host transaction: the hook is not told of it (change-notifications.md §2.2).
        self.notifier.advanced("main", snap.txid);
        self.publish(Arc::new(snap), attached, role.generation, None);
        self.plan_epoch.fetch_add(1, Ordering::Release);
    }

    /// The page count bounding a `read_pages` that names `txid`, or `None` when the connection does
    /// not pin it (README.md §3.3).
    #[cfg(unix)]
    pub(crate) fn page_service_page_count(
        &self,
        pins: &crate::pageservice::owner::ConnPins,
        txid: u64,
    ) -> Option<u32> {
        let live = self.live.lock().expect("live lock not poisoned");
        if pins.get(&txid).copied().unwrap_or(0) == 0 {
            return None;
        }
        live.service.as_ref().map(|window| window.page_count())
    }

    /// Release one of a connection's pins on `txid` (README.md §3.4); `false` when it holds none.
    #[cfg(unix)]
    pub(crate) fn page_service_end_read(
        &self,
        pins: &mut crate::pageservice::owner::ConnPins,
        txid: u64,
    ) -> bool {
        let mut live = self.live.lock().expect("live lock not poisoned");
        unpin_connection(&mut live, pins, txid)
    }

    /// Release every pin of a closed connection.
    #[cfg(unix)]
    pub(crate) fn page_service_release_pins(&self, pins: &mut crate::pageservice::owner::ConnPins) {
        let mut live = self.live.lock().expect("live lock not poisoned");
        for (txid, count) in std::mem::take(pins) {
            for _ in 0..count {
                live.deregister(txid);
            }
        }
    }

    /// Claim the in-process writer barrier only if it is free right now (compaction never waits —
    /// spec/design/api.md §2.6).
    fn try_acquire_local_writer(&self) -> bool {
        let mut gate = self.writer_active.lock().expect("writer lock not poisoned");
        if gate.active {
            return false;
        }
        gate.active = true;
        true
    }

    /// Claim the in-process writer gate only if it is free right now (no gates — the attach/detach
    /// scope of [`acquire_writer_scoped`](Self::acquire_writer_scoped)), else fail `55006` with
    /// `busy` as the message. A host-API act never waits for the writer gate (api.md §2.3): the gate
    /// may be held by a session on this very thread (an open BEGIN / `update` block), which waiting
    /// would deadlock, so like compaction it reports object_in_use and the host ends the transaction
    /// first. Released by [`release_writer`](Self::release_writer).
    fn try_acquire_writer_local(&self, busy: String) -> Result<()> {
        if !self.try_acquire_local_writer() {
            return Err(EngineError::new(SqlState::ObjectInUse, busy));
        }
        if !self.under_page_service()
            && let Err(error) = self.check_coordinator_pids()
        {
            self.release_local_writer();
            return Err(error);
        }
        Ok(())
    }

    /// Compact database `lname` (`main` or an attachment) under the local writer barrier the caller
    /// holds (spec/design/api.md §2.6): require a drained reader watermark, then rewrite the storage at the next version and publish the reloaded root while
    /// still holding the watermark lock, so no reader pins in between.
    fn compact_locked(&self, lname: &str, name: &str, rekey: Option<&Rekey>) -> Result<()> {
        let main = lname == "main";
        let coordinator = if main {
            self.coordinator.clone()
        } else {
            self.attachments
                .lock()
                .expect("attachments lock not poisoned")
                .get(lname)
                .and_then(|attachment| attachment.coordinator.clone())
        };
        if let Some(coordinator) = &coordinator {
            coordinator.check_pid()?;
        }
        #[allow(unused_mut)]
        let mut live = self.live.lock().expect("live lock not poisoned");
        if live.oldest().is_some() {
            return Err(EngineError::new(
                SqlState::ObjectInUse,
                format!("cannot compact database \"{name}\" while a reader is open"),
            ));
        }
        let prev = if main {
            Arc::clone(
                &self
                    .roots
                    .read()
                    .expect("roots lock not poisoned")
                    .committed,
            )
        } else {
            self.committed_attachment(lname)
                .expect("attachment exists (checked by compact)")
        };
        // A rebuild's scratch domain spills through the handle's scratch target (encryption.md §6).
        let spill = self
            .storage
            .lock()
            .expect("storage lock not poisoned")
            .spill
            .clone();
        let compacted = self.with_storage(lname, |st| match rekey {
            Some(rekey) => st.rekey(
                &prev,
                prev.txid + 1,
                rekey.target.clone(),
                spill.as_ref(),
                name,
            ),
            None => st.compact(&prev, prev.txid + 1),
        })?;
        #[cfg(unix)]
        let compacted_txid = compacted.txid;
        // Compaction rewrites the file, not its contents: the hook is not told of it
        // (change-notifications.md §2.3).
        self.notifier.advanced(lname, compacted.txid);
        let mut roots = self.roots.write().expect("roots lock not poisoned");
        if main {
            roots.committed = Arc::new(compacted);
        } else {
            roots
                .attached
                .insert(lname.to_string(), Arc::new(compacted));
        }
        drop(roots);
        // A page-service owner restarts its invalidation window at the compacted snapshot and reads
        // pages from the replacement file (spec/pageservice/README.md §4, §6.2).
        #[cfg(unix)]
        if main && live.service.is_some() {
            let paging = self
                .storage
                .lock()
                .expect("storage lock not poisoned")
                .paging
                .clone();
            let meta = crate::pageservice::owner::committed_meta(&paging, compacted_txid)?;
            live.service
                .as_mut()
                .expect("checked above")
                .reset(compacted_txid, meta);
            if let Some(owner) = self.service_owner() {
                owner.reopen_file()?;
            }
        }
        drop(live);
        self.plan_epoch.fetch_add(1, Ordering::Release);
        Ok(())
    }

    /// Whether this handle has a scratch target that is not sealed (scratch encryption off,
    /// spec/design/encryption.md §6): an encrypted database may not join it.
    pub(crate) fn spills_plaintext(&self) -> bool {
        self.storage
            .lock()
            .expect("storage lock not poisoned")
            .spill
            .as_ref()
            .is_some_and(|s| !s.encrypts())
    }

    /// A begin pinned main at `main_txid` and these attachments: report the commits in them this
    /// handle did not make (change-notifications.md §2.2).
    pub(crate) fn observe_commits(
        &self,
        main_txid: u64,
        attached: &HashMap<String, Arc<Snapshot>>,
    ) {
        if !self.notifier.on() {
            return;
        }
        let mut pinned: Vec<(&str, u64)> = vec![("main", main_txid)];
        let mut names: Vec<(&str, u64)> = attached
            .iter()
            .map(|(name, snap)| (name.as_str(), snap.txid))
            .collect();
        names.sort();
        pinned.extend(names);
        self.notifier.observed(&pinned);
    }

    /// Pin the committed root (an `Arc` clone under a momentary read lock) — returns the file
    /// snapshot. The published snapshot is immutable, so the reader runs lock-free against it.
    fn pin(&self) -> Arc<Snapshot> {
        let r = self.roots.read().expect("roots lock not poisoned");
        r.committed.clone()
    }

    /// Pin the whole `Roots` under one read lock (attached-databases.md §5): the committed file
    /// snapshot together with the current attached roots, so a session captures a CONSISTENT
    /// cross-database view (snapshot isolation across `main` + every attachment). Used at session mint
    /// and per-autocommit-statement refresh; a single Load, never two racy reads.
    fn pin_roots(&self) -> (Arc<Snapshot>, HashMap<String, Arc<Snapshot>>) {
        let r = self.roots.read().expect("roots lock not poisoned");
        (r.committed.clone(), r.attached.clone())
    }

    /// Atomically pin the committed roots AND register a reader pin on the committed version — the load
    /// and the registration happen while holding the `live` lock, so the writer's reclamation watermark
    /// ([`oldest_live_version`], also under `live`) can never observe a version chosen by a reader that
    /// has not yet registered (transactions.md §8). Closing this load→register window is what makes the
    /// free-list reuse gate sound: without it a reader could pin a version the watermark had already
    /// judged free to reclaim. Lock order is `live` THEN `roots` — [`publish`] takes the same order, so a
    /// reader either sees the new committed and pins it, or is counted at the old version. The caller
    /// deregisters (`Session::finish_block` / a cursor's [`ReaderPin`] drop).
    fn pin_latest(&self) -> PinnedRoots {
        let mut live = self.live.lock().expect("live lock not poisoned");
        let r = self.roots.read().expect("roots lock not poisoned");
        let version = r.committed.txid;
        live.register(version);
        (
            r.committed.clone(),
            r.attached.clone(),
            version,
            live.generation,
        )
    }

    /// Whether any cross-session reader currently pins a committed snapshot (the live registry,
    /// transactions.md §8). The within-session compaction watermark for a host attachment
    /// (attached-databases.md §5): the committing writer holds the write gate but is not itself in
    /// `live`, so an empty registry means no other session can observe a page the commit reclaims.
    /// Also the [`Database::detach`] in-use gate (a live reader pins the whole roots → every
    /// attachment).
    pub(crate) fn has_live_readers(&self) -> bool {
        self.live
            .lock()
            .expect("live lock not poisoned")
            .oldest()
            .is_some()
    }

    /// The mode of the host attachment named `name` (exact), or `None` if no such attachment —
    /// the read-only write gate's inspection point ([`Engine::check_attachment_writable`]).
    pub(crate) fn attachment_mode(&self, name: &str) -> Option<AttachMode> {
        self.attachments
            .lock()
            .expect("attachments lock not poisoned")
            .get(name)
            .map(|a| a.mode)
    }

    /// Commit a dirtied attachment's working snapshot into its block store (attached-databases.md §5, the
    /// N-root commit). An IN-MEMORY attachment only STAGES temp-style (pages written, NO fsync —
    /// no durability barrier) and returns the [`StagedCommit`] that [`adopt_attachments`] adopts once main
    /// has persisted and the roots have published. A FILE attachment (Slice 2) advances the version
    /// (`base_txid + 1`) for its alternating meta slot + reopen, commits DURABLY through
    /// [`Storage::commit_durable`] (dirty pages + meta + fsync, its own page space), then takes the
    /// post-commit residency flip; `can_reclaim` gates its reclamation. Called from
    /// [`Engine::commit_tx`] under the writer gate, so the storage mutation is single-writer. A
    /// detached-mid-transaction attachment (unreachable under the gate) no-ops.
    pub(crate) fn commit_attachment(
        &self,
        name: &str,
        snap: &mut Snapshot,
        base_txid: u64,
        can_reclaim: bool,
        stages_rows: bool,
        summary: Option<&crate::notify::PendingEvent>,
    ) -> Result<Option<StagedCommit>> {
        // The attachment's committed root and the watermark, read before the attachments lock: the
        // commit lists the pages it orphans in that root (incremental-reclaim.md §10).
        let service = self
            .attachments
            .lock()
            .expect("attachments lock not poisoned")
            .get(name)
            .and_then(|att| att.svc.clone());
        if let Some(inner) = service {
            // A file attachment under the page service commits through its inner handle, under the
            // gate this writer took for it (page-service.md §5.5).
            snap.txid = base_txid + 1;
            let committed = inner.commit_service_attachment(snap, stages_rows, summary)?;
            *snap = (*committed).clone();
            return Ok(None);
        }
        let prev = self.committed_attachment(name);
        // An in-memory attachment reuses the pages its earlier commits listed only when the handle
        // has no live reader: a reader pins every attached root, and its version (main's) does not
        // say which attachment root it holds.
        let no_readers = !self.has_live_readers();
        let mut atts = self
            .attachments
            .lock()
            .expect("attachments lock not poisoned");
        if let Some(att) = atts.get_mut(name) {
            let att_storage = att
                .storage
                .as_mut()
                .expect("an attachment off the page service owns its storage");
            if att_storage.path.is_some() {
                snap.txid = base_txid + 1;
                let prev = prev.expect("an attached file has a committed root");
                let budget = BudgetCtx {
                    name,
                    prev: &prev,
                    no_readers: false,
                    stages_rows,
                    oldest: None,
                };
                // A local reader pins the whole roots map, so reuse is safe only when that common
                // watermark says no older attachment root is live.
                att_storage.commit_durable(snap, can_reclaim, can_reclaim, Some(&budget))?;
                snap.demote_clean_leaves(); // post-commit residency flip (bplus-reshape.md B4)
            } else {
                // Every commit advances an in-memory attachment's version as a file attachment's,
                // so the integrity check can tell a commit that raced its capture
                // (spec/design/integrity-check.md §2).
                snap.txid = base_txid + 1;
                let budget = prev.as_deref().map(|prev| BudgetCtx {
                    name,
                    prev,
                    no_readers,
                    stages_rows,
                    oldest: None,
                });
                let staged =
                    att_storage.stage_in_memory(snap, budget.as_ref(), name.to_string())?;
                return Ok(Some(staged));
            }
        }
        Ok(None)
    }

    /// Adopt the in-memory attachment commits [`commit_attachment`] staged, after main persisted and the
    /// roots published (attached-databases.md §5): advance each attachment's page accounting and put
    /// the pages its commit orphaned on its free list, relative to its now-published root in
    /// `attached`. A leak-triggered rebuild (a store loaded from an image) is safe only when no
    /// cross-session reader pins an older root (the live registry; the committing writer holds the
    /// gate but is not in `live`) — read here, after publish, so a reader that pinned during the
    /// commit is counted. The commit is already published, so a rebuild walk that cannot read a page
    /// only skips that rebuild, and the read error surfaces on the next read of that page.
    pub(crate) fn adopt_attachments(
        &self,
        staged: Vec<StagedCommit>,
        attached: &HashMap<String, Arc<Snapshot>>,
    ) {
        if staged.is_empty() {
            return;
        }
        let can_reclaim = !self.has_live_readers();
        let mut atts = self
            .attachments
            .lock()
            .expect("attachments lock not poisoned");
        for commit in staged {
            if let (Some(att), Some(snap)) =
                (atts.get_mut(&commit.name), attached.get(&commit.name))
            {
                let _ = att.with_storage(|st| st.adopt_staged(snap, commit, can_reclaim));
            }
        }
    }

    /// Run `f` on the storage of database `name` (`main` or an attachment; `42704` otherwise).
    fn with_storage<R>(&self, name: &str, f: impl FnOnce(&mut Storage) -> Result<R>) -> Result<R> {
        let lname = name.to_string();
        if lname == "main" {
            return f(&mut self.storage.lock().expect("storage lock not poisoned"));
        }
        let mut atts = self
            .attachments
            .lock()
            .expect("attachments lock not poisoned");
        match atts.get_mut(&lname) {
            Some(att) if lname != "temp" => att.with_storage(f),
            _ => Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("database \"{name}\" is not attached"),
            )),
        }
    }

    /// The published committed root of attachment `name` (exact), if attached.
    fn committed_attachment(&self, name: &str) -> Option<Arc<Snapshot>> {
        self.roots
            .read()
            .expect("roots lock not poisoned")
            .attached
            .get(name)
            .cloned()
    }

    /// Check every limited in-memory domain of a multi-root commit before any domain writes a page
    /// (memory.md §8.3): attachments commit before main, so a later domain's `54P06` must not follow an
    /// earlier domain's pack. `main` is the working main snapshot persisted at publish
    /// (`None` when main is unchanged and does not persist, transactions.md §2.1); `attached` the
    /// dirtied attachments' working snapshots.
    pub(crate) fn precheck_budgets(
        &self,
        main: Option<&Snapshot>,
        main_stages_rows: bool,
        attached: &[(&str, &Snapshot)],
    ) -> Result<()> {
        // As the attachment's commit will merge (`commit_attachment`).
        let no_readers = !self.has_live_readers();
        // By name, so which domain a `54P06` names never depends on hash-set order.
        let mut attached = attached.to_vec();
        attached.sort_by(|a, b| a.0.cmp(b.0));
        for (name, snap) in &attached {
            let Some(prev) = self.attached_root(name) else {
                continue;
            };
            let service = self
                .attachments
                .lock()
                .expect("attachments lock not poisoned")
                .get(*name)
                .and_then(|att| att.svc.clone());
            if let Some(inner) = service {
                // A service attachment's commit runs through its inner handle: its reader registry
                // (which counts other processes' pins when it owns the file) gates reuse and
                // compaction.
                inner.precheck_service_budget(name, snap, &prev)?;
                continue;
            }
            let mut atts = self
                .attachments
                .lock()
                .expect("attachments lock not poisoned");
            if let Some(att) = atts.get_mut(*name) {
                att.with_storage(|st| {
                    st.precheck_budget(
                        snap,
                        true,
                        &BudgetCtx {
                            name,
                            prev: &prev,
                            no_readers,
                            stages_rows: snap.staged_bytes() != 0,
                            oldest: None,
                        },
                    )
                })?;
            }
        }
        // An unchanged main does not persist, so it has no budget to check (transactions.md §2.1).
        let Some(main) = main else {
            return Ok(());
        };
        let prev = Arc::clone(
            &self
                .roots
                .read()
                .expect("roots lock not poisoned")
                .committed,
        );
        let oldest = self.oldest_live_version(main.txid);
        let mut st = self.storage.lock().expect("storage lock not poisoned");
        let can_reuse = oldest >= st.free_gen_txid;
        st.precheck_budget(
            main,
            can_reuse,
            &BudgetCtx {
                name: "main",
                prev: &prev,
                no_readers: false,
                stages_rows: main_stages_rows,
                oldest: Some(oldest),
            },
        )
    }

    /// The page-service role generation the current writer took its gate under (0 when not under
    /// the page service).
    fn writer_gen(&self) -> u64 {
        #[cfg(unix)]
        if let Some(role) = self
            .writer_role
            .lock()
            .expect("writer role lock poisoned")
            .as_ref()
        {
            return role.generation;
        }
        0
    }

    /// The current published committed (file) version (the monotonic commit counter).
    pub(crate) fn committed_version(&self) -> u64 {
        self.roots
            .read()
            .expect("roots lock not poisoned")
            .committed
            .txid
    }

    /// Register a streaming cursor's pinned snapshot `version` in the live-reader watermark and return
    /// the deregistering RAII guard (spec/design/streaming.md §5). The guard's `Drop` deregisters,
    /// advancing `oldest_live_txid`; it is boxed as `dyn Any` so the cursor ([`Rows`]) holds it
    /// opaquely without `api.rs` depending on this module's types.
    fn reader_pin(self: &Arc<Self>, version: u64) -> Box<dyn std::any::Any> {
        let generation = {
            let mut live = self.live.lock().expect("live lock not poisoned");
            live.register(version);
            live.generation
        };
        Box::new(ReaderPin {
            shared: self.clone(),
            version,
            generation,
        })
    }

    /// A deregistering RAII guard for a pin ALREADY registered (by [`pin_latest`]) — used for the
    /// autocommit read's provisional pin, whose registration was done atomically with the snapshot load,
    /// so this only wraps the drop-time deregister (it does NOT register again).
    fn reader_pin_for(self: &Arc<Self>, version: u64, generation: u64) -> Box<dyn std::any::Any> {
        Box::new(ReaderPin {
            shared: self.clone(),
            version,
            generation,
        })
    }

    /// Publish the new committed root TOGETHER with the current attached roots (the §3 commit window +
    /// the N-root commit, attached-databases.md §5) — one pointer/map swap under a single write lock, so
    /// a reader pins a consistent cross-database snapshot. `attached` is the committing session's pinned
    /// attachment view (unchanged attachments carry their prior root through; a dirtied one carries its
    /// freshly-adopted root). An empty map (nothing attached) is byte-for-byte the pre-attachment
    /// single-root publish.
    ///
    /// `role_gen` is the page-service role the commit ran under (0 when not under the page
    /// service). When the role changed since — a lost acknowledgement resolved as committed under a
    /// new role (README.md §6.5) — nothing is published, because the new role's committed state
    /// already holds the commit, and this returns `false`.
    ///
    /// `summary` is a reported commit's main table set: a serving owner queues its notice on every
    /// watcher (README.md §3.8). `None` (a maintenance commit) sends none.
    fn publish(
        &self,
        committed: Arc<Snapshot>,
        attached: HashMap<String, Arc<Snapshot>>,
        role_gen: u64,
        summary: Option<&crate::notify::PendingEvent>,
    ) -> bool {
        // Take `live` THEN `roots` (the same order as `pin_latest`), so a reader registering a pin is
        // serialized against this publish (transactions.md §8): it either sees the old committed and is
        // counted at that version, or sees the new one — never a version the reclamation watermark misses.
        // A page-service owner publishes the commit's meta page and written indices with the root
        // (spec/pageservice/README.md §6.2).
        #[cfg(unix)]
        let commit = self
            .storage
            .lock()
            .expect("storage lock not poisoned")
            .last_commit
            .take();
        #[cfg(unix)]
        let txid = committed.txid;
        #[allow(unused_mut)]
        let mut live = self.live.lock().expect("live lock not poisoned");
        if live.generation != role_gen {
            return false;
        }
        #[cfg(unix)]
        let mut notices = crate::pageservice::owner::QueuedNotices::none();
        #[cfg(unix)]
        let commit = match (live.service.as_mut(), commit) {
            (Some(window), Some((meta, written))) => {
                window.published(txid, meta, written);
                if let Some(summary) = summary {
                    notices = window.notify(txid, &wire_summary(summary), 0);
                }
                None
            }
            (_, commit) => commit,
        };
        #[cfg(not(unix))]
        let _ = summary;
        let mut r = self.roots.write().expect("roots lock not poisoned");
        // A page client's reader may already have adopted this version, or the owner's maintenance
        // commit after it, through begin_read: never move the roots back.
        #[cfg(unix)]
        let client = self.page_client();
        #[cfg(unix)]
        let newer = client.is_none() || txid > r.committed.txid;
        #[cfg(not(unix))]
        let newer = true;
        if newer {
            r.committed = committed;
            r.attached = attached;
        }
        drop(r);
        drop(live);
        #[cfg(unix)]
        notices.write_inline(self.inline_notices());
        // A page client adopts its own commit: the owner published exactly this version, and no
        // other commit came between its base and it (README.md §6.4).
        #[cfg(unix)]
        if let (Some(conn), Some((meta, _))) = (&client, commit) {
            self.client_adopt_own_commit(conn, txid, meta);
        }
        true
    }

    /// Publish new attached roots beside the unchanged main root (an attachment-only commit,
    /// transactions.md §2.1), under the same lock order as [`Shared::publish`].
    fn publish_attached(&self, attached: HashMap<String, Arc<Snapshot>>) {
        let _live = self.live.lock().expect("live lock not poisoned");
        self.roots
            .write()
            .expect("roots lock not poisoned")
            .attached = attached;
    }

    /// The page size minted sessions serialize/split at: the file's page size for a file-backed core,
    /// else the in-memory default. A session's stores must split at the file's page size so they match
    /// the physical pages `persist` writes — and so every core builds byte-identical file-backed
    /// databases (CLAUDE.md §8). In-memory this is the default, so it is a no-op there.
    fn page_size(&self) -> u32 {
        self.storage
            .lock()
            .expect("storage lock not poisoned")
            .page_size
    }

    /// Copy the immutable host configuration onto a freshly minted execution engine. The database
    /// path remains the persistence identity; the independent spill directory is scratch backing.
    /// The published snapshot's stores already own the shared paging context; installing it as this
    /// session's write pager would bypass the core's page-accounting owner.
    fn session_engine(&self, snap: &Snapshot, opts: SessionOptions) -> Engine {
        let explicit_work_mem = opts.work_mem != 0;
        let mut session = SessionState::with_options(opts, self.env.clone());
        if !explicit_work_mem {
            session.work_mem = self.work_mem;
        }
        let mut engine = Engine::from_snapshot_with_session(snap.clone(), session);
        let facts = self.facts.read().expect("facts lock not poisoned");
        engine.page_size = facts.page_size;
        engine.path = facts.path.clone();
        engine.spill = facts.spill.clone();
        engine.read_only = facts.read_only;
        engine
    }

    /// Whether this core is a read-only file-backed database (a write is `25006`). In-memory cores
    /// are always writable.
    fn read_only(&self) -> bool {
        self.facts
            .read()
            .expect("facts lock not poisoned")
            .read_only
    }

    /// The on-disk page high-water for a file-backed core; `0` in-memory (no backing file).
    fn page_count(&self) -> u32 {
        self.storage
            .lock()
            .expect("storage lock not poisoned")
            .page_count
    }

    /// The backing file path for a file-backed core; `None` in-memory.
    fn path(&self) -> Option<std::path::PathBuf> {
        self.storage
            .lock()
            .expect("storage lock not poisoned")
            .path
            .clone()
    }

    /// Durably persist `snap` to the backing store via an **incremental** copy-on-write commit
    /// (file.rs `persist`, transactions.md §9) — the publish chokepoint for every host (bplus-reshape.md
    /// B3): a file-backed core pwrites + `fdatasync`s; an in-memory core packs the same dirty pages
    /// into its `MemoryBlockStore`, whose `sync` is a no-op — the file commit minus durability, one
    /// code path. Called from [`Session::publish`] under the writer gate, so the
    /// `page_count`/`free_pages` mutation is single-writer. Writes the dirty pages this commit
    /// introduced, their validation descriptor, and the alternate meta, then syncs once. The
    /// published root and allocator accounting advance only after successful durability.
    fn persist(&self, snap: &mut Snapshot, stages_rows: bool) -> Result<()> {
        // Under the page service the writer's role decides: a client commits through the owner; an
        // owner commits locally after checking, under the storage lock, that its role is still
        // current (README.md §6.5).
        #[cfg(unix)]
        let owner_role = match self.handoff.get() {
            None => None,
            Some(_) => {
                let role = self
                    .writer_role
                    .lock()
                    .expect("writer role lock poisoned")
                    .clone();
                match role {
                    Some(role) if role.client.is_some() => {
                        return self.persist_client(&role, snap, stages_rows);
                    }
                    Some(role) if role.owner.is_some() => Some(role),
                    _ => return Err(handoff::stale_role()),
                }
            }
        };
        // The reader-liveness watermark (transactions.md §8) gates two things at the main-domain commit:
        //   - can_reclaim (oldest_live == the new version, i.e. no reader live at an older version) lets the
        //     periodic COMPACT recompute the free-list (freeing this commit's fresh orphans);
        //   - can_reuse (oldest_live ≥ the free-list's generation) lets this commit REUSE the free-list — a
        //     page dead at generation G is only safe to overwrite once no reader pins a version older than G.
        // Both consult the SAME registry; single-handle / all-readers-current keeps oldest_live == committed,
        // so both hold and behavior (and on-disk bytes) are identical to an ungated commit. The watermark is
        // computed BEFORE the storage lock so the `live` lock is never held under it (a clean lock order).
        let oldest = self.oldest_live_version(snap.txid);
        let can_reclaim = oldest == snap.txid;
        let prev = Arc::clone(
            &self
                .roots
                .read()
                .expect("roots lock not poisoned")
                .committed,
        );
        let mut st = self.storage.lock().expect("storage lock not poisoned");
        #[cfg(unix)]
        if let Some(role) = &owner_role
            && !self.role_is(role)
        {
            return Err(handoff::stale_role());
        }
        let can_reuse = oldest >= st.free_gen_txid;
        let budget = BudgetCtx {
            name: self.domain_name(),
            prev: &prev,
            no_readers: false,
            stages_rows,
            oldest: Some(oldest),
        };
        st.commit_durable(snap, can_reclaim, can_reuse, Some(&budget))
    }

    /// Whether MAIN is file-backed (durable) rather than in-memory — the input to the one-durable-writer
    /// count (attached-databases.md §5).
    pub(crate) fn is_file_backed(&self) -> bool {
        self.storage
            .lock()
            .expect("storage lock not poisoned")
            .path
            .is_some()
    }

    /// Whether the host attachment `name` (exact) is file-backed (durable, Slice 2) rather than
    /// in-memory — it counts against the one-durable-writer slot (§5) and selects the durable commit path.
    pub(crate) fn attachment_is_file(&self, name: &str) -> bool {
        self.attachments
            .lock()
            .expect("attachments lock not poisoned")
            .get(name)
            .is_some_and(|a| {
                a.svc.is_some() || a.storage.as_ref().is_some_and(|st| st.path.is_some())
            })
    }

    /// The page size of the host attachment `name`'s OWN page space (attached-databases.md §2) — used to
    /// build its NEW stores (CREATE TABLE / CREATE INDEX) at the size its commit serializes to. A file
    /// attachment carries its own page size, baked into the file, which may differ from main's.
    pub(crate) fn attachment_page_size(&self, name: &str) -> u32 {
        self.attachments
            .lock()
            .expect("attachments lock not poisoned")
            .get_mut(name)
            .map(|a| a.with_storage(|st| st.page_size))
            .expect("attachment exists (the qualifier gate passed)")
    }

    /// The oldest version a live reader pinned, floored at `new_txid` (the version this commit
    /// publishes) so "no live reader" reads as `new_txid` — the safe case for compaction (temp-tables.md
    /// §6). Any live reader pins a version older than `new_txid` (it opened before this commit), so a
    /// non-empty registry yields a value `< new_txid` and defers compaction. Distinct from the public
    /// [`Database::oldest_live_txid`], which floors at the CURRENTLY-committed version.
    fn oldest_live_version(&self, new_txid: u64) -> u64 {
        self.live
            .lock()
            .expect("live lock not poisoned")
            .oldest()
            .map(|o| o.min(new_txid))
            .unwrap_or(new_txid)
    }
}

impl Shared {
    /// Make every relaxed domain's pending commits durable (validated-cow.md §4) — main's, then each
    /// attachment's — returning the first failure.
    fn flush_all(&self) -> Result<()> {
        let mut result = self
            .storage
            .lock()
            .expect("storage lock not poisoned")
            .flush();
        let mut atts = self
            .attachments
            .lock()
            .expect("attachments lock not poisoned");
        let mut names: Vec<_> = atts.keys().cloned().collect();
        names.sort();
        for name in names {
            let flushed = atts
                .get_mut(&name)
                .expect("listed above")
                .with_storage(|st| st.flush());
            if result.is_ok() {
                result = flushed;
            }
        }
        result
    }
}

impl Drop for Shared {
    fn drop(&mut self) {
        // A page-service owner that was not closed stops serving: clients see EOF, and the endpoint
        // and owner record are removed while presence EX is still held; a client closes its
        // connection (README.md §6.5).
        #[cfg(unix)]
        self.end_service(false);
        // No flush here: pending relaxed commits become durable at close (validated-cow.md §4),
        // never in a destructor — a dropped handle is what a crashed process leaves behind.
    }
}

/// A commit's table set as `commit_end` and `commit_notice` carry it (README.md §3.5): unknown when
/// its frame would exceed `max_frame_length`.
#[cfg(unix)]
pub(crate) fn wire_summary(
    event: &crate::notify::PendingEvent,
) -> crate::pageservice::codec::CommitEnd {
    use crate::pageservice::codec::{
        COMMIT_FLAG_SCHEMA_CHANGED, COMMIT_FLAG_TABLES_UNKNOWN, CommitEnd, MAX_FRAME_LENGTH,
    };
    // A commit_notice's length field covers code, request id, txid, flags and the list count.
    let fixed = 1 + 4 + 8 + 1 + 4;
    let listed: usize = event.tables.iter().map(|t| 4 + t.len()).sum();
    if fixed + listed > MAX_FRAME_LENGTH as usize {
        return CommitEnd {
            flags: COMMIT_FLAG_SCHEMA_CHANGED | COMMIT_FLAG_TABLES_UNKNOWN,
            tables: Vec::new(),
        };
    }
    CommitEnd {
        flags: if event.schema_changed {
            COMMIT_FLAG_SCHEMA_CHANGED
        } else {
            0
        },
        tables: event.tables.clone(),
    }
}

/// Drop one of a page-service connection's pins on `txid` from `pins` and the registry; `false`
/// when the connection holds none.
#[cfg(unix)]
fn unpin_connection(
    live: &mut LiveRegistry,
    pins: &mut crate::pageservice::owner::ConnPins,
    txid: u64,
) -> bool {
    let Some(count) = pins.get_mut(&txid) else {
        return false;
    };
    *count -= 1;
    if *count == 0 {
        pins.remove(&txid);
    }
    live.deregister(txid);
    true
}

/// An RAII reader-liveness pin for a streaming cursor (spec/design/streaming.md §5): registered in
/// the [`LiveRegistry`] when the cursor is built ([`Shared::reader_pin`]) and deregistered on `Drop`
/// (cursor `close`/drop, or the transient mint-a-session `Database::query` whose session is dropped
/// while the cursor lives — the pin's `Arc<Shared>` keeps the registry alive). Held opaquely by
/// [`Rows`] as `Box<dyn Any>`. Until *continuous* reclamation lands (transactions.md §8) the
/// registration is forward-looking — a streaming cursor is already safe trivially because it owns its
/// snapshot's pages — but it keeps that follow-on safe with no retrofit (streaming.md §5).
struct ReaderPin {
    shared: Arc<Shared>,
    version: u64,
    /// The registry generation the pin was registered under.
    generation: u64,
}

impl Drop for ReaderPin {
    fn drop(&mut self) {
        // A destructor must not panic (a second panic while unwinding aborts the process), so a
        // poisoned lock is entered anyway: deregistering a pin is safe on any registry state.
        self.shared
            .live
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .deregister_in(self.generation, self.version);
    }
}

/// The host-facing database handle (CLAUDE.md §3, spec/design/session.md §2.4): a thread-safe,
/// cheaply-clonable **shared core**. `Send + Sync + Clone`; every thread holds its own clone of the
/// same `Shared` core. It mints independently-usable [`Session`]s
/// ([`read_session`](Database::read_session) / [`write_session`](Database::write_session) /
/// [`session`](Database::session)) — the durable per-connection state (transactions across calls,
/// session bindings, the envelope) lives on a `Session`, never on the `Database`. It also offers
/// bare convenience methods ([`execute`](Database::execute) / [`query`](Database::query) /
/// [`execute_script`](Database::execute_script) / [`view`](Database::view) /
/// [`update`](Database::update)) that mint a **fresh** autocommit session per call and discard it:
/// committed data persists through the shared core, but no session-local state carries to the next
/// call.
#[derive(Clone)]
pub struct Database(Arc<Shared>);

impl Default for Database {
    fn default() -> Self {
        Self::in_memory(crate::executor::DEFAULT_PAGE_SIZE)
    }
}

impl Database {
    /// A fresh, empty in-memory shared core that serializes/splits at `page_size` (private —
    /// [`Database::create_memory`], [`Database::default`], and the test helpers are its
    /// callers). The page-backed B-tree's fan-out tracks the page size (spec/fileformat/format.md),
    /// so an in-memory tree must be built at the size it will serialize to; that is why
    /// [`MemoryOptions::page_size`] is meaningful for the in-memory backing too.
    fn in_memory(page_size: u32) -> Database {
        Self::in_memory_with(page_size, &crate::environment::Environment::default())
    }

    /// [`in_memory`](Self::in_memory) over the environment `env` ([`Database::create_memory`] with
    /// `MemoryOptions::environment`).
    fn in_memory_with(page_size: u32, env: &crate::environment::Environment) -> Database {
        // B3 (bplus-reshape.md): an in-memory database is a `MemoryBlockStore` seeded with the
        // empty from-scratch image, read/written through the same pager + Packed path as a file.
        // txid 0 is the pre-first-commit version (the same committed version an in-memory core
        // always started at); the first commit publishes txid 1 into the alternate meta slot.
        let image = Snapshot::default()
            .to_image(page_size, 0)
            .expect("an empty in-memory image always serializes");
        let engine =
            Engine::from_image_in(&image, env).expect("an empty in-memory image always loads");
        Database::from_engine_coordinated(engine, None)
    }

    /// Build a shared core from a freshly opened/created/loaded [`Engine`] (file.rs / `from_image`):
    /// lift its committed snapshot into the published roots and its storage identity (path/page
    /// size/pager/page accounting) into [`Storage`]. Since B3 every engine carries a paging context —
    /// a file's `FileBlockStore` or an in-memory `MemoryBlockStore` — so this is the one
    /// constructor for both hosts. The committed snapshot's stores already carry the shared
    /// `Arc<SharedPaging>`, so every pinned/cloned snapshot faults clean pages through the one pool
    /// (spec/design/pager.md). The engine's environment becomes the handle's.
    pub(crate) fn from_engine(engine: Engine) -> Database {
        Self::from_engine_coordinated(engine, None)
    }

    fn from_engine_coordinated(engine: Engine, coordinator: Option<FileCoordinator>) -> Database {
        let env = engine.session.env.clone();
        let work_mem = engine.session.work_mem;
        let coordinator = coordinator.map(Arc::new);
        let paging = engine
            .paging
            .clone()
            .expect("every engine carries a paging context (B3)");
        let storage = Storage {
            page_size: engine.page_size,
            page_count: engine.page_count,
            free_pages: engine.free_pages.clone(),
            paging,
            read_only: engine.read_only,
            path: engine.path.clone(),
            spill: engine.spill.clone(),
            spilled: false,
            live_at_compaction: engine.live_at_compaction,
            free_gen_txid: engine.free_gen_txid,
            free_chain: engine.free_chain.clone(),
            incr: engine.incr.clone(),
            budget: StorageBudget::default(),
            adopted_txid: None,
            live: engine.live,
            initial: Vec::new(),
            files: None,
            dir_synced: false,
            record_commits: false,
            last_commit: None,
            service_client: false,
            relaxed: false,
            flushing: None,
            inline_flush: false,
            floor_free: None,
            floor_base: 0,
            client_planning: None,
            service_pending: Vec::new(),
            service_reuse: None,
            deadline: crate::idle_flush::DeadlineFlush::default(),
        };
        let shared = Arc::new(Shared {
            roots: RwLock::new(Roots {
                committed: Arc::new(engine.committed),
                attached: HashMap::new(),
            }),
            writer_active: Mutex::new(LocalGate::default()),
            writer_free: Condvar::new(),
            writer_idle: Condvar::new(),
            waiter_delay_us: AtomicU64::new(WAITER_DELAY.as_micros() as u64),
            live: Mutex::new(LiveRegistry::default()),
            facts: RwLock::new(EngineFacts {
                page_size: storage.page_size,
                path: storage.path.clone(),
                spill: storage.spill.clone(),
                read_only: storage.read_only,
            }),
            storage: Mutex::new(storage),
            attachments: Mutex::new(HashMap::new()),
            attachment_count: AtomicUsize::new(0),
            coordinator,
            #[cfg(unix)]
            handoff: std::sync::OnceLock::new(),
            #[cfg(unix)]
            role: RwLock::new(None),
            #[cfg(unix)]
            writer_role: Mutex::new(None),
            plan_epoch: AtomicU64::new(0),
            notifier: Arc::default(),
            inline_notices: std::sync::atomic::AtomicBool::new(false),
            service_attach_count: AtomicUsize::new(0),
            held_gates: Mutex::new(Vec::new()),
            writer_pins: Mutex::new(attach::AttachPins::default()),
            name: std::sync::OnceLock::new(),
            env,
            work_mem,
        });
        Database(shared)
    }

    /// Reconstruct an **in-memory** shared core from a database image — the bytes a file-backed
    /// commit would write (`XX001` on a malformed image). A write republishes in memory and never
    /// persists. The conformance harness's `# fixture:` path uses it to run records against a
    /// pre-built on-disk state that SQL cannot construct (the collation version-skew read-safety
    /// guard, collation.md §12).
    ///
    /// The shared-core analogue of [`Engine::from_image`] — since B3 the image becomes the core's
    /// `MemoryBlockStore`, demand-paged like a file (one read path).
    ///
    /// The image's collation references resolve against `environment`, which becomes the handle's.
    pub fn from_image(
        image: &[u8],
        environment: crate::environment::Environment,
    ) -> Result<Database> {
        Ok(Database::from_engine(Engine::from_image_in(
            image,
            &environment,
        )?))
    }

    /// Serialize the whole committed state to a single, clean from-scratch on-disk image (the inverse
    /// of [`from_image`](Database::from_image); spec/fileformat/format.md). `txid` is written into both
    /// meta slots. Pins the committed snapshot (lock-free, never blocking a writer) and serializes it
    /// at `page_size` — the shared-core analogue of `Engine::to_image`, used by the byte-level golden
    /// round-trip tests (CLAUDE.md §8) and by hosts that snapshot an in-memory database to bytes.
    pub fn to_image(&self, page_size: u32, txid: u64) -> Result<Vec<u8>> {
        let snap = self.0.pin();
        snap.to_image(page_size, txid)
    }

    /// Build a new **in-memory** database whose initial state is the database image `bytes`
    /// (spec/design/api.md §2.8; SQLite's `sqlite3_deserialize`): the bytes of a jed database file,
    /// or what [`serialize`](Database::serialize) returned. The bytes are copied — the caller keeps
    /// its buffer — and the image is opened as a file is, from its newer valid meta slot, at the
    /// image's own page size and version. Later commits change only the in-memory copy; serialize
    /// again to get them back as bytes. A malformed image is `XX001`; an encrypted one is `55000`
    /// (an in-memory database cannot be encrypted).
    pub fn deserialize(bytes: &[u8], opts: crate::file::DeserializeOptions) -> Result<Database> {
        let engine = match Engine::from_image_in(bytes, &opts.environment) {
            Ok(engine) => engine,
            Err(e) if e.state == SqlState::CredentialRequired => {
                return Err(credential_without_file());
            }
            Err(e) => return Err(e),
        };
        let db = Database::from_engine(engine);
        db.0.storage
            .lock()
            .expect("storage lock not poisoned")
            .budget
            .limit = opts.max_storage_bytes;
        Ok(db)
    }

    /// Export database `name` — `main` or an attachment — as bytes (spec/design/api.md §2.8; SQLite's
    /// `sqlite3_serialize`): the clean from-scratch image of its committed state, at its page size and
    /// committed version, which [`deserialize`](Database::deserialize) loads and which is also a
    /// valid database file. The image holds no dead pages and is byte-identical in every core for the
    /// same committed state. The export pins the committed snapshot as a read session does and never
    /// takes the writer gate: commits proceed meanwhile and are not included; an open transaction's
    /// uncommitted changes are never included. Errors: `42704` for a name that is not attached (and
    /// for `temp`), `0A000` for an encrypted database (the export would be plaintext). Not metered and
    /// not reachable from SQL.
    pub fn serialize(&self, name: &str) -> Result<Vec<u8>> {
        self.serialize_named(name, name)
    }

    /// [`serialize`](Self::serialize) of `lname` on this handle, reporting it as `name` (a page-service
    /// attachment is exported through its inner handle, as `main`).
    fn serialize_named(&self, lname: &str, name: &str) -> Result<Vec<u8>> {
        let not_attached = || {
            EngineError::new(
                SqlState::UndefinedObject,
                format!("database \"{name}\" is not attached"),
            )
        };
        if lname != "main" {
            let service = match self
                .0
                .attachments
                .lock()
                .expect("attachments lock not poisoned")
                .get(lname)
            {
                Some(attachment) if lname != "temp" => attachment.svc.clone(),
                _ => return Err(not_attached()),
            };
            if let Some(inner) = service {
                return Database(inner).serialize_named("main", name);
            }
        }
        let (snap, attached, version, generation) = self.0.refresh_and_pin()?;
        // The pin keeps the snapshot's pages from reuse while the image reads them.
        let _pin = self.0.reader_pin_for(version, generation);
        let snap = if lname == "main" {
            snap
        } else {
            attached.get(lname).cloned().ok_or_else(not_attached)?
        };
        let (page_size, encrypted) = self
            .0
            .with_storage(lname, |st| Ok((st.page_size, st.paging.codec().is_some())))?;
        if encrypted {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("cannot serialize encrypted database \"{name}\""),
            ));
        }
        snap.to_image(page_size, snap.txid)
    }

    /// The canonical name of every persistent table in the latest committed snapshot, sorted
    /// ascending by exact name (the catalog's standing order — no map-iteration order may leak,
    /// CLAUDE.md §8). Secondary indexes are not tables and are excluded (api.md §6). Reads a pinned
    /// snapshot lock-free; session-local temp tables are not visible here (use
    /// [`Session::table_names`] for a session's view).
    ///
    /// Not the embedding API — SQL is the introspection surface (`SELECT name FROM jed_tables`,
    /// introspection.md). This is the `#[doc(hidden)]` `tooling` accessor the in-repo CLI / white-box
    /// tests reach for, the same seam as [`table`](Database::table).
    #[doc(hidden)]
    pub fn table_names(&self) -> Vec<String> {
        let snap = self.0.pin();
        snap.table_names()
    }

    /// The definition of persistent table `name` (exact name) in the latest committed snapshot,
    /// or `None` if there is no such table. Returns an owned clone (the pinned snapshot is transient).
    /// The [`Table`] type is part of the doc-hidden `tooling` introspection seam, not the embedding
    /// API — SQL is the introspection surface (`jed_columns`, introspection.md); white-box tests / the
    /// CLI reach the catalog detail through `tooling::Table`.
    pub fn table(&self, name: &str) -> Option<Table> {
        let snap = self.0.pin();
        snap.table(name).cloned()
    }

    /// The definition of composite type `name` (exact name) in the latest committed snapshot,
    /// or `None`. Like [`table`](Database::table), the [`CompositeType`] return is the doc-hidden
    /// `tooling` introspection seam, not the embedding API.
    pub fn composite_type(&self, name: &str) -> Option<CompositeType> {
        let snap = self.0.pin();
        snap.composite_type(name).cloned()
    }

    /// The on-disk transaction id (commit counter) of the latest committed snapshot — the value
    /// written into the meta slot (spec/fileformat/format.md). Equal to [`version`](Database::version);
    /// the on-disk-format name for the same monotonic counter.
    pub fn txid(&self) -> u64 {
        self.version()
    }

    /// The `txid` of the newest commit to `database` known durable in its own file: its local floor
    /// (spec/design/api.md §2.11). At most [`data_version`](Database::data_version). Under
    /// `synchronous = off` it trails the newest commit until a flush; after an open it is `0` until
    /// the first barrier this handle runs. An in-memory database reports its committed `txid`.
    /// `temp` or a name not attached is `42704`; a page client is `0A000`.
    pub fn durable_version(&self, database: &str) -> Result<u64> {
        if let Some(floor) = self.0.local_floor(database)? {
            return Ok(floor);
        }
        let (main, attached) = self.0.pin_roots();
        if database == "main" {
            return Ok(main.txid);
        }
        Ok(attached.get(database).map_or(0, |snap| snap.txid))
    }

    /// Wait until [`durable_version`](Database::durable_version) of `database` reaches `txid`,
    /// running the flush that gets it there (spec/design/api.md §2.11). Returns whether it was
    /// reached within `timeout` (`None`: no limit). A `txid` above the database's committed `txid`
    /// is `22023`; a failed flush is `58030` and the database must be reopened.
    pub fn wait_durable(
        &self,
        database: &str,
        txid: u64,
        timeout: Option<std::time::Duration>,
    ) -> Result<bool> {
        let deadline = timeout.map(|t| std::time::Instant::now() + t);
        if txid > self.data_version(database)? {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("database \"{database}\" has no commit {txid} to wait for"),
            ));
        }
        self.0.wait_floor(database, Some(txid), true, deadline)
    }

    /// Make every commit to `database` durable now (spec/design/api.md §2.11): an explicit flush
    /// point for a `synchronous = off` handle. It covers the newest commit in the file, including
    /// one by another process that this handle has not read yet. A no-op with nothing pending, in
    /// memory, and on a read-only handle.
    pub fn flush(&self, database: &str) -> Result<()> {
        self.0.wait_floor(database, None, false, None)?;
        Ok(())
    }

    /// The `txid` of the newest commit to `database` (`main` or an attachment) this handle can see
    /// now, after bringing it up to date with other processes as a read begin does
    /// (spec/design/change-notifications.md §1). Equal values mean nothing committed to it in
    /// between. Delivers queued commit events first. `temp` or a name not attached is `42704`.
    pub fn data_version(&self, database: &str) -> Result<u64> {
        let ((snap, attached, version, generation), atts) = self.0.refresh_and_pin_all()?;
        self.0
            .live
            .lock()
            .expect("live lock not poisoned")
            .deregister_in(generation, version);
        drop(atts);
        self.0.notifier.deliver();
        if database == "main" {
            return Ok(snap.txid);
        }
        match attached.get(database) {
            Some(snap) if database != "temp" => Ok(snap.txid),
            _ => Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("database \"{database}\" is not attached"),
            )),
        }
    }

    /// Install, replace (`Some`) or remove (`None`) the handle's commit hook
    /// (spec/design/change-notifications.md §2): after each commit, one [`CommitEvent`] per database
    /// it changed, delivered in commit order with no engine lock held. Other processes' commits
    /// arrive with their tables: an owner hears of its clients' commits as it publishes them, and a
    /// page client is sent its owner's notices, delivered on a thread of the handle's own while the
    /// host is idle. A new hook is told of later commits only; removing it discards undelivered
    /// events.
    ///
    /// [`CommitEvent`]: crate::CommitEvent
    pub fn set_commit_hook(&self, hook: Option<crate::notify::CommitHook>) {
        let (main, attached) = self.0.pin_roots();
        let mut current = vec![("main".to_string(), main.txid)];
        current.extend(
            attached
                .iter()
                .map(|(name, snap)| (name.clone(), snap.txid)),
        );
        let on = hook.is_some();
        self.0.notifier.set_hook(hook, current);
        // A page client watches its owner's commits while it has a hook (README.md §3.8). Best
        // effort: a lost connection watches again when its handle reconnects.
        #[cfg(unix)]
        if let Some(conn) = self.0.page_client() {
            let _ = conn.watch_commits(on, false);
        }
        #[cfg(not(unix))]
        let _ = on;
    }

    /// Write an owner's commit notices on the publishing thread (the deterministic simulator).
    pub(crate) fn sim_set_inline_notices(&self) {
        self.0.inline_notices.store(true, Ordering::Release);
    }

    /// The page payload size this database serializes at (the file's fixed page size for a file-backed
    /// core, else the in-memory page size).
    pub fn page_size(&self) -> u32 {
        self.0.page_size()
    }

    /// The on-disk page high-water for a file-backed database; `0` in-memory.
    pub fn page_count(&self) -> u32 {
        self.0.page_count()
    }

    /// Set the committed-storage limit of database `name` — `main` or an attachment — in bytes
    /// (spec/design/memory.md §8.1); zero or negative is unlimited. Shared by every session on the
    /// handle and checked at each later commit: an in-memory database's page high-water (§8.2), a
    /// file-backed database's live pages (§8.7). A name that is not attached is `42704`.
    pub fn set_max_storage_bytes(&self, name: &str, bytes: i64) -> Result<()> {
        self.0.with_storage(name, |st| {
            st.budget.limit = bytes;
            Ok(())
        })
    }

    /// The committed storage of database `name` — `main` or an attachment — in bytes, the measure
    /// `max_storage_bytes` limits: an in-memory database's logical page high-water times its page size
    /// (spec/design/memory.md §8.2), a file-backed database's live pages times its page size (§8.7).
    /// Deterministic; not RSS, and not the file length.
    pub fn storage_bytes(&self, name: &str) -> Result<i64> {
        self.0.with_storage(name, |st| Ok(st.storage_bytes()))
    }

    /// Compact database `name` — `main` or an attachment — returning its dead space (spec/design/
    /// api.md §2.6): rewrite it as the garbage-free from-scratch image of its committed snapshot at the
    /// next version and swap the storage atomically (a file through temp file + rename, an in-memory
    /// database by replacing its byte store). Rows, catalog, and later results and costs are unchanged.
    /// Never waits: `42704` for a name that is not attached, `25006` for a read-only database, and
    /// `55006` while a write transaction or reader is open on this handle or another process has the
    /// file open. Not metered and not reachable from SQL.
    pub fn compact(&self, name: &str) -> Result<()> {
        self.compact_named(name, name, None)
    }

    /// Check the storage of database `name` — `main` or an attachment — and report what is wrong with
    /// it (spec/design/integrity-check.md): the pinned generation's meta, manifest, catalog and
    /// sequences; every table's and index's tree (page verification, node types, key order and
    /// separator bounds, leaf depth, value decoding, primary-key placement, row counts, GIN posting
    /// runs, GiST bounds); and the space accounting (free list, live page count). Under
    /// [`IntegrityLevel::Full`](crate::IntegrityLevel) it also checks that every index holds exactly
    /// the entries its table derives, evaluating expression keys and partial predicates in the
    /// handle's environment; an index this binary or environment cannot derive is skipped. With
    /// [`IntegrityCheckOptions::constraints`](crate::IntegrityCheckOptions), at either level, it
    /// then re-checks each table's declared constraints against its stored rows: `NOT NULL` and
    /// column typmods, `CHECK` (evaluated as at write time; one this environment cannot evaluate is
    /// skipped), uniqueness over each unique index's entries, and foreign keys under their `MATCH`
    /// rule.
    ///
    /// The check pins the committed snapshot as a read session does and never takes the writer
    /// gate: commits proceed meanwhile and are not seen. Pages are read through the handle's pager,
    /// so a leaf already resident is not re-read. A page that fails verification is a finding, never
    /// an error. Errors: `42704` for a name that is not attached (and for `temp`), `57014` when
    /// `opts.cancel` is cancelled, and an I/O error from the block store. Not metered and not
    /// reachable from SQL.
    pub fn integrity_check(
        &self,
        name: &str,
        opts: &crate::integrity::IntegrityCheckOptions,
    ) -> Result<crate::integrity::IntegrityReport> {
        self.integrity_check_named(name, name, opts)
    }

    /// [`integrity_check`](Self::integrity_check) of `lname` on this handle, reporting it as `name`
    /// (a page-service attachment is checked through its inner handle, as `main`).
    fn integrity_check_named(
        &self,
        lname: &str,
        name: &str,
        opts: &crate::integrity::IntegrityCheckOptions,
    ) -> Result<crate::integrity::IntegrityReport> {
        if let Some(cancel) = &opts.cancel {
            cancel.check()?;
        }
        let not_attached = || {
            EngineError::new(
                SqlState::UndefinedObject,
                format!("database \"{name}\" is not attached"),
            )
        };
        if lname != "main" {
            let service = match self
                .0
                .attachments
                .lock()
                .expect("attachments lock not poisoned")
                .get(lname)
            {
                Some(attachment) if lname != "temp" => attachment.svc.clone(),
                _ => return Err(not_attached()),
            };
            if let Some(inner) = service {
                return Database(inner).integrity_check_named("main", name, opts);
            }
        }
        // Pin the committed snapshot as a read session does, then read its generation's meta under
        // the storage lock, which a commit holds while it writes. A meta slot the pinned generation
        // no longer holds means later commits overwrote it: pin again.
        for _ in 0..64 {
            let (snap, attached, version, generation) = self.0.refresh_and_pin()?;
            let _pin = self.0.reader_pin_for(version, generation);
            let snap = if lname == "main" {
                snap
            } else {
                attached.get(lname).cloned().ok_or_else(not_attached)?
            };
            let found = self
                .0
                .with_storage(lname, |st| st.integrity_generation(snap.txid))?;
            if let Some((generation, paging)) = found {
                return crate::integrity::run(&snap, &paging, generation, name, opts);
            }
            std::thread::yield_now();
        }
        Err(EngineError::new(
            SqlState::ObjectInUse,
            format!("database \"{name}\" changed too often to pin a generation to check"),
        ))
    }

    /// Change the credential of the encrypted file database `name` (`"main"` or a file attachment) to
    /// `credential` (spec/design/encryption.md §5): the data key is rewrapped in the key block and no
    /// page is rewritten, so the change is quick apart from `kdf`'s Argon2id for a passphrase, which
    /// runs before the writer gate is taken. Once it returns, only `credential` unlocks the file; if
    /// it fails partway, the handle must be reopened and exactly one of the two credentials unlocks it.
    ///
    /// Never waits: `42704` for a name that is not attached, `25006` for a read-only database, `55000`
    /// for an in-memory database, `28P03` for a plaintext file, `55006` while a write transaction is
    /// open, and `22023` for Argon2id parameters out of range. Not reachable from SQL.
    pub fn change_credential(
        &self,
        name: &str,
        credential: crate::crypto::Credential,
        kdf: crate::crypto::Argon2Params,
    ) -> Result<()> {
        let lname = name.to_string();
        let mut service = None;
        let read_only = if lname == "main" {
            self.0.read_only()
        } else {
            match self
                .0
                .attachments
                .lock()
                .expect("attachments lock not poisoned")
                .get(&lname)
            {
                Some(attachment) if lname != "temp" => {
                    service = attachment.svc.clone();
                    attachment.mode == AttachMode::ReadOnly
                }
                _ => {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!("database \"{name}\" is not attached"),
                    ));
                }
            }
        };
        if read_only {
            return Err(EngineError::new(
                SqlState::ReadOnlySqlTransaction,
                format!("cannot change the credential of read-only database \"{name}\""),
            ));
        }
        // A file attachment under the page service changes its credential through its own handle.
        if let Some(inner) = service {
            return Database(inner).change_credential("main", credential, kdf);
        }
        let (codec, file) = self.0.with_storage(&lname, |st| {
            Ok((st.paging.codec().cloned(), st.path.is_some()))
        })?;
        let codec = match (codec, file) {
            (Some(codec), _) => codec,
            (None, false) => return Err(credential_without_file()),
            (None, true) => return Err(not_encrypted()),
        };
        // Only the owner of a database the page service shares writes its key block; a page client
        // asks the host to change it there (encryption.md §5).
        #[cfg(unix)]
        if lname == "main" && self.0.handoff.get().is_some() && self.0.service_owner().is_none() {
            return Err(EngineError::new(
                SqlState::ObjectNotInPrerequisiteState,
                "only the process that owns the database can change its credential",
            ));
        }
        // Derive the new wrapping key first: Argon2id takes long enough that nobody should wait for
        // it behind the writer gate (encryption.md §5).
        let block = codec.rewrap(&credential, kdf)?;
        if !self.0.try_acquire_local_writer() {
            return Err(EngineError::new(
                SqlState::ObjectInUse,
                format!(
                    "cannot change the credential of database \"{name}\" while a write transaction is open"
                ),
            ));
        }
        let result = self.0.with_storage(&lname, |st| st.write_key_block(block));
        self.0.release_local_writer();
        result
    }

    /// Rewrite the file database `name` (`"main"` or a file attachment) under a **new data key**
    /// (spec/design/encryption.md §5): encrypted for `credential` when it is `Some` — rotating an
    /// encrypted file's key, or encrypting a plaintext one — and plaintext when it is `None`,
    /// decrypting an encrypted file. Every tree is rebuilt under the target page layout and the
    /// result replaces the file as [`compact`](Self::compact) does, with its limits: it never waits,
    /// and a reader, a write transaction or another process holding the file is `55006`. When it
    /// returns, only `credential` unlocks the file. Any copy of the file made before still opens with
    /// its old credential: rotation protects the file from here on, not old copies.
    ///
    /// A row or index key the target layout cannot store (an encrypted page holds 40 bytes less, and
    /// its pointers are wider) or a result over `max_storage_bytes` (`54P06`) fails before the file
    /// is replaced, leaving it untouched. Other errors: `42704` for a name that is not attached,
    /// `25006` read-only, `55000` in memory or when encrypting through a handle whose scratch files
    /// are plaintext (encryption.md §6), `0A000` for a page size below 1024 under encryption,
    /// `22023` for Argon2id parameters out of range. Under the page service only the owner rekeys,
    /// with no client pinning a snapshot; a client connected meanwhile fails `28P04` at its next
    /// transaction (`28P02` when the file was encrypted) and must reopen. Not reachable from SQL.
    pub fn rekey(
        &self,
        name: &str,
        credential: Option<crate::crypto::Credential>,
        kdf: crate::crypto::Argon2Params,
    ) -> Result<()> {
        let lname = name.to_string();
        if lname != "main"
            && (lname == "temp"
                || !self
                    .0
                    .attachments
                    .lock()
                    .expect("attachments lock not poisoned")
                    .contains_key(&lname))
        {
            return Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("database \"{name}\" is not attached"),
            ));
        }
        let (source, file, page_size) = self.0.with_storage(&lname, |st| {
            Ok((st.paging.codec().cloned(), st.path.is_some(), st.page_size))
        })?;
        if !file {
            return Err(credential_without_file());
        }
        let target = match &credential {
            None => None,
            Some(credential) => {
                if (page_size as usize) < crate::crypto::MIN_PAGE_SIZE {
                    return Err(EngineError::new(
                        SqlState::FeatureNotSupported,
                        "an encrypted database needs a page size of at least 1024",
                    ));
                }
                if self.0.spills_plaintext() {
                    return Err(EngineError::new(
                        SqlState::ObjectNotInPrerequisiteState,
                        "cannot encrypt a database through a handle whose scratch files are not encrypted",
                    ));
                }
                // The new key block's data key, salt and nonce are the next draws of the database's
                // key-entropy stream (a new stream for a plaintext file); the KDF runs before any
                // gate is taken (encrypted.md §12).
                let rng = match &source {
                    Some(codec) => codec.rng(),
                    None => self.0.env.key_stream(),
                };
                Some(crate::crypto::create(credential, kdf, rng)?)
            }
        };
        self.compact_named(&lname, name, Some(&Rekey { target }))
    }

    /// Compact database `lname` of this handle, naming it `name` in errors (an inner handle of a
    /// service attachment compacts its main under the attachment's name).
    fn compact_named(&self, lname: &str, name: &str, rekey: Option<&Rekey>) -> Result<()> {
        let lname = lname.to_string();
        let mut service = None;
        let read_only = if lname == "main" {
            self.0.read_only()
        } else {
            match self
                .0
                .attachments
                .lock()
                .expect("attachments lock not poisoned")
                .get(&lname)
            {
                Some(attachment) if lname != "temp" => {
                    service = attachment.svc.clone();
                    attachment.mode == AttachMode::ReadOnly
                }
                _ => {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!("database \"{name}\" is not attached"),
                    ));
                }
            }
        };
        if read_only {
            return Err(EngineError::new(
                SqlState::ReadOnlySqlTransaction,
                format!("cannot compact read-only database \"{name}\""),
            ));
        }
        if let Some(inner) = service {
            // A service attachment is compacted by its inner handle, under its own gate and
            // watermark (page-service.md §6): only its owner can, and only with no pin from any
            // process.
            if !self.0.try_acquire_local_writer() {
                return Err(EngineError::new(
                    SqlState::ObjectInUse,
                    format!("cannot compact database \"{name}\" while a write transaction is open"),
                ));
            }
            let result = Database(inner).compact_named("main", name, rekey);
            self.0.release_local_writer();
            return result;
        }
        #[cfg(unix)]
        if self.0.handoff.get().is_some() && self.0.service_owner().is_none() && lname == "main" {
            // Compaction is an owner operation (page-service.md §6).
            return Err(EngineError::new(
                SqlState::ObjectInUse,
                format!("cannot compact database \"{name}\" while another process has it open"),
            ));
        }
        let busy = || {
            EngineError::new(
                SqlState::ObjectInUse,
                format!("cannot compact database \"{name}\" while a write transaction is open"),
            )
        };
        if !self.0.try_acquire_local_writer() {
            return Err(busy());
        }
        // A page-service owner's gate is shared with client write transactions; compaction takes it
        // without waiting and first adopts any client commit (page-service.md §6).
        #[cfg(unix)]
        let owner = if lname == "main" {
            self.0.service_owner()
        } else {
            None
        };
        #[cfg(unix)]
        if let Some(owner) = &owner {
            if !owner.gate.try_acquire() {
                self.0.release_local_writer();
                return Err(busy());
            }
            if let Err(error) = self.0.adopt_foreign(owner) {
                owner.gate.release();
                self.0.release_local_writer();
                return Err(error);
            }
        }
        let result = self.0.compact_locked(&lname, name, rekey);
        #[cfg(unix)]
        if let Some(owner) = &owner {
            owner.gate.release();
        }
        self.0.release_local_writer();
        result
    }

    /// The backing file path for a file-backed database; `None` in-memory.
    pub fn path(&self) -> Option<std::path::PathBuf> {
        self.0.path()
    }

    /// Open a database that another machine (or process) serves over a stream: a page client whose
    /// connection is the standard input and output of `command`, run once per connection
    /// (spec/pageservice/README.md §5.3). The CLI opens `ssh://host/path` as
    /// `["ssh", "host", "jed", "pages", "/path"]`. `name` identifies the database in this process
    /// (one handle per name, like a path) and is what [`path`](Self::path) reports.
    ///
    /// The handle is an ordinary page client: it runs its own engine over pages fetched through the
    /// command, commits through it, and when the connection ends it runs the command again
    /// (re-election, README.md §6.5) — it never becomes the owner, whatever `opts.ownership` says.
    /// `opts.credential` unlocks an encrypted database here and is also sent in every connection's
    /// `hello`, for a serving end that must own the database (README.md §3.1).
    /// An open that cannot reach the database in `opts.file_lock_timeout_ms` fails `08006` with the
    /// command's standard error; an error the remote side reports (`58P01`, `0A000`, …) is returned
    /// as is. Unix only.
    #[cfg(unix)]
    pub fn open_remote(command: Vec<String>, name: &str, opts: OpenOptions) -> Result<Database> {
        handoff::open_remote(
            crate::pageservice::remote::RemoteLockHost::new(command),
            name,
            opts,
        )
    }

    /// [`open_remote`](Self::open_remote) over an in-process `jed pages` for the database at `path`
    /// (tests): each connection is a [`serve_page_stream`](Self::serve_page_stream) thread over OS
    /// pipes.
    #[cfg(all(unix, test))]
    pub(crate) fn open_remote_in_process(
        path: &Path,
        read_only: bool,
        name: &str,
        opts: OpenOptions,
    ) -> Result<Database> {
        handoff::open_remote(
            crate::pageservice::remote::RemoteLockHost::with_dialer(
                crate::pageservice::remote::in_process_dialer(path.to_path_buf(), read_only),
            ),
            name,
            opts,
        )
    }

    /// Serve one page-service connection on `input`/`output` for the database at `path` until it
    /// ends: the serving side of [`open_remote`](Self::open_remote), run by `jed pages`
    /// (spec/pageservice/README.md §5.3). The stream is relayed to the database's live owner when it
    /// has one; otherwise this process opens the database as a `yield` owner (read-only when
    /// `read_only`), which keeps serving its local endpoint too. It opens with the credential from
    /// the client's `hello`, never `opts.credential`, and no owner receives that credential.
    /// `read_only` also makes the connection read-only whatever the client asks. Unix only.
    #[cfg(unix)]
    pub fn serve_page_stream(
        path: &Path,
        opts: OpenOptions,
        read_only: bool,
        input: Box<dyn std::io::Read + Send>,
        output: Box<dyn std::io::Write + Send>,
    ) -> Result<()> {
        crate::pageservice::remote::serve_pages(path, opts, read_only, input, output)
    }

    /// Turn page-client read-ahead (spec/design/page-service.md §5.3) on or off for connections this
    /// process makes afterwards. On by default for the stream transport. Test- and benchmark-only:
    /// the page-service benchmark's no-read-ahead baseline.
    #[cfg(unix)]
    #[doc(hidden)]
    pub fn set_page_client_read_ahead_for_testing(enabled: bool) {
        crate::pageservice::client::READ_AHEAD_DISABLED
            .store(!enabled, std::sync::atomic::Ordering::Relaxed);
    }

    /// The serving owner of this handle's current role, if it is one.
    #[cfg(unix)]
    pub(crate) fn page_service_owner(
        &self,
    ) -> Option<Arc<crate::pageservice::owner::PageServiceOwner>> {
        self.0.service_owner()
    }

    /// Make a serving page-service owner drop the connection instead of acknowledging its next
    /// client commit, after the commit is durable — the case `commit_status` resolves
    /// (spec/pageservice/README.md §6.4). Test-only; no effect on a handle that is not a
    /// page-service owner.
    #[doc(hidden)]
    pub fn hang_up_next_page_service_ack_for_testing(&self) {
        #[cfg(unix)]
        if let Some(owner) = self.0.service_owner() {
            owner.hang_up_next_ack();
        }
    }

    /// Make a serving page-service owner exit its process (status 70) instead of acknowledging its
    /// next client commit, after the commit is durable, so the client resolves the commit under the
    /// next owner — itself, when it is the only other process (spec/pageservice/README.md §6.5).
    /// Test-only; no effect on a handle that is not a page-service owner.
    #[doc(hidden)]
    pub fn crash_before_next_page_service_ack_for_testing(&self) {
        #[cfg(unix)]
        if let Some(owner) = self.0.service_owner() {
            owner.crash_before_next_ack();
        }
    }

    /// This handle's page-service role: `"owner"`, `"client"`, or `"none"` (not under the page
    /// service, or between roles). Test-only (spec/pageservice/README.md §6.5).
    #[doc(hidden)]
    pub fn page_service_role_for_testing(&self) -> &'static str {
        #[cfg(unix)]
        if let Some(role) = self.0.current_role() {
            if role.owner.is_some() {
                return "owner";
            }
            if role.client.is_some() {
                return "client";
            }
        }
        "none"
    }

    /// Override the host scratch directory for per-core spill tests and the conformance harness's
    /// forced temp-spill mode ([`crate::tooling::set_spill_dir`]). Production hosts install the OS temp
    /// directory at open/create; keeping this crate-private avoids widening the embedding API before
    /// the configurable spill-target slice. Sessions minted afterwards inherit it.
    pub(crate) fn set_spill_dir_for_test(&self, dir: std::path::PathBuf) {
        let mut storage = self.0.storage.lock().expect("storage lock not poisoned");
        // A sealed scratch target stays sealed (spec/design/encryption.md §6).
        let encrypt = storage.paging.codec().is_some()
            || storage.spill.as_ref().is_some_and(|s| s.encrypts());
        storage.spill = Some(crate::file::seal_scratch(
            crate::spillhost::os_spill_host(dir),
            encrypt,
            &self.0.env,
        ));
        self.0.facts.write().expect("facts lock not poisoned").spill = storage.spill.clone();
    }

    /// Whether this database was opened read-only (a write is `25006`). In-memory databases are
    /// always writable.
    pub fn read_only(&self) -> bool {
        self.0.read_only()
    }

    /// The from-scratch image of the committed snapshot in the encrypted variant, under a fresh key
    /// block for `credential` whose key material — and every page nonce after it — comes from the
    /// insecure stream seeded with `seed` (spec/fileformat/encrypted.md §8): the bytes an
    /// `encrypted_*` golden pins. Test-only.
    #[cfg(test)]
    pub(crate) fn encrypted_image_for_testing(
        &self,
        seed: u64,
        credential: &crate::crypto::Credential,
    ) -> Result<Vec<u8>> {
        let codec = crate::crypto::create(
            credential,
            crate::crypto::Argon2Params::default(),
            crate::seam::seeded_random_source(seed),
        )?;
        let snap = self.0.pin();
        snap.to_image_sealed(self.page_size(), 1, Some(&codec))
    }

    /// White-box test helper (CLAUDE.md §10): all rows of persistent table `name` in primary-key
    /// (encoded byte) order from the latest committed snapshot, every value fully materialized, or
    /// `None` if absent. Not the embedding API — the SELECT path is the supported row access.
    pub(crate) fn rows_in_key_order(&self, name: &str) -> Option<Vec<Vec<Value>>> {
        let snap = self.0.pin();
        snap.rows_in_key_order(name)
    }

    /// Create a **new in-memory** shared database that never touches the filesystem and return
    /// the host handle (spec/design/api.md §2.1). The page size (`0` →
    /// [`DEFAULT_PAGE_SIZE`](crate::executor::DEFAULT_PAGE_SIZE)) fixes its tree fan-out and must
    /// be a power of two in `[256, 65536]` (`0A000` otherwise); once the options are valid this
    /// cannot fail. A caller wanting an infallible in-memory handle wraps it (api.md §2.1.1).
    pub fn create_memory(opts: MemoryOptions) -> Result<Database> {
        let page_size = create_page_size(opts.page_size)?;
        let db = Database::in_memory_with(page_size, &opts.environment);
        db.0.storage
            .lock()
            .expect("storage lock not poisoned")
            .budget
            .limit = opts.max_storage_bytes;
        Ok(db)
    }

    /// Create a **new** single-file shared database at `path` and return the host handle
    /// (spec/design/api.md §2.1). An empty path is `22023`; a path that already exists is
    /// `58P02`. The page size (`0` → [`DEFAULT_PAGE_SIZE`](crate::executor::DEFAULT_PAGE_SIZE)) is
    /// locked into the file's meta. `opts.open` configures the returned handle exactly as
    /// [`open_with_options`](Database::open_with_options) would; `opts.open.read_only` is `22023`
    /// (a database cannot be created read-only), and `opts.open.credential` creates the file
    /// encrypted. Invalid options fail before anything is created.
    pub fn create<P: AsRef<Path>>(path: P, opts: CreateOptions) -> Result<Database> {
        let path = path.as_ref();
        if path.as_os_str().is_empty() {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "database path must not be empty",
            ));
        }
        let CreateOptions {
            page_size,
            kdf,
            open,
        } = opts;
        if open.read_only {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                "a database cannot be created read-only",
            ));
        }
        let page_size = create_page_size(page_size)?;
        // Locking support is a file check, after the option checks (api.md §2.1 check order).
        let locking = crate::coordinator::resolve_mode(open.locking)?;
        // The handle's environment (environment.md), shared into every minted session.
        let env = open.environment.clone();
        let mut coordinator = FileCoordinator::create(path, locking, open.file_lock_timeout_ms)?;
        let canonical = coordinator
            .as_ref()
            .map_or(path, FileCoordinator::path)
            .to_path_buf();
        let mut engine = Engine::create_via(
            &crate::filehost::OsFileHost,
            &canonical,
            DatabaseOptions {
                page_size,
                no_sync: open.skip_fsync,
            },
            open.credential
                .as_ref()
                .map(|credential| crate::file::Encryption {
                    credential,
                    kdf,
                    environment: &env,
                }),
            open.cache_bytes,
        )?;
        engine.set_environment(env.clone());
        if open.scratch_encryption == crate::file::ScratchEncryption::On {
            engine.spill = engine
                .spill
                .take()
                .map(|host| crate::file::seal_scratch(host, true, &env));
        }
        // `0` means the default budget, as for open (api.md §2.1).
        if open.work_mem != 0 {
            engine.session.work_mem = open.work_mem;
        }
        if coordinator.as_ref().is_some_and(FileCoordinator::serving) {
            // The creator took presence EX: it is the owner and serves, whatever its ownership
            // preference (README.md §6.1). The handle keeps the path claim through its roles.
            let coordinator = coordinator.take().expect("service creation coordinates");
            let db = Database::from_engine_coordinated(engine, None);
            db.0.storage
                .lock()
                .expect("storage lock not poisoned")
                .budget
                .limit = open.max_storage_bytes;
            // A creator that later yields reconnects as a page client with these settings (its
            // credential included).
            let open_opts = OpenOptions {
                locking: Locking::Auto,
                environment: env,
                ..open
            };
            return start_service_owner(db, &canonical, coordinator, open_opts, os_service_hosts());
        }
        let db = Database::from_engine_coordinated(engine, coordinator);
        {
            let mut storage = db.0.storage.lock().expect("storage lock not poisoned");
            storage.budget.limit = open.max_storage_bytes;
            storage.set_synchronous(
                open.synchronous == crate::file::Synchronous::Off,
                open.flush_interval_ms,
                &db.0.env,
            );
        }
        Ok(db)
    }

    /// Open an **existing** file-backed shared database at `path` with default open settings.
    pub fn open<P: AsRef<Path>>(path: P) -> Result<Database> {
        Database::open_with_options(path, OpenOptions::default())
    }

    /// Open an **existing** file-backed shared database at `path` with explicit open settings
    /// (the buffer-pool budget, read-only mode, work-mem). (The shared-core analogue of
    /// [`Engine::open_with_options`].)
    pub fn open_with_options<P: AsRef<Path>>(path: P, opts: OpenOptions) -> Result<Database> {
        let locking = crate::coordinator::resolve_mode(opts.locking)?;
        if locking == Locking::Auto {
            return open_service(path.as_ref(), opts);
        }
        let max_storage_bytes = opts.max_storage_bytes;
        let relaxed = opts.synchronous == crate::file::Synchronous::Off;
        let flush_interval_ms = opts.flush_interval_ms;
        let coordinator = FileCoordinator::open(path.as_ref(), locking, opts.file_lock_timeout_ms)?;
        let canonical = coordinator
            .as_ref()
            .map_or(path.as_ref(), FileCoordinator::path);
        let engine = Engine::open_with_options(
            canonical,
            OpenOptions {
                // Coordination is already established at the shared-core layer.
                locking: Locking::None,
                ..opts
            },
        )?;
        let db = Database::from_engine_coordinated(engine, coordinator);
        {
            let mut storage = db.0.storage.lock().expect("storage lock not poisoned");
            storage.budget.limit = max_storage_bytes;
            storage.set_synchronous(relaxed, flush_interval_ms, &db.0.env);
        }
        Ok(db)
    }

    /// The environment this handle was created or opened with (spec/design/environment.md): its
    /// loaded collations and time zones, host functions, and random and clock sources. Every session,
    /// attachment, and temp domain of this handle uses it.
    pub fn environment(&self) -> &crate::environment::Environment {
        &self.0.env
    }

    /// The committed version currently published (the monotonic commit counter, transactions.md
    /// §8). Advances by 1 on every `WriteHandle::commit`.
    pub fn version(&self) -> u64 {
        self.0.committed_version()
    }

    /// The oldest still-live snapshot version (transactions.md §8) — the Phase-6 reclamation
    /// watermark. With live readers it is the minimum version any of them pinned; with none it is
    /// the committed version (nothing older is reachable).
    pub fn oldest_live_txid(&self) -> u64 {
        let committed = self.version();
        let live = self.0.live.lock().expect("live lock not poisoned");
        live.oldest().map(|o| o.min(committed)).unwrap_or(committed)
    }

    /// Attach a database named `name` to this handle, reachable by the database qualifier `name.table`
    /// (spec/design/attached-databases.md §4). Attaching is a HOST-API act, never SQL — an untrusted,
    /// SQL-only session cannot attach anything (the pure-SQL safety spine, §4/§13). `source` is either
    /// [`AttachSource::memory`] (a fresh, empty in-memory database) or [`AttachSource::file`] (an existing
    /// single-file jed database on disk, Slice 2 — its committed state becomes the attachment's initial
    /// root, its own page size honored). `read_only` attaches it read-only: every write to it (DML or
    /// DDL) is `25006`, it never competes for the one-durable-writer slot (§5), and a file source is
    /// additionally opened `O_RDONLY`. The name is case-folded; it must not name a reserved database
    /// (`main` / `temp`) or one already attached (`42710`). Opening a file surfaces the same host/file
    /// codes as opening `main` (`58P01`/`58P02`/`XX001`/…). Publishing the new root is atomic under the
    /// writer gate.
    pub fn attach(&self, name: &str, source: AttachSource, read_only: bool) -> Result<()> {
        let lname = name.to_string();
        if lname.is_empty() {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                "attachment name must not be empty",
            ));
        }
        // Open a file source BEFORE taking the writer gate (an open may block on I/O and can fail): a
        // standalone engine over the file, whose committed snapshot + storage identity become the
        // attachment. If the name is taken, the built `Storage` drops here (closing the just-opened file).
        if !source.file && source.credential.is_some() {
            return Err(credential_without_file());
        }
        let locking = if source.file {
            crate::coordinator::resolve_mode(source.locking)?
        } else {
            Locking::None
        };
        // Under the page service the attachment is owner or page client of its file, elected as an
        // open is (page-service.md §5.5).
        #[cfg_attr(not(unix), allow(unused_mut))]
        let mut service: Option<(Arc<Shared>, std::path::PathBuf)> = None;
        #[cfg(unix)]
        if source.file && locking == Locking::Auto {
            let path = source.path.as_ref().expect("a file source carries a path");
            let (inner, real) = self
                .0
                .open_service_attachment(name, path, &source, read_only)?;
            // An encrypted attachment may not join a handle that spills to plaintext scratch files
            // (spec/design/encryption.md §6).
            let encrypted = inner
                .storage
                .lock()
                .expect("storage lock not poisoned")
                .paging
                .codec()
                .is_some();
            if encrypted && self.0.spills_plaintext() {
                let _ = Database(inner).close();
                return Err(EngineError::new(
                    SqlState::ObjectNotInPrerequisiteState,
                    "an encrypted database cannot be attached to a handle whose scratch files are not encrypted",
                ));
            }
            service = Some((inner, real));
        }
        let file_backing: Option<(Storage, Snapshot, Option<Arc<FileCoordinator>>)> = if source.file
            && service.is_none()
        {
            let path = source.path.as_ref().expect("a file source carries a path");
            let coordinator =
                FileCoordinator::open(path, locking, source.file_lock_timeout_ms)?.map(Arc::new);
            let canonical = coordinator
                .as_ref()
                .map_or(path.as_path(), |coordinator| coordinator.path());
            // Through main's file host (crate::filehost), so the simulated filesystem serves
            // attachments too.
            // A file attachment also follows the handle's synchronous setting (validated-cow.md §4).
            let (files, relaxed, inline_flush, deadline) = {
                let main = self.0.storage.lock().expect("storage lock not poisoned");
                (
                    main.files.clone(),
                    main.relaxed,
                    main.inline_flush,
                    main.deadline.settings(),
                )
            };
            let os = crate::filehost::OsFileHost;
            let host: &dyn crate::filehost::FileHost = match &files {
                Some(files) => files.as_ref(),
                None => &os,
            };
            let engine = Engine::open_via(
                host,
                canonical,
                OpenOptions {
                    read_only,
                    locking: Locking::None,
                    // An attachment uses its handle's environment (environment.md §3).
                    environment: self.0.env.clone(),
                    credential: source.credential.clone(),
                    ..OpenOptions::default()
                },
            )?;
            // An encrypted attachment may not join a handle that spills to plaintext scratch files
            // (spec/design/encryption.md §6).
            if engine.encrypted() && self.0.spills_plaintext() {
                return Err(EngineError::new(
                    SqlState::ObjectNotInPrerequisiteState,
                    "an encrypted database cannot be attached to a handle whose scratch files are not encrypted",
                ));
            }
            let paging = engine
                .paging
                .clone()
                .expect("an opened engine carries a paging context (B3)");
            let storage = Storage {
                page_size: engine.page_size,
                page_count: engine.page_count,
                free_pages: engine.free_pages.clone(),
                paging,
                read_only: engine.read_only,
                path: engine.path.clone(),
                spill: engine.spill.clone(),
                spilled: false,
                live_at_compaction: engine.live_at_compaction,
                free_gen_txid: engine.free_gen_txid,
                free_chain: engine.free_chain.clone(),
                incr: engine.incr.clone(),
                budget: StorageBudget {
                    limit: source.max_storage_bytes,
                    ..StorageBudget::default()
                },
                adopted_txid: None,
                live: engine.live,
                initial: Vec::new(),
                files,
                dir_synced: false,
                record_commits: false,
                last_commit: None,
                service_client: false,
                relaxed,
                flushing: None,
                inline_flush,
                floor_free: None,
                floor_base: 0,
                client_planning: None,
                service_pending: Vec::new(),
                service_reuse: None,
                deadline,
            };
            Some((storage, engine.committed, coordinator))
        } else {
            None
        };
        // Close a just-opened service attachment's inner handle when the attach fails.
        let release_service = |service: Option<(Arc<Shared>, std::path::PathBuf)>| {
            if let Some((inner, _)) = service {
                let _ = Database(inner).close();
            }
        };
        if let Err(error) = self.0.try_acquire_writer_local(format!(
            "cannot attach database \"{name}\" while a write transaction is open"
        )) {
            release_service(service);
            return Err(error);
        }
        let mut service = service;
        let result = (|| {
            {
                let atts = self
                    .0
                    .attachments
                    .lock()
                    .expect("attachments lock not poisoned");
                if lname == "main" || lname == "temp" || atts.contains_key(&lname) {
                    return Err(EngineError::new(
                        SqlState::DuplicateObject,
                        format!("database \"{name}\" already exists"),
                    ));
                }
            }
            // A file source becomes (its storage, its committed root); an in-memory source is a fresh,
            // empty snapshot whose NEW stores attach to its OWN paging (the temp seam — a snapshot's
            // `store_paging` is "the paging new stores bind to"). A service attachment's storage is
            // its inner handle's.
            let (storage, root, coordinator, svc, real_path) = match (service.take(), file_backing)
            {
                (Some((inner, real)), _) => {
                    let root = (*inner.pin()).clone();
                    (None, root, None, Some(inner), real)
                }
                (None, Some((st, committed, coordinator))) => (
                    Some(st),
                    committed,
                    coordinator,
                    None,
                    std::path::PathBuf::new(),
                ),
                (None, None) => {
                    let mut storage = Storage::new_temp(self.0.page_size());
                    storage.budget.limit = source.max_storage_bytes;
                    let mut empty = Snapshot::with_environment(self.0.env.clone());
                    empty.set_store_paging(storage.paging().clone());
                    (Some(storage), empty, None, None, std::path::PathBuf::new())
                }
            };
            let is_service = svc.is_some();
            let mode = if read_only {
                AttachMode::ReadOnly
            } else {
                AttachMode::ReadWrite
            };
            self.0
                .attachments
                .lock()
                .expect("attachments lock not poisoned")
                .insert(
                    lname.clone(),
                    Attachment {
                        name: lname.clone(),
                        mode,
                        storage,
                        coordinator,
                        svc,
                        real_path,
                    },
                );
            self.0.attachment_count.fetch_add(1, Ordering::Release);
            if is_service {
                self.0.service_attach_count.fetch_add(1, Ordering::Release);
            }
            // Read-modify-write the roots in place under the pin lock (the publish order: live,
            // then roots): a page client's adoption may replace main's committed root meanwhile,
            // since attach and detach hold no service gate.
            let _live = self.0.live.lock().expect("live lock not poisoned");
            let mut r = self.0.roots.write().expect("roots lock not poisoned");
            self.0.notifier.attached(&lname, root.txid);
            r.attached.insert(lname.clone(), Arc::new(root));
            Ok(())
        })();
        self.0.release_writer();
        release_service(service); // the name was taken
        result
    }

    /// Detach a previously attached database (spec/design/attached-databases.md §4/§8). A host-API act.
    /// It is `55006` (object_in_use) while any live transaction / cursor still pins a committed snapshot
    /// (the reader-liveness watermark, §5 — a reader pins the whole roots, so an open reader pins every
    /// attachment), and `42704` if no database of that name is attached (`main` / `temp` are not
    /// detachable). On success the attachment's root is dropped from the published roots and its storage
    /// released, under the writer gate.
    pub fn detach(&self, name: &str) -> Result<()> {
        let lname = name.to_string();
        self.0.try_acquire_writer_local(format!(
            "cannot detach database \"{name}\" while a write transaction is open"
        ))?;
        let mut removed: Option<Attachment> = None;
        let result = (|| {
            {
                let atts = self
                    .0
                    .attachments
                    .lock()
                    .expect("attachments lock not poisoned");
                if lname == "main" || lname == "temp" || !atts.contains_key(&lname) {
                    return Err(EngineError::new(
                        SqlState::UndefinedObject,
                        format!("database \"{name}\" is not attached"),
                    ));
                }
            }
            if self.0.has_live_readers() {
                return Err(EngineError::new(
                    SqlState::ObjectInUse,
                    format!("cannot detach database \"{name}\" while it is in use"),
                ));
            }
            removed = self
                .0
                .attachments
                .lock()
                .expect("attachments lock not poisoned")
                .remove(&lname);
            self.0.attachment_count.fetch_sub(1, Ordering::Release);
            if let Some(inner) = removed.as_ref().and_then(|att| att.svc.as_ref()) {
                self.0.service_attach_count.fetch_sub(1, Ordering::Release);
                // Keep the plan-cache epoch monotone: plan_epoch_now no longer sums this inner
                // handle's epoch.
                self.0.plan_epoch.fetch_add(
                    inner.plan_epoch.load(Ordering::Acquire) + 1,
                    Ordering::Release,
                );
            }
            // Read-modify-write the roots in place under the pin lock (the publish order: live,
            // then roots): a page client's adoption may replace main's committed root meanwhile,
            // since attach and detach hold no service gate.
            let _live = self.0.live.lock().expect("live lock not poisoned");
            let mut r = self.0.roots.write().expect("roots lock not poisoned");
            r.attached.remove(&lname);
            self.0.notifier.detached(&lname);
            Ok(())
        })();
        self.0.release_writer();
        let mut result = result;
        if let Some(inner) = removed.as_mut().and_then(|att| att.svc.take()) {
            // Close the inner handle: an owner flushes its pending relaxed commits (validated-cow.md
            // §4), drains its clients, and hands ownership on; a client closes its connection
            // (README.md §6.5).
            drop(removed);
            let closed = Database(inner).close();
            if result.is_ok() {
                result = closed;
            }
            return result;
        }
        // A detached file attachment's pending relaxed commits become durable before its file is
        // released (validated-cow.md §4); a failed flush is what detach reports.
        if let Some(storage) = removed.as_mut().and_then(|att| att.storage.as_mut()) {
            let flushed = storage.flush();
            if result.is_ok() {
                result = flushed;
            }
        }
        // Dropping a coordinator joins its probe thread; do that only after releasing the local writer
        // barrier because the probe may already be waiting to enter it.
        drop(removed);
        result
    }

    /// Open a **READ ONLY** session over a consistent snapshot (spec/design/session.md §2.4,
    /// transactions.md §10). Pins the committed root now and registers the version in the live set;
    /// the session serves reads from that snapshot for its life — lock-free, never blocked by and
    /// never blocking a writer — and `close`/`Drop` deregisters. A write through it is `25006`.
    /// (The old `SharedDb::read()` → `ReadHandle`.)
    pub fn read_session(&self) -> Session {
        self.read_session_with(SessionOptions::default())
    }

    /// Open a pinned [read session](Self::read_session) with the supplied options.
    pub fn read_session_with(&self, opts: SessionOptions) -> Session {
        self.session_with_access(opts, true)
    }

    /// Open a **READ WRITE** session with an eager open write block (spec/design/session.md §2.4 —
    /// the BEGIN READ WRITE eager-gate form, transactions.md §10). **Blocks** until no other writer
    /// is active (CLAUDE.md §3 — single writer), then captures the committed snapshot as a private
    /// working set. Statements run against the working set with full transaction semantics
    /// (read-your-writes, failed-block poisoning); `commit` publishes it, `rollback`/`close`/`Drop`
    /// discards it and releases the gate. (The old `SharedDb::write()` → `WriteHandle`.)
    pub fn write_session(&self) -> Session {
        self.write_session_with(SessionOptions::default())
    }

    /// Open an eager [write session](Self::write_session) with the supplied options.
    pub fn write_session_with(&self, opts: SessionOptions) -> Session {
        if self.0.read_only() {
            // A read-only file has no writer (api.md §2.1); a "write" session degrades to a pinned
            // read-only one — a write through it is `25006`, mirroring PostgreSQL hot standby.
            return self.read_session_with(opts);
        }
        let acquired = self.0.acquire_writer(opts.lock_timeout_ms).and_then(|()| {
            if opts.commit_durability != crate::CommitDurability::Local {
                return Ok(());
            }
            // A `local` commit a relaxed page client could not confirm is refused up front.
            self.0
                .check_local_commit()
                .inspect_err(|_| self.0.release_writer())
        });
        if let Err(error) = acquired {
            let mut session = self.read_session_with(opts);
            session.pending_error = Some(error);
            return session;
        }
        let (base, attached) = self.0.pin_roots();
        let base_version = base.txid;
        let mut engine = self.0.session_engine(&base, opts);
        engine.core = Some(self.0.clone()); // route to the attachment registry (§5)
        engine.attached_committed = self.0.writer_view(attached); // the attached roots together (§5)
        engine
            .begin_tx(Some(true))
            .expect("a fresh handle has no open transaction");
        Session {
            shared: self.0.clone(),
            engine,
            access: Access::ReadWrite,
            gate_held: true,
            commit_waits: Vec::new(),
            pinned: None,
            pin_gen: 0,
            pin_atts: attach::AttachPins::default(),
            role_gen: self.0.writer_gen(),
            base_version,
            pending_error: None,
            refresh_on_next_read: false,
            plan_epoch: self.0.plan_epoch_now(),
        }
    }

    /// Mint an **additional configured** session over this database (spec/design/session.md
    /// §2.1/§2.4), with its own envelope from `opts`. The session shares committed storage with every
    /// other session over this `Database`, and runs **autocommit** with the lazy gate: an autocommit
    /// read pins the latest committed for that one statement (no gate); an autocommit write takes the
    /// gate per statement, publishes, and releases it; `BEGIN`/`COMMIT`/`ROLLBACK` open and end an
    /// explicit block. (The old `Engine::session(opts)` swap → an independent owns-its-`Engine`
    /// session.)
    pub fn session(&self, opts: SessionOptions) -> Session {
        self.session_with_access(opts, self.0.read_only())
    }

    fn session_with_access(&self, opts: SessionOptions, read_only: bool) -> Session {
        // A read-only file-backed core mints read-only sessions (a write is `25006`); it pins the
        // committed version in the watermark ATOMICALLY like a read session (§8). A writable core mints
        // the autocommit lazy-gate session — no persistent pin (each autocommit read pins per statement).
        let (snap, attached, version, access, pinned, generation, pin_atts) = if read_only {
            let ((snap, attached, version, generation), pin_atts) = self.0.pin_latest_all();
            (
                snap,
                attached,
                version,
                Access::ReadOnly,
                Some(version),
                generation,
                pin_atts,
            )
        } else {
            let (snap, attached) = self.0.pin_roots();
            let version = snap.txid;
            (
                snap,
                attached,
                version,
                Access::ReadWrite,
                None,
                0,
                attach::AttachPins::default(),
            )
        };
        let mut engine = self.0.session_engine(&snap, opts);
        engine.core = Some(self.0.clone()); // route to the attachment registry (§5)
        engine.attached_committed = attached; // pin the attached roots together (§5)
        if pinned.is_some() {
            // The engine enforces read-only too, so `begin_tx` rejects an explicit `BEGIN READ WRITE`
            // (25006) and downgrades a plain `BEGIN` to a read-only block (the access check above only
            // catches direct writes).
            engine.read_only = true;
        }
        Session {
            shared: self.0.clone(),
            engine,
            access,
            gate_held: false,
            commit_waits: Vec::new(),
            pinned,
            pin_gen: generation,
            pin_atts,
            role_gen: generation,
            base_version: version,
            pending_error: None,
            refresh_on_next_read: access == Access::ReadOnly && self.0.has_shared_coordinator(),
            plan_epoch: self.0.plan_epoch_now(),
        }
    }
}

#[cfg(unix)]
use handoff::{open_service, start_service_owner};

#[cfg(unix)]
fn os_service_hosts() -> handoff::ServiceHosts {
    handoff::ServiceHosts::os()
}

#[cfg(not(unix))]
fn os_service_hosts() {}

/// Off Unix `Locking::Auto` resolves to a non-serving owner (page-service.md §14), so no handle
/// serves or becomes a page client.
#[cfg(not(unix))]
fn start_service_owner(
    _db: Database,
    _path: &Path,
    _coordinator: FileCoordinator,
    _opts: OpenOptions,
    _hosts: (),
) -> Result<Database> {
    unreachable!("the page service is Unix-only")
}

#[cfg(not(unix))]
fn open_service(_path: &Path, _opts: OpenOptions) -> Result<Database> {
    unreachable!("the page service is Unix-only")
}

/// The access mode a [`Session`] was minted with (spec/design/session.md §2.4/§5.1). Distinct from
/// the privilege envelope (§5.3): `ReadOnly` is the coarse snapshot read-only mode (a write is
/// `25006`), the analogue of the old `ReadHandle`.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Access {
    /// Pins a stable snapshot, never takes the writer gate; a write is `25006`.
    ReadOnly,
    /// May write; takes the gate per autocommit write or for an open block.
    ReadWrite,
}

/// The unified per-caller handle (spec/design/session.md §2.4): the §3 envelope + a private
/// [`Engine`] + an access mode. Independently usable; a read-only session runs concurrently with —
/// and never blocks — the one writer. `!Send` (the `Engine` holds `Rc`/`RefCell` state), so a
/// session is created and used on one thread; the `Send + Sync` [`Database`] is what crosses
/// threads and mints a session per thread.
pub struct Session {
    shared: Arc<Shared>,
    /// A private executor handle; `engine.session` is this session's envelope ([`SessionState`]).
    /// Owning its committed snapshot keeps structurally-shared pages alive even after a later commit.
    engine: Engine,
    access: Access,
    /// Whether this session currently holds the single-writer gate (an eager write session, an open
    /// writable block, or mid-autocommit-write).
    gate_held: bool,
    /// What the commit just published waits for once the writer gate is released: each changed
    /// database and the `txid` the commit gave it (a `commit_durability = local` session only).
    commit_waits: Vec<(String, u64)>,
    /// The live-registry version this session has registered (a read session, or an open READ ONLY
    /// block); `None` otherwise. Deregistered on `close`/end/`Drop`, advancing the watermark.
    pinned: Option<u64>,
    /// The committed version the current working set / pin is based on; the published version is
    /// `base_version + 1` (the monotonic commit counter, transactions.md §8).
    base_version: u64,
    /// Deferred host error for infallible eager-session constructors (notably `write_session`).
    pending_error: Option<EngineError>,
    /// A stable read session refreshes once, immediately before its first observable statement.
    refresh_on_next_read: bool,
    /// Last foreign-refresh epoch observed by this session's prepared-plan cache.
    plan_epoch: u64,
    /// The registry generation `pinned` was registered under; the page-service role generation
    /// the session's open transaction or pinned snapshot began under (README.md §6.5).
    pin_gen: u64,
    role_gen: u64,
    /// The pins on file attachments under the page service taken with `pinned`
    /// (shared_attach.rs), released after it.
    pin_atts: attach::AttachPins,
}

impl Session {
    #[cfg(test)]
    pub(crate) fn test_engine(&self) -> &Engine {
        &self.engine
    }

    /// Run a (possibly mutating) statement on this session, binding `$N` params (spec/design/api.md
    /// §5). Routes by the session's state (read-only / open block / autocommit) with the lazy-gate
    /// lifecycle (§2.4).
    pub fn execute(&mut self, sql: &str, params: &[Value]) -> Result<u64> {
        crate::api::drain_affected(self.query(sql, params)?)
    }

    /// Run a **query** on this session, returning a row cursor. A single-table no-blocking-operator
    /// read is served by a **lazy streaming** cursor (spec/design/streaming.md §4, S3); a blocking
    /// read (`ORDER BY`/`DISTINCT`/aggregate/window/join) by a **lazy buffered** cursor (S4) that
    /// buffers its input but yields the output one row at a time. The read is routed first (an
    /// autocommit read re-pins the latest committed, PG-faithful), then the lazy cursor runs over the
    /// pinned snapshot — bounded peak output memory, early-exit — and its snapshot version is
    /// registered in the reader-liveness watermark (streaming.md §5), released when the cursor is
    /// closed or dropped. A top-level set operation / pure-query `WITH` is served by a **lazy deferred**
    /// cursor (streaming.md §7) that defers the whole run to the first pull and yields the result one
    /// row at a time; a data-modifying `WITH` (a write) still falls back to the materialized `dispatch`
    /// path.
    pub fn query(&mut self, sql: &str, params: &[Value]) -> Result<Rows> {
        if let Some(error) = &self.pending_error {
            return Err(error.clone());
        }
        // A parse error (42601 / the 54000 input-size limit) is a statement error: inside an open
        // block it aborts the block like an execution error (transactions.md §6 — PostgreSQL aborts
        // on ANY error).
        let ast = self
            .engine
            .parse(sql)
            .map_err(|e| self.engine.poison_on_lane_err(e))?;
        self.query_ast(ast, params)
    }

    /// Route an already-parsed query AST through the session's lazy lanes — the autocommit re-pin,
    /// the streaming / buffered / deferred cursors, and the reader-liveness watermark pin — falling
    /// back to the materialized `dispatch` for a shape no lazy lane covers (a write, a data-modifying
    /// `WITH`). Shared by [`query`](Session::query) (parse-then-route) and
    /// [`query_prepared`](Session::query_prepared) (route the prepared AST), so a prepared query
    /// streams and pins its snapshot exactly like an ad-hoc one.
    fn query_ast(&mut self, ast: Statement, params: &[Value]) -> Result<Rows> {
        self.query_ast_cached(&ast, params, None, None)
    }

    /// [`query_ast`](Session::query_ast) with an optional prepared-statement plan cache: a scan-shaped
    /// SELECT plans once and, when `cache` is `Some`, reuses that plan across executes over unchanged
    /// estimator inputs (spec/design/api.md §2.4). Ad-hoc [`query`](Session::query) passes `None`.
    fn query_ast_cached(
        &mut self,
        ast: &Statement,
        params: &[Value],
        cache: Option<&PreparedCache>,
        insert_cache: Option<&RefCell<Option<CachedInsert>>>,
    ) -> Result<Rows> {
        let rows = self.query_ast_routed(ast, params, cache, insert_cache);
        // The statement's begin may have observed other processes' commits (change-notifications.md
        // §2.2), and an autocommit write queued its own.
        self.deliver_commit_events();
        rows
    }

    fn query_ast_routed(
        &mut self,
        ast: &Statement,
        params: &[Value],
        cache: Option<&PreparedCache>,
        insert_cache: Option<&RefCell<Option<CachedInsert>>>,
    ) -> Result<Rows> {
        if let Some(error) = &self.pending_error {
            return Err(error.clone());
        }
        if !matches!(ast, Statement::Rollback) {
            self.stale_role()?;
        }
        if self.access == Access::ReadOnly
            && !self.engine.in_transaction()
            && !self.engine.query_is_write(ast, cache)
        {
            self.refresh_initial_read()?;
        }
        // Route the read before building the streaming cursor: an autocommit (non-block, writable
        // access) read re-pins the latest committed so the snapshot is current (PG-faithful); a
        // read-only session uses its existing pin, and an open block uses its working set. The re-pin is
        // ATOMIC (load committed + register the watermark pin under one `live` lock, §8): the read's
        // version can then never be reclaimed in a load→register gap. The pin is PROVISIONAL — a cursor
        // adopts it (its drop deregisters), else it drops here (a materialized dispatch / an early return),
        // so a read that pins no long-lived cursor leaks nothing.
        let mut provisional: Option<Box<dyn std::any::Any>> = None;
        if self.access != Access::ReadOnly
            && !self.engine.in_transaction()
            && !self.engine.query_is_write(ast, cache)
        {
            // refresh_and_pin: an owner's adoption of client commits or a page client's begin_read
            // (and each service attachment's read begin), then the atomic load+register.
            let ((snap, attached, version, generation), atts) =
                self.shared.refresh_and_pin_all()?;
            self.base_version = version;
            self.engine.committed = (*snap).clone();
            self.engine.attached_committed = attached;
            // Main's pin, then the attachments' (released in that order).
            provisional = Some(Box::new((
                self.shared.reader_pin_for(version, generation),
                atts,
            )));
        }
        // After the refresh: a reload it adopted invalidates cached plans.
        let epoch = self.shared.plan_epoch_now();
        if epoch != self.plan_epoch {
            if let Some(cache) = cache {
                cache.scan.borrow_mut().take();
                cache.with.borrow_mut().take();
            }
            if let Some(cache) = insert_cache {
                cache.borrow_mut().take();
            }
            self.plan_epoch = epoch;
        }
        // A read served by a lazy lane never reaches the materialized `dispatch`, so enforce the
        // read-path admission gates (25P02 / 54P02 / 42501) here — after refreshing so privilege
        // resolution sees the snapshot the read will use. Reads only: transaction control must still
        // work in a failed block, and a write is gated inside dispatch on the fall-through below (the
        // safe-total-`query` contract, CLAUDE.md §13).
        if !ast.is_transaction_control()
            && !self.engine.query_is_write(ast, cache)
            && let Err(e) = self.engine.gate_read_lanes(ast)
        {
            return Err(self.engine.poison_on_lane_err(e));
        }
        // One plan-once scan lane serves streaming AND buffered; a prepared statement reuses its
        // cached plan (`cache`). Register the pinned snapshot version in the watermark (streaming.md
        // §5); the returned guard deregisters on cursor close/drop, advancing `oldest_live_txid`.
        match self.engine.try_scan_query(ast, params, cache) {
            Err(e) => return Err(self.engine.poison_on_lane_err(e)),
            Ok(Some(mut rows)) => {
                // Bundle the reader-liveness pin with an open-stream guard: the guard increments the
                // engine's open_streams so a session-local temp compaction defers while this cursor may
                // still fault its pinned temp tree (temp-tables.md §6); both release on close/drop. An
                // autocommit read transfers its already-registered provisional pin; a read-only session
                // registers a per-cursor pin on its already-mint-protected version.
                let pin = match provisional.take() {
                    Some(p) => p,
                    None => self.cursor_pin(),
                };
                let open_stream = self.engine.open_stream_guard();
                rows.attach_pin(Box::new((pin, open_stream)));
                // A drain-time fault inside an open block aborts it (the open-time lane errors are
                // poisoned at the returns above); a no-op for an autocommit read.
                self.engine.attach_block_poison(&mut rows);
                return Ok(rows);
            }
            Ok(None) => {}
        }
        match self.engine.try_deferred_query(ast, params, cache) {
            Err(e) => return Err(self.engine.poison_on_lane_err(e)),
            Ok(Some(mut rows)) => {
                // A lazy deferred set-op / WITH cursor (streaming.md §7) is a live reader too — pin its
                // snapshot version in the watermark, released on cursor close/drop (bundled with the
                // open-stream guard, as above).
                let pin = match provisional.take() {
                    Some(p) => p,
                    None => self.cursor_pin(),
                };
                let open_stream = self.engine.open_stream_guard();
                rows.attach_pin(Box::new((pin, open_stream)));
                self.engine.attach_block_poison(&mut rows);
                return Ok(rows);
            }
            Ok(None) => {}
        }
        // The dispatch fall-through handles transaction control (a nested BEGIN's 25001 must NOT
        // poison) and self-poisons on a regular statement error, so its nuanced poisoning is left
        // intact — only the lazy-lane reads above, which bypass it, are poisoned here.
        let outcome = self.dispatch(ast.clone(), params, insert_cache)?;
        let cost_ceiling = self.engine.session.finished_cost_guard(outcome.cost());
        Ok(Rows::from_outcome(
            outcome,
            self.engine.session.query_account(),
            cost_ceiling,
        ))
    }

    fn refresh_initial_read(&mut self) -> Result<()> {
        if !self.refresh_on_next_read {
            return Ok(());
        }
        // Pin the new version before releasing the old one: a page client's owner pin on the new
        // version is kept by this registration (spec/pageservice/README.md §6.3).
        let ((snap, attached, version, generation), atts) = self.shared.refresh_and_pin_all()?;
        if let Some(old) = self.pinned.take() {
            self.shared
                .live
                .lock()
                .expect("live lock not poisoned")
                .deregister_in(self.pin_gen, old);
            // The old attachment pins after main's.
            drop(std::mem::take(&mut self.pin_atts));
        }
        self.pin_atts = atts;
        self.base_version = version;
        self.engine.committed = (*snap).clone();
        self.engine.attached_committed = attached;
        self.pinned = Some(version);
        self.pin_gen = generation;
        self.role_gen = generation;
        self.refresh_on_next_read = false;
        Ok(())
    }

    /// Run a (possibly mutating) statement under a [`CancellationToken`] (spec/design/api.md §11.4):
    /// arm `cancel` on this session for the statement's duration so a flipped token (from any thread)
    /// aborts it with `57014 query_canceled` at the next execution checkpoint — not only at the
    /// boundary. The cheap boundary poll fires before any work; the in-statement meter checkpoint does the
    /// rest. The previous token (if a caller nested arming) is restored on return.
    pub fn execute_cancelable(
        &mut self,
        sql: &str,
        params: &[Value],
        cancel: &CancellationToken,
    ) -> Result<u64> {
        self.armed(cancel, |s| s.execute(sql, params))
    }

    /// Run a **query** under a [`CancellationToken`] (spec/design/api.md §11.4) — the query sibling of
    /// [`execute_cancelable`](Session::execute_cancelable).
    pub fn query_cancelable(
        &mut self,
        sql: &str,
        params: &[Value],
        cancel: &CancellationToken,
    ) -> Result<Rows> {
        self.armed(cancel, |s| s.query(sql, params))
    }

    /// Arm `cancel` on the session, run `f`, then restore the prior token. The `replace` ends the
    /// borrow of `session.cancel` before `f(self)` runs, so `f` reborrows the session freely; the
    /// restore runs on both the `Ok` and `Err` paths (a panic poisons the session regardless).
    fn armed<R>(
        &mut self,
        cancel: &CancellationToken,
        f: impl FnOnce(&mut Session) -> Result<R>,
    ) -> Result<R> {
        cancel.check()?;
        let prev = self.engine.session.cancel.replace(cancel.clone());
        let r = f(self);
        self.engine.session.cancel = prev;
        r
    }

    /// The lazy-gate dispatch (spec/design/session.md §2.4). A read-only session rejects writes
    /// (`25006`) and reads its pin; `BEGIN`/`COMMIT`/`ROLLBACK` open/end an explicit block (eager
    /// gate for a writable block); a statement inside an open block runs against the working set; an
    /// autocommit read pins the latest committed for that statement; an autocommit write takes the
    /// gate, publishes, and releases it.
    fn dispatch(
        &mut self,
        ast: Statement,
        params: &[Value],
        insert_cache: Option<&RefCell<Option<CachedInsert>>>,
    ) -> Result<Outcome> {
        if self.access == Access::ReadOnly {
            // Every read-only session sets `engine.read_only`, so the executor itself enforces it
            // (PostgreSQL hot-standby — api.md §2.1): an autocommit write / an in-block write / an
            // explicit `BEGIN READ WRITE` all fail `25006`, and an in-block write poisons the block
            // (`25P02` thereafter, §6). No gate / publish is needed for a read-only session.
            return self
                .engine
                .execute_stmt_params_cached(ast, params, insert_cache);
        }
        match &ast {
            Statement::Begin { writable } => return self.begin_block(*writable),
            Statement::Commit => return self.end_block(true),
            Statement::Rollback => return self.end_block(false),
            _ => {}
        }
        if self.engine.in_transaction() {
            // Inside an open block (an eager write session, or this session after BEGIN): run on the
            // working set. The gate is already held for a writable block.
            return self
                .engine
                .execute_stmt_params_cached(ast, params, insert_cache);
        }
        if !self.engine.stmt_is_write_with_views(&ast) {
            // Autocommit read: the snapshot was already pinned + committed set upstream (query_ast_cached's
            // atomic autocommit-read pin for a writable session; the mint pin for a read-only session), and
            // that pin is held across this synchronous materialize (transactions.md §8) — so the read's
            // version is visible to the reclamation watermark for the whole fault. Re-loading committed here
            // would both double-work and (on a read-only session) break snapshot stability.
            return self
                .engine
                .execute_stmt_params_cached(ast, params, insert_cache);
        }
        // Autocommit write — the lazy gate (§2.4): take it, capture the latest committed as the
        // working base, run, publish (persist + swap) at the next version on success, release. A
        // persist I/O failure surfaces as the statement's error and publishes nothing.
        self.shared
            .acquire_writer(self.engine.session.lock_timeout_ms())?;
        self.check_local_commit()?;
        self.gate_held = true;
        self.refresh_committed();
        let result = match self
            .engine
            .execute_stmt_params_cached(ast, params, insert_cache)
        {
            Ok(outcome) => self.publish().map(|()| outcome),
            Err(e) => Err(e),
        };
        self.shared.release_writer();
        self.gate_held = false;
        self.deliver_commit_events();
        self.commit_wait(result)
    }

    /// Open an explicit transaction block (spec/design/session.md §2.4). A writable block acquires
    /// the writer gate **eagerly** (the BEGIN READ WRITE form) and bases its working set on the
    /// latest committed; a READ ONLY block pins its snapshot and registers it in the watermark (like
    /// a read session) without the gate.
    fn begin_block(&mut self, writable: Option<bool>) -> Result<Outcome> {
        // A nested BEGIN (a block is already open) must NOT re-acquire the writer gate / re-pin — a
        // second `acquire_writer` on the gate this very session already holds would deadlock. Defer to
        // the executor, which rejects it `25001` against the open transaction (the single-handle Engine
        // path's behavior). transactions.md §4.2; the Go core carries the identical guard.
        if self.engine.in_transaction() {
            return self.engine.begin_tx(writable);
        }
        let rw = writable.unwrap_or(true);
        if rw {
            self.shared
                .acquire_writer(self.engine.session.lock_timeout_ms())?;
            self.check_local_commit()?;
            self.gate_held = true;
            self.role_gen = self.shared.writer_gen();
            self.refresh_committed();
        } else {
            // A READ ONLY block pins its snapshot atomically (load+register under one lock, §8), so the
            // version it reads can never be reclaimed in a load→register gap.
            let ((snap, attached, version, generation), atts) =
                self.shared.refresh_and_pin_all()?;
            self.base_version = version;
            self.engine.committed = (*snap).clone();
            self.engine.attached_committed = attached;
            self.pinned = Some(version);
            self.pin_atts = atts;
            self.pin_gen = generation;
            self.role_gen = generation;
        }
        match self.engine.begin_tx(writable) {
            Ok(outcome) => {
                self.deliver_commit_events();
                Ok(outcome)
            }
            Err(e) => {
                // begin_tx rejected (e.g. `BEGIN READ WRITE` on a read-only session → 25006): release
                // the writer gate this begin eagerly acquired so the session is not left holding it
                // (the rw=false branch acquires no gate and begin_tx does not error there).
                if self.gate_held {
                    self.shared.release_writer();
                    self.gate_held = false;
                }
                Err(e)
            }
        }
    }

    /// End the open block (spec/design/session.md §2.4). `commit`: a changed writable block publishes
    /// its working set at the next version; a failed/read-only block publishes nothing (a failed
    /// COMMIT is a ROLLBACK, PostgreSQL). Either way the gate is released and any pin deregistered.
    fn end_block(&mut self, commit: bool) -> Result<Outcome> {
        if commit
            && self.engine.in_transaction()
            && let Err(stale) = self.stale_role()
        {
            // The block began under a page-service role that has since changed: COMMIT fails and
            // ends it, publishing nothing (README.md §6.5).
            let _ = self.engine.rollback_tx();
            self.engine.staged_attachments.clear();
            self.finish_block();
            return Err(stale);
        }
        let result = if commit {
            let failed = self.engine.tx_failed();
            match self.engine.commit_tx() {
                // A clean writable block: persist + swap roots at the next version. A failed/read-only
                // block (or a commit_tx error) publishes nothing — a failed COMMIT is a ROLLBACK (PG).
                Ok(outcome) if !failed && self.gate_held => self.publish().map(|()| outcome),
                other => {
                    self.engine.staged_attachments.clear();
                    self.engine.commit_memo = None;
                    other
                }
            }
        } else {
            self.engine.rollback_tx()
        };
        self.finish_block();
        self.deliver_commit_events();
        self.commit_wait(result)
    }

    /// Release the writer gate (if held) and deregister the watermark pin (if registered) — the
    /// shared-core bookkeeping common to ending a block, closing, and `Drop`.
    fn finish_block(&mut self) {
        if self.gate_held {
            self.shared.release_writer();
            self.gate_held = false;
        }
        if let Some(v) = self.pinned.take() {
            // Reached from `Drop for Session`, so never panic on a poisoned lock (see `ReaderPin`).
            self.shared
                .live
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .deregister_in(self.pin_gen, v);
            drop(std::mem::take(&mut self.pin_atts)); // after main's pin
        }
    }

    /// A cursor's pins when it does not adopt an autocommit read's: the attachment pins
    /// ([`Shared::cursor_attach_pins`]), then one more pin on the session's base version. Dropped
    /// main first, then the attachments.
    fn cursor_pin(&self) -> Box<dyn std::any::Any> {
        let atts = self
            .shared
            .cursor_attach_pins(&self.pin_atts, self.gate_held);
        Box::new((self.shared.reader_pin(self.base_version), atts))
    }

    /// Fail a statement of a transaction (or a read-only session's pinned snapshot) that began
    /// under a page-service role the handle no longer has (README.md §6.5): `08006`.
    fn stale_role(&self) -> Result<()> {
        #[cfg(unix)]
        {
            if !self.shared.has_shared_coordinator() {
                return Ok(());
            }
            let open = self.engine.in_transaction()
                || (self.access == Access::ReadOnly
                    && self.pinned.is_some()
                    && !self.refresh_on_next_read);
            if !open {
                return Ok(());
            }
            if self.shared.handoff.get().is_some() {
                let stale = match self.shared.current_role() {
                    None => true,
                    Some(role) => {
                        self.role_gen != role.generation
                            || role.client.as_ref().is_some_and(|conn| conn.is_broken())
                    }
                };
                if stale {
                    return Err(handoff::stale_role());
                }
            }
            // A file attachment under the page service changes role on its own (shared_attach.rs).
            if self.gate_held {
                return self.shared.writer_stale();
            }
            if self.pinned.is_some() {
                return self.pin_atts.stale();
            }
        }
        Ok(())
    }

    /// Re-pin the latest committed root as this session's base (spec/design/session.md §2.4): the
    /// autocommit read/write path always works against the newest committed state.
    fn refresh_committed(&mut self) {
        let (snap, attached) = self.shared.pin_roots();
        self.base_version = snap.txid;
        self.engine.committed = (*snap).clone();
        // The latest attached roots together (§5), with the writer's service attachments.
        self.engine.attached_committed = self.shared.writer_view(attached);
        self.shared
            .observe_commits(snap.txid, &self.engine.attached_committed);
    }

    /// Publish the engine's committed root into the shared cell at the next version (the §3 commit
    /// window — a pointer swap, transactions.md §2). Called after a clean autocommit write or an
    /// explicit COMMIT of a writable block, under the writer gate.
    ///
    /// File-backed: the new file snapshot is **persisted durably first** ([`Shared::persist`]) and the
    /// root is swapped only on success, so a persist I/O failure leaves the shared committed state
    /// (and this session's version) unchanged and surfaces the error to the caller. In-memory persist
    /// is a no-op.
    fn publish(&mut self) -> Result<()> {
        // Taken first, so any failure below drops the staged attachment commits unadopted.
        let staged = std::mem::take(&mut self.engine.staged_attachments);
        // The committed transaction's compression memo lives until main's persist below has
        // encoded its leaves, and drops when this returns (crate::compress_memo).
        let _compress_memo = self.engine.commit_memo.take();
        // Only changed domains publish (transactions.md §2.1). Consume the changes the preceding commit
        // reported, so no later publish can reuse them; an unchanged commit writes nothing and keeps
        // main's version.
        let changes = std::mem::take(&mut self.engine.commit_changes);
        if !changes.main && !changes.attached {
            return Ok(());
        }
        self.shared.check_coordinator_pids()?;
        if !changes.main {
            // Attachment-only: main is unchanged, so its published root is reused as-is.
            self.queue_commit_events(changes.events, 0);
            self.shared
                .publish_attached(self.engine.attached_committed.clone());
            self.shared
                .adopt_attachments(staged, &self.engine.attached_committed);
            self.note_commit_wait(false, true);
            return Ok(());
        }
        let attached_changed = changes.attached;
        let mut snap = self.engine.committed.clone();
        snap.txid = self.base_version + 1; // main-domain version and reclamation watermark
        // Main's table set: a page client sends it with the commit, a serving owner to its watchers.
        let main_summary = changes
            .events
            .iter()
            .find(|e| e.database == "main")
            .cloned();
        self.shared
            .stage_commit_summary(snap.txid, main_summary.as_ref());
        // durable before publish (packs into the byte store, any host)
        self.shared
            .persist(&mut snap, self.engine.commit_stages_rows)?;
        #[cfg(test)]
        if let Some(hook) = AFTER_PERSIST_HOOK.lock().expect("hook lock").as_ref() {
            hook(); // the persist→publish window (test seam; §8 fallback-reader race point)
        }
        // The post-commit residency flip (bplus-reshape.md B4): the persist above assigned page ids
        // to every dirty node it wrote, so the committed tree can shed its leaf payloads — clean
        // leaves demote to `OnDisk` references faulted back through the pool on next touch. The
        // session's own committed base takes the same flipped shape, so a long-lived writer sheds
        // residency too (read-your-writes for the NEXT statement re-faults — one read path).
        snap.demote_clean_leaves();
        // Durable: queue the commit's events before its roots are visible (change-notifications.md
        // §4), so no begin observes this commit as another process's.
        self.queue_commit_events(changes.events, snap.txid);
        let role_gen = self.shared.writer_gen();
        let published = Arc::new(snap.clone());
        self.engine.committed = snap;
        self.base_version += 1;
        // The N-root commit (attached-databases.md §5): publish the new main root TOGETHER with the
        // current attached roots in one atomic swap. `commit_tx` already adopted each dirtied
        // attachment's working root into `engine.attached_committed` (and staged its pages into the
        // attachment's in-RAM store, adopted just below); an unchanged attachment carries its prior root
        // through. An empty map (nothing attached) is byte-for-byte the pre-attachment single-root
        // publish.
        if !self.shared.publish(
            published,
            self.engine.attached_committed.clone(),
            role_gen,
            main_summary.as_ref(),
        ) {
            // A lost acknowledgement resolved as committed under a new page-service role
            // (README.md §6.5): that role's committed state already holds the commit.
            let (committed, attached) = self.shared.pin_roots();
            self.base_version = committed.txid;
            self.engine.committed = (*committed).clone();
            self.engine.attached_committed = attached;
            self.note_commit_wait(true, attached_changed);
            return Ok(());
        }
        self.shared
            .adopt_attachments(staged, &self.engine.attached_committed);
        self.note_commit_wait(true, attached_changed);
        Ok(())
    }

    /// Record what a `commit_durability = local` commit waits for once it has released the writer
    /// gate (validated-cow.md §4.2): the `txid` it gave each database it changed. A transaction
    /// changes at most one file database, so naming every attachment costs one floor read each.
    fn note_commit_wait(&mut self, main: bool, attached: bool) {
        if self.engine.session.commit_durability() != crate::CommitDurability::Local {
            return;
        }
        if main {
            self.commit_waits
                .push(("main".to_string(), self.base_version));
        }
        if attached {
            for (name, snap) in &self.engine.attached_committed {
                if name != "temp" {
                    self.commit_waits.push((name.clone(), snap.txid));
                }
            }
        }
    }

    /// Refuse a write whose `local` commit could not learn when it is durable; the writer gate
    /// just taken is released.
    fn check_local_commit(&self) -> Result<()> {
        if self.engine.session.commit_durability() != crate::CommitDurability::Local {
            return Ok(());
        }
        if let Err(e) = self.shared.check_local_commit() {
            self.shared.release_writer();
            return Err(e);
        }
        Ok(())
    }

    /// After a commit released the writer gate: wait until it is durable, when the session asks
    /// for that (validated-cow.md §4.2). A failed barrier turns the commit's success into `58030`:
    /// the commit was published and may not have survived.
    fn commit_wait<T>(&mut self, result: Result<T>) -> Result<T> {
        let waits = std::mem::take(&mut self.commit_waits);
        let value = result?;
        for (database, txid) in waits {
            if let Err(e) = self.shared.wait_commit_floor(&database, txid) {
                return Err(EngineError::new(
                    e.state,
                    format!(
                        "the commit was published, but it may not be durable: {}",
                        e.message
                    ),
                ));
            }
        }
        Ok(value)
    }

    /// Queue a durable commit's events with their txids: main's is `main_txid`, an attachment's its
    /// new committed root's (change-notifications.md §4).
    fn queue_commit_events(&self, events: Vec<crate::notify::PendingEvent>, main_txid: u64) {
        if events.is_empty() {
            return;
        }
        let with_txids = events
            .into_iter()
            .map(|event| {
                let txid = if event.database == "main" {
                    main_txid
                } else {
                    self.engine
                        .attached_committed
                        .get(&event.database)
                        .map_or(0, |s| s.txid)
                };
                (event, txid)
            })
            .collect();
        self.shared.notifier.committed(with_txids);
    }

    /// Deliver queued commit events (change-notifications.md §2.3), unless this session holds the
    /// writer gate: a hook that writes would wait on it. They are delivered when the block ends.
    fn deliver_commit_events(&self) {
        if !self.gate_held {
            self.shared.notifier.deliver();
        }
    }

    /// Commit an open write block / write session (publish + release the gate, §2.4). With no open
    /// block this is a lenient no-op (PostgreSQL). The session stays usable (autocommit) afterward.
    pub fn commit(&mut self) -> Result<()> {
        if self.engine.in_transaction() {
            self.end_block(true)?;
        }
        Ok(())
    }

    /// Roll back an open write block / write session (discard the working set + release the gate,
    /// §2.4). With no open block this is a no-op success.
    pub fn rollback(&mut self) -> Result<()> {
        if self.engine.in_transaction() {
            self.end_block(false)?;
        }
        Ok(())
    }

    /// Close the session (spec/design/session.md §2.3): roll back any open block and deregister its
    /// snapshot pin (advancing the watermark). Idempotent; `Drop` does the same for an un-closed
    /// session.
    pub fn close(&mut self) {
        if self.engine.in_transaction() {
            let _ = self.end_block(false);
        } else {
            self.finish_block();
        }
        // Drop the session's reference. A streaming cursor can still own the original store.
        self.engine.session.bindings = Default::default();
    }

    /// Open an explicit transaction block on this session (spec/design/session.md §2.2 — the host-API
    /// spelling of SQL `BEGIN`). `writable` true is READ WRITE (eager gate, the BEGIN READ WRITE
    /// form); false is READ ONLY (pins + registers in the watermark, no gate). Statements then run on
    /// the session until `commit`/`rollback`. A nested `begin` (a block is already open) is `25001`.
    pub fn begin(&mut self, writable: bool) -> Result<()> {
        self.begin_block(Some(writable)).map(|_| ())
    }

    /// Run `f` in a READ ONLY transaction on this session (bbolt-style auto-commit/rollback, §2.2).
    pub fn view<R>(&mut self, f: impl FnOnce(&mut Transaction) -> Result<R>) -> Result<R> {
        self.with_block(Some(false), f)
    }

    /// Run `f` in a READ WRITE transaction on this session (bbolt-style auto-commit/rollback, §2.2):
    /// the block is opened (eager gate), `f` runs, and the session commits on success / rolls back on
    /// error — publishing through the shared core.
    pub fn update<R>(&mut self, f: impl FnOnce(&mut Transaction) -> Result<R>) -> Result<R> {
        self.with_block(Some(true), f)
    }

    fn with_block<R>(
        &mut self,
        writable: Option<bool>,
        f: impl FnOnce(&mut Transaction) -> Result<R>,
    ) -> Result<R> {
        self.begin_block(writable)?;
        // A scoped handle: this session ends the block (publishing through the shared core / releasing
        // the gate), so the handle's own commit/rollback — and SQL COMMIT/ROLLBACK through it — are
        // 2D000 (api.md §2.2): the closure's writes are never discarded by ending the block early.
        let r = {
            let mut tx = Transaction::borrow(&mut self.engine);
            f(&mut tx)
        };
        match r {
            Ok(_) if self.engine.tx_failed() => {
                // The closure swallowed a statement error: the block is failed, so "commit" would be
                // a silent ROLLBACK (transactions.md §6). A closure API reports that — its writes
                // are never discarded behind an Ok return.
                let _ = self.end_block(false);
                Err(EngineError::new(
                    SqlState::InFailedSqlTransaction,
                    "current transaction is aborted, commands ignored until end of transaction block",
                ))
            }
            Ok(v) => {
                self.end_block(true)?;
                Ok(v)
            }
            Err(e) => {
                let _ = self.end_block(false);
                Err(e)
            }
        }
    }

    /// Run a multi-statement `sql` **script** on this session (spec/design/session.md §4.2): split
    /// it, run each statement in order, discard result rows, and return the `O(1)` [`ScriptSummary`].
    /// When this session is `Idle` the whole run is one implicit transaction (all-or-nothing,
    /// published through the shared core); when it is `Open` the run joins that transaction. In-script
    /// transaction control is `0A000`.
    pub fn execute_script(&mut self, sql: &str) -> Result<ScriptSummary> {
        let owns_wrapper = !self.engine.in_transaction();
        if !owns_wrapper {
            self.stale_role()?;
        }
        if owns_wrapper {
            self.begin_block(Some(true))?;
        }
        match self.engine.run_script_body(sql) {
            Ok(summary) => {
                if owns_wrapper {
                    self.end_block(true)?;
                }
                Ok(summary)
            }
            Err(e) => {
                if owns_wrapper {
                    let _ = self.end_block(false);
                }
                Err(e)
            }
        }
    }

    /// The snapshot version this session is currently based on (a read session's pinned version, or
    /// the latest base for a writable session).
    pub fn version(&self) -> u64 {
        self.base_version
    }

    /// The canonical name of every table visible to this session, sorted ascending by exact
    /// name (CLAUDE.md §8). Unlike [`Database::table_names`], this sees the session's view — the open
    /// transaction's working set if any, else the session's pinned committed snapshot. (Temp tables
    /// are excluded, matching the persistent catalog listing.)
    ///
    /// Not the embedding API — SQL is the introspection surface (`SELECT name FROM jed_tables`,
    /// introspection.md). This is the `#[doc(hidden)]` `tooling` accessor the in-repo CLI / white-box
    /// tests reach for, the same seam as [`table`](Session::table).
    #[doc(hidden)]
    pub fn table_names(&self) -> Vec<String> {
        self.engine.table_names()
    }

    /// The definition of table `name` (exact name) as this session sees it — session-local
    /// temp → the session's main snapshot (temp-tables.md §3) — or `None`. The [`Table`]
    /// type is the doc-hidden `tooling` introspection seam, not the embedding API (see
    /// [`Database::table`]).
    pub fn table(&self, name: &str) -> Option<&Table> {
        self.engine.table(name)
    }

    /// The definition of composite type `name` (exact name) as this session sees it, or `None`.
    /// The [`CompositeType`] return is the doc-hidden `tooling` introspection seam (see
    /// [`Database::composite_type`]).
    pub fn composite_type(&self, name: &str) -> Option<&CompositeType> {
        self.engine.composite_type(name)
    }

    /// The definition of sequence `name` (exact name) as this session sees it — session-local
    /// temp, then main — or `None`. The doc-hidden `tooling` seam the CLI dump uses to recreate an
    /// identity column's sequence state (cli.md §3); SQL's `jed_sequences` is the introspection
    /// surface.
    #[doc(hidden)]
    pub fn sequence(&self, name: &str) -> Option<&crate::catalog::SequenceDef> {
        self.engine.sequence(name)
    }

    /// The main database's user-defined types, for the CLI dump (cli.md §3).
    #[doc(hidden)]
    pub fn user_types(&self) -> crate::tooling::UserTypes<'_> {
        let snap = self.engine.read_snap();
        crate::tooling::UserTypes {
            enums: snap
                .enum_types_sorted()
                .into_iter()
                .map(Arc::as_ref)
                .collect(),
            composites: snap.composite_types_sorted(),
            domains: snap.domains_sorted(),
        }
    }

    /// Every view of the main database this session sees, in dependency order — a view after every
    /// view it reads, ties in name byte order (spec/design/views.md §11, the CLI dump order). The
    /// [`ViewDef`](crate::tooling::ViewDef) return is the doc-hidden `tooling` introspection seam;
    /// SQL's `jed_views` is the introspection surface.
    #[doc(hidden)]
    pub fn views_in_dependency_order(&self) -> Vec<crate::catalog::ViewDef> {
        self.engine.views_in_dependency_order()
    }

    /// Every function, operator, aggregate and cast definition of the main database this session
    /// sees (builtin-registration.md D12): the functions, then the operators, the aggregates and the
    /// casts, each kind in catalog key order. Each is its recreating statement and the tables
    /// whose row types its signature uses. The CLI dump (cli.md §3) quotes type identifiers in a
    /// copy of each definition, leaving the catalog's introspection text untouched.
    #[doc(hidden)]
    pub fn function_definitions(&self) -> Vec<(String, Vec<String>)> {
        let snap = self.engine.read_snap();
        let mut out: Vec<(String, Vec<String>)> = Vec::new();
        let signature_type = |ty: &mut String, tables: &mut Vec<String>| {
            if ty.is_empty() {
                return;
            }
            // A declared type can shadow a table of the same name. Ask the signature resolver
            // which one this spelling actually names before deferring the definition.
            if snap.table(ty).is_some() && snap.func_type(ty).is_ok_and(|t| t.table.is_some()) {
                tables.push(ty.clone());
            }
            let array = ty.strip_suffix("[]");
            let base = array.unwrap_or(ty);
            let mut sql = if snap.type_name_taken(base) || snap.table(base).is_some() {
                crate::executor::quote_ident_text(base)
            } else {
                crate::parser::quote_identifier(base)
            };
            if array.is_some() {
                sql.push_str("[]");
            }
            *ty = sql;
        };
        for d in snap.functions_sorted() {
            let mut d = (**d).clone();
            let mut tables = Vec::new();
            for p in d.params.iter_mut().chain(d.columns.iter_mut().flatten()) {
                signature_type(&mut p.ty, &mut tables);
            }
            signature_type(&mut d.result, &mut tables);
            out.push((d.create_statement(), tables));
        }
        for d in snap.operators_sorted() {
            let mut d = (**d).clone();
            let mut tables = Vec::new();
            signature_type(&mut d.left, &mut tables);
            signature_type(&mut d.right, &mut tables);
            out.push((d.create_statement(), tables));
        }
        for d in snap.aggregates_sorted() {
            let mut d = (**d).clone();
            let mut tables = Vec::new();
            for ty in &mut d.args {
                signature_type(ty, &mut tables);
            }
            signature_type(&mut d.stype, &mut tables);
            signature_type(&mut d.mstype, &mut tables);
            out.push((d.create_statement(), tables));
        }
        for d in snap.casts_sorted() {
            let mut d = (**d).clone();
            let mut tables = Vec::new();
            signature_type(&mut d.source, &mut tables);
            signature_type(&mut d.target, &mut tables);
            out.push((d.create_statement(), tables));
        }
        out
    }

    /// White-box test helper (CLAUDE.md §10): all rows of table `name` in primary-key order as this
    /// session sees them (the working set if a block is open, else the pinned snapshot), every value
    /// materialized, or `None` if absent. Not the embedding API.
    pub(crate) fn rows_in_key_order(&self, name: &str) -> Option<Vec<Vec<Value>>> {
        self.engine.rows_in_key_order(name)
    }

    /// White-box test helper: serialize this session's committed view to a from-scratch on-disk image
    /// at `page_size` (CLAUDE.md §8 byte-level round-trip). Hosts use [`Database::to_image`]; this is
    /// the in-crate convenience for tests that build + serialize on one session handle.
    pub(crate) fn to_image(&self, page_size: u32, txid: u64) -> Result<Vec<u8>> {
        self.engine.to_image(page_size, txid)
    }

    /// The backing database's latest committed transaction id (the on-disk meta `txid`). Reads the
    /// shared committed cell (the file's state), not the session's pinned base. In-crate storage tests
    /// use this; hosts use [`Database::txid`].
    pub(crate) fn txid(&self) -> u64 {
        self.shared.committed_version()
    }

    /// The backing database's page payload size. In-crate storage tests; hosts use [`Database::page_size`].
    pub(crate) fn page_size(&self) -> u32 {
        self.shared.page_size()
    }

    /// The backing file's on-disk page high-water (`0` in-memory). Reads the shared storage state, so
    /// it reflects every committed write. In-crate storage tests; hosts use [`Database::page_count`].
    pub(crate) fn page_count(&self) -> u32 {
        self.shared.page_count()
    }

    /// The backing file path (`None` in-memory). In-crate storage tests; hosts use [`Database::path`].
    pub(crate) fn path(&self) -> Option<std::path::PathBuf> {
        self.shared.path()
    }

    /// Whether the backing database was opened read-only. In-crate storage/host tests; hosts use
    /// [`Database::read_only`].
    pub(crate) fn read_only(&self) -> bool {
        self.shared.read_only()
    }

    /// Set the per-database default collation for new `text` columns (collation.md §4). White-box
    /// config used by the collation tests; `2C000` for an unknown collation. The default is committed
    /// *snapshot* state (persisted as the `is_default` flag), so outside a block this **commits** —
    /// take the writer gate, re-pin the latest committed, set, publish — exactly like an autocommit
    /// write, so the change survives the next statement's re-pin and is visible to it.
    pub(crate) fn set_default_collation(&mut self, name: &str) -> Result<()> {
        if self.access == Access::ReadOnly {
            return Err(EngineError::new(
                SqlState::ReadOnlySqlTransaction,
                "cannot set the default collation on a read-only session",
            ));
        }
        if self.engine.in_transaction() {
            // Part of the open block; it publishes when the block commits.
            return self.engine.set_default_collation(name);
        }
        self.shared
            .acquire_writer(self.engine.session.lock_timeout_ms())?;
        self.check_local_commit()?;
        self.gate_held = true;
        self.refresh_committed();
        let result = match self.engine.set_default_collation(name) {
            Ok(()) => {
                // Published outside `commit_tx`: a catalog-only change stages no record version.
                self.engine.commit_stages_rows = false;
                self.publish()
            }
            Err(e) => Err(e),
        };
        self.shared.release_writer();
        self.gate_held = false;
        self.deliver_commit_events();
        self.commit_wait(result)
    }

    /// The session's current default collation name.
    pub(crate) fn default_collation(&self) -> String {
        self.engine.default_collation()
    }

    /// The collations available to this session (built-ins + any host-loaded set).
    pub(crate) fn collations(&self) -> Vec<CollationInfo> {
        self.engine.collations()
    }

    /// The host-loaded collations currently in effect (collation.md §9).
    pub(crate) fn loaded_collations(&self) -> Vec<CollationInfo> {
        self.engine.loaded_collations()
    }

    /// The transaction status (`Idle`/`Open`/`Failed`, spec/design/session.md §2.2).
    pub fn status(&self) -> TxStatus {
        self.engine.session.status()
    }

    /// Whether an explicit transaction block is open on this session.
    pub fn in_transaction(&self) -> bool {
        self.engine.in_transaction()
    }

    // --- The relocated envelope (spec/design/session.md §3): each setter/getter delegates to the
    // private engine's `SessionState`. ---

    /// Set the execution-cost ceiling (§5.2); `<= 0` ⇒ unlimited.
    pub fn set_max_cost(&mut self, limit: i64) {
        self.engine.session.set_max_cost(limit);
    }
    /// The current execution-cost ceiling.
    pub fn max_cost(&self) -> i64 {
        self.engine.session.max_cost()
    }
    /// Set the per-session cumulative cost budget (§5.4); `<= 0` ⇒ unlimited.
    pub fn set_lifetime_max_cost(&mut self, limit: i64) {
        self.engine.session.set_lifetime_max_cost(limit);
    }
    /// The current per-session cumulative cost budget (`0` ⇒ unlimited).
    pub fn lifetime_max_cost(&self) -> i64 {
        self.engine.session.lifetime_max_cost()
    }
    /// The session's running cumulative execution cost so far (§5.4).
    pub fn lifetime_cost(&self) -> i64 {
        self.engine.session.lifetime_cost()
    }
    /// Set the maximum input SQL length in bytes; `0` ⇒ unlimited.
    pub fn set_max_sql_length(&mut self, bytes: usize) {
        self.engine.session.set_max_sql_length(bytes);
    }
    /// The current input-SQL byte limit.
    pub fn max_sql_length(&self) -> usize {
        self.engine.session.max_sql_length()
    }

    pub fn set_lock_timeout_ms(&mut self, milliseconds: u64) {
        self.engine.session.set_lock_timeout_ms(milliseconds);
    }

    pub fn lock_timeout_ms(&self) -> u64 {
        self.engine.session.lock_timeout_ms()
    }

    /// Set whether this session's commits wait until they are durable in their own file
    /// (spec/design/api.md §2.11). With [`CommitDurability::Local`] a commit under
    /// `synchronous = off` is published, releases the writer gate, and returns once a barrier it
    /// shares with the other waiting commits covers it.
    ///
    /// [`CommitDurability::Local`]: crate::CommitDurability::Local
    pub fn set_commit_durability(&mut self, durability: crate::CommitDurability) {
        self.engine.session.set_commit_durability(durability);
    }

    /// Whether this session's commits wait until they are durable.
    pub fn commit_durability(&self) -> crate::CommitDurability {
        self.engine.session.commit_durability()
    }
    /// Set the work-memory budget in bytes; `0` ⇒ unlimited.
    /// Cumulative scalar allocation budget per statement; non-positive restores the default.
    pub fn set_max_scalar_bytes(&mut self, bytes: i64) {
        self.engine.session.set_max_scalar_bytes(bytes);
    }
    pub fn max_scalar_bytes(&self) -> i64 {
        self.engine.session.max_scalar_bytes()
    }
    /// Live query-memory budget per statement (spec/design/memory.md §2); non-positive restores the
    /// default, unlimited. Over-budget fails `54P05`.
    pub fn set_max_query_memory_bytes(&mut self, bytes: i64) {
        self.engine.session.set_max_query_memory_bytes(bytes);
    }
    pub fn max_query_memory_bytes(&self) -> i64 {
        self.engine.session.max_query_memory_bytes()
    }
    pub fn set_work_mem(&mut self, bytes: usize) {
        self.engine.session.set_work_mem(bytes);
    }
    /// The current work-memory budget.
    pub fn work_mem(&self) -> usize {
        self.engine.session.work_mem()
    }
    /// Replace the default table-privilege set — the `GRANT … ON ALL TABLES` default (§5.3).
    pub fn set_default_privileges(&mut self, privs: PrivilegeSet) {
        self.engine.session.set_default_privileges(privs);
    }
    /// Grant `privs` on a specific object (table or function), beyond the default (§5.3).
    pub fn grant(&mut self, privs: PrivilegeSet, object: &str) {
        self.engine.session.grant(privs, object);
    }
    /// Revoke `privs` from a specific object (revoke wins over grant and the default, §5.3).
    pub fn revoke(&mut self, privs: PrivilegeSet, object: &str) {
        self.engine.session.revoke(privs, object);
    }
    /// Read-only access to the authorization envelope (§5.3).
    pub fn privileges(&self) -> &Privileges {
        self.engine.session.privileges()
    }
    /// Set whether DDL is permitted on this session (§5.3); a denied schema change is `42501`.
    pub fn set_allow_ddl(&mut self, allow: bool) {
        self.engine.session.set_allow_ddl(allow);
    }
    /// Whether DDL is permitted on this session.
    pub fn allow_ddl(&self) -> bool {
        self.engine.session.allow_ddl()
    }
    /// Set the session **time zone** (§6.2); an unrecognized zone is `22023`.
    pub fn set_time_zone(&mut self, zone: &str) -> Result<()> {
        self.engine.session.set_time_zone(zone)
    }
    /// Render `v` as PostgreSQL shows a result column (spec/design/timezones.md §9.5): exactly
    /// [`Value::render`], except every `timestamptz` — at any depth inside an array, composite, or
    /// range — renders in this session's **current** time zone (`2024-01-15 07:00:00-05`). Host-side
    /// and unmetered. `22008` only for a finite instant within an offset of jed's `i64` extremes,
    /// outside PostgreSQL's range. [`Value::render`] stays the zone-free (UTC) canonical form.
    pub fn render(&self, v: &Value) -> Result<String> {
        v.render_in(&self.engine.session.time_zone)
    }
    /// The environment this session runs in — its database handle's (spec/design/environment.md).
    pub fn environment(&self) -> &crate::environment::Environment {
        &self.engine.session.env
    }
    /// Reset the authorization envelope to fully permissive — every table privilege, no per-object
    /// delta, DDL (incl. temp DDL) allowed (§5.3).
    pub fn reset_privileges(&mut self) {
        self.engine.reset_privileges();
    }
    /// Set whether session-local temporary-table DDL is permitted (temp-tables.md §5); a denied
    /// temp DDL is `42501`.
    pub fn set_allow_temp_ddl(&mut self, allow: bool) {
        self.engine.session.set_allow_temp_ddl(allow);
    }
    /// Set whether `CREATE FUNCTION` may bind a host kernel (one registered with
    /// [`EnvironmentBuilder::register_kernel`](crate::EnvironmentBuilder::register_kernel)) on this
    /// session; while it is false such a definition fails with SQLSTATE `42501`. A definition
    /// binding one of jed's own kernels needs only `allow_ddl`.
    pub fn set_allow_host_kernels(&mut self, allow: bool) {
        self.engine.session.set_allow_host_kernels(allow);
    }
    /// Whether `CREATE FUNCTION` may bind a host kernel on this session. It defaults to
    /// [`SessionOptions::allow_ddl`](crate::SessionOptions)'s value.
    pub fn allow_host_kernels(&self) -> bool {
        self.engine.session.allow_host_kernels()
    }
    /// Set the per-session temporary-table resident budget in bytes; `0` ⇒ never spill
    /// (temp-tables.md §6).
    pub fn set_temp_buffers(&mut self, bytes: usize) {
        self.engine.session.set_temp_buffers(bytes);
    }
    /// Set the per-session temporary-table storage ceiling in bytes; `0` ⇒ unlimited
    /// (temp-tables.md §7). An over-ceiling temp write aborts `54P03`.
    pub fn set_max_temp_storage_bytes(&mut self, bytes: usize) {
        self.engine.session.set_max_temp_storage_bytes(bytes);
    }
    /// Run the COLLATION UPGRADE migration on the live database (collation.md §12) — re-pin every
    /// catalog collation to the loaded version + rebuild its collated index keys, clearing a version
    /// skew. Returns the number of re-pinned collations. The privileged host op behind the version-skew
    /// read-safety guard.
    ///
    /// This rebuilds persisted index keys, so it is a **WRITE**: it must publish to the shared core
    /// (like an autocommit write, §2.4), or the next autocommit read's `refresh_committed` would re-pin
    /// the pre-upgrade snapshot and the rebuilt index would never become visible (no pushdown). Inside
    /// an open block it mutates the working set and the block's commit publishes.
    pub fn upgrade_collations(&mut self) -> Result<usize> {
        if self.engine.in_transaction() {
            return self.engine.upgrade_collations();
        }
        self.shared
            .acquire_writer(self.engine.session.lock_timeout_ms())?;
        self.check_local_commit()?;
        self.gate_held = true;
        self.refresh_committed();
        let result = match self.engine.upgrade_collations() {
            // Nothing was skewed ⇒ no state change, so there is no new version to publish (mirrors
            // the executor, which only swaps in the rebuilt snapshot when `n > 0`).
            Ok(n) if n > 0 => {
                // Published outside `commit_tx`: the rebuilt index entries are staged writes
                // (memory.md §7, §8.3), no longer pending once published.
                self.engine.commit_stages_rows = self.engine.committed.staged_bytes() != 0;
                self.engine.committed.clear_staged();
                self.publish().map(|()| n)
            }
            other => other,
        };
        self.shared.release_writer();
        self.gate_held = false;
        self.deliver_commit_events();
        self.commit_wait(result)
    }
    /// Parse `sql` once into a reusable [`PreparedStatement`] (spec/design/api.md §2.4); run it with
    /// [`execute_prepared`](Session::execute_prepared) / [`query_prepared`](Session::query_prepared).
    /// Parse errors (`42601`, …) and the `54000` input-size limit surface here.
    pub fn prepare(&self, sql: &str) -> Result<PreparedStatement> {
        self.engine.prepare(sql)
    }

    /// Prepare a read SELECT with strict physical choices for its root query.
    /// Pass [`ExecutionStats::plan_choices`](crate::ExecutionStats::plan_choices)
    /// unchanged to replay a capture, or edit it to test a different plan.
    /// Availability is checked against the executing snapshot and bindings.
    pub fn prepare_with_plan(
        &self,
        sql: &str,
        request: &[impl AsRef<str>],
    ) -> Result<PreparedStatement> {
        self.prepare(sql)?
            .with_plan(request)
            .map_err(|e| self.engine.poison_on_lane_err(e))
    }

    /// Run a [`PreparedStatement`] on this session, binding `$N` params — the prepared analogue of
    /// [`execute`](Session::execute), dispatched through the session's lazy-gate lifecycle (§2.4).
    pub fn execute_prepared(&mut self, stmt: &PreparedStatement, params: &[Value]) -> Result<u64> {
        crate::api::drain_affected(self.query_prepared(stmt, params)?)
    }
    /// Run a prepared **query** on this session, returning a row cursor. The prepared AST routes
    /// through the same lazy lanes as the ad-hoc [`query`](Session::query) (spec/design/streaming.md
    /// §3/§4/§7) — the plan-once scan lane / deferred, with the snapshot pinned in the reader-liveness
    /// watermark — so a prepared query streams identically to a one-shot one, but reuses its cached
    /// plan across executes (spec/design/api.md §2.4).
    pub fn query_prepared(&mut self, stmt: &PreparedStatement, params: &[Value]) -> Result<Rows> {
        self.query_ast_cached(
            stmt.ast(),
            params,
            Some(stmt.cache()),
            Some(stmt.insert_cache()),
        )
    }
}

impl Drop for Session {
    fn drop(&mut self) {
        // An un-ended write session / open block discards its working set (committed untouched) and
        // releases the gate; a still-registered read pin deregisters (advancing the watermark). After
        // an explicit commit/rollback/close these are already cleared, so this is then a no-op.
        self.finish_block();
    }
}

/// The deterministic-simulation runner's view of the live process (spec/design/simulation-testing.md
/// §8.3, the live checker): the published committed snapshot, the page high-water, the in-memory
/// free list the next commit allocates from, and the shared paging context. Read-only.
#[cfg(feature = "sim")]
pub(crate) struct SimLiveState {
    pub(crate) committed: Arc<Snapshot>,
    pub(crate) page_count: u32,
    pub(crate) free_pages: Vec<u32>,
    pub(crate) paging: Arc<crate::paging::SharedPaging>,
}

#[cfg(feature = "sim")]
impl Session {
    /// The version of attachment `name` this session reads (its pinned or base root), or 0.
    pub(crate) fn sim_attached_version(&self, name: &str) -> u64 {
        self.engine
            .attached_committed
            .get(name)
            .map_or(0, |snap| snap.txid)
    }
}

#[cfg(feature = "sim")]
impl Session {
    /// Check the session's temp domain after its commit (simulation-testing.md §8.3): a
    /// never-reopened store lists every page it orphans, so each body page below its high-water is
    /// reachable from the committed temp root or on its free list, and none is both.
    pub(crate) fn sim_check_temp(&self) -> std::result::Result<(), String> {
        match &self.engine.temp_storage {
            Some(temp) => temp.incr_check_memory(&self.engine.session.temp_committed),
            None => Ok(()),
        }
    }
}

#[cfg(feature = "sim")]
impl Database {
    pub(crate) fn sim_live_state(&self) -> SimLiveState {
        let committed = self
            .0
            .roots
            .read()
            .expect("roots lock not poisoned")
            .committed
            .clone();
        let st = self.0.storage.lock().expect("storage lock not poisoned");
        SimLiveState {
            committed,
            page_count: st.page_count,
            free_pages: st.free_pages.clone(),
            paging: st.paging.clone(),
        }
    }

    /// The page-service connection of a page-client handle (S8), `None` for an owner or a handle
    /// outside the page service.
    #[cfg(unix)]
    pub(crate) fn sim_page_client(&self) -> Option<Arc<crate::pageservice::client::PsConnection>> {
        self.0.page_client()
    }

    /// Whether this handle is the page-service owner (S8).
    #[cfg(unix)]
    pub(crate) fn sim_is_owner(&self) -> bool {
        self.0.service_owner().is_some()
    }

    /// As the page-service owner, revoke every client write transaction held through it (the
    /// simulator's `revoke` step). False when this handle is not the owner.
    #[cfg(unix)]
    pub(crate) fn sim_revoke_clients(&self) -> bool {
        match self.0.service_owner() {
            Some(owner) => {
                owner.sim_revoke_all();
                true
            }
            None => false,
        }
    }

    /// As the page-service owner, arm a revocation of the next page-client commit on this thread,
    /// once it has planned (the simulator's `revoke commit` step). False when this handle is not the
    /// owner.
    #[cfg(unix)]
    pub(crate) fn sim_arm_commit_revoke(&self) -> bool {
        let Some(owner) = self.0.service_owner() else {
            return false;
        };
        let fired = std::cell::Cell::new(false);
        CLIENT_COMMIT_PLANNED_HOOK.with(|hook| {
            *hook.borrow_mut() = Some(Box::new(move || {
                if !fired.replace(true) {
                    owner.sim_revoke_all();
                }
            }));
        });
        true
    }

    /// Disarm a `revoke commit` that never fired (the end of a simulated trace).
    #[cfg(unix)]
    pub(crate) fn sim_disarm_commit_revoke() {
        CLIENT_COMMIT_PLANNED_HOOK.with(|hook| *hook.borrow_mut() = None);
    }

    /// As a page client, empty the main domain's buffer pool, so the next page read reaches the
    /// owner (the simulator's `revoke` step).
    #[cfg(unix)]
    pub(crate) fn sim_invalidate_client_pool(&self) {
        if let Some(role) = self.0.current_role()
            && role.client.is_some()
            && let Some(paging) = role.paging.as_ref()
        {
            paging.invalidate_all();
        }
    }

    /// Open the database at `path` under the page service over the simulator's hosts (S8): the
    /// election, then the owner or page-client role it wins.
    #[cfg(unix)]
    pub(crate) fn sim_open_service(
        host: Arc<dyn crate::coordinator::LockHost>,
        files: Arc<dyn crate::filehost::FileHost>,
        spill: Arc<dyn crate::spillhost::SpillHost>,
        path: &Path,
        opts: OpenOptions,
    ) -> Result<Database> {
        handoff::open_service_with(
            handoff::ServiceHosts {
                host,
                files: Some(files),
                spill: Some(spill),
                background: false,
            },
            path,
            opts,
            true,
        )
    }

    /// Route MAIN's file operations (compaction, the first commit's directory barrier, opening a
    /// file attachment) through the simulator's filesystem instead of the OS.
    pub(crate) fn sim_set_files(&self, files: Arc<dyn crate::filehost::FileHost>) {
        self.0
            .storage
            .lock()
            .expect("storage lock not poisoned")
            .files = Some(files);
    }

    /// Set main's synchronous = off (`relaxed`), its time-based flush interval, and whether its cap
    /// flush runs on the committing thread (with no idle flusher), so every flush lands in the step
    /// that caused it. File attachments inherit all three.
    pub(crate) fn sim_set_relaxed(
        &self,
        relaxed: bool,
        inline_flush: bool,
        flush_interval_ms: u64,
    ) {
        let mut st = self.0.storage.lock().expect("storage lock not poisoned");
        st.set_synchronous(relaxed, flush_interval_ms, &self.0.env);
        st.inline_flush = inline_flush;
    }

    /// Run main's cap flush on the committing thread (a page-service process opened with its
    /// synchronous setting from the options). File attachments inherit it.
    pub(crate) fn sim_set_inline_flush(&self) {
        self.0
            .storage
            .lock()
            .expect("storage lock not poisoned")
            .inline_flush = true;
    }

    /// Whether the process holds a relaxed batch pending on database `name` (the simulator's
    /// trailing-truncation check, validated-cow.md §4).
    #[cfg(feature = "sim")]
    pub(crate) fn sim_engine_pending(&self, name: &str) -> bool {
        if name == "main" {
            return self
                .0
                .storage
                .lock()
                .expect("storage lock not poisoned")
                .engine_pending();
        }
        self.0
            .attachments
            .lock()
            .expect("attachments lock not poisoned")
            .get_mut(name)
            .is_some_and(|a| a.with_storage(|st| st.engine_pending()))
    }

    /// Whether database `name` (`main` or an attachment) holds no relaxed commit pending a flush
    /// ([`Storage::engine_flushed`]); `false` if there is no such database.
    pub(crate) fn sim_engine_flushed(&self, name: &str) -> bool {
        if name == "main" {
            return self
                .0
                .storage
                .lock()
                .expect("storage lock not poisoned")
                .engine_flushed();
        }
        self.0
            .attachments
            .lock()
            .expect("attachments lock not poisoned")
            .get_mut(name)
            .is_some_and(|a| a.with_storage(|st| st.engine_flushed()))
    }

    /// The committed version of attachment `name` this handle has adopted (a service attachment's
    /// inner handle's), or `None` if it is not attached.
    pub(crate) fn sim_attached_version(&self, name: &str) -> Option<u64> {
        if !self.sim_has_attachment(name) {
            return None;
        }
        self.0.attached_root(name).map(|snap| snap.txid)
    }

    /// Whether attachment `name` is attached to this handle.
    pub(crate) fn sim_has_attachment(&self, name: &str) -> bool {
        self.0
            .attachments
            .lock()
            .expect("attachments lock not poisoned")
            .contains_key(name)
    }

    /// The handle whose page-service role serves database `name`: this one for main, an attachment's
    /// inner handle (README.md §6.6), or `None` when `name` is not attached under the service.
    pub(crate) fn sim_service_db(&self, name: &str) -> Option<Database> {
        if name == "main" {
            return Some(self.clone());
        }
        self.0
            .attachments
            .lock()
            .expect("attachments lock not poisoned")
            .get(name)
            .and_then(|att| att.svc.clone())
            .map(Database)
    }

    /// Database `name`'s page high-water and in-memory free-list length — the allocator state its
    /// next commit draws from (`main` or an attachment) — and where the free list's trailing run below
    /// the high-water starts (the high-water when its top page is not free; format.md *Trailing
    /// truncation*); `None` if there is no such database.
    /// Database `name`'s first body page and the unlisted dead pages its incremental-reclamation
    /// state carries in (incremental-reclaim.md §5, the simulator's growth oracle); `(2, 0)` when
    /// there is no such database.
    #[cfg(feature = "sim")]
    pub(crate) fn sim_incr_state(&self, name: &str) -> (u32, i64) {
        self.0
            .with_storage(name, |st| {
                let tolerated = st.incr.as_ref().map_or(0, |incr| incr.tolerated);
                Ok((st.paging.cap().first_body(), tolerated))
            })
            .unwrap_or((2, 0))
    }

    pub(crate) fn sim_allocator(&self, name: &str) -> Option<(u32, u32, u32)> {
        let of = |st: &Storage| {
            let (_, trail) = crate::format::trailing_run(&st.free_pages, st.page_count);
            (st.page_count, st.free_pages.len() as u32, trail)
        };
        if name == "main" {
            let st = self.0.storage.lock().expect("storage lock not poisoned");
            return Some(of(&st));
        }
        let mut atts = self
            .0
            .attachments
            .lock()
            .expect("attachments lock not poisoned");
        atts.get_mut(name).map(|a| a.with_storage(|st| of(st)))
    }
}

impl Database {
    // --- Bare convenience methods (CLAUDE.md §2 / spec/design/session.md §2.4): each mints a FRESH
    // autocommit session, runs the statement, and drops it. Committed data persists through the
    // shared core; session-local state (an open block, session bindings, `currval`, session-local
    // temp tables) does NOT carry to the next call — for durable connection state mint an explicit
    // [`session`](Database::session) / [`read_session`](Database::read_session) /
    // [`write_session`](Database::write_session). ---

    /// Run a (possibly mutating) statement, binding `$N` params, on a fresh autocommit session,
    /// returning the affected-row count (exec-side sugar over the total `query` seam).
    pub fn execute(&self, sql: &str, params: &[Value]) -> Result<u64> {
        self.session(SessionOptions::default()).execute(sql, params)
    }

    /// Run a query on a fresh autocommit session, returning a row cursor.
    pub fn query(&self, sql: &str, params: &[Value]) -> Result<Rows> {
        self.session(SessionOptions::default()).query(sql, params)
    }

    /// Run a statement on a fresh autocommit session under a [`CancellationToken`] (spec/design/api.md
    /// §11.4): a flipped token (from any thread) aborts it `57014` at the next execution checkpoint.
    pub fn execute_cancelable(
        &self,
        sql: &str,
        params: &[Value],
        cancel: &CancellationToken,
    ) -> Result<u64> {
        self.session(SessionOptions::default())
            .execute_cancelable(sql, params, cancel)
    }

    /// Run a query on a fresh autocommit session under a [`CancellationToken`] (spec/design/api.md
    /// §11.4) — the query sibling of [`execute_cancelable`](Database::execute_cancelable).
    pub fn query_cancelable(
        &self,
        sql: &str,
        params: &[Value],
        cancel: &CancellationToken,
    ) -> Result<Rows> {
        self.session(SessionOptions::default())
            .query_cancelable(sql, params, cancel)
    }

    /// Run a multi-statement script on a fresh autocommit session (spec/design/session.md §4.2): the
    /// whole run is one implicit transaction (all-or-nothing).
    pub fn execute_script(&self, sql: &str) -> Result<ScriptSummary> {
        self.session(SessionOptions::default()).execute_script(sql)
    }

    /// Run `f` in a READ ONLY transaction on a fresh session (scoped, panic-safe sugar, §2.2).
    pub fn view<R>(&self, f: impl FnOnce(&mut Transaction) -> Result<R>) -> Result<R> {
        self.session(SessionOptions::default()).view(f)
    }

    /// Run `f` in a READ WRITE transaction on a fresh session (scoped, panic-safe sugar, §2.2): the
    /// closure's statements commit together, or roll back together on error/panic.
    pub fn update<R>(&self, f: impl FnOnce(&mut Transaction) -> Result<R>) -> Result<R> {
        self.session(SessionOptions::default()).update(f)
    }

    /// Run the COLLATION UPGRADE migration on the live database (collation.md §12), returning the
    /// number of re-pinned collations. Mints a fresh write session for the migration.
    pub fn upgrade_collations(&self) -> Result<usize> {
        self.session(SessionOptions::default()).upgrade_collations()
    }

    /// Parse `sql` once into a reusable [`PreparedStatement`] (spec/design/api.md §2.4); run it with
    /// [`execute_prepared`](Database::execute_prepared) / [`query_prepared`](Database::query_prepared).
    /// The statement owns only the parsed AST, so it outlives the session used to parse it.
    pub fn prepare(&self, sql: &str) -> Result<PreparedStatement> {
        self.session(SessionOptions::default()).prepare(sql)
    }

    /// Run a [`PreparedStatement`] on a fresh autocommit session, binding `$N` params (the prepared
    /// analogue of [`execute`](Database::execute)).
    pub fn execute_prepared(&self, stmt: &PreparedStatement, params: &[Value]) -> Result<u64> {
        self.session(SessionOptions::default())
            .execute_prepared(stmt, params)
    }

    /// Run a prepared **query** on a fresh autocommit session, returning a row cursor.
    pub fn query_prepared(&self, stmt: &PreparedStatement, params: &[Value]) -> Result<Rows> {
        self.session(SessionOptions::default())
            .query_prepared(stmt, params)
    }

    /// Release this handle (spec/design/api.md §2.3). The bare convenience methods autocommit, so
    /// there is never uncommitted work to discard; a session's open write transaction is the
    /// session's to end (session.md §2.3), so `close` never waits for the writer gate — it would
    /// deadlock against a block open on this very thread — and fails `55006` while one is held,
    /// without ending the block. The refusal still consumes this handle (Rust ownership): the
    /// session's own clone of the shared core keeps the file open until its block ends, and a host
    /// that wants to retry closes a clone. Another clone of the shared core may still be live, so the
    /// backing file is released when the last handle drops. Idempotent.
    ///
    /// Under the page service, closing ends the handle's role for every clone: a serving owner drains
    /// its clients for its shutdown grace and releases ownership; a client closes its connection
    /// (spec/pageservice/README.md §6.5).
    pub fn close(self) -> Result<()> {
        if !self.0.try_acquire_local_writer() {
            return Err(EngineError::new(
                SqlState::ObjectInUse,
                "cannot close the database while a write transaction is open",
            ));
        }
        self.0.release_local_writer();
        #[cfg(unix)]
        self.0.end_service(true);
        // Each file attachment under the page service ends its own role too (README.md §6.6).
        #[cfg(unix)]
        for inner in self.0.service_inners() {
            inner.end_service(true);
        }
        // A relaxed domain's pending commits become durable before the handle is released
        // (validated-cow.md §4); a failed flush is what close reports.
        self.0.flush_all()
    }
}

#[cfg(test)]
mod create_options_tests {
    use super::*;

    fn tmp(name: &str) -> std::path::PathBuf {
        let path = std::env::temp_dir().join(format!("jed-{}-{name}", std::process::id()));
        let _ = std::fs::remove_file(&path);
        path
    }

    fn capacity(db: &Database) -> usize {
        db.0.storage
            .lock()
            .expect("storage lock not poisoned")
            .paging
            .capacity()
    }

    /// `cache_bytes: 0` is the default budget, never a one-leaf cache (api.md §2.1), on create
    /// and open alike — the options-0-is-default rule `work_mem` follows.
    #[test]
    fn cache_bytes_zero_selects_the_default() {
        let path = tmp("cache_zero.jed");
        let open = OpenOptions {
            cache_bytes: 0,
            skip_fsync: true,
            locking: Locking::None,
            ..OpenOptions::default()
        };
        let db = Database::create(
            &path,
            CreateOptions {
                open: open.clone(),
                ..CreateOptions::default()
            },
        )
        .unwrap();
        assert_eq!(capacity(&db), crate::paging::DEFAULT_CACHE_BYTES);
        drop(db);
        let db = Database::open_with_options(&path, open).unwrap();
        assert_eq!(capacity(&db), crate::paging::DEFAULT_CACHE_BYTES);
        drop(db);
        let _ = std::fs::remove_file(&path);
    }

    /// A file create configures its handle from `open` exactly as an open does
    /// (spec/design/api.md §2.1): the cache budget and `work_mem` reach the created handle.
    #[test]
    fn create_honours_open_cache_bytes_and_work_mem() {
        for locking in [Locking::None, Locking::Auto] {
            let path = tmp(&format!("create_cache_{locking:?}.jed"));
            let open = OpenOptions {
                cache_bytes: 4 * 1024,
                work_mem: 1 << 20,
                skip_fsync: true,
                locking,
                ..OpenOptions::default()
            };
            let db = Database::create(
                &path,
                CreateOptions {
                    page_size: 1024,
                    open: open.clone(),
                    ..CreateOptions::default()
                },
            )
            .unwrap();
            assert_eq!(capacity(&db), 4 * 1024, "{locking:?}");
            let created_work_mem = db.session(SessionOptions::default()).work_mem();
            assert_eq!(created_work_mem, 1 << 20, "{locking:?}");
            db.close().unwrap();

            // The same settings on an open give the same handle.
            let reopened = Database::open_with_options(&path, open).unwrap();
            assert_eq!(capacity(&reopened), 4 * 1024, "{locking:?}");
            let opened_work_mem = reopened.session(SessionOptions::default()).work_mem();
            assert_eq!(created_work_mem, opened_work_mem, "{locking:?}");
            reopened.close().unwrap();

            // The default budget when unset.
            let _ = std::fs::remove_file(&path);
            let db = Database::create(
                &path,
                CreateOptions {
                    open: OpenOptions {
                        skip_fsync: true,
                        locking,
                        ..OpenOptions::default()
                    },
                    ..CreateOptions::default()
                },
            )
            .unwrap();
            assert_eq!(capacity(&db), crate::paging::DEFAULT_CACHE_BYTES);
            db.close().unwrap();
            let _ = std::fs::remove_file(&path);
        }
    }
}

#[cfg(test)]
mod compress_memo_tests {
    use super::*;

    /// A shared core persists main in its publish, after `commit_tx`: the committing transaction's
    /// compression memo lives until then and no longer (crate::compress_memo).
    #[test]
    fn the_publish_drops_the_committed_transactions_memo() {
        let large = "INSERT INTO t SELECT g, repeat(CAST(g AS text) || 'ab', 50000) \
                     FROM generate_series(1, 3) g";
        let db = Database::create_memory(MemoryOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default());
        s.execute("CREATE TABLE t (id bigint PRIMARY KEY, body text)", &[])
            .unwrap();
        s.execute("BEGIN", &[]).unwrap();
        s.execute(large, &[]).unwrap();
        let tx = s.engine.session.tx.as_ref().unwrap();
        // Downgraded at once: the test must not hold the memo itself.
        let lent = Arc::downgrade(
            &tx.working
                .store("t")
                .compress_memo()
                .expect("a lent handle"),
        );
        s.execute("COMMIT", &[]).unwrap();
        assert!(lent.upgrade().is_none(), "the publish drops the memo");
        assert!(s.engine.commit_memo.is_none());
        s.execute(
            "INSERT INTO t SELECT g, repeat('cd', 90000) FROM generate_series(4, 5) g",
            &[],
        )
        .unwrap();
        assert!(
            s.engine.commit_memo.is_none(),
            "an autocommit publish drops it too"
        );
        assert!(s.engine.committed.store("t").compress_memo().is_none());
    }
}

#[cfg(test)]
mod cancel_internal_tests {
    use super::*;
    use crate::cancel::CancellationToken;

    /// White-box mid-execution proof (spec/design/api.md §11.4): arm the cancel poll DIRECTLY on the
    /// running session (bypassing the cancelable wrappers' boundary `check`), run a multi-row scan, and
    /// assert the abort comes from the meter checkpoint (`57014`) — NOT the boundary. A 57014 here can only
    /// come from the executor consulting `session.cancel` mid-statement, so this pins that the cancel
    /// poll threads through `new_meter` into the running statement. Then clear it and confirm the same
    /// query completes (the poll is the only difference). This reaches the private session state the
    /// public `tests/cancellation.rs` cannot.
    ///
    /// Since S4 (streaming.md §6) `query()` returns a LAZY cursor — a bare scan buffers its input on the
    /// first pull — so building the cursor no longer runs the scan; the meter checkpoint trips during the
    /// drain and the `57014` surfaces via `Rows::error()`, not at `query()` time. (This is the very
    /// surface-during-iteration contract S4 adds; the cancel-threads-through-the-meter proof is unchanged.)
    #[test]
    fn cancel_mid_scan_aborts_via_meter() {
        let mut db = Database::create_memory(MemoryOptions::default()).unwrap();
        db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
            .unwrap();
        for i in 1..=20 {
            db.query_outcome(&format!("INSERT INTO t VALUES ({i})"), &[])
                .unwrap();
        }

        let mut session = db.session(SessionOptions::default());
        // An always-cancel poll set straight on the session: the boundary `check` in the cancelable
        // wrappers is bypassed, so the only 57014 path left is the meter's `guard` during the scan.
        let token = CancellationToken::new();
        token.cancel();
        session.engine.session.cancel = Some(token);
        // Building the lazy cursor is fine; the meter checkpoint aborts during the drain (streaming.md §6).
        let mut rows = session.query("SELECT id FROM t", &[]).unwrap();
        let err = rows
            .by_ref()
            .find_map(|r| r.err())
            .expect("the meter checkpoint must abort the running scan");
        assert_eq!(
            err.code(),
            "57014",
            "the abort came from the meter checkpoint"
        );

        // Cleared: the same query completes and returns every row (the poll was the only difference).
        session.engine.session.cancel = None;
        let rows = session.query("SELECT id FROM t", &[]).unwrap();
        assert_eq!(rows.map(|r| r.unwrap()).count(), 20);
    }
}

#[cfg(test)]
mod temp_reclaim_internal_tests {
    //! Within-session reclamation of never-reopened stores (spec/design/incremental-reclaim.md §10) +
    //! session-local temp through a MemoryBlockStore — spec/design/temp-tables.md §6,
    //! spec/design/bplus-reshape.md. These per-core tests reach the private storage internals the
    //! corpus cannot express: the invariant (every body page is live or listed free, so the high-water
    //! stays at the live pages plus one commit's), the watermark gate (a pinned reader holds back the
    //! generations listed after its version), the compact temp footprint, and the zero-file-write
    //! invariant. The SQL-visible temp behavior (rows, errors, 54P03) is the
    //! corpus's job (resource/temp_budget.test); these assert the storage internals. Mirrors the Go
    //! reclaim_compaction_test.go / temp_blockstore_test.go and the TS reclaim_compaction/temp_blockstore
    //! tests.

    use super::*;
    use crate::file::DatabaseOptions;

    fn rows(sess: &mut Session, sql: &str) -> Vec<Vec<Value>> {
        match sess.query_outcome(sql, &[]).unwrap() {
            Outcome::Query { rows, .. } => rows,
            other => panic!("expected a query, got {other:?}"),
        }
    }

    fn text0(rows: &[Vec<Value>]) -> &str {
        match &rows[0][0] {
            Value::Text(s) => s,
            v => panic!("expected a text value, got {v:?}"),
        }
    }

    /// The page accounting of the main in-memory domain: the high-water, the first body page, the
    /// live count, the free list's length, the number of unmerged generations, and how many pages
    /// the newest of them lists (what the last commit orphaned).
    struct Pages {
        count: u32,
        first_body: u32,
        live: u32,
        free: usize,
        gens: usize,
        last_listed: usize,
    }

    fn pages(db: &Database) -> Pages {
        let st = db.0.storage.lock().unwrap();
        Pages {
            count: st.page_count,
            first_body: st.paging.cap().first_body(),
            live: st.live.live,
            free: st.free_pages.len(),
            gens: st.incr.as_ref().map_or(0, |incr| incr.gens.len()),
            last_listed: st
                .incr
                .as_ref()
                .and_then(|incr| incr.gens.last())
                .map_or(0, |g| g.pages.len()),
        }
    }

    /// The invariant of an in-memory store (incremental-reclaim.md §10.4): every body page below
    /// the high-water is live or on the free list, by the counts and then against a reachability
    /// walk of the committed root (the check `JED_INCR_VERIFY=on` runs after every commit).
    fn assert_every_page_listed(db: &Database, when: &str) {
        let p = pages(db);
        assert_eq!(
            i64::from(p.count) - i64::from(p.first_body) - i64::from(p.live) - p.free as i64,
            0,
            "{when}: {} pages, {} live, {} free",
            p.count,
            p.live,
            p.free
        );
        let committed = db.0.pin();
        let checked = db.0.storage.lock().unwrap().incr_check_memory(&committed);
        checked.unwrap();
    }

    /// A multi-level table in an in-memory database at page 256.
    fn churn_table() -> Database {
        let db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        let mut sess = db.session(SessionOptions::default());
        sess.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, pad text)", &[])
            .unwrap();
        sess.query_outcome(
            "INSERT INTO t SELECT g, 'pad-pad-pad-pad-pad-pad-pad-pad' || g::text FROM generate_series(1, 1000) g",
            &[],
        )
        .unwrap();
        db
    }

    /// Single-row churn on an in-memory database (each update an autocommit copy-on-write commit that
    /// orphans its root→leaf path and the rewritten catalog path) leaves the store at its live pages
    /// plus about one commit's path, where the periodic rebuild let it climb to twice its live pages
    /// (incremental-reclaim.md §10.5). No commit walks the database. Mirrors the Go
    /// TestWithinSessionCompactionBoundsInMemoryChurn and
    /// TestReclaimTriggerInMemoryCommitsDoNotWalkEveryTime.
    #[test]
    fn in_memory_churn_stays_at_live_pages_plus_one_commit() {
        const ROUNDS: usize = 400;
        let db = churn_table();
        let mut sess = db.session(SessionOptions::default());
        let walks = crate::format::RECLAIM_WALKS.with(|w| w.get());
        // The widest path a commit replaced: each rewrites one root→leaf path of `t` and of the
        // catalog tree, and orphans the same number of pages.
        let mut widest = 0;
        for k in 0..ROUNDS {
            sess.query_outcome(&format!("UPDATE t SET pad = 'r{k}' WHERE id = 500"), &[])
                .unwrap();
            assert_every_page_listed(&db, &format!("round {k}"));
            // With no reader, every commit's orphans merge before the next plan: one generation.
            let after = pages(&db);
            assert!(
                after.gens <= 1,
                "round {k}: {} generations unmerged",
                after.gens
            );
            widest = widest.max(after.last_listed);
        }
        let walked = crate::format::RECLAIM_WALKS.with(|w| w.get()) - walks;
        assert_eq!(
            walked, 0,
            "{walked} of {ROUNDS} steady commits walked the database"
        );
        let p = pages(&db);
        let slack = p.count - p.first_body - p.live;
        assert!(
            widest > 0 && slack as usize <= 2 * widest,
            "the high-water holds {slack} pages over the {} live ones; a commit replaces at most {widest}",
            p.live
        );
        assert!(
            u64::from(p.count) * 4 < u64::from(p.live) * 5,
            "{} pages for {} live ones: the store is not near its live size",
            p.count,
            p.live
        );
        assert_eq!(
            db.storage_bytes("main").unwrap(),
            i64::from(p.count) * 256,
            "storage_bytes is the high-water"
        );

        // The churned value and every row survive the reuse (a reused page was dead, never a live one).
        let got = rows(&mut sess, "SELECT pad FROM t WHERE id = 500");
        assert_eq!(got.len(), 1);
        assert_eq!(text0(&got), format!("r{}", ROUNDS - 1));
        assert_eq!(rows(&mut sess, "SELECT id FROM t").len(), 1000);
    }

    /// A pinned read session holds back only the generations listed after its version
    /// (incremental-reclaim.md §10.5): the first commit after the pin still reuses the pages listed up
    /// to that version, later commits extend the high-water while their orphans wait in unmerged
    /// generations, and once the reader closes the next commit merges them all and the store stops
    /// growing. The in-memory counterpart of `incr_reclaim_reader_holds_only_newer_generations`.
    #[test]
    fn in_memory_reader_holds_back_only_newer_generations() {
        const ROUNDS: usize = 200;
        let db = churn_table();
        let mut sess = db.session(SessionOptions::default());
        let update = |sess: &mut Session, k: usize| {
            sess.query_outcome(&format!("UPDATE t SET pad = 'p{k}' WHERE id = 500"), &[])
                .unwrap();
        };
        for k in 0..50 {
            update(&mut sess, k);
        }
        let steady = pages(&db);

        // Pin the committed version. Its own generation (the pages the last commit orphaned) is dead
        // at that version, so the next commit merges and reuses it: the high-water does not move.
        let mut reader = db.read_session();
        let pinned = rows(&mut reader, "SELECT pad FROM t WHERE id = 500");
        update(&mut sess, 50);
        let first = pages(&db);
        assert_eq!(
            first.count, steady.count,
            "the first commit after the pin did not reuse the pages listed before it"
        );
        assert_eq!(
            first.gens, 1,
            "the first commit after the pin lists one generation"
        );

        // Every later generation is newer than the reader, so none merges and each commit extends.
        for k in 51..50 + ROUNDS {
            update(&mut sess, k);
            assert_every_page_listed(&db, &format!("round {k} under the pin"));
        }
        let held = pages(&db);
        assert_eq!(
            held.gens, ROUNDS,
            "a pinned reader should hold back every generation listed after its version"
        );
        assert!(
            (held.count - steady.count) as usize >= ROUNDS,
            "with a reader pinned the high-water should grow by a path per commit: {} then {}",
            steady.count,
            held.count
        );
        assert_eq!(
            rows(&mut reader, "SELECT pad FROM t WHERE id = 500"),
            pinned,
            "the pinned reader's snapshot changed"
        );

        // Close the reader: the next commit merges every generation and reuses its pages.
        drop(reader);
        for k in 0..ROUNDS {
            update(&mut sess, 1000 + k);
            let p = pages(&db);
            assert!(
                p.gens <= 1,
                "{} generations unmerged with no reader",
                p.gens
            );
            assert_every_page_listed(&db, &format!("round {k} after the reader closed"));
        }
        let after = pages(&db);
        assert_eq!(
            after.count, held.count,
            "after the reader closed the store should reuse the held pages, not grow"
        );
        assert_eq!(rows(&mut sess, "SELECT id FROM t").len(), 1000);
    }

    /// A store loaded from an image of raw file bytes starts as that file opened
    /// (incremental-reclaim.md §10.4): the image's persisted free list is the base list, and the
    /// first commit also lists the image's free-list chain and manifest-overflow pages, which no
    /// in-memory commit writes again. Dead pages no list holds (here taken off the list by hand, as a
    /// page client's commit leaves them in a file) are found once by the file's leak trigger; no
    /// later commit rebuilds.
    #[test]
    fn loaded_image_lists_its_chain_and_rebuilds_its_leaks() {
        let path =
            std::env::temp_dir().join(format!("jed_loaded_image_{}.jed", std::process::id()));
        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
        let file = Database::create(
            &path,
            CreateOptions {
                page_size: 256,
                open: OpenOptions {
                    skip_fsync: true,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .unwrap();
        let exec = |db: &Database, sql: &str| {
            db.session(SessionOptions::default())
                .query_outcome(sql, &[])
                .unwrap_or_else(|e| panic!("{sql}: {}", e.message));
        };
        exec(&file, "CREATE TABLE t (id i32 PRIMARY KEY, pad text)");
        exec(
            &file,
            "INSERT INTO t SELECT g, 'pad-pad-pad-pad-pad-pad-pad-pad' || g::text FROM generate_series(1, 1000) g",
        );
        // A free list long enough for a chain, then a commit wide enough for manifest-overflow pages.
        exec(&file, "DELETE FROM t WHERE id > 600");
        exec(&file, "UPDATE t SET pad = pad || 'x'");
        file.close().unwrap();
        let raw = std::fs::read(&path).unwrap();
        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));

        let db = Database::deserialize(&raw, crate::file::DeserializeOptions::default()).unwrap();
        let (dependencies, base) = {
            let st = db.0.storage.lock().unwrap();
            let incr = st.incr.as_ref().expect("a loaded image has its state");
            assert!(
                !st.free_chain.is_empty() && !incr.manifest.is_empty(),
                "the image has {} free-list chain pages and {} manifest-overflow pages: the test needs both",
                st.free_chain.len(),
                incr.manifest.len()
            );
            assert_eq!(st.incr_leaked(), 0, "the file was written with no leak");
            let mut pages = st.free_chain.clone();
            pages.extend_from_slice(&incr.manifest);
            (pages, st.free_pages.clone())
        };
        assert!(!base.is_empty(), "the image's free list is the base list");

        let walks = crate::format::RECLAIM_WALKS.with(|w| w.get());
        exec(&db, "UPDATE t SET pad = 'first' WHERE id = 300");
        {
            let st = db.0.storage.lock().unwrap();
            let free: HashSet<u32> = st.free_pages.iter().copied().collect();
            for page in &dependencies {
                assert!(
                    free.contains(page),
                    "the first commit did not list the image's chain or manifest page {page}"
                );
            }
            assert!(
                st.free_chain.is_empty(),
                "an in-memory commit wrote a chain"
            );
        }
        assert_every_page_listed(&db, "the first commit of a loaded image");

        // Take pages off the base list: dead, and on no list.
        const LEAKED: usize = 40;
        {
            let mut st = db.0.storage.lock().unwrap();
            let listed = st.incr.as_ref().unwrap().newer().unwrap_or_default();
            let mut taken = 0;
            st.free_pages.retain(|p| {
                let take = taken < LEAKED && !listed.contains(p);
                taken += usize::from(take);
                !take
            });
            assert_eq!(taken, LEAKED, "the base list is too short for the test");
            st.incr.as_mut().unwrap().tolerated = LEAKED as i64;
            assert!(st.incr_due(), "{LEAKED} unlisted pages should be due");
        }
        exec(&db, "UPDATE t SET pad = 'second' WHERE id = 300");
        assert_every_page_listed(&db, "the commit that found the leak");
        assert_eq!(
            crate::format::RECLAIM_WALKS.with(|w| w.get()) - walks,
            1,
            "the leak trigger should rebuild exactly once"
        );
        for k in 0..50 {
            exec(&db, &format!("UPDATE t SET pad = 'k{k}' WHERE id = 300"));
            assert_every_page_listed(&db, &format!("round {k} after the rebuild"));
        }
        assert_eq!(
            crate::format::RECLAIM_WALKS.with(|w| w.get()) - walks,
            1,
            "no commit after the rebuild should walk the database"
        );
        let mut sess = db.session(SessionOptions::default());
        assert_eq!(rows(&mut sess, "SELECT id FROM t").len(), 600);
    }

    /// A reader holds back every generation of an in-memory attachment, whatever its version: reader
    /// versions are main's, and a commit that changes only the attachment does not advance main's, so
    /// a reader at the current main version can hold an older attachment root. While it is open the
    /// attachment's commits reuse no page it may read (its snapshot stays intact, and the high-water
    /// grows); once it closes they reuse the held pages and the high-water stops.
    #[test]
    fn in_memory_attachment_reader_holds_back_every_generation() {
        const ROUNDS: usize = 40;
        let db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        db.attach("aux", AttachSource::memory(), false).unwrap();
        let mut sess = db.session(SessionOptions::default());
        sess.query_outcome("CREATE TABLE aux.t (id i32 PRIMARY KEY, pad text)", &[])
            .unwrap();
        sess.query_outcome(
            "INSERT INTO aux.t SELECT g, 'pad-pad-pad-pad-pad-pad-pad-pad' || g::text FROM generate_series(1, 60) g",
            &[],
        )
        .unwrap();
        let update = |sess: &mut Session, k: usize| {
            sess.query_outcome(&format!("UPDATE aux.t SET pad = 'u{k}' WHERE id = 30"), &[])
                .unwrap();
        };
        // The attachment's invariant, against a reachability walk of its published root.
        let check = |when: &str| {
            let root = db.0.committed_attachment("aux").expect("aux is attached");
            db.0.with_storage("aux", |st| {
                assert_eq!(
                    i64::from(st.page_count)
                        - i64::from(st.paging.cap().first_body())
                        - i64::from(st.live.live)
                        - st.free_pages.len() as i64,
                    0,
                    "{when}: {} pages, {} live, {} free",
                    st.page_count,
                    st.live.live,
                    st.free_pages.len()
                );
                st.incr_check_memory(&root).unwrap();
                Ok(())
            })
            .unwrap();
        };
        let high_water = || db.storage_bytes("aux").unwrap();
        for k in 0..5 {
            update(&mut sess, k);
            check(&format!("round {k} before the reader"));
        }
        let steady = high_water();
        let main_version = db.version();

        let mut reader = db.read_session();
        const READ: &str = "SELECT id, pad FROM aux.t ORDER BY id";
        let pinned = rows(&mut reader, READ);
        assert_eq!(pinned.len(), 60);
        for k in 0..ROUNDS {
            update(&mut sess, 100 + k);
            check(&format!("round {k} under the reader"));
            // Every page of the reader's attachment root is still what it was.
            assert_eq!(
                rows(&mut reader, READ),
                pinned,
                "round {k}: the reader's snapshot of the attachment changed"
            );
        }
        assert_eq!(
            db.version(),
            main_version,
            "the attachment-only commits should not advance main's version"
        );
        let held = high_water();
        assert!(
            held >= steady + (ROUNDS as i64) * 256,
            "with a reader open the attachment should not reuse its orphans: {steady} then {held} bytes"
        );

        drop(reader);
        for k in 0..ROUNDS {
            update(&mut sess, 200 + k);
            check(&format!("round {k} after the reader closed"));
        }
        assert_eq!(
            high_water(),
            held,
            "after the reader closed the attachment should reuse the held pages, not grow"
        );
        let got = rows(&mut sess, "SELECT pad FROM aux.t WHERE id = 30");
        assert_eq!(text0(&got), format!("u{}", 200 + ROUNDS - 1));
        assert_eq!(rows(&mut sess, "SELECT id FROM aux.t").len(), 60);
    }

    /// A store that would orphan one page twice, or orphan a page its free list already holds, is
    /// corrupt (only a loaded image can be). The commit fails `XX001` before it writes or adopts
    /// anything, where listing the page would panic at adoption. The corruption is staged through
    /// `initial`, the pages a commit orphans besides those its walk finds.
    #[test]
    fn in_memory_commit_fails_closed_on_a_twice_orphaned_page() {
        let db = churn_table();
        let mut sess = db.session(SessionOptions::default());
        let update = |sess: &mut Session, k: usize| {
            sess.query_outcome(&format!("UPDATE t SET pad = 'c{k}' WHERE id = 500"), &[])
        };
        for k in 0..20 {
            update(&mut sess, k).unwrap();
        }
        let before = pages(&db);

        // The catalog root is rewritten, and so orphaned, by every commit.
        let (cat_root, free_page) = {
            let mut st = db.0.storage.lock().unwrap();
            let cat_root = st.budget.last_cat_root.page;
            st.initial = vec![cat_root];
            (cat_root, *st.free_pages.last().expect("a free page"))
        };
        assert_ne!(cat_root, 0);
        let err = update(&mut sess, 100).unwrap_err();
        assert_eq!(err.code(), "XX001", "{}", err.message);
        // (The failed commit did merge the last generation into the base, which the watermark allowed.)
        let after = pages(&db);
        assert_eq!(
            (after.count, after.live, after.free),
            (before.count, before.live, before.free),
            "the failed commit changed the page accounting"
        );

        // A page the free list holds.
        db.0.storage.lock().unwrap().initial = vec![free_page];
        let err = update(&mut sess, 101).unwrap_err();
        assert_eq!(err.code(), "XX001", "{}", err.message);

        db.0.storage.lock().unwrap().initial.clear();
        update(&mut sess, 102).unwrap();
        assert_every_page_listed(&db, "the commit after the failed ones");
        let got = rows(&mut sess, "SELECT pad FROM t WHERE id = 500");
        assert_eq!(text0(&got), "c102");
    }

    /// A file commit lists the pages it orphans in its own free list (incremental-reclaim.md), so
    /// steady churn never walks the database and the file stays at its live pages plus what the last
    /// commit wrote. Mirrors the Go TestReclaimTriggerFileCommitsListTheirOrphans.
    #[test]
    fn reclaim_trigger_file_commits_list_their_orphans() {
        let path =
            std::env::temp_dir().join(format!("jed_reclaim_trigger_{}.jed", std::process::id()));
        let _ = std::fs::remove_file(&path);
        let db = Database::create(
            &path,
            CreateOptions {
                page_size: 256,
                open: OpenOptions {
                    skip_fsync: true,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .unwrap();
        let mut sess = db.session(SessionOptions::default());
        sess.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, pad text)", &[])
            .unwrap();
        sess.query_outcome(
            "INSERT INTO t SELECT g, 'pad-pad-pad-pad-pad-pad-pad-pad' || g::text FROM generate_series(1, 1000) g",
            &[],
        )
        .unwrap();
        let walks = crate::format::RECLAIM_WALKS.with(|w| w.get());
        for k in 0..400 {
            sess.query_outcome(&format!("UPDATE t SET pad = 'r{k}' WHERE id = 500"), &[])
                .unwrap();
            // Every page below the high-water is meta, live, listed free, or a free-list chain or
            // manifest page the commit itself wrote.
            let st = db.0.storage.lock().unwrap();
            let unlisted = i64::from(st.page_count)
                - i64::from(st.paging.cap().first_body())
                - i64::from(st.live.live)
                - st.free_pages.len() as i64
                - st.free_chain.len() as i64;
            assert!(
                (0..=2).contains(&unlisted),
                "round {k}: {} pages, {} live, {} free, {} chain: {unlisted} dead pages unlisted",
                st.page_count,
                st.live.live,
                st.free_pages.len(),
                st.free_chain.len()
            );
        }
        let walked = crate::format::RECLAIM_WALKS.with(|w| w.get()) - walks;
        assert_eq!(
            walked, 0,
            "{walked} of 400 steady commits walked the database"
        );
        drop(sess);
        drop(db);
        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn session_local_temp_runs_through_blockstore() {
        let db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        let mut sess = db.session(SessionOptions::default());
        sess.query_outcome("CREATE TEMP TABLE lt (id i32 PRIMARY KEY, pad text)", &[])
            .unwrap();
        let base = "x".repeat(40);
        for i in 1..=60 {
            // 60 rows at page 256 → a multi-level tree with demoted leaves.
            sess.query_outcome(
                &format!("INSERT INTO lt VALUES ({i}, 'r{i:02}-{base}')"),
                &[],
            )
            .unwrap();
        }
        assert!(
            sess.engine.temp_storage.is_some(),
            "session-local temp DDL should have created a temp storage domain",
        );

        // Reads fault demoted leaves back through the temp pool.
        let got = rows(&mut sess, "SELECT pad FROM lt WHERE id = 42");
        assert_eq!(got.len(), 1);
        assert_eq!(text0(&got), format!("r42-{base}"));
        assert_eq!(rows(&mut sess, "SELECT id FROM lt").len(), 60);

        // Churn one row 400×; the high-water plateaus (each commit reuses the pages the one before
        // it orphaned), it does not grow ~linearly.
        let pad = "y".repeat(40);
        for k in 0..400 {
            sess.query_outcome(
                &format!("UPDATE lt SET pad = 'u{k}-{pad}' WHERE id = 30"),
                &[],
            )
            .unwrap();
        }
        let pc = sess.engine.temp_storage.as_ref().unwrap().page_count();
        assert!(
            pc <= 200,
            "temp churn not bounded by reclamation: page_count={pc} after 400 updates",
        );

        let after = rows(&mut sess, "SELECT pad FROM lt WHERE id = 30");
        assert_eq!(after.len(), 1);
        assert_eq!(text0(&after), format!("u399-{pad}"));
        assert_eq!(rows(&mut sess, "SELECT id FROM lt").len(), 60);
    }

    #[test]
    fn multi_leaf_temp_past_page_budget_aborts_54p03() {
        // ~20 pages of budget: a single leaf (≤ ~240 record bytes) is far under it, so a record-byte
        // measure would never abort; the page footprint crosses it as the tree grows past ~20 pages.
        let db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        let mut opts = SessionOptions::default();
        opts.max_temp_storage_bytes = 20 * 256;
        let mut sess = db.session(opts);
        sess.query_outcome("CREATE TEMP TABLE lt (id i32 PRIMARY KEY, pad text)", &[])
            .unwrap();
        let pad = "z".repeat(40);
        let mut aborted = false;
        for i in 1..=400 {
            match sess.query_outcome(&format!("INSERT INTO lt VALUES ({i}, 'r{i}-{pad}')"), &[]) {
                Ok(_) => {}
                Err(e) => {
                    assert_eq!(
                        e.code(),
                        "54P03",
                        "insert {i}: want 54P03, got {}",
                        e.code()
                    );
                    aborted = true;
                    break;
                }
            }
        }
        assert!(
            aborted,
            "a multi-leaf temp table past its page budget should abort 54P03; it never did (undercount bug)",
        );
    }

    #[test]
    fn session_local_temp_makes_zero_file_writes() {
        // The bare-Engine autocommit path (crate::execute) — like the Go test — correctly skips the main
        // persist for a pure-temp commit, so it is the faithful vehicle for the zero-file-write invariant
        // (the Database/Session publish path persists the main image unconditionally, a pre-existing
        // publish-path issue — the publish-decoupling follow-on, attached-databases.md §5).
        let path = std::env::temp_dir().join(format!(
            "{}-jed_temp_zerofile_internal.jed",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&path);
        let mut db = Engine::create(
            &path,
            DatabaseOptions {
                page_size: 256,
                no_sync: false,
            },
        )
        .unwrap();
        crate::execute(&mut db, "CREATE TABLE p (id i32 PRIMARY KEY)").unwrap();
        crate::execute(&mut db, "INSERT INTO p VALUES (1)").unwrap();
        let base_txid = db.txid();
        let base_pages = db.page_count();

        crate::execute(
            &mut db,
            "CREATE TEMP TABLE lt (id i32 PRIMARY KEY, pad text)",
        )
        .unwrap();
        let pad = "q".repeat(40);
        for i in 1..=40 {
            crate::execute(&mut db, &format!("INSERT INTO lt VALUES ({i}, '{pad}')")).unwrap();
        }
        for k in 0..40 {
            crate::execute(
                &mut db,
                &format!("UPDATE lt SET pad = 'u{k}' WHERE id = 20"),
            )
            .unwrap();
        }
        assert_eq!(
            db.txid(),
            base_txid,
            "session-local temp writes advanced the file txid"
        );
        assert_eq!(
            db.page_count(),
            base_pages,
            "session-local temp writes grew the file high-water",
        );

        // The temp data is nonetheless present and correct (it lives in the temp store).
        match crate::execute(&mut db, "SELECT id FROM lt").unwrap() {
            Outcome::Query { rows, .. } => assert_eq!(rows.len(), 40),
            other => panic!("expected a query, got {other:?}"),
        }
        let _ = std::fs::remove_file(&path);
    }

    // CREATE TABLE … AS (spec/design/create-table-as.md): the SQL-visible behavior is the corpus's
    // (ddl/create_table_as*.test); this covers the host surface it cannot drive — the query's bound
    // parameters (§1), the affected-row count, and the column-definition form's refusal of parameters.
    // Mirrors the Go create_table_as_test.go and the TS create_table_as test.

    #[test]
    fn create_table_as_binds_parameters() {
        let db = Database::create_memory(MemoryOptions::default()).unwrap();
        let mut sess = db.session(SessionOptions::default());
        sess.query_outcome("CREATE TABLE src (id i32 PRIMARY KEY, name text)", &[])
            .unwrap();
        sess.query_outcome("INSERT INTO src VALUES (1, 'a'), (2, 'b'), (3, 'c')", &[])
            .unwrap();
        let sql = "CREATE TABLE t AS SELECT id, name, $2::text AS tag FROM src WHERE id >= $1";
        let params = [Value::Int(2), Value::Text("x".to_string())];
        match sess.query_outcome(sql, &params).unwrap() {
            Outcome::Statement { rows_affected, .. } => assert_eq!(rows_affected, Some(2)),
            other => panic!("expected a statement, got {other:?}"),
        }
        let got = rows(&mut sess, "SELECT id, name, tag FROM t ORDER BY id");
        assert_eq!(
            got,
            vec![
                vec![
                    Value::Int(2),
                    Value::Text("b".into()),
                    Value::Text("x".into())
                ],
                vec![
                    Value::Int(3),
                    Value::Text("c".into()),
                    Value::Text("x".into())
                ],
            ]
        );
        // A missing parameter is the query's own count mismatch, and nothing is created.
        let err = sess
            .query_outcome("CREATE TABLE u AS SELECT $1::i32 AS a", &[])
            .unwrap_err();
        assert_eq!(err.code(), "42601");
        let err = sess.query_outcome("SELECT a FROM u", &[]).unwrap_err();
        assert_eq!(err.code(), "42P01");
        // WITH NO DATA binds the parameters but runs nothing.
        match sess
            .query_outcome(
                "CREATE TABLE v AS SELECT $1::i32 AS a WITH NO DATA",
                &[Value::Int(1)],
            )
            .unwrap()
        {
            Outcome::Statement { rows_affected, .. } => assert_eq!(rows_affected, None),
            other => panic!("expected a statement, got {other:?}"),
        }
        assert!(rows(&mut sess, "SELECT a FROM v").is_empty());
        // SELECT … INTO and EXPLAIN [ANALYZE] CREATE TABLE … AS bind the query's parameters too (§6/§7).
        match sess
            .query_outcome("SELECT id INTO x FROM src WHERE id <= $1", &[Value::Int(2)])
            .unwrap()
        {
            Outcome::Statement { rows_affected, .. } => assert_eq!(rows_affected, Some(2)),
            other => panic!("expected a statement, got {other:?}"),
        }
        let explain = "EXPLAIN CREATE TABLE y AS SELECT id FROM src WHERE id = $1";
        match sess.query_outcome(explain, &[Value::Int(1)]).unwrap() {
            Outcome::Query { rows, .. } => assert!(!rows.is_empty()),
            other => panic!("expected a query, got {other:?}"),
        }
        let err = sess.query_outcome("SELECT id FROM y", &[]).unwrap_err();
        assert_eq!(err.code(), "42P01");
        let analyze = "EXPLAIN ANALYZE CREATE TABLE y AS SELECT id FROM src WHERE id = $1";
        sess.query_outcome(analyze, &[Value::Int(1)]).unwrap();
        assert_eq!(
            rows(&mut sess, "SELECT id FROM y"),
            vec![vec![Value::Int(1)]]
        );
        // The column-definition form is plain DDL: it takes no parameters.
        let err = sess
            .query_outcome("CREATE TABLE w (a i32)", &[Value::Int(1)])
            .unwrap_err();
        assert_eq!(err.code(), "42601");
    }

    // CREATE TEMP TABLE … ON COMMIT (spec/design/temp-tables.md §5.1): the SQL-visible behavior is the
    // corpus's (ddl/temp_on_commit.test); these cover the host transaction and prepared-statement
    // surfaces, the zero-main-file-write invariant, and the footprint under max_temp_storage_bytes.
    // Mirrors the Go temp_on_commit_test.go and the TS temp_on_commit test.

    #[test]
    fn temp_on_commit_host_transaction() {
        let db = Database::create_memory(MemoryOptions::default()).unwrap();
        let mut sess = db.session(SessionOptions::default());
        sess.query_outcome(
            "CREATE TEMP TABLE d (id i32 PRIMARY KEY) ON COMMIT DELETE ROWS",
            &[],
        )
        .unwrap();
        // A Session::update closure commits through the same path as SQL COMMIT.
        sess.update(|tx| {
            tx.execute("INSERT INTO d VALUES (1), (2)", &[])?;
            assert_eq!(tx.query("SELECT id FROM d", &[])?.count(), 2);
            tx.execute("CREATE TEMP TABLE x (a i32) ON COMMIT DROP", &[])?;
            Ok(())
        })
        .unwrap();
        assert_eq!(rows(&mut sess, "SELECT id FROM d").len(), 0);
        let err = sess.query_outcome("SELECT a FROM x", &[]).unwrap_err();
        assert_eq!(err.code(), "42P01");

        // A prepared SELECT over an ON COMMIT DROP table re-resolves after the commit drops it (temp
        // relations are never plan-cached).
        sess.query_outcome("BEGIN", &[]).unwrap();
        sess.query_outcome("CREATE TEMP TABLE y (a i32) ON COMMIT DROP", &[])
            .unwrap();
        sess.query_outcome("INSERT INTO y VALUES (7)", &[]).unwrap();
        let sel = sess.prepare("SELECT a FROM y").unwrap();
        assert_eq!(
            sess.query_prepared(&sel, &[])
                .unwrap()
                .map(|r| r.unwrap())
                .count(),
            1
        );
        sess.query_outcome("COMMIT", &[]).unwrap();
        match sess.query_prepared(&sel, &[]) {
            Err(e) => assert_eq!(e.code(), "42P01"),
            Ok(_) => panic!("prepared SELECT after the drop should be 42P01"),
        }
    }

    #[test]
    fn temp_on_commit_makes_zero_file_writes() {
        // The commit-time truncate and drop touch only the temp domain (temp-tables.md §2 D1).
        let path = std::env::temp_dir().join(format!(
            "{}-jed_temp_on_commit_zerofile.jed",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&path);
        let mut db = Engine::create(
            &path,
            DatabaseOptions {
                page_size: 256,
                no_sync: false,
            },
        )
        .unwrap();
        crate::execute(&mut db, "CREATE TABLE p (id i32 PRIMARY KEY)").unwrap();
        let base_txid = db.txid();
        let base_pages = db.page_count();

        crate::execute(
            &mut db,
            "CREATE TEMP TABLE d (id i32 PRIMARY KEY, pad text) ON COMMIT DELETE ROWS",
        )
        .unwrap();
        let pad = "q".repeat(40);
        for i in 1..=20 {
            crate::execute(&mut db, &format!("INSERT INTO d VALUES ({i}, '{pad}')")).unwrap();
        }
        crate::execute(
            &mut db,
            "CREATE TEMP TABLE x (a serial PRIMARY KEY) ON COMMIT DROP",
        )
        .unwrap();
        for sql in [
            "BEGIN",
            "CREATE TEMP TABLE y (a i32) ON COMMIT DROP",
            "INSERT INTO y VALUES (1)",
            "INSERT INTO d VALUES (1, 'x')",
            "COMMIT",
        ] {
            crate::execute(&mut db, sql).unwrap();
        }
        assert_eq!(
            db.txid(),
            base_txid,
            "ON COMMIT actions advanced the file txid"
        );
        assert_eq!(
            db.page_count(),
            base_pages,
            "ON COMMIT actions grew the file high-water",
        );
        match crate::execute(&mut db, "SELECT id FROM d").unwrap() {
            Outcome::Query { rows, .. } => assert_eq!(rows.len(), 0),
            other => panic!("expected a query, got {other:?}"),
        }
        drop(db);
        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn temp_on_commit_delete_rows_stays_under_budget() {
        // Rows written to an ON COMMIT DELETE ROWS table count against max_temp_storage_bytes only until
        // their commit empties the table; compaction reclaims the freed pages, so many autocommit inserts
        // never reach the ceiling the same inserts into an ordinary temp table cross
        // (multi_leaf_temp_past_page_budget_aborts_54p03).
        let db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        let mut opts = SessionOptions::default();
        opts.max_temp_storage_bytes = 20 * 256;
        let mut sess = db.session(opts);
        sess.query_outcome(
            "CREATE TEMP TABLE d (id i32 PRIMARY KEY, pad text) ON COMMIT DELETE ROWS",
            &[],
        )
        .unwrap();
        let pad = "z".repeat(40);
        for i in 1..=400 {
            sess.query_outcome(&format!("INSERT INTO d VALUES ({i}, 'r-{pad}')"), &[])
                .unwrap();
        }
        assert_eq!(rows(&mut sess, "SELECT id FROM d").len(), 0);
    }
}

#[cfg(all(test, unix))]
mod rejected_client_commit_tests {
    //! A page-client commit the owner certainly did not commit (here its write transaction was
    //! revoked) leaves the client's resident remap list as it was (deferred-interior.md §9.11): the
    //! commit installs its own list for its walks, and the next commit plans its deferral from the
    //! resident list. Mirrors the Go TestRejectedClientCommitRestoresTheRemapList; the simulator's
    //! `revoke commit` regression traces cover every core.

    use super::*;

    #[test]
    fn rejected_client_commit_restores_the_remap_list() {
        let dir = std::env::temp_dir().join(format!("jed-rejected-commit-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("db.jed");
        let owner = Database::create(path.clone(), CreateOptions::default()).unwrap();
        owner
            .execute("CREATE TABLE t (id i64 PRIMARY KEY, v text)", &[])
            .unwrap();
        owner
            .execute(
                "INSERT INTO t SELECT g, lpad(g::text, 200, 'x') FROM generate_series(1, 2000) g",
                &[],
            )
            .unwrap();
        assert_eq!(owner.page_service_role_for_testing(), "owner");
        let client = Database::open_remote_in_process(
            &path,
            false,
            &format!("remote:{}", path.display()),
            OpenOptions::default(),
        )
        .unwrap();
        assert_eq!(client.page_service_role_for_testing(), "client");
        let remap = || client.0.storage.lock().unwrap().paging.remap();
        let before = remap();

        let mut s = client.session(SessionOptions::default());
        s.begin(true).unwrap();
        s.execute("UPDATE t SET v = 'changed' WHERE id = 1000", &[])
            .unwrap();
        // The owner revokes the write transaction while the client's commit is past its plan, after
        // it installed the commit's list and before it sends the delta.
        let service = owner.0.service_owner().expect("the owner serves");
        let revoked = std::rc::Rc::new(std::cell::Cell::new(false));
        let fired = std::rc::Rc::clone(&revoked);
        CLIENT_COMMIT_PLANNED_HOOK.with(|hook| {
            *hook.borrow_mut() = Some(Box::new(move || {
                if !fired.replace(true) {
                    service.sim_revoke_all();
                }
            }));
        });
        let err = s.commit().unwrap_err();
        CLIENT_COMMIT_PLANNED_HOOK.with(|hook| *hook.borrow_mut() = None);
        assert!(revoked.get(), "the commit never reached its plan");
        assert_eq!(err.code(), "25P03", "{err:?}");
        let after = remap();
        assert!(
            Arc::ptr_eq(&before, &after),
            "the rejected commit left its remap list ({} entries) installed",
            after.len()
        );
        drop(s);

        // The next commits plan from the restored list, and the file stays sound.
        client
            .execute("UPDATE t SET v = 'later' WHERE id = 10", &[])
            .unwrap();
        client
            .execute("UPDATE t SET v = 'last' WHERE id = 1990", &[])
            .unwrap();
        let report = owner
            .integrity_check("main", &crate::integrity::IntegrityCheckOptions::default())
            .unwrap();
        assert!(report.ok(), "{:?}", report.findings);
        let rows: Vec<_> = owner
            .query(
                "SELECT v FROM t WHERE id IN (10, 1000, 1990) ORDER BY id",
                &[],
            )
            .unwrap()
            .collect::<Result<_>>()
            .unwrap();
        let got: Vec<String> = rows
            .iter()
            .map(|r| match &r[0] {
                crate::value::Value::Text(t) => t.to_string(),
                other => panic!("{other:?}"),
            })
            .collect();
        let pad = format!("{}1000", "x".repeat(196));
        assert_eq!(got, vec!["later".to_string(), pad, "last".to_string()]);
        drop(client);
        drop(owner);
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A revocation a page read reports inside the commit, after the pager began it (here the
    /// live-page verification walk's), also leaves the handle usable (deferred-interior.md §9.11):
    /// the owner holds no write transaction and no commit frame was sent, so the next commit runs.
    /// The verification setting is process-wide and is left on, as the chain-sharing tests leave it.
    #[test]
    fn a_revocation_a_commit_read_reports_leaves_the_handle_usable() {
        let dir = std::env::temp_dir().join(format!("jed-revoked-read-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("db.jed");
        let owner = Database::create(path.clone(), CreateOptions::default()).unwrap();
        owner
            .execute("CREATE TABLE t (id i64 PRIMARY KEY, v text)", &[])
            .unwrap();
        owner
            .execute(
                "INSERT INTO t SELECT g, lpad(g::text, 200, 'x') FROM generate_series(1, 2000) g",
                &[],
            )
            .unwrap();
        let client = Database::open_remote_in_process(
            &path,
            false,
            &format!("remote:{}", path.display()),
            OpenOptions::default(),
        )
        .unwrap();
        assert_eq!(client.page_service_role_for_testing(), "client");
        crate::format::VERIFY_LIVE_PAGES.store(true, std::sync::atomic::Ordering::Relaxed);

        let mut s = client.session(SessionOptions::default());
        s.begin(true).unwrap();
        s.execute("UPDATE t SET v = 'changed' WHERE id = 1000", &[])
            .unwrap();
        // Revoke after the plan and empty the client's pool, so the verification walk's next page
        // read reaches the owner and reports the revocation before any commit frame is sent.
        let service = owner.0.service_owner().expect("the owner serves");
        let paging = client
            .0
            .current_role()
            .and_then(|role| role.paging.clone())
            .expect("a page client's paging");
        let revoked = std::rc::Rc::new(std::cell::Cell::new(false));
        let fired = std::rc::Rc::clone(&revoked);
        CLIENT_COMMIT_PLANNED_HOOK.with(|hook| {
            *hook.borrow_mut() = Some(Box::new(move || {
                if !fired.replace(true) {
                    service.sim_revoke_all();
                    paging.invalidate_all();
                }
            }));
        });
        let err = s.commit().unwrap_err();
        CLIENT_COMMIT_PLANNED_HOOK.with(|hook| *hook.borrow_mut() = None);
        assert!(revoked.get(), "the commit never reached its plan");
        assert_eq!(err.code(), "25P03", "{err:?}");
        drop(s);

        client
            .execute("UPDATE t SET v = 'later' WHERE id = 10", &[])
            .unwrap();
        let report = owner
            .integrity_check("main", &crate::integrity::IntegrityCheckOptions::default())
            .unwrap();
        assert!(report.ok(), "{:?}", report.findings);
        drop(client);
        drop(owner);
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A client reader adopting the owner's newer generation while this process's own commit is
    /// finishing leaves the adopted generation's remap list resident (deferred-interior.md §9.11):
    /// the adoption takes the storage lock before it loads, so it cannot install its list ahead of
    /// the committing thread's own.
    #[test]
    fn client_adoption_during_a_local_commit_keeps_the_adopted_list() {
        let dir = std::env::temp_dir().join(format!("jed-adopt-race-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("db.jed");
        let owner = Database::create(path.clone(), CreateOptions::default()).unwrap();
        owner
            .execute("CREATE TABLE t (id i64 PRIMARY KEY, v text)", &[])
            .unwrap();
        owner
            .execute(
                "INSERT INTO t SELECT g, lpad(g::text, 200, 'x') FROM generate_series(1, 2000) g",
                &[],
            )
            .unwrap();
        owner
            .execute("CREATE TABLE u (id i64 PRIMARY KEY, v i64)", &[])
            .unwrap();
        owner.execute("INSERT INTO u VALUES (1, 0)", &[]).unwrap();
        let client = std::sync::Arc::new(
            Database::open_remote_in_process(
                &path,
                false,
                &format!("remote:{}", path.display()),
                OpenOptions::default(),
            )
            .unwrap(),
        );
        assert_eq!(client.page_service_role_for_testing(), "client");
        let remap = |db: &Database| db.0.storage.lock().unwrap().paging.remap();

        // Inside the client's commit, after the owner acknowledged it: the owner commits a change that
        // retains an interior, and a client reader starts adopting it.
        let owner = std::sync::Arc::new(owner);
        // The client's paging, taken before the commit holds the storage lock.
        let paging = client.0.storage.lock().unwrap().paging.clone();
        let reader: std::rc::Rc<std::cell::RefCell<Option<std::thread::JoinHandle<i64>>>> =
            std::rc::Rc::default();
        let slot = std::rc::Rc::clone(&reader);
        let (o, c) = (
            std::sync::Arc::clone(&owner),
            std::sync::Arc::clone(&client),
        );
        CLIENT_COMMIT_SYNCED_HOOK.with(|hook| {
            *hook.borrow_mut() = Some(Box::new(move || {
                if slot.borrow().is_some() {
                    return;
                }
                o.execute("DELETE FROM t WHERE id = 1000", &[]).unwrap();
                let c = std::sync::Arc::clone(&c);
                let before = paging.remap();
                *slot.borrow_mut() = Some(std::thread::spawn(move || {
                    let rows: Vec<_> = c
                        .query("SELECT count(*) FROM t", &[])
                        .unwrap()
                        .collect::<Result<_>>()
                        .unwrap();
                    match rows[0][0] {
                        crate::value::Value::Int(n) => n,
                        ref other => panic!("{other:?}"),
                    }
                }));
                // Give the reader time to reach its adoption: installing its list ahead of this
                // commit's is the race.
                let deadline = std::time::Instant::now() + std::time::Duration::from_millis(500);
                while std::time::Instant::now() < deadline && Arc::ptr_eq(&before, &paging.remap())
                {
                    std::thread::sleep(std::time::Duration::from_millis(5));
                }
            }));
        });
        client
            .execute("UPDATE u SET v = 1 WHERE id = 1", &[])
            .unwrap();
        CLIENT_COMMIT_SYNCED_HOOK.with(|hook| *hook.borrow_mut() = None);
        let handle = reader.borrow_mut().take().expect("the hook fired");
        assert_eq!(handle.join().unwrap(), 1999);
        assert_eq!(
            *remap(&client),
            *remap(&owner),
            "the client's resident remap list is not its adopted generation's"
        );
        drop(client);
        drop(owner);
        let _ = std::fs::remove_dir_all(&dir);
    }
}

#[cfg(test)]
mod residency_flip_tests {
    //! The storePaging-at-creation contract (bplus-reshape.md B4): a table CREATEd in this session
    //! (never loaded from a file) binds the domain pager at creation, so the post-commit residency
    //! flip demotes its committed leaves — an in-memory database (which never reopens) must not keep
    //! every table fully-resident decoded for the handle's lifetime, and a file-backed database must
    //! take the same shape in its creating session as after a reopen. Mirrors the Go
    //! TestInSessionTableJoinsResidencyFlip and the TS residency_flip test.

    use super::*;
    use crate::pmap::{Child, Node};

    /// Tally a committed table tree's leaf residency forms: Decoded (vals resident), Packed
    /// (block-backed), and OnDisk (demoted references).
    fn count_leaf_forms(root: &Node) -> (usize, usize, usize) {
        fn walk(n: &Node, acc: &mut (usize, usize, usize)) {
            if n.is_leaf() {
                if n.packed.is_some() {
                    acc.1 += 1;
                } else {
                    acc.0 += 1;
                }
                return;
            }
            for c in &n.children {
                match c {
                    Child::OnDisk(_) => acc.2 += 1,
                    Child::Resident(child) => walk(child, acc),
                }
            }
        }
        let mut acc = (0, 0, 0);
        walk(root, &mut acc);
        acc
    }

    fn run(db: &mut Database) {
        db.execute_script("CREATE TABLE t (k i32 PRIMARY KEY, v i32)")
            .unwrap();
        db.execute_script("CREATE INDEX t_v ON t (v)").unwrap();
        // 200 rows at page size 256 → a multi-leaf tree; autocommit runs the flip on every commit.
        for k in 0..200 {
            db.execute_script(&format!("INSERT INTO t VALUES ({k}, {})", k * 2))
                .unwrap();
        }
        let snap = db.0.pin();
        let st = snap.store("t");
        assert!(
            st.is_file_backed(),
            "an in-session-created table store should bind the domain pager at creation"
        );
        assert!(
            snap.index_store("t_v").is_file_backed(),
            "an in-session-created index store should bind the domain pager at creation"
        );
        let (decoded, packed, ondisk) = count_leaf_forms(st.tree_root().expect("t is non-empty"));
        // The root leaf stays resident by the PMap convention; every other committed leaf must have
        // demoted. A multi-leaf tree therefore has OnDisk children and no Decoded leaf at all (the
        // root is interior); nothing should be resident-Packed right after a commit (packed forms
        // arise on fault, and the flip demoted the just-written Decoded forms).
        assert!(
            ondisk > 0,
            "expected a multi-leaf demoted tree, got decoded={decoded} packed={packed} ondisk={ondisk}"
        );
        assert_eq!(
            decoded, 0,
            "committed leaves should demote after the flip (packed={packed} ondisk={ondisk})"
        );
        // Reads fault the demoted leaves back through the pool and still see every row.
        let mut rows = db.query("SELECT count(*), sum(v) FROM t", &[]).unwrap();
        let row = rows.next().expect("one row").unwrap();
        assert_eq!(row[0], Value::Int(200));
        assert_eq!(row[1], Value::Int(39800));
    }

    #[test]
    fn in_memory_table_joins_residency_flip() {
        let mut db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        run(&mut db);
    }

    #[test]
    fn file_create_session_table_joins_residency_flip() {
        let path =
            std::env::temp_dir().join(format!("{}-jed_residency_flip.jed", std::process::id()));
        let _ = std::fs::remove_file(&path);
        let mut db = Database::create(
            &path,
            CreateOptions {
                page_size: 256,
                ..Default::default()
            },
        )
        .unwrap();
        run(&mut db);
        db.close().unwrap();
        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
    }
}

#[cfg(test)]
mod reclaim_watermark_tests {
    //! Deterministic regression for the reader-liveness watermark gating within-session free-list reuse
    //! (transactions.md §8) — the concurrency case the corpus cannot express (CLAUDE.md §10). A
    //! file-backed reader that pins the committed snapshot in the persist→publish window (the "fallback
    //! reader") must never observe rows from a later commit, even though continuous within-session
    //! reclamation is recycling pages. It reproduced a snapshot-isolation violation before the free-list
    //! generation gate + atomic pin registration landed. Uses the AFTER_PERSIST_HOOK seam to make the
    //! race deterministic. Mirrors the Go TestFallbackReaderSnapshotIsolationUnderReclamation.

    use super::*;
    use crate::value::Value;
    use crate::{CreateOptions, OpenOptions};
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::mpsc;

    fn count(s: &mut Session) -> i64 {
        let rows: Vec<_> = s
            .query("SELECT count(*) FROM t", &[])
            .unwrap()
            .collect::<Result<_>>()
            .unwrap();
        match &rows[0][0] {
            Value::Int(n) => *n,
            v => panic!("expected an int count, got {v:?}"),
        }
    }

    /// Under incremental reclamation (incremental-reclaim.md §3.3) a pinned reader holds back only
    /// the generations listed after its version. Its snapshot stays intact while the writer churns,
    /// the writer still reuses pages listed before the pin, and once the reader closes the next commits
    /// merge the held generations and stop growing the file. Mirrors the Go
    /// TestIncrReclaimReaderHoldsOnlyNewerGenerations.
    #[test]
    fn incr_reclaim_reader_holds_only_newer_generations() {
        let path = std::env::temp_dir().join(format!("jed_incr_reader_{}.jed", std::process::id()));
        let _ = std::fs::remove_file(&path);
        let db = Database::create(
            &path,
            CreateOptions {
                page_size: 256,
                open: OpenOptions {
                    skip_fsync: true,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .unwrap();
        let exec = |sql: &str| {
            db.session(SessionOptions::default())
                .query_outcome(sql, &[])
                .unwrap_or_else(|e| panic!("{sql}: {}", e.message));
        };
        exec("CREATE TABLE t (id i64 PRIMARY KEY, v text)");
        exec("INSERT INTO t SELECT g, repeat('a', 30) FROM generate_series(1, 200) g");
        for i in 0..50 {
            exec(&format!(
                "UPDATE t SET v = repeat('b', 30) WHERE id = {}",
                1 + i % 200
            ));
        }
        let steady = db.page_count();
        let mut rd = db.read_session();
        let pinned = count(&mut rd);
        for i in 0..300 {
            exec(&format!(
                "UPDATE t SET v = repeat('c', 30) WHERE id = {}",
                1 + i % 200
            ));
            if i % 50 == 0 {
                // A no-op delete: an empty commit.
                exec(&format!("DELETE FROM t WHERE id = {}", 1000 + i));
            }
        }
        let gens = || {
            db.0.storage
                .lock()
                .unwrap()
                .incr
                .as_ref()
                .map_or(0, |incr| incr.gens.len())
        };
        assert!(
            gens() > 0,
            "a pinned reader left no newer generation unmerged"
        );
        assert_eq!(
            count(&mut rd),
            pinned,
            "the pinned reader's snapshot changed"
        );
        drop(rd);
        let grown = db.page_count();
        assert!(
            grown > steady,
            "the file did not grow under the pin ({steady} → {grown}): the test does not exercise the gate"
        );
        for i in 0..300 {
            exec(&format!(
                "UPDATE t SET v = repeat('d', 30) WHERE id = {}",
                1 + i % 200
            ));
        }
        let leaked = db.0.storage.lock().unwrap().incr_leaked();
        assert!(
            gens() <= 1,
            "{} generations remain unmerged with no reader",
            gens()
        );
        assert_eq!(leaked, 0, "{leaked} dead pages left unlisted");
        let after = db.page_count();
        assert!(
            after <= grown,
            "the file kept growing after the reader closed: {grown} → {after}"
        );
        drop(db);
        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
    }

    #[test]
    fn fallback_reader_snapshot_isolation_under_reclamation() {
        let path = std::env::temp_dir().join(format!(
            "{}-jed_fallback_reader_isolation.jed",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&path);
        {
            let mut db = Database::create(
                &path,
                CreateOptions {
                    page_size: 256,
                    open: OpenOptions {
                        skip_fsync: true,
                        ..Default::default()
                    },
                    ..Default::default()
                },
            )
            .unwrap();
            db.query_outcome("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
                .unwrap();
            // A multi-leaf tree so within-session compaction runs and a free-list accumulates.
            for i in 1..=120 {
                db.query_outcome(&format!("INSERT INTO t VALUES ({i})"), &[])
                    .unwrap();
            }
        }
        let mut db = Database::open_with_options(
            &path,
            OpenOptions {
                cache_bytes: 4 * 256,
                skip_fsync: true,
                ..OpenOptions::default()
            },
        )
        .unwrap();

        let (ready_tx, ready_rx) = mpsc::channel::<()>(); // hook → reader: "pin now"
        let (pinned_tx, pinned_rx) = mpsc::channel::<()>(); // reader → hook: "pinned"
        let (done_tx, done_rx) = mpsc::channel::<()>(); // main → reader: "reuse-commits done"
        let fired = Arc::new(AtomicBool::new(false));

        // The reader thread: pin the fallback version, read its count, hold the pin across the
        // reuse-commits, then re-read — snapshot isolation demands the count is unchanged.
        let reader_db = db.clone();
        let reader = std::thread::spawn(move || {
            ready_rx.recv().unwrap();
            let mut rd = reader_db.read_session();
            let pinned_count = count(&mut rd);
            pinned_tx.send(()).unwrap();
            done_rx.recv().unwrap();
            let got = count(&mut rd);
            assert_eq!(
                got, pinned_count,
                "SNAPSHOT ISOLATION VIOLATED: fallback reader pinned count={pinned_count} but now sees {got} (its pages were reclaimed and overwritten)"
            );
        });

        // The hook fires in the persist→publish window; it acts ONLY on a commit that put a page
        // reachable at the still-published (fallback) version on the free list: one that compacted
        // (advanced free_gen_txid past the published version) or that listed its orphans as a newer
        // generation (incremental reclamation, incremental-reclaim.md §3.3).
        {
            let shared = db.0.clone();
            let fired = fired.clone();
            let ready = Mutex::new(Some(ready_tx));
            let pinned = Mutex::new(Some(pinned_rx));
            *AFTER_PERSIST_HOOK.lock().unwrap() = Some(Box::new(move || {
                if fired.load(Ordering::SeqCst) {
                    return;
                }
                let published = shared.committed_version();
                let (generation, listed) = {
                    let st = shared.storage.lock().unwrap();
                    let listed = st
                        .incr
                        .as_ref()
                        .and_then(|incr| incr.gens.last())
                        .is_some_and(|g| g.txid > published);
                    (st.free_gen_txid, listed)
                };
                if generation <= published && !listed {
                    return; // nothing reachable at the published version entered the free list yet
                }
                fired.store(true, Ordering::SeqCst);
                ready.lock().unwrap().take().unwrap().send(()).unwrap();
                pinned.lock().unwrap().take().unwrap().recv().unwrap();
            }));
        }

        // Drive commits until one compacts and fires the hook (the writer blocks in the hook while the
        // reader pins the fallback version, then the commit publishes).
        let mut i = 121;
        while !fired.load(Ordering::SeqCst) && i <= 4000 {
            db.query_outcome(&format!("INSERT INTO t VALUES ({i})"), &[])
                .unwrap();
            i += 1;
        }
        *AFTER_PERSIST_HOOK.lock().unwrap() = None;
        assert!(
            fired.load(Ordering::SeqCst),
            "no compacting commit occurred — test did not exercise the reuse path"
        );

        // Hammer reuse-commits while the reader is pinned at the fallback version: on the buggy path these
        // recycle a page the reader still references and overwrite it; the gate must defer that reuse.
        for j in 4001..=4200 {
            db.query_outcome(&format!("INSERT INTO t VALUES ({j})"), &[])
                .unwrap();
        }
        done_tx.send(()).unwrap();
        reader.join().unwrap();
        db.close().unwrap();
        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
    }
}

#[cfg(test)]
mod multi_root_failure_tests {
    //! A multi-root commit that fails after an in-memory attachment was staged (attached-databases.md
    //! §5) must leave that attachment's storage matching its still-published root. Before staging was
    //! split from adoption, the attachment adopted its page accounting and compacted relative to the
    //! UNPUBLISHED root, so its free list held pages the published root still referenced; the next
    //! commit overwrote them under every reader of the old root (silent corruption or `XX001`). Fault
    //! injection and storage internals are out of the corpus's reach (CLAUDE.md §10). Mirrors the Go
    //! multi_root_failure_test.go and the TS multi_root_failure test.

    use super::*;
    use crate::pager::{Fault, FaultPoint};
    use crate::value::Value;

    const ROWS: i64 = 200;

    /// Every `(id, v)` of `a.t` in key order, read through a fresh session.
    fn attachment_rows(db: &Database) -> Result<Vec<(i64, i64)>> {
        let mut s = db.session(SessionOptions::default());
        let rows = s.query("SELECT id, v FROM a.t ORDER BY id", &[])?;
        rows.map(|row| {
            let row = row?;
            Ok(match (&row[0], &row[1]) {
                (Value::Int(id), Value::Int(v)) => (*id, *v),
                other => panic!("expected two integers, got {other:?}"),
            })
        })
        .collect()
    }

    fn expected(v: impl Fn(i64) -> i64) -> Vec<(i64, i64)> {
        (1..=ROWS).map(|id| (id, v(id))).collect()
    }

    /// Seed `a.t` with `ROWS` rows (v = 0) in one commit — a multi-leaf tree at page size 256.
    fn seed_attachment(s: &mut Session) {
        s.execute("CREATE TABLE a.t (id i64 PRIMARY KEY, v i64)", &[])
            .unwrap();
        s.execute(
            &format!("INSERT INTO a.t SELECT g, 0 FROM generate_series(1, {ROWS}) AS g"),
            &[],
        )
        .unwrap();
    }

    /// The failing transaction rewrites every leaf of `a.t` and doubles it, so adopting it would list
    /// every page of the committed tree as free.
    fn dirty_attachment(s: &mut Session) {
        s.execute("UPDATE a.t SET v = 1", &[]).unwrap();
        s.execute(
            &format!(
                "INSERT INTO a.t SELECT g, 1 FROM generate_series({}, {}) AS g",
                ROWS + 1,
                3 * ROWS
            ),
            &[],
        )
        .unwrap();
    }

    #[test]
    fn failed_main_persist_leaves_in_memory_attachment_intact() {
        let path =
            std::env::temp_dir().join(format!("jed_multi_root_failure_{}.jed", std::process::id()));
        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
        let db = Database::create(
            &path,
            CreateOptions {
                page_size: 256,
                open: OpenOptions {
                    skip_fsync: true,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .unwrap();
        db.attach("a", AttachSource::memory(), false).unwrap();
        let mut s = db.session(SessionOptions::default());
        s.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
            .unwrap();
        seed_attachment(&mut s);

        // Main's durable commit fails at its barrier after the attachment was dirtied in the same tx.
        s.begin(true).unwrap();
        dirty_attachment(&mut s);
        s.execute("INSERT INTO t VALUES (1)", &[]).unwrap();
        db.0.storage
            .lock()
            .unwrap()
            .paging
            .pager()
            .arm_fault(Fault::new(FaultPoint::Sync(1), None));
        let err = s.commit().unwrap_err();
        assert_eq!(err.code(), "58030", "{err:?}");

        // Nothing published: a fresh session sees the attachment's prior root.
        assert_eq!(attachment_rows(&db).unwrap(), expected(|_| 0));
        // Main now refuses writes until reopened, but each attempt that also changes main still
        // stages attachment pages before main's persist fails. They must never land on pages the
        // published root uses. (An attachment-only commit would not persist main at all,
        // transactions.md §2.1.)
        for k in 0..4 {
            s.begin(true).unwrap();
            s.execute(
                &format!("UPDATE a.t SET v = {} WHERE id % 7 = {k}", 10 + k),
                &[],
            )
            .unwrap();
            s.execute(&format!("INSERT INTO t VALUES ({})", 10 + k), &[])
                .unwrap();
            let err = s.commit().unwrap_err();
            assert_eq!(err.code(), "58030", "{err:?}");
            assert_eq!(attachment_rows(&db).unwrap(), expected(|_| 0));
        }
        drop(s);
        drop(db);
        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
    }

    #[test]
    fn failed_later_attachment_leaves_earlier_attachment_intact() {
        let db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        db.attach("a", AttachSource::memory(), false).unwrap();
        db.attach("b", AttachSource::memory(), false).unwrap();
        let mut s = db.session(SessionOptions::default());
        s.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
            .unwrap();
        s.execute("CREATE TABLE b.t (id i64 PRIMARY KEY)", &[])
            .unwrap();
        seed_attachment(&mut s);

        // `a` stages before `b` (in-memory attachments commit in name order); `b`'s pack fails.
        s.begin(true).unwrap();
        dirty_attachment(&mut s);
        s.execute("INSERT INTO b.t VALUES (1)", &[]).unwrap();
        s.execute("INSERT INTO t VALUES (1)", &[]).unwrap();
        db.0.attachments
            .lock()
            .unwrap()
            .get_mut("b")
            .unwrap()
            .storage
            .as_ref()
            .unwrap()
            .paging
            .pager()
            .arm_fault(Fault::new(FaultPoint::BodyWrite(1), None));
        let err = s.commit().unwrap_err();
        assert_eq!(err.code(), "58030", "{err:?}");
        assert_eq!(attachment_rows(&db).unwrap(), expected(|_| 0));

        // Main and `a` stay writable. Each later commit rewrites one leaf path and reuses `a`'s free
        // list; the leaves it does not touch are still the published root's and must survive.
        for k in 0..6 {
            s.execute(
                &format!("UPDATE a.t SET v = 7 WHERE id = {}", 1 + 37 * k),
                &[],
            )
            .unwrap();
            s.execute(&format!("INSERT INTO t VALUES ({})", k + 2), &[])
                .unwrap();
        }
        let updated = |id: i64| (id - 1) % 37 == 0 && id <= 1 + 37 * 5;
        assert_eq!(
            attachment_rows(&db).unwrap(),
            expected(|id| if updated(id) { 7 } else { 0 })
        );
        let mut fresh = db.session(SessionOptions::default());
        let n: Vec<_> = fresh
            .query("SELECT count(*) FROM t", &[])
            .unwrap()
            .collect::<Result<_>>()
            .unwrap();
        assert_eq!(n[0][0], Value::Int(6));
    }
}

#[cfg(test)]
mod temp_spill_internal_tests {
    //! Temp-table spill-to-disk (spec/design/temp-tables.md §6, slice 3): once a session-local temp
    //! domain's page bytes outgrow `temp_buffers` on a host with a spill directory, the domain migrates
    //! from its in-RAM store to a scratch file and its page cache is bounded by `temp_buffers`. These
    //! per-core tests reach what the corpus cannot (the corpus runs in-memory databases, which have no
    //! spill target): the residency flip itself, the bounded pool, the unlinked scratch file, and the
    //! results/cost/54P03 neutrality of spilling. Mirrors Go temp_spill_test.go and TS temp_spill.test.ts.

    use super::*;

    const WORKLOAD: &[&str] = &[
        "CREATE TEMP TABLE s (id i32 PRIMARY KEY, grp i32, pad text)",
        "CREATE INDEX s_grp ON s (grp)",
        "INSERT INTO s SELECT g, g % 7, repeat('x', 40 + g % 13) FROM generate_series(1, 400) AS g",
        "UPDATE s SET pad = repeat('y', 3 + id % 9) WHERE id % 5 = 0",
        "DELETE FROM s WHERE id % 11 = 0",
        "INSERT INTO s SELECT g, g % 7, repeat('z', g % 17) FROM generate_series(401, 600) AS g",
    ];

    const QUERIES: &[&str] = &[
        "SELECT count(*), sum(id) FROM s",
        "SELECT id, pad FROM s WHERE id = 250",
        "SELECT id FROM s WHERE grp = 3 ORDER BY id",
        "SELECT pad FROM s ORDER BY id DESC LIMIT 5",
        "SELECT grp, count(*) FROM s GROUP BY grp ORDER BY grp",
    ];

    fn spill_db(dir: &std::path::Path) -> Database {
        let db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        db.set_spill_dir_for_test(dir.to_path_buf());
        db
    }

    fn scratch_dir(tag: &str) -> std::path::PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "jed-temp-spill-{tag}-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    /// Run the workload + queries under `temp_buffers`, returning each query's rows and every
    /// statement's cost, plus whether the domain spilled.
    fn run(db: &Database, temp_buffers: usize) -> (Vec<(Vec<Vec<Value>>, i64)>, bool, Session) {
        let mut opts = SessionOptions::default();
        opts.temp_buffers = temp_buffers;
        opts.max_temp_storage_bytes = 0;
        let mut sess = db.session(opts);
        let mut out = Vec::new();
        for sql in WORKLOAD {
            let o = sess.query_outcome(sql, &[]).unwrap();
            out.push((Vec::new(), o.cost()));
        }
        for sql in QUERIES {
            match sess.query_outcome(sql, &[]).unwrap() {
                Outcome::Query { rows, cost, .. } => out.push((rows, cost)),
                other => panic!("expected a query, got {other:?}"),
            }
        }
        let spilled = sess.engine.temp_storage.as_ref().unwrap().spilled();
        (out, spilled, sess)
    }

    #[test]
    fn spilled_temp_domain_matches_resident_rows_and_cost() {
        let dir = scratch_dir("parity");
        let resident_db = spill_db(&dir);
        let (resident, resident_spilled, _a) = run(&resident_db, 0);
        assert!(!resident_spilled, "temp_buffers = 0 must never spill");

        let spill_db = spill_db(&dir);
        let (spilled, did_spill, sess) = run(&spill_db, 4 * 256);
        assert!(did_spill, "a temp domain past temp_buffers should spill");
        assert_eq!(resident, spilled, "spilling changed rows or cost");

        // The page cache is bounded by temp_buffers (bytes), not pinned.
        let ts = sess.engine.temp_storage.as_ref().unwrap();
        assert_eq!(ts.paging().capacity(), 4 * 256);
        assert!(ts.paging().resident_bytes() <= 4 * 256 || ts.paging().resident_leaves() == 1);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn spill_needs_a_spill_target() {
        // An in-memory database has no spill directory, so temp stays resident past temp_buffers.
        let db = Database::create_memory(MemoryOptions {
            page_size: 256,
            ..Default::default()
        })
        .unwrap();
        let (out, spilled, _s) = run(&db, 4 * 256);
        assert!(!spilled);
        assert_eq!(out.len(), WORKLOAD.len() + QUERIES.len());
    }

    #[test]
    fn scratch_file_is_unlinked_and_released() {
        let dir = scratch_dir("unlink");
        let db = spill_db(&dir);
        let (_, did_spill, sess) = run(&db, 4 * 256);
        assert!(did_spill);
        #[cfg(unix)]
        assert_eq!(
            std::fs::read_dir(&dir).unwrap().count(),
            0,
            "the scratch file should be unlinked while open",
        );
        drop(sess);
        assert_eq!(std::fs::read_dir(&dir).unwrap().count(), 0);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn spilling_does_not_move_the_54p03_point() {
        let dir = scratch_dir("ceiling");
        let abort_at = |temp_buffers: usize| -> (usize, bool) {
            let db = spill_db(&dir);
            let mut opts = SessionOptions::default();
            opts.temp_buffers = temp_buffers;
            opts.max_temp_storage_bytes = 40 * 256;
            let mut sess = db.session(opts);
            sess.query_outcome("CREATE TEMP TABLE lt (id i32 PRIMARY KEY, pad text)", &[])
                .unwrap();
            let pad = "z".repeat(40);
            for i in 1..=1000 {
                if let Err(e) =
                    sess.query_outcome(&format!("INSERT INTO lt VALUES ({i}, 'r{i}-{pad}')"), &[])
                {
                    assert_eq!(e.code(), "54P03");
                    let spilled = sess.engine.temp_storage.as_ref().unwrap().spilled();
                    return (i, spilled);
                }
            }
            panic!("never hit 54P03");
        };
        let (resident_at, resident_spilled) = abort_at(0);
        let (spilled_at, did_spill) = abort_at(2 * 256);
        assert!(!resident_spilled);
        assert!(did_spill);
        assert_eq!(resident_at, spilled_at);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn pool_capacity_follows_a_later_temp_buffers_change() {
        let dir = scratch_dir("retune");
        let db = spill_db(&dir);
        let (_, did_spill, mut sess) = run(&db, 4 * 256);
        assert!(did_spill);
        sess.set_temp_buffers(16 * 256);
        sess.query_outcome("INSERT INTO s VALUES (100000, 1, 'x')", &[])
            .unwrap();
        let ts = sess.engine.temp_storage.as_ref().unwrap();
        assert_eq!(ts.paging().capacity(), 16 * 256);
        let _ = std::fs::remove_dir_all(&dir);
    }
}

#[cfg(test)]
#[path = "leaf_lazy_tests.rs"]
mod leaf_lazy_tests;

#[cfg(test)]
#[path = "unchanged_commit_tests.rs"]
mod unchanged_commit_tests;

#[cfg(test)]
#[path = "catalog_tree_tests.rs"]
mod catalog_tree_tests;

#[cfg(test)]
#[path = "batched_durability_tests.rs"]
mod batched_durability_tests;

#[cfg(unix)]
#[path = "shared_handoff.rs"]
mod handoff;

#[path = "shared_attach.rs"]
mod attach;

#[path = "backup.rs"]
mod backup;
pub use backup::BackupForm;

#[cfg(test)]
#[path = "cancellation_bench.rs"]
mod cancellation_bench;

#[cfg(test)]
mod integrity_generation_tests {
    //! The integrity check reads an in-memory domain's catalog root, high-water and free list from
    //! the handle (spec/design/integrity-check.md §2), so they must belong to the version it pinned:
    //! a commit adopted after the pin makes `integrity_generation` refuse, and the check pins again.
    //! Mirrors the Go core's `stagedTxid` test. In-memory main only: an in-memory attachment's
    //! version does not advance per commit in any core, so its commits cannot be told apart yet
    //! (an open follow-on, spec/design/integrity-check.md §8).
    use super::*;

    fn run(db: &Database, sql: &str) {
        db.session(SessionOptions::default())
            .execute(sql, &[])
            .unwrap_or_else(|e| panic!("{sql}: {}", e.message));
    }

    fn generation_of(db: &Database, name: &str, txid: u64) -> Option<u32> {
        db.0.with_storage(name, |st| st.integrity_generation(txid))
            .unwrap()
            .map(|(g, _)| g.root.page)
    }

    fn version_of(db: &Database, name: &str) -> u64 {
        let (snap, attached, ..) = db.0.pin_latest();
        if name == "main" {
            snap.txid
        } else {
            attached[name].txid
        }
    }

    #[test]
    fn a_later_commit_supersedes_the_pinned_in_memory_generation() {
        let db = Database::default();
        for name in ["main"] {
            let before = version_of(&db, name);
            assert!(generation_of(&db, name, before).is_some(), "{name}: fresh");
            run(&db, &format!("CREATE TABLE {name}.t (id i32 PRIMARY KEY)"));
            let pinned = version_of(&db, name);
            assert_ne!(pinned, before, "{name}: a commit advances the version");
            let root = generation_of(&db, name, pinned).expect("the adopted version");
            // A commit after the pin: the accounting now belongs to the next version.
            run(&db, &format!("INSERT INTO {name}.t VALUES (1)"));
            assert_eq!(generation_of(&db, name, pinned), None, "{name}: superseded");
            let next = version_of(&db, name);
            let next_root = generation_of(&db, name, next).expect("the new version");
            assert_ne!(root, next_root, "{name}: the catalog moved");
            let report = db
                .integrity_check(name, &crate::IntegrityCheckOptions::default())
                .unwrap();
            assert!(report.ok(), "{name}: {:#?}", report.findings);
            assert_eq!(report.rows, 1);
        }
    }
}
