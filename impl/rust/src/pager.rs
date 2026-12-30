//! Block-device pager — the host-independent storage policy (spec/design/pager.md) above the
//! [`BlockStore`](crate::blockstore) host seam (spec/design/hosts.md §3). It composes a `BlockStore`
//! kept open for the handle's life, expressing the rest of the core's page-level operations
//! (`read_block`/`write_block`/`reserve`/`sync`) over the host's byte device — converting a page index
//! to a byte offset (`index × page_size`), owning the 1 MiB preallocation chunk, and deciding which
//! durability barrier each step needs. The host (the file backing, [`FileBlockStore`](crate::blockstore))
//! is the only per-platform code below; everything here is identical across hosts (hosts.md §1).
//!
//! The whole-image load and the commit route through `read_block`/`write_block`; the bounded buffer
//! pool + lazy node loading that make the resident set bounded (P6.4b) read through this same
//! `read_block`. The **fault-injection seam** (spec/design/storage.md §7) lives here, not in the host
//! — it tests the *commit recipe*, which is host-independent (hosts.md §3).

use crate::blockstore::BlockStore;
use crate::error::{EngineError, Result, SqlState};
use std::collections::{BTreeMap, HashSet};
use std::sync::Arc;

/// The **maximum** file-growth step — ~1 MiB worth of pages. The file grows *geometrically*
/// (≈doubling its current size — [`Pager::reserve`]), so a small database's file stays proportional to
/// its data instead of jumping to a fixed 1 MiB; this caps a step so a large database never
/// over-reserves more than ~1 MiB of slack. Real, durably-allocated zero blocks let a steady-state
/// commit write its body into **already-allocated** space, so the per-commit `fdatasync`
/// ([`Pager::sync`]) carries **no** ext4 metadata-journaling for a file-size change — the
/// durable-commit win (spec/design/pager.md §7, TODO.md). A synchronous file commit covers
/// the allocation in its final barrier.
const PREALLOC_CHUNK_BYTES: u32 = 1024 * 1024;

/// The **minimum** file-growth step — 16 KiB worth of pages. Floors the geometric growth so a fresh
/// load does not `fsync` every page or two while the file is still tiny; above it the doubling does the
/// amortizing. Denominated in bytes (not pages) so it scales with `page_size` like the cap — at a
/// 64 KiB page size it bottoms out at a single page, at 256 B it is 64 pages, reserving the same
/// ~16 KiB either way.
const PREALLOC_FLOOR_BYTES: u32 = 16 * 1024;

/// The preallocation **cap** in **pages** for a file of `page_size` bytes: `max(1, 1 MiB / page_size)`.
fn prealloc_chunk_pages(page_size: u32) -> u32 {
    (PREALLOC_CHUNK_BYTES / page_size.max(1)).max(1)
}

/// The pages [`Pager::reserve`] adds in one step growing from `pages`: the current size, clamped to
/// the preallocation floor and cap (pager.md §7).
pub(crate) fn growth_step(pages: u32, page_size: u32) -> u32 {
    pages.clamp(
        prealloc_floor_pages(page_size),
        prealloc_chunk_pages(page_size),
    )
}

/// The preallocation **floor** in **pages** for a file of `page_size` bytes: `max(1, 16 KiB /
/// page_size)`. Always `≤ prealloc_chunk_pages` (16 KiB ≤ 1 MiB), so the clamp in [`Pager::reserve`]
/// is well-formed.
fn prealloc_floor_pages(page_size: u32) -> u32 {
    (PREALLOC_FLOOR_BYTES / page_size.max(1)).max(1)
}

