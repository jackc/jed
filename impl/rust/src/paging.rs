//! Shared paging context for a **file-backed** database (spec/design/pager.md §2/§3): the open
//! [`Pager`] plus the bounded leaf [`BufferPool`], shared by every table store and snapshot of one
//! database. Page ids are file-global (one page space per file), so there is exactly **one** pool and
//! one pager per database, behind `Arc<SharedPaging>` — a `TableStore`/`Snapshot` clone shares it.
//!
//! The read path faults a clean **leaf** through [`SharedPaging::fault_leaf`]: a pool hit returns the
//! cached node, a miss reads the page through the pager, decodes it (the node codec, format.rs) and
//! caches it, evicting under CLOCK when full. **No pins** (pager.md §4): eviction only drops the
//! cache entry, and a clean leaf is immutable so any in-flight `Arc` stays valid and a re-load is a
//! harmless duplicate. An in-memory database has no `SharedPaging` (it is fully resident).
//!
//! Not a §8 byte contract (pager.md §3): the pool changes *when* a page is resident, never *what* a
//! query observes — so each core realizes it idiomatically (like P5.3's per-core concurrency). The
//! pool internally locks only for hit/flight/CLOCK bookkeeping; the physical read takes the pager
//! lock separately, and checksum + PAX parsing run outside both locks. Commits still serialize with
//! the physical read through the pager lock.

use std::sync::{Arc, Mutex, MutexGuard};

use crate::bufferpool::BufferPool;
use crate::error::Result;
use crate::format::{Cap, LeafBlock, PageRef};
use crate::pager::Pager;
use crate::pmap::Node;

/// The default memory budget for the resident leaf cache, in **bytes** (256 MiB) — the
/// [`crate::OpenOptions::cache_bytes`] default (spec/design/pager.md §3, api.md §2.1). Sized so the
/// dominant case — a RAM-sized database (CLAUDE.md §9) — stays fully cache-resident under the
/// default; stated in bytes so the budget does not silently scale with a file's page size.
/// The pool charges each resident leaf what it holds against it ([`crate::bufferpool::Weigh`]).
pub(crate) const DEFAULT_CACHE_BYTES: usize = 256 * 1024 * 1024;

/// The buffer pool's byte budget for a `cache_bytes` setting: the setting itself, with `0` selecting
/// [`DEFAULT_CACHE_BYTES`] (api.md §2.1: an option's zero value is the default, never a one-leaf
/// cache). The pool keeps one leaf resident whatever the budget — the minimum to walk a root→leaf
/// path (pager.md §3).
pub(crate) fn cache_budget(cache_bytes: usize) -> usize {
    if cache_bytes == 0 {
        DEFAULT_CACHE_BYTES
    } else {
        cache_bytes
    }
}

const SCAN_WINDOW_BYTES: usize = 64 << 10;

/// The cursor owns the raw run. A shared node takes its own page so
/// retaining one leaf cannot keep the entire read window alive.
#[derive(Default)]
pub(crate) struct ScanWindow {
    pages: Vec<u32>,
    first: u32,
    buf: Vec<u8>,
}

impl ScanWindow {
    pub(crate) fn hint(&mut self, pages: &[PageRef]) {
        self.pages.clear();
        self.pages.extend(pages.iter().map(|p| p.page));
    }

    fn read(&mut self, paging: &SharedPaging, page: u32) -> Option<&[u8]> {
        let ps = paging.page_size as usize;
        let offset = page.wrapping_sub(self.first) as usize;
        if offset < self.buf.len() / ps {
            return Some(&self.buf[offset * ps..(offset + 1) * ps]);
        }
        let at = self.pages.iter().position(|&p| p == page)?;
        let mut count = 1;
        while count < SCAN_WINDOW_BYTES / ps
            && at + count < self.pages.len()
            && self.pages[at + count] as u64 == page as u64 + count as u64
        {
            count += 1;
        }
        if count < 2 {
            return None;
        }
        let mut pager = paging.pager.lock().expect("pager mutex poisoned");
        if !pager.coalesce_reads() || pager.read_run(page, count, &mut self.buf).is_err() {
            self.buf.clear();
            return None; // let the ordinary demand read report any error
        }
        drop(pager);
        self.first = page;
        Some(&self.buf[..ps])
    }
}