/// A block device: fixed-size pages addressed by index, over a [`BlockStore`] host kept open for the
/// handle's life. One page at a time (storage.md §2); the demand-paging buffer pool (P6.4b) faults
/// pages in through [`Pager::read_block`].
pub(crate) struct Pager {
    store: Box<dyn BlockStore>,
    page_size: u32,
    /// The number of pages physically **allocated** on disk — the file length in pages, which the
    /// chunked preallocation ([`Pager::reserve`]) runs ahead of the committed high-water. A commit
    /// whose pages all fall below this never grows the file (storage.md §9). Distinct from the
    /// committed logical `page_count` the meta records: the slack pages in `[page_count,
    /// allocated_pages)` are unreferenced trailing zeros (no byte-contract impact — past the
    /// high-water).
    allocated_pages: u32,
    validation: Option<(Vec<u8>, Arc<HashSet<u32>>)>,
    acknowledged: Option<(u64, u32)>,
    adopted: Option<(u64, u32)>,
    needs_stabilize: bool,
    commit_in_progress: bool,
    poisoned: bool,
    /// Set on a page client's pager: the owner validated the meta it serves (or wrote it), so the
    /// client adopts it without re-reading its manifest pages (page-service.md §5.3).
    trust_meta: bool,
    /// Batched durability (validated-cow.md §4): the meta slot holding the newest durable meta;
    /// every commit writes the other one.
    floor_slot: u32,
    /// The local floor (validated-cow.md §4.2): the `txid` of the newest generation this pager
    /// knows durable. `0` until a generation is adopted that needs no stabilization. It only grows.
    floor_txid: u64,
    /// The CRC-64 digest of every body page (never a meta or manifest page) written by a commit
    /// after the floor, by page id — what a pending commit's manifest lists besides its own pages.
    /// Empty under synchronous = on.
    pending: BTreeMap<u32, u64>,
    /// Set when a commit of the current batch lowered the high-water (format.md *Trailing
    /// truncation*) and the file has not been shortened yet: the shrink waits for the barrier that
    /// makes the newest generation durable. `shrink_pages` is that newest generation's high-water.
    shrink_pending: bool,
    shrink_pages: u32,
    /// The file is the encrypted variant (spec/fileformat/encrypted.md): its meta's inline manifest
    /// holds fewer entries, which moves the relaxed batch cap.
    encrypted: bool,
    /// The armed one-shot commit fault — the **fault-injection seam** (spec/design/storage.md §7),
    /// `#[cfg(test)]` so it is **entirely absent from a production build** (zero footprint). `None`
    /// unless a test armed one with [`arm_fault`](Pager::arm_fault).
    #[cfg(test)]
    fault: Option<Fault>,
    /// Writes to **body** pages (index ≥ 2) seen since the fault was armed — drives `BodyWrite(n)`.
    #[cfg(test)]
    body_writes: u32,
    /// `sync()` calls seen since the fault was armed — drives `Sync(n)`.
    #[cfg(test)]
    syncs: u32,
}

/// A point in the commit write sequence at which the [fault-injection seam](Pager::arm_fault) can
/// simulate a crash (spec/design/storage.md §7). Pages 0/1 are always the meta slots and every
/// body/catalog page is ≥ 2 (format.md), so `MetaWrite` is identified by the page **index**, never by
/// counting body pages. Testing only.
#[cfg(test)]
#[derive(Clone, Copy, Debug)]
pub(crate) enum FaultPoint {
    /// The `n`-th write to a **body** page (index ≥ 2), 1-based, counted since the fault was armed —
    /// a clean crash mid-body, before publication.
    BodyWrite(u32),
    /// The write to a **meta** slot (index < 2), after body/manifest writes and before the flush.
    MetaWrite,
    /// The `n`-th `sync()` since arming (steady-state `1` = final commit barrier).
    Sync(u32),
}

/// A one-shot crash/tear the pager simulates at a chosen commit point — the **fault-injection seam**
/// (spec/design/storage.md §7). **Testing only** (`#[cfg(test)]`). Not a §8 byte contract: like the
/// buffer pool (pager.md §3), each core realizes it idiomatically; the cross-core contract is the
/// *recovery outcome*, not the mechanism.
#[cfg(test)]
#[derive(Clone, Copy, Debug)]
pub(crate) struct Fault {
    point: FaultPoint,
    /// For a write point: write this many **leading** bytes of the page before failing (a torn page);
    /// `None` = write nothing (a clean crash before the page lands). Ignored for `Sync`.
    tear_bytes: Option<usize>,
}

#[cfg(test)]
impl Fault {
    pub(crate) fn new(point: FaultPoint, tear_bytes: Option<usize>) -> Fault {
        Fault { point, tear_bytes }
    }
}

impl Pager {
    /// Adopt an already-open `store` as the byte backing, reading the page size from its meta header
    /// (offset 8, format.md). The host layer (`file.rs`) opens the host — mapping a missing path to
    /// `58P01` — and hands it here wrapped in a [`BlockStore`]. A store smaller than a meta header, or
    /// a zero page size, is `XX001`.
    pub(crate) fn from_store(mut store: Box<dyn BlockStore>) -> Result<Pager> {
        let size = store.size()?;
        if size < 12 {
            return Err(corrupt("database file smaller than a meta header"));
        }
        let header = store.read_at(0, 12)?;
        let page_size = u32::from_be_bytes([header[8], header[9], header[10], header[11]]);
        if !(256..=65536).contains(&page_size) || !page_size.is_power_of_two() {
            return Err(corrupt("zero page size in meta header"));
        }
        // The allocation high-water is the current file length in pages — already past the committed
        // page_count if a prior session preallocated slack (reused for free on this session's growth).
        let allocated_pages = (size / page_size as u64) as u32;
        Ok(Pager {
            store,
            page_size,
            allocated_pages,
            validation: None,
            acknowledged: None,
            adopted: None,
            needs_stabilize: false,
            commit_in_progress: false,
            poisoned: false,
            trust_meta: false,
            floor_slot: 0,
            floor_txid: 0,
            pending: BTreeMap::new(),
            shrink_pending: false,
            shrink_pages: 0,
            encrypted: false,
            #[cfg(test)]
            fault: None,
            #[cfg(test)]
            body_writes: 0,
            #[cfg(test)]
            syncs: 0,
        })
    }

    /// Replace the byte backing, returning the old one (compaction, spec/design/api.md §2.6): the
    /// caller closes a file before renaming its replacement over it by swapping in a
    /// [`ClosedBlockStore`](crate::blockstore::ClosedBlockStore), and swaps the reopened old file
    /// back if the rename fails.
    pub(crate) fn swap_store(&mut self, store: Box<dyn BlockStore>) -> Box<dyn BlockStore> {
        std::mem::replace(&mut self.store, store)
    }

    /// Move the store's bytes into `store` and adopt it, dropping the old backing — a session-local
    /// temp domain spilling from its in-RAM store to a scratch file (spec/design/temp-tables.md §6).
    /// The page layout is unchanged byte for byte, so every page id stays valid. Copies in bounded
    /// chunks; on an error the old store stays in place, untouched.
    pub(crate) fn migrate_store(&mut self, mut store: Box<dyn BlockStore>) -> Result<()> {
        const CHUNK: u64 = 1 << 20;
        let size = self.store.size()?;
        let mut offset = 0;
        while offset < size {
            let len = (size - offset).min(CHUNK) as usize;
            let bytes = self.store.read_at(offset, len)?;
            store.write_at(offset, &bytes)?;
            offset += len as u64;
        }
        self.store = store;
        Ok(())
    }

    /// Whether the backing skips its durability barrier (`fsync=off`).
    pub(crate) fn skips_sync(&self) -> bool {
        self.store.skips_sync()
    }

    /// Refuse every later commit: the storage this pager reads is gone or unknown, so the handle
    /// must be closed and reopened (a failed compaction after its rename, api.md §2.6).
    pub(crate) fn poison(&mut self) {
        self.poisoned = true;
    }

    /// Adopt meta pages without manifest validation (a page client, page-service.md §5.3).
    pub(crate) fn set_trust_meta(&mut self) {
        self.trust_meta = true;
    }

    pub(crate) fn trusts_meta(&self) -> bool {
        self.trust_meta
    }

    pub(crate) fn allocated_pages(&self) -> u32 {
        self.allocated_pages
    }