/// One database's pager + leaf buffer pool, shared (`Arc`) by all its stores and snapshots.
pub(crate) struct SharedPaging {
    pager: Mutex<Pager>,
    /// One reusable input page. Only overflow readers borrow it, and
    /// only while filling and consuming a chain. Never contains decoded values.
    overflow_page: Mutex<Vec<u8>>,
    pool: BufferPool<Node>,
    /// The store fetches several pages in one request (a page client): scans read ahead
    /// ([`prefetch_leaves`](Self::prefetch_leaves)).
    batches: bool,
    pub(crate) coalesce: bool,
    /// An encrypted database's page codec (spec/fileformat/encrypted.md): every body page read
    /// through this context is opened, and every commit page sealed, under its keys. `None` for a
    /// plaintext file and every in-memory or temp store.
    codec: Option<Arc<crate::crypto::PageCodec>>,
    /// The capacities the file's variant implies (format.md *Page model*, encrypted.md §1).
    cap: Cap,
    /// The file's page size, which read-ahead divides the byte budget by.
    page_size: u32,
    /// Deferral (spec/design/deferred-interior.md §9): the committed generation's remap list, which
    /// interior reads of the live generation resolve through. Set when an engine is loaded from a
    /// selected meta and by every commit.
    remap: Mutex<Arc<crate::format::RemapState>>,
}

impl SharedPaging {
    /// Wrap an open `pager` with a CLOCK pool whose resident leaves hold at most `capacity` bytes.
    pub(crate) fn new(pager: Pager, capacity: usize) -> Arc<SharedPaging> {
        SharedPaging::with_codec(pager, capacity, None)
    }

    /// [`new`](Self::new) for a file `codec` encrypts (`None`: plaintext).
    pub(crate) fn with_codec(
        pager: Pager,
        capacity: usize,
        codec: Option<Arc<crate::crypto::PageCodec>>,
    ) -> Arc<SharedPaging> {
        let batches = pager.batches_reads();
        let cap = Cap::of(pager.page_size(), codec.is_some());
        let page_size = pager.page_size();
        Arc::new(SharedPaging {
            coalesce: pager.coalesce_reads() && page_size as usize <= SCAN_WINDOW_BYTES / 2,
            pager: Mutex::new(pager),
            overflow_page: Mutex::new(Vec::new()),
            pool: BufferPool::new(capacity),
            batches,
            codec,
            cap,
            page_size,
            remap: Mutex::new(Arc::default()),
        })
    }

    /// The committed remap list (deferred-interior.md §9).
    pub(crate) fn remap(&self) -> Arc<crate::format::RemapState> {
        Arc::clone(&self.remap.lock().unwrap())
    }

    pub(crate) fn set_remap(&self, remap: Arc<crate::format::RemapState>) {
        *self.remap.lock().unwrap() = remap;
    }

    /// The database's page codec, when it is encrypted.
    pub(crate) fn codec(&self) -> Option<&Arc<crate::crypto::PageCodec>> {
        self.codec.as_ref()
    }

    /// The database's page capacities (plaintext or encrypted layout).
    pub(crate) fn cap(&self) -> Cap {
        self.cap
    }

    /// Read the body page `page` names and return its plaintext block: the stored bytes of a
    /// plaintext file, or an encrypted page checked against the pointer's tag and opened
    /// (encrypted.md §4) — the decryption runs outside the pager lock.
    pub(crate) fn read_body(&self, page: PageRef) -> Result<Vec<u8>> {
        let block = self
            .pager
            .lock()
            .expect("pager mutex poisoned")
            .read_block(page.page)?;
        self.open_block(page, block)
    }