    pub(crate) fn cached_validation(&self, meta: &[u8]) -> Option<Arc<HashSet<u32>>> {
        self.validation
            .as_ref()
            .filter(|(bytes, _)| bytes == meta)
            .map(|(_, pages)| Arc::clone(pages))
    }

    pub(crate) fn cache_validation(&mut self, meta: &[u8], pages: Arc<HashSet<u32>>) {
        self.validation = Some((meta.to_vec(), pages));
    }

    /// Adopt the selected meta's generation. `floor_slot` is the slot it becomes the floor in once
    /// stabilized (validated-cow.md §3–§4): the selected slot, or `txid & 1` when both fully
    /// validated slots carry its txid (create, compaction), so the next commit writes the other slot as txid
    /// parity would. A newly adopted generation ends any pending batch.
    pub(crate) fn adopt_generation(
        &mut self,
        txid: u64,
        crc: u32,
        descriptor: bool,
        floor_slot: u32,
    ) {
        let generation = Some((txid, crc));
        if self.adopted != generation {
            self.adopted = generation;
            self.needs_stabilize = descriptor && self.acknowledged != generation;
            self.floor_slot = floor_slot;
            self.pending.clear();
            // Not the floor yet (validated-cow.md §4.2): this handle has run no barrier over the
            // generation, and cannot tell whether its writer did, nor whether a compacted or
            // created image's directory entry is durable.
        }
    }

    /// Reject failed writers before serialization can fault inherited pages. Serialization
    /// errors discard the working snapshot without starting a storage commit.
    pub(crate) fn check_commit(&self) -> Result<()> {
        if self.commit_requires_reopen() {
            return Err(EngineError::new(
                SqlState::IoError,
                "storage commit failed; close and reopen before writing",
            ));
        }
        Ok(())
    }

    pub(crate) fn commit_requires_reopen(&self) -> bool {
        self.poisoned || self.commit_in_progress
    }

    /// Begin after serialization succeeds, before the first reserve/write. A writer resumed
    /// after a process-only crash must stabilize its adopted generation before changing storage.
    pub(crate) fn begin_commit(&mut self) -> Result<()> {
        self.check_commit()?;
        self.commit_in_progress = true;
        self.stabilize()
    }

    /// Run the stabilizing barrier of an adopted generation, if it still awaits one
    /// (validated-cow.md §3): the generation is then the floor.
    pub(crate) fn stabilize(&mut self) -> Result<()> {
        if self.needs_stabilize {
            self.sync()?;
            self.needs_stabilize = false;
            self.acknowledged = self.adopted;
            if let Some((txid, _)) = self.adopted {
                self.raise_floor(txid);
            }
        }
        Ok(())
    }

    /// The local floor (validated-cow.md §4.2).
    pub(crate) fn floor_txid(&self) -> u64 {
        self.floor_txid
    }

    fn raise_floor(&mut self, txid: u64) {
        self.floor_txid = self.floor_txid.max(txid);
    }

    /// End a commit whose meta was never written: the pages it wrote are unreachable orphans of the
    /// committed state (beyond its high-water or in its free list), so the handle stays usable. Only
    /// the page-service owner calls it, for a client delta it rejected or aborted.
    pub(crate) fn abandon_commit(&mut self) {
        self.commit_in_progress = false;
    }

    /// Recover from a page client's commit the owner certainly did not commit (page-service.md
    /// §5.6): the failed send poisoned nothing durable, so the handle stays usable.
    pub(crate) fn recover_uncommitted(&mut self) {
        self.poisoned = false;
        self.commit_in_progress = false;
    }

    /// Drop any write the store buffered for a commit that failed (a page client's store).
    pub(crate) fn discard_pending(&mut self) {
        self.store.discard_pending();
    }

    /// Record a commit whose `meta` was written to `slot`. `durable` is whether its barrier ran
    /// (synchronous = on, or a page client's commit): the meta is then the floor and nothing is
    /// pending. A relaxed commit instead adds its own `dirty` manifest entries to the pending set
    /// (validated-cow.md §4).
    pub(crate) fn finish_commit(
        &mut self,
        meta: &[u8],
        slot: u32,
        durable: bool,
        dirty: &[(u32, u64)],
    ) {
        self.validation = None;
        let generation = Some((
            u64::from_be_bytes(meta[12..20].try_into().unwrap()),
            u32::from_be_bytes(meta[32..36].try_into().unwrap()),
        ));
        self.acknowledged = generation;
        self.adopted = generation;
        self.needs_stabilize = false;
        self.commit_in_progress = false;
        if durable {
            self.floor_slot = slot;
            self.pending.clear();
            if let Some((txid, _)) = generation {
                self.raise_floor(txid);
            }
            return;
        }
        for &(id, digest) in dirty {
            self.pending.insert(id, digest);
        }
    }

    /// The meta slot the next commit writes: the one not holding the floor (format.md, *Slot
    /// alternation*). Under synchronous = on this is `txid & 1`.
    pub(crate) fn commit_slot(&self) -> u32 {
        self.floor_slot ^ 1
    }

    /// Set the floor directly: `create`'s bootstrap image carries `txid` in both slots, so the floor
    /// slot is `txid & 1` (format.md, *Slot alternation*), and `create` made the image durable
    /// before returning, so `txid` is the local floor (validated-cow.md §4.2).
    pub(crate) fn set_created_floor(&mut self, txid: u64) {
        self.floor_slot = (txid & 1) as u32;
        self.raise_floor(txid);
    }

    /// Whether a relaxed batch is pending a flush.
    pub(crate) fn has_pending(&self) -> bool {
        !self.pending.is_empty()
    }

    /// The pending set in page order (validated-cow.md §4).
    pub(crate) fn pending_entries(&self) -> Vec<(u32, u64)> {
        self.pending
            .iter()
            .map(|(&id, &digest)| (id, digest))
            .collect()
    }

    /// Whether an adopted generation still awaits its stabilizing barrier.
    #[cfg(feature = "sim")]
    pub(crate) fn needs_stabilize(&self) -> bool {
        self.needs_stabilize
    }

    /// Whether a failed write or barrier poisoned this pager.
    pub(crate) fn is_poisoned(&self) -> bool {
        self.poisoned
    }

    /// A flush (validated-cow.md §4): one durable barrier makes every pending commit durable, so
    /// the newest meta — in the non-floor slot — becomes the floor. A failed barrier poisons the
    /// pager ([`sync`](Pager::sync)), so the next commit reports it. `shrink` lets a flush that
    /// follows a lowering commit shorten the file ([`settle_truncation`](Pager::settle_truncation)); a
    /// page client's `begin_write` flush passes `false` and leaves the shrink to the owner's next
    /// barrier (format.md *Trailing truncation*).
    pub(crate) fn flush_pending(&mut self, shrink: bool) -> Result<()> {
        if self.pending.is_empty() {
            return Ok(());
        }
        if self.poisoned {
            return Err(EngineError::new(
                SqlState::IoError,
                "database writer requires reopen after failed commit",
            ));
        }
        self.sync()?;
        self.floor_slot ^= 1;
        self.pending.clear();
        if let Some((txid, _)) = self.acknowledged {
            self.raise_floor(txid);
        }
        if shrink {
            self.shrink_after_barrier();
        }
        Ok(())
    }

    /// A waiter flush's barriers (validated-cow.md §4.2): afterwards the adopted generation is the
    /// floor. Stabilization and the pending set's flush each run their own barrier. A handle that
    /// has run no barrier since it adopted a generation with nothing pending (an opened image)
    /// runs one here, because only its own barrier proves that generation durable.
    pub(crate) fn flush_to_floor(&mut self) -> Result<()> {
        self.stabilize()?;
        self.flush_pending(true)?;
        if let Some((txid, _)) = self.adopted
            && self.floor_txid < txid
        {
            self.sync()?;
            self.raise_floor(txid);
        }
        Ok(())
    }