    /// A chain owns its page buffer exclusively. Concurrent readers can
    /// take an empty buffer. Neither checksum nor decompression holds a lock.
    pub(crate) fn read_overflow<T>(
        &self,
        first: PageRef,
        len: usize,
        consume: impl FnOnce(std::borrow::Cow<'_, [u8]>) -> Result<T>,
    ) -> Result<T> {
        let mut block = std::mem::take(&mut *self.overflow_page.lock().unwrap());
        let result = crate::format::read_overflow_payload(
            first,
            len,
            self.cap,
            None,
            &mut block,
            |page, dst| {
                if self.codec.is_some() {
                    *dst = self.read_body(page)?;
                    return Ok(());
                }
                self.pager
                    .lock()
                    .expect("pager mutex poisoned")
                    .read_block_into(page.page, dst)
            },
            consume,
        );
        // Authenticated reads return a fresh plaintext block. Drop it here.
        if self.codec.is_none() {
            *self.overflow_page.lock().unwrap() = block;
        }
        result
    }

    /// [`read_body`](Self::read_body) as a shared buffer: a plaintext page is the host's own block
    /// when the host keeps one (the in-memory host), so a cached leaf shares it.
    pub(crate) fn read_body_shared(&self, page: PageRef) -> Result<Arc<Vec<u8>>> {
        let block = self
            .pager
            .lock()
            .expect("pager mutex poisoned")
            .read_block_shared(page.page)?;
        match &self.codec {
            None => Ok(block),
            Some(codec) => Ok(Arc::new(codec.open_body(page.page, &block, &page.tag)?)),
        }
    }

    fn open_block(&self, page: PageRef, block: Vec<u8>) -> Result<Vec<u8>> {
        match &self.codec {
            None => Ok(block),
            Some(codec) => codec.open_body(page.page, &block, &page.tag),
        }
    }

    /// Fault the clean **leaf** at `page` to a resident node, through the buffer pool: a hit returns
    /// the cached `Arc`, a miss reads + decodes the page (with this table's `col_types`) and caches
    /// it, evicting under CLOCK if full. A page id belongs to exactly one table, so caching by global
    /// page id with a caller-supplied decoder is consistent (pager.md §4).
    pub(crate) fn fault_leaf(
        self: &Arc<Self>,
        page: PageRef,
        shape: &Arc<crate::format::LeafShape>,
    ) -> Result<Arc<Node>> {
        self.fault_leaf_after(page, shape, 0, None)
    }

    pub(crate) fn fault_leaf_after(
        self: &Arc<Self>,
        page: PageRef,
        shape: &Arc<crate::format::LeafShape>,
        prior: usize,
        window: Option<&std::cell::RefCell<ScanWindow>>,
    ) -> Result<Arc<Node>> {
        let node = self.pool.get_or_load_after(page.page, prior, || {
            let mut window = window.map(|w| w.borrow_mut());
            let block = match window.as_mut().and_then(|w| w.read(self, page.page)) {
                Some(bytes) => match &self.codec {
                    Some(codec) => {
                        LeafBlock::Shared(Arc::new(codec.open_body(page.page, bytes, &page.tag)?))
                    }
                    None => LeafBlock::Window(bytes),
                },
                None => LeafBlock::Shared(self.read_body_shared(page)?),
            };
            // Packed decode (packed-leaf.md §5): retain the page block + PAX directories, decode no
            // values — a spillable value is reconstructed as an unfetched reference only when a
            // column the query touches is read. The shared `col_types` `Arc` is cloned into the leaf
            // (O(1)), so a resident leaf adds no per-leaf column-type copy (§9).
            crate::format::decode_leaf_node(
                block,
                page,
                Arc::clone(shape),
                Arc::downgrade(self),
                self.cap,
            )
        })?;
        // The pool is keyed by page alone, so a pointer into another tree's leaf can return a node
        // decoded for that tree's columns. Its directories were validated against those columns,
        // not these, so serving it would index regions that do not exist (storage.md §7).
        if let Some(packed) = &node.packed
            && !crate::format::same_leaf_shape(packed.shape(), shape)
        {
            return Err(crate::error::EngineError::new(
                crate::error::SqlState::DataCorrupted,
                "leaf page belongs to a different tree",
            ));
        }
        Ok(node)
    }

    /// Whether the leaf at `page` is resident in the pool (the integrity check serves a resident
    /// leaf from the pool rather than re-reading it, spec/design/integrity-check.md §5.1).
    pub(crate) fn leaf_resident(&self, page: u32) -> bool {
        self.pool.contains(page)
    }

    /// [`fault_leaf`](Self::fault_leaf) for a leaf whose page `block` the caller has already read
    /// and found to be a leaf: decoded and admitted to the pool as a fault would, without a second
    /// read.
    pub(crate) fn fault_leaf_block(
        self: &Arc<Self>,
        page: PageRef,
        shape: &Arc<crate::format::LeafShape>,
        block: Vec<u8>,
    ) -> Result<Arc<Node>> {
        let node = self.pool.get_or_load(page.page, move || {
            crate::format::decode_leaf_node(
                LeafBlock::Shared(Arc::new(block)),
                page,
                Arc::clone(shape),
                Arc::downgrade(self),
                self.cap,
            )
        })?;
        if let Some(packed) = &node.packed
            && !crate::format::same_leaf_shape(packed.shape(), shape)
        {
            return Err(crate::error::EngineError::new(
                crate::error::SqlState::DataCorrupted,
                "leaf page belongs to a different tree",
            ));
        }
        Ok(node)
    }

    /// Whether scans over this paging read ahead (spec/design/page-service.md §5.3).
    pub(crate) fn batches_reads(&self) -> bool {
        self.batches
    }

    /// Read ahead (spec/design/page-service.md §5.3): bring the leaves at `pages` that are not
    /// resident into the pool with one batched store read, decoded as a fault would decode them. At
    /// most a quarter of the pool is read ahead at once, so read-ahead cannot evict the leaf the scan
    /// is on. A failure is ignored: the fault that follows reads the page again and reports it.
    pub(crate) fn prefetch_leaves(
        self: &Arc<Self>,
        pages: &[PageRef],
        shape: &Arc<crate::format::LeafShape>,
    ) {
        if !self.batches {
            return;
        }
        let limit = (self.pool.capacity() / (self.page_size as usize).max(1) / 4).max(1);
        let missing: Vec<PageRef> = pages
            .iter()
            .copied()
            .filter(|page| !self.pool.contains(page.page))
            .take(limit)
            .collect();
        if missing.len() < 2 {
            return;
        }
        let indices: Vec<u32> = missing.iter().map(|p| p.page).collect();
        let Ok(blocks) = self
            .pager
            .lock()
            .expect("pager mutex poisoned")
            .read_blocks(&indices)
        else {
            return;
        };
        for (page, block) in missing.into_iter().zip(blocks) {
            let _ = self.pool.get_or_load(page.page, || {
                crate::format::decode_leaf_node(
                    LeafBlock::Shared(Arc::new(self.open_block(page, block)?)),
                    page,
                    Arc::clone(shape),
                    Arc::downgrade(self),
                    self.cap,
                )
            });
        }
    }

    /// Lock the pager for the commit write path (file.rs `persist` pwrites dirty pages + meta).
    pub(crate) fn pager(&self) -> MutexGuard<'_, Pager> {
        self.pager.lock().expect("pager mutex poisoned")
    }