    /// Whether the pending set fills the inline manifest of one meta page: the batch cap, after
    /// which a flush follows (validated-cow.md §4).
    pub(crate) fn batch_cap_reached(&self) -> bool {
        let cap = crate::format::Cap::of(self.page_size, self.encrypted);
        self.pending.len() >= crate::format::manifest_capacities(self.page_size as usize, cap).0
    }

    /// Mark the file as the encrypted variant (set when it is unlocked or created encrypted).
    pub(crate) fn set_encrypted(&mut self) {
        self.encrypted = true;
    }

    /// Arm a one-shot commit fault (the **fault-injection seam**, spec/design/storage.md §7) and
    /// reset the since-arm counters, so the next commit's body-write / meta-write / `sync()` sequence
    /// triggers it. The fault auto-disarms when it fires. **Testing only.**
    #[cfg(test)]
    pub(crate) fn arm_fault(&mut self, fault: Fault) {
        self.fault = Some(fault);
        self.body_writes = 0;
        self.syncs = 0;
    }

    /// The page size fixed into this file's meta header (format.md) — the block width the demand-
    /// paged loader and fault path read at.
    pub(crate) fn page_size(&self) -> u32 {
        self.page_size
    }

    /// Reconcile the physical allocation high-water after another process appended to the file.
    /// This must run before a shared participant plans its own append; otherwise its stale local
    /// `allocated_pages` could ask the host to resize below the foreign process's real file length.
    pub(crate) fn refresh_allocated_pages(&mut self) -> Result<()> {
        let size = self.store.size()?;
        let pages = (size / self.page_size as u64) as u32;
        self.allocated_pages = self.allocated_pages.max(pages);
        Ok(())
    }

    /// Read one page (block `index`) — random access, the demand-paging read path (P6.4b). Converts
    /// the page index to a byte offset for the host's [`read_at`](BlockStore::read_at).
    pub(crate) fn read_block(&mut self, index: u32) -> Result<Vec<u8>> {
        self.store.read_at(
            index as u64 * self.page_size as u64,
            self.page_size as usize,
        )
    }

    pub(crate) fn coalesce_reads(&self) -> bool {
        self.store.coalesce_reads()
    }

    pub(crate) fn read_run(&mut self, first: u32, count: usize, buf: &mut Vec<u8>) -> Result<()> {
        self.store.read_into(
            first as u64 * self.page_size as u64,
            count * self.page_size as usize,
            buf,
        )
    }

    pub(crate) fn read_block_into(&mut self, index: u32, buf: &mut Vec<u8>) -> Result<()> {
        self.store.read_into(
            index as u64 * self.page_size as u64,
            self.page_size as usize,
            buf,
        )
    }

    /// [`read_block`](Pager::read_block) as a shared buffer — the in-memory host's stored block
    /// itself, so a cached leaf does not hold a second copy of its page.
    pub(crate) fn read_block_shared(&mut self, index: u32) -> Result<std::sync::Arc<Vec<u8>>> {
        self.store.read_shared(
            index as u64 * self.page_size as u64,
            self.page_size as usize,
        )
    }

    /// Read several pages in one store request when the store batches reads (a page client,
    /// spec/design/page-service.md §5.3), page by page otherwise.
    pub(crate) fn read_blocks(&mut self, indices: &[u32]) -> Result<Vec<Vec<u8>>> {
        self.store.read_pages(indices, self.page_size)
    }

    /// Whether the store fetches several pages in one request.
    pub(crate) fn batches_reads(&self) -> bool {
        self.store.batches_reads()
    }

    /// Write one page at block `index`. A synchronous commit on a local file can extend
    /// the file through these writes. Other callers reserve the high-water first.
    pub(crate) fn write_block(&mut self, index: u32, bytes: &[u8]) -> Result<()> {
        if self.poisoned {
            return Err(EngineError::new(SqlState::IoError, "storage is poisoned"));
        }
        let result = self.fault_on_write(index, bytes).and_then(|()| {
            self.store
                .write_at(index as u64 * self.page_size as u64, bytes)
        });
        if result.is_err() {
            self.poisoned = true;
        }
        result
    }

    /// The fault-injection seam's write hook (spec/design/storage.md §7). In a non-test build this is
    /// a no-op (`Ok(())`), so `write_block` carries **zero** fault-injection footprint in production.
    /// Under test, if an armed [`Fault`] targets this write it optionally performs a **torn** partial
    /// write, then disarms and returns an injected-crash error so `persist` aborts mid-commit.
    #[cfg(not(test))]
    #[inline]
    fn fault_on_write(&mut self, _index: u32, _bytes: &[u8]) -> Result<()> {
        Ok(())
    }

    #[cfg(test)]
    fn fault_on_write(&mut self, index: u32, bytes: &[u8]) -> Result<()> {
        let Some(fault) = self.fault else {
            return Ok(());
        };
        let hit = match fault.point {
            FaultPoint::MetaWrite => index < 2,
            FaultPoint::BodyWrite(n) => {
                if index >= 2 {
                    self.body_writes += 1;
                    self.body_writes == n
                } else {
                    false
                }
            }
            FaultPoint::Sync(_) => false,
        };
        if !hit {
            return Ok(());
        }
        self.fault = None; // one-shot
        if let Some(k) = fault.tear_bytes {
            let k = k.min(bytes.len());
            self.store
                .write_at(index as u64 * self.page_size as u64, &bytes[..k])?;
        }
        Err(injected_crash())
    }

    /// Both eager and staged growth use the same geometric steps, saturating at the u32 ceiling.
    fn growth_target(&self, min_pages: u32) -> u32 {
        let mut target = self.allocated_pages;
        while target < min_pages {
            target = target.saturating_add(growth_step(target, self.page_size));
        }
        target
    }

    /// Eagerly allocate and sync real zero blocks before writing (hosts.md §2.1).
    pub(crate) fn reserve(&mut self, min_pages: u32) -> Result<()> {
        if min_pages <= self.allocated_pages {
            return Ok(());
        }
        let target = self.growth_target(min_pages);
        if let Err(e) = self.store.set_size(target as u64 * self.page_size as u64) {
            self.poisoned = true;
            return Err(e);
        }
        self.allocated_pages = target;
        Ok(())
    }

    /// Write the body or auxiliary pages of a validated commit. Local synchronous writers
    /// can supply the bytes of a new extent directly, before the single publication barrier.
    pub(crate) fn write_commit_pages(
        &mut self,
        page_count: u32,
        pages: &[(u32, Vec<u8>)],
        relaxed: bool,
    ) -> Result<()> {
        if relaxed || !self.store.can_stage_growth() {
            self.reserve(page_count)?;
        }
        for (index, bytes) in pages {
            self.write_block(*index, bytes)?;
        }
        Ok(())
    }

    /// After the body, free list and manifest have supplied the extension, fill only the
    /// unused part of the last growth step (at most 1 MiB). A growing commit needs a full
    /// barrier even when the final page exactly fills the step (validated-cow.md §1).
    pub(crate) fn write_commit_meta(
        &mut self,
        slot: u32,
        meta: &[u8],
        high_water: u32,
        relaxed: bool,
    ) -> Result<()> {
        let grew = high_water > self.allocated_pages;
        let target = self.growth_target(high_water);
        if grew && target > high_water {
            let offset = u64::from(high_water) * u64::from(self.page_size);
            let slack = (target - high_water) * self.page_size;
            if let Err(e) = self.store.stage_slack(offset, slack as usize) {
                self.poisoned = true;
                return Err(e);
            }
        }
        self.write_block(slot, meta)?;
        if !relaxed {
            self.sync_commit(grew)?;
            self.allocated_pages = target;
        }
        Ok(())
    }