    /// Drop any stale pool entry for a rewritten page (bufferpool.rs `invalidate`): a no-op unless a
    /// reclaim domain reused a freed page id, in which case the pool's prior decode must be evicted. This
    /// marks and detaches an in-flight decode as well as dropping a resident entry, closing the stale
    /// insertion race and making post-commit callers load fresh now that decode runs outside the pool
    /// lock. Commit paths call this after writing; the reader-liveness watermark ensures an old
    /// snapshot's page is never reused under that reader.
    pub(crate) fn invalidate(&self, page: u32) {
        self.pool.invalidate(page);
    }

    /// Drop every resident leaf (a page client whose owner invalidated its whole cache,
    /// spec/pageservice/README.md §3.2).
    pub(crate) fn invalidate_all(&self) {
        self.pool.invalidate_all();
    }

    /// Make every later access through this paging fail with `error` and close its store: a
    /// page-service owner that released ownership no longer touches the file
    /// (spec/pageservice/README.md §6.5). Leaves already in the pool still serve the snapshots that
    /// cached them.
    pub(crate) fn revoke(&self, error: crate::error::EngineError) {
        let mut pager = self.pager();
        drop(pager.swap_store(Box::new(crate::blockstore::RevokedBlockStore(error))));
        pager.poison();
    }

    /// The pool's byte budget — carried over to the replacement pool when compaction reopens the
    /// database (spec/design/api.md §2.6).
    pub(crate) fn capacity(&self) -> usize {
        self.pool.capacity()
    }

    /// Re-bound the pool to `capacity` bytes, evicting until the resident set fits (a spilled temp
    /// domain, spec/design/temp-tables.md §6).
    pub(crate) fn set_capacity(&self, capacity: usize) {
        self.pool.set_capacity(capacity);
    }

    /// The number of leaf pages currently resident in the pool — the gauge the public
    /// [`crate::Engine::resident_leaves`] reports and the `cache_pages` budget bounds (P6.4c,
    /// spec/design/pager.md §3).
    pub(crate) fn resident_leaves(&self) -> usize {
        self.pool.resident()
    }

    /// The bytes the resident leaves are charged together (≤ the budget, or one leaf).
    pub(crate) fn resident_bytes(&self) -> usize {
        self.pool.charged()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::blockstore::FileBlockStore;

    #[test]
    fn scan_window_stops_at_gaps_and_discards_partial_reads() {
        const PS: usize = 16384;
        let path = std::env::temp_dir().join(format!("jed_scan_window_{}.jed", std::process::id()));
        let mut image = vec![0; 11 * PS];
        image[8..12].copy_from_slice(&(PS as u32).to_be_bytes());
        for page in 2..11 {
            image[page * PS] = page as u8;
        }
        std::fs::write(&path, image).unwrap();
        let store = FileBlockStore::new(std::fs::File::open(&path).unwrap(), true);
        let paging = SharedPaging::new(Pager::from_store(Box::new(store)).unwrap(), PS);
        let mut w = ScanWindow::default();
        w.hint(&[2, 3, 4, 5, 6, 8, 9, 10, 11].map(PageRef::plain));
        assert_eq!(w.read(&paging, 2).unwrap()[0], 2);
        assert_eq!(w.buf.len(), SCAN_WINDOW_BYTES);
        assert_eq!(w.read(&paging, 3).unwrap()[0], 3);
        assert!(w.read(&paging, 6).is_none());
        assert!(w.read(&paging, 8).is_none()); // run ended beyond EOF
        assert!(w.buf.is_empty());
        assert_eq!(paging.read_body_shared(PageRef::plain(8)).unwrap()[0], 8);
        assert!(paging.read_body_shared(PageRef::plain(11)).is_err());
        drop(paging);
        std::fs::remove_file(path).unwrap();
    }
}