    /// Shorten the file after a commit lowered the committed high-water to `page_count` (format.md
    /// *Trailing truncation*): a file longer than `page_count` plus one growth step — the step
    /// [`reserve`](Pager::reserve) would add growing from `page_count` — is cut to exactly that, so the
    /// next growth after a shrink is already allocated (pager.md §7). Best effort: the commit is
    /// already durable, so a failed shrink leaves the file longer and the allocation high-water
    /// unchanged, which is harmless. Shrinking needs no barrier (hosts.md §2.1).
    pub(crate) fn trim_slack(&mut self, page_count: u32) {
        let target = page_count.saturating_add(growth_step(page_count, self.page_size));
        if self.allocated_pages <= target {
            return;
        }
        if self
            .store
            .set_size(target as u64 * self.page_size as u64)
            .is_ok()
        {
            self.allocated_pages = target;
        }
    }

    /// Record the high-water `page_count` a commit published. `lowered` is whether the commit
    /// lowered it (trailing truncation); `durable` is whether the commit's barrier ran. The file is
    /// shortened only after a barrier that covers the newest generation: at once for a durable
    /// commit, at the next flush for a relaxed one (validated-cow.md §4), so a shrink never reaches
    /// the disk while a batch is pending and the floor still needs the pages above the new high-water.
    pub(crate) fn settle_truncation(&mut self, page_count: u32, lowered: bool, durable: bool) {
        self.shrink_pending |= lowered;
        self.shrink_pages = page_count;
        if durable {
            self.shrink_after_barrier();
        }
    }

    /// Record the high-water of a page client's commit this owner published (page-service.md §6).
    /// A client commit never lowers the high-water, so it never sets a shrink, but it is now the
    /// newest generation: a shrink an owner commit deferred targets its high-water, so the flush that
    /// performs it never cuts the pages the client commit grew the file by (format.md *Trailing
    /// truncation*).
    pub(crate) fn note_client_commit(&mut self, page_count: u32) {
        self.shrink_pages = page_count;
    }

    /// Shorten the file to the newest generation's high-water plus one growth step when a commit
    /// since the last barrier lowered it. Called right after a successful barrier.
    fn shrink_after_barrier(&mut self) {
        if self.shrink_pending {
            self.shrink_pending = false;
            self.trim_slack(self.shrink_pages);
        }
    }

    /// The host durability barrier. A validated COW commit calls this once after writing its
    /// body, manifest, and meta; an adopted generation needs one additional stabilization call.
    /// Preallocated storage avoids a separate file-growth metadata flush in steady state.
    pub(crate) fn sync(&mut self) -> Result<()> {
        self.sync_commit(false)
    }

    fn sync_commit(&mut self, grew: bool) -> Result<()> {
        let result = self.fault_on_sync().and_then(|()| {
            if grew {
                self.store.sync_growth()
            } else {
                self.store.sync()
            }
        });
        if result.is_err() {
            self.poisoned = true;
        }
        result
    }

    /// The fault-injection seam's `sync()` hook (spec/design/storage.md §7) — a no-op in a non-test
    /// build. Under test, fails the `n`-th `sync()` since arming **before flushing** (the data is
    /// already written-through; only the durability barrier is skipped), then disarms.
    #[cfg(not(test))]
    #[inline]
    fn fault_on_sync(&mut self) -> Result<()> {
        Ok(())
    }

    #[cfg(test)]
    fn fault_on_sync(&mut self) -> Result<()> {
        if let Some(Fault {
            point: FaultPoint::Sync(n),
            ..
        }) = self.fault
        {
            self.syncs += 1;
            if self.syncs == n {
                self.fault = None; // one-shot
                return Err(injected_crash());
            }
        }
        Ok(())
    }
}

fn corrupt(msg: &str) -> EngineError {
    EngineError::new(SqlState::DataCorrupted, msg)
}

/// The error an armed [`Fault`] returns to abort `persist` mid-commit — a simulated crash, reported as
/// an ordinary I/O failure so the commit path rolls back exactly as a real write error would.
#[cfg(test)]
fn injected_crash() -> EngineError {
    EngineError::new(SqlState::IoError, "injected commit crash (fault injection)")
}
