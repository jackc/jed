//! In-memory storage seam (CLAUDE.md §9).
//!
//! A table's rows are held in a [`PMap`](crate::pmap) — a persistent (copy-on-write) ordered
//! map keyed by the primary-key encoding (spec/design/encoding.md), so iteration is in key
//! order (the order-preserving encoding makes that the correct logical order with no
//! comparator) **and** the whole store is an O(1) `Clone` that snapshots independently of its
//! source. That cheap, structurally-shared clone is what carries the §3 staging-buffer /
//! transaction model (spec/design/transactions.md §2): a `TableStore` clone is the committed
//! version a reader holds while a writer mutates its own copy.
//!
//! Since Phase 6 (P6.1) the [`PMap`] is the **page-backed B-tree**: its fan-out is size-driven,
//! so each entry's on-disk **weight** (record size) and the page payload `cap` (= `page_size − 16`)
//! govern when a node splits (spec/fileformat/format.md). The store holds the column types and
//! `cap` so it can compute weights ([`crate::format::record_size`]) the map itself never needs.

use crate::bufferpool::Weigh;
use crate::paging::ScanWindow;
use std::cell::{Cell, RefCell};
use std::sync::{Arc, Weak};

use crate::catalog::ColType;
use crate::compress_memo::CompressMemo;
use crate::cost::Meter;
use crate::error::Result;
use crate::paging::SharedPaging;
use crate::pmap::{IndexCursor, IndexEdit, KeyBound, LeafSource, Node, PMap};
use crate::staged_keys::StagedKeys;
use crate::value::{Unfetched, Value};

/// A stored row: one value per column, in column order.
pub type Row = Vec<Value>;

#[derive(Default)]
struct ScanState {
    bytes: Cell<usize>,
    window: RefCell<ScanWindow>,
}

/// The buffer-pool leaf source for one store (spec/design/pager.md §4): faults a clean leaf page
/// through this database's shared pool, decoding it with this table's column types. Built per call
/// from the store's `paging` + `col_types` (disjoint field borrows, so it composes with a `&mut`
/// mutation of `rows`). A store with no `paging` (in-memory) builds none and never faults.
struct PagedSource<'a> {
    scanned: Option<&'a ScanState>,
    paging: &'a Arc<SharedPaging>,
    shape: &'a Arc<crate::format::LeafShape>,
}

impl LeafSource for PagedSource<'_> {
    fn load_leaf(&self, page: crate::format::PageRef) -> Result<Arc<Node>> {
        let Some(scan) = self.scanned else {
            return self.paging.fault_leaf(page, self.shape);
        };
        let prior = scan.bytes.get();
        let node = self.paging.fault_leaf_after(
            page,
            self.shape,
            prior,
            self.paging.coalesce.then_some(&scan.window),
        )?;
        scan.bytes.set(prior.saturating_add(node.weigh()));
        Ok(node)
    }

    fn prefetches(&self) -> bool {
        self.paging.batches_reads() || (self.scanned.is_some() && self.paging.coalesce)
    }

    fn prefetch(&self, pages: &[crate::format::PageRef]) {
        if let Some(scan) = self.scanned {
            scan.window.borrow_mut().hint(pages);
        } else {
            self.paging.prefetch_leaves(pages, self.shape);
        }
    }
}

/// A **pull** scan cursor over a [`TableStore`]'s `(key, row)` pairs within a bound (the S3
/// streaming cursor, spec/design/streaming.md §4/§5). It **owns** an O(1) snapshot clone of the
/// store — the copy-on-write persistent map shares structure, so the clone pins the root and keeps
/// its pages alive for the cursor's whole life (transactions.md §5) — and an underlying
/// [`RangeCursor`] over that snapshot's map. Each [`next`](StoreScan::next) rebuilds the leaf source
/// from the owned snapshot's `paging`/`col_types` (the disjoint-field [`make_src`] discipline), so
/// the cursor borrows nothing and is `'static`: a streaming `Rows` can own it and outlive the handle
/// that produced it. Built by [`TableStore::store_scan`].
pub(crate) struct StoreScan {
    scanned: ScanState,
    store: TableStore,
    cursor: crate::pmap::RangeCursor,
}

impl StoreScan {
    /// The next in-bound `(key, row)` pair, or `None` at end. Yields the EXACT same sequence as the
    /// push [`scan_range`](TableStore::scan_range) / [`scan_range_rev`](TableStore::scan_range_rev)
    /// (the S2 contract). Faults a clean leaf through the snapshot's pool only when the traversal
    /// descends into it, so a caller that stops pulling early faults no leaves past the stop (the
    /// LIMIT short-circuit, cost.md §3). The returned row is **owned** (cloned out), eviction-safe
    /// under demand paging (pager.md §4), exactly like [`PMap::iter`].
    pub(crate) fn next(&mut self) -> Result<Option<(Vec<u8>, Row)>> {
        let src = scan_src(&self.store.paging, &self.store.shape, &self.scanned);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.cursor.next(src_ref)
    }

    /// SELECT's row-only pull: identical traversal without cloning an unused storage key.
    pub(crate) fn next_row(&mut self) -> Result<Option<Row>> {
        let src = scan_src(&self.store.paging, &self.store.shape, &self.scanned);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.cursor.next_row(src_ref)
    }

    /// [`next_row`](Self::next_row) into a caller-owned buffer, reusing its allocation (the read-ahead
    /// window's recycled rows, extensibility.md §4.2.1): `false` at the end. On error `out` holds a
    /// partial row the caller must discard.
    pub(crate) fn next_row_into(&mut self, out: &mut Row) -> Result<bool> {
        let src = scan_src(&self.store.paging, &self.store.shape, &self.scanned);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.cursor.next_row_into(src_ref, out)
    }

    pub(crate) fn col_types(&self) -> &[ColType] {
        self.store.col_types()
    }

    pub(crate) fn try_slot(
        &mut self,
        visit: impl FnOnce(&crate::pmap::Node, usize) -> Result<bool>,
    ) -> Result<bool> {
        let src = scan_src(&self.store.paging, &self.store.shape, &self.scanned);
        self.cursor
            .try_slot(src.as_ref().map(|s| s as &dyn LeafSource), visit)
    }

    pub(crate) fn fold_prefix(
        &mut self,
        width: usize,
        visit: &mut dyn FnMut(&crate::pmap::Node, std::ops::Range<usize>) -> Result<bool>,
    ) -> Result<()> {
        let src = scan_src(&self.store.paging, &self.store.shape, &self.scanned);
        self.cursor
            .fold_prefix(src.as_ref().map(|s| s as &dyn LeafSource), width, visit)
    }

    /// Materialize the unfetched values in the columns `mask` selects, in place, through the snapshot's
    /// pager (large-values.md §14) — the per-row resolve step of a streaming pipeline. Delegates to the
    /// owned snapshot store, so it reads through the same pinned pages the scan walks.
    pub(crate) fn resolve_columns(&self, row: &mut Row, mask: &[bool]) -> Result<()> {
        self.store.resolve_columns(row, mask)
    }
}

enum PointState {
    Deferred(Vec<u8>),
    Prefetched(Option<Row>),
    Done,
}

/// A one-row, row-only point cursor. Spillable touched rows may be prefetched while computing the
/// existing up-front cost block; fixed-width probes defer their one descent to first pull, preserving
/// early-drop and corruption timing.
pub(crate) struct PointStoreScan {
    store: TableStore,
    state: PointState,
}

impl PointStoreScan {
    pub(crate) fn next_row(&mut self) -> Result<Option<Row>> {
        let state = std::mem::replace(&mut self.state, PointState::Done);
        match state {
            PointState::Deferred(key) => self.store.get(&key),
            PointState::Prefetched(row) => Ok(row),
            PointState::Done => Ok(None),
        }
    }

    pub(crate) fn resolve_columns(&self, row: &mut Row, mask: &[bool]) -> Result<()> {
        self.store.resolve_columns(row, mask)
    }
}

/// Build the leaf source from a store's paging context + column types (disjoint from `rows`). Free
/// function (not a `&self` method) so the borrow is of `paging`/`col_types` only — `rows` stays free
/// to be mutated alongside it.
fn make_src<'a>(
    paging: &'a Option<Arc<SharedPaging>>,
    shape: &'a Arc<crate::format::LeafShape>,
) -> Option<PagedSource<'a>> {
    paging.as_ref().map(|p| PagedSource {
        paging: p,
        shape,
        scanned: None,
    })
}

// The cursor owns the counter across pulls. Page-service prefetch keeps
// its existing batched admission policy.
fn scan_src<'a>(
    paging: &'a Option<Arc<SharedPaging>>,
    shape: &'a Arc<crate::format::LeafShape>,
    scanned: &'a ScanState,
) -> Option<PagedSource<'a>> {
    let mut src = make_src(paging, shape)?;
    if !src.paging.batches_reads() {
        src.scanned = Some(scanned);
    }
    Some(src)
}

/// One pinned table leaf per index walk. The consumer borrows it until
/// the next lookup, so retaining the hint costs no extra Arc operations.
pub(crate) struct IndexSlots<'a> {
    rows: &'a PMap,
    src: Option<PagedSource<'a>>,
    leaf: Option<Arc<Node>>,
    base: isize,
    misses: u8,
}

impl IndexSlots<'_> {
    pub(crate) fn locate(&mut self, key: &[u8]) -> Result<(&Node, usize)> {
        self.lookup(key)?.ok_or_else(|| {
            crate::error::EngineError::data_corrupted("an index entry references a stored row")
        })
    }

    /// A primary key join can miss. A secondary fetch cannot. Both
    /// can keep a leaf pinned and test a predicted slot for local keys.
    pub(crate) fn lookup(&mut self, key: &[u8]) -> Result<Option<(&Node, usize)>> {
        // Low bytes only suggest a position. Always verify the entire
        // encoded key, including for repeated or variable-width probes.
        let end = key.len();
        let word = if end >= 2 {
            u16::from_be_bytes([key[end - 2], key[end - 1]]) as isize
        } else {
            key.first().copied().unwrap_or_default() as isize
        };
        // Scattered keys should not pay two searches on every lookup.
        // After two misses sample only the next 32-entry window.
        if self.misses < 2
            && let Some(leaf) = self.leaf.as_deref()
        {
            let guess = (word - self.base) as usize;
            let hit = if guess < leaf.len() && leaf.cmp_key_at(guess, key).is_eq() {
                Some(guess)
            } else {
                leaf.search(key).ok()
            };
            if let Some(i) = hit {
                self.base = word - i as isize;
                self.misses = 0;
                return Ok(Some((self.leaf.as_deref().unwrap(), i)));
            }
        }
        self.misses = (self.misses + 1) % 32;
        let src = self.src.as_ref().map(|s| s as &dyn LeafSource);
        let (slot, _) = self.rows.point_slot(key, src)?;
        Ok(slot.map(|(leaf, i)| {
            self.base = word - i as isize;
            (&**self.leaf.insert(leaf), i)
        }))
    }

    fn descend(&mut self, key: &[u8], missing: &'static str) -> Result<(&Node, usize)> {
        let src = self.src.as_ref().map(|s| s as &dyn LeafSource);
        let (slot, _) = self.rows.point_slot(key, src)?;
        slot.map(|(leaf, i)| (&**self.leaf.insert(leaf), i))
            .ok_or_else(|| crate::error::EngineError::data_corrupted(missing))
    }
}

/// A join edge borrows one immutable index and holds at most one
/// verified leaf, independent of the number or fanout of its probes.
pub(crate) struct IndexProbes<'a> {
    store: &'a TableStore,
    height: usize,
    last: Option<(crate::pmap::LeafRoute<'a>, Arc<Node>, (usize, usize))>,
}

impl IndexProbes<'_> {
    pub(crate) fn fold(
        &mut self,
        bound: &mut KeyBound,
        width: usize,
        m: &mut Meter,
        visit: &mut dyn FnMut(&Node, std::ops::Range<usize>, &mut Meter) -> Result<bool>,
    ) -> Result<()> {
        let store = self.store;
        if !self
            .last
            .as_ref()
            .is_some_and(|(route, _, _)| route.contains(bound))
        {
            let Some(route) = store.rows.single_leaf(bound) else {
                m.charge_block(store.overlap_node_count(bound), 0);
                return store
                    .store_scan(std::mem::take(bound), false)
                    .fold_prefix(width, &mut |leaf, span| visit(leaf, span, m));
            };
            m.charge_block(self.height, 0);
            let src = make_src(&store.paging, &store.shape);
            let leaf = route.load(src.as_ref().map(|s| s as &dyn LeafSource))?;
            self.last = Some((route, leaf, (0, 0)));
        } else {
            m.charge_block(self.height, 0);
        }
        let (_, leaf, span) = self.last.as_mut().unwrap();
        *span = bound.probe_window(leaf, *span);
        let (start, end) = *span;
        for i in (start..end).step_by(width) {
            if !visit(leaf, i..end.min(i + width), m)? {
                break;
            }
        }
        Ok(())
    }
}

/// GIN postings arrive in storage order. Test the far edge of the pinned
/// leaf before searching it. A hit still pays for a logical point descent.
pub(crate) struct GinSlots<'a> {
    slots: IndexSlots<'a>,
    store: &'a TableStore,
    height: usize,
    spillable: Option<&'a [bool]>,
    reverse: bool,
}

impl GinSlots<'_> {
    pub(crate) fn locate(&mut self, key: &[u8]) -> Result<(&Node, usize, usize, usize)> {
        let hit = self.slots.leaf.as_ref().and_then(|leaf| {
            let past = if self.reverse {
                leaf.cmp_key_at(0, key).is_gt()
            } else {
                leaf.cmp_key_at(leaf.len() - 1, key).is_lt()
            };
            if past { None } else { leaf.search(key).ok() }
        });
        let (leaf, i) = match hit {
            Some(i) => (self.slots.leaf.as_deref().unwrap(), i),
            None => self
                .slots
                .descend(key, "a GIN entry references a stored row")?,
        };
        if let Some(mask) = self.spillable {
            let u = leaf.record_scan_units(i, &self.store.shape, self.store.cap, mask);
            return Ok((leaf, i, self.height + u.pages, u.decompress));
        }
        Ok((leaf, i, self.height, 0))
    }
}

// Interleaved secondary entries may revisit a small neighborhood of
// primary keys. Predict a slot from the low bytes but always verify the
// complete key. A miss takes the existing exact point-lookup path.
const INTEGER_HINTS: usize = 128;
pub(crate) struct IntegerIndexSlots<'a> {
    slots: IndexSlots<'a>,
    hints: Vec<Option<(Arc<Node>, isize)>>,
    max_bytes: usize,
    misses: u8,
}

impl IntegerIndexSlots<'_> {
    #[inline]
    pub(crate) fn integer(
        &mut self,
        key: &[u8],
        col: usize,
        ty: crate::types::ScalarType,
    ) -> Result<Option<i64>> {
        if self.misses >= 64 || self.hints.is_empty() || key.len() < 2 {
            let (node, slot) = self.slots.locate(key)?;
            return Ok(node.integer_at(slot, col, ty));
        }
        let n = key.len();
        let word = u16::from_be_bytes([key[n - 2], key[n - 1]]) as usize;
        let hint = &mut self.hints[(word >> 5) & (INTEGER_HINTS - 1)];
        if let Some((leaf, base)) = hint {
            let slot = (word as isize - *base) as usize;
            if slot < leaf.len() && leaf.cmp_key_at(slot, key).is_eq() {
                self.misses = 0;
                return Ok(leaf.integer_at(slot, col, ty));
            }
        }
        self.misses += 1;
        let (leaf, slot) = self.slots.locate(key)?;
        let value = leaf.integer_at(slot, col, ty);
        if leaf
            .packed
            .as_ref()
            .is_some_and(|p| p.held() <= self.max_bytes)
        {
            *hint = Some((
                Arc::clone(self.slots.leaf.as_ref().unwrap()),
                word as isize - slot as isize,
            ));
        }
        Ok(value)
    }
}

/// A single table's rows, keyed by encoded primary key. Cloning is O(1) and yields an
/// independent snapshot (the [`PMap`] shares structure; mutating one leaves the other
/// untouched) — the foundation of the transaction model (spec/design/transactions.md §2).
#[derive(Clone)]
pub struct TableStore {
    rows: PMap,
    /// An unmodified GiST index owns a disk root instead of a flat key store.
    pub(crate) disk_gist: Option<Arc<crate::gist::disk::DiskGist>>,
    /// Writer's private GiST root. Only a first fill or bulk build uses
    /// flat keys. A later edit copies just the affected branches.
    pub(crate) resident_gist: Option<Arc<crate::gist::GistTree>>,
    /// Next synthetic rowid for a table with no primary key. Monotonic — never
    /// reused, so a DELETE-then-INSERT cannot collide with a freed key. Unused for
    /// tables that have a primary key. Reconstructed on load (spec/fileformat).
    next_rowid: i64,
    /// Page payload capacity `C = page_size − 16` (`PAGE_HEADER`) — the split threshold for the
    /// page-backed B-tree (spec/fileformat/format.md). Fixed for the life of the database.
    cap: crate::format::Cap,
    /// The table's resolved column types ([`ColType`] — a scalar, or a composite resolved to its
    /// field-type tree), for the value codec and for computing each row's on-disk record weight
    /// ([`crate::format::record_size`]). `Arc` so a snapshot clone stays O(1).
    col_types: Arc<Vec<ColType>>,
    /// The leaf column-class shape (`{fixed, var}` counts — spec/fileformat/format.md v24 "Leaf
    /// node"), derived once from `col_types`: the B+tree's leaf-overhead arithmetic needs it on
    /// every size-driven split/merge decision without seeing the types themselves.
    shape: Arc<crate::format::LeafShape>,
    /// The shared pager + leaf buffer pool for a **file-backed** database (spec/design/pager.md):
    /// the read/mutation path faults `OnDisk` leaves through it. `None` for an in-memory database
    /// and for a table created in-session (fully resident until the file is reopened); attached by
    /// the demand-paged file load. `Arc` so a snapshot clone shares the one pool per database.
    paging: Option<Arc<SharedPaging>>,
    /// The stored bytes ([`crate::format::record_footprint`]) of the record versions written since
    /// this store was last published that it still holds — the transaction's pending writes
    /// (spec/design/memory.md §7). Net: replacing or removing a version written since publication
    /// returns that version's bytes. It travels with the store, so discarding a working snapshot
    /// discards it too; a commit clears it before publishing.
    staged: i64,
    /// The stored bytes an overwrite or removal returns, by key (memory.md §7.1).
    /// A snapshot shares the directory until the first write.
    staged_keys: StagedKeys,
    /// Whether writes record their key in `staged_keys` — set by the executor before each write
    /// from the session's budget (memory.md §7.1). A version written without it is counted but not
    /// recorded, so a later rewrite of it is counted again.
    net: bool,
    /// The writing transaction's compression memo ([`crate::compress_memo`]), lent by the executor
    /// with each write like `net`: the B-tree weight and the commit encoder plan this store's
    /// records with it. A `Weak` handle, so the store never keeps the memo alive — once the
    /// transaction ends it is dead, and a published or discarded store holds nothing.
    memo: Weak<CompressMemo>,
}

impl TableStore {
    /// An index stores zero value columns. Its kind determines the leaf
    /// separator policy, including after a reopen or a rebuild.
    pub(crate) fn new_index(cap: crate::format::Cap, kind: crate::catalog::IndexKind) -> Self {
        Self::with_shape(cap, crate::format::LeafShape::index(kind))
    }

    /// A new empty store for a **table**'s data tree: `pk` is its primary key's member ordinals in
    /// key order (empty for a table keyed by its synthetic rowid). The key decides the leaf layout
    /// (spec/fileformat/format.md "Leaf node"): whether keys have one length, and which leading
    /// key columns a leaf does not store.
    pub(crate) fn new_table(
        cap: crate::format::Cap,
        col_types: Vec<ColType>,
        pk: &[usize],
    ) -> Self {
        Self::with_shape(
            cap,
            Arc::new(crate::format::LeafShape::table(col_types, pk)),
        )
    }

    /// A new empty store for a tree of this leaf shape.
    pub(crate) fn with_shape(
        cap: crate::format::Cap,
        shape: Arc<crate::format::LeafShape>,
    ) -> Self {
        TableStore {
            rows: PMap::new(),
            disk_gist: None,
            resident_gist: None,
            next_rowid: 0,
            cap,
            col_types: shape.col_types.clone(),
            shape,
            paging: None,
            staged: 0,
            staged_keys: StagedKeys::default(),
            net: false,
            memo: Weak::new(),
        }
    }

    /// Replace the table's resolved column types with an equivalent re-resolution — after `ALTER
    /// TYPE … ADD VALUE` gave an enum column a new label table (spec/design/enum.md §3). The leaf
    /// layout is unchanged (an enum column is variable-width whatever its labels), so the tree and
    /// every resident leaf stay as they are; only values decoded from now on see the new labels.
    pub(crate) fn replace_col_types(&mut self, col_types: Vec<ColType>, pk: &[usize]) {
        let shape = Arc::new(crate::format::LeafShape::table(col_types, pk));
        self.col_types = shape.col_types.clone();
        self.shape = shape;
    }

    /// An empty store with this store's shape and paging — `TRUNCATE` (spec/design/grammar.md §65) and
    /// the commit-time emptying of an `ON COMMIT DELETE ROWS` temp table (temp-tables.md §5.1). The synthetic rowid counter carries
    /// over (it is monotonic, never reused); nothing is staged, since nothing is written.
    pub(crate) fn truncated(&self) -> TableStore {
        TableStore {
            rows: PMap::new(),
            disk_gist: None,
            resident_gist: None,
            next_rowid: self.next_rowid,
            cap: self.cap,
            col_types: self.col_types.clone(),
            shape: self.shape.clone(),
            paging: self.paging.clone(),
            staged: 0,
            staged_keys: StagedKeys::default(),
            net: self.net,
            memo: self.memo.clone(),
        }
    }

    /// An empty store with this store's shape and paging whose synthetic rowid counter restarts at
    /// 0 — a materialized view's table half emptied for a refresh (materialized-views.md §3.1),
    /// PostgreSQL's new heap.
    pub(crate) fn emptied(&self) -> TableStore {
        TableStore {
            next_rowid: 0,
            ..self.truncated()
        }
    }

    /// Attach this database's shared paging context (the demand-paged file load, format.rs): the
    /// store's `OnDisk` leaves now fault through the pool. One pool per database, shared by every
    /// store and snapshot.
    pub(crate) fn attach_paging(&mut self, paging: Arc<SharedPaging>) {
        self.paging = Some(paging);
    }

    /// This database's shared paging context, when the store is paged.
    pub(crate) fn paging(&self) -> Option<&SharedPaging> {
        self.paging.as_deref()
    }

    /// This row's on-disk record size — the weight the page-backed B-tree splits on. Accounts for
    /// out-of-line spill at `cap` (an externalized value weighs its pointer, not its full body —
    /// spec/design/large-values.md §12), so split points match the serialized pages.
    /// Also returns the record's stored bytes, the pending-write measure (memory.md §7).
    fn weight(&self, key: &[u8], row: &Row) -> (u32, i64) {
        let memo = self.memo.upgrade();
        let (size, stored) =
            crate::format::record_footprint(&self.shape, key, row, self.cap, memo.as_deref());
        (size as u32, stored as i64)
    }

    /// Lend the writer's compression memo to the tree edit that follows, for the leaf-size
    /// arithmetic's disposition plans ([`crate::compress_memo::lend_to_tree`]). Only a tree whose
    /// leaf sizes depend on string or array content plans there.
    fn lend_memo(&self) -> Option<crate::compress_memo::TreeLoan> {
        (!self.shape.item_cols.is_empty())
            .then(|| crate::compress_memo::lend_to_tree(self.memo.upgrade()))
    }

    /// An existing private tree is authoritative even during staging, when
    /// the statement-visible tree still represents the original snapshot.
    pub(crate) fn writer_gist(
        &self,
        ops: &[crate::gist::GistOpclass],
    ) -> Result<Arc<crate::gist::GistTree>> {
        if let Some(tree) = &self.resident_gist {
            if tree.ops != ops {
                return Err(crate::error::EngineError::data_corrupted(
                    "GiST operator class changed without rebuilding the index",
                ));
            }
            return Ok(tree.clone());
        }
        let entries = self.iter_entries()?;
        let tree = crate::gist::build_from_leaf_keys(
            ops,
            self.cap.gist_node(),
            entries.iter().map(|(k, _)| k.as_slice()),
        )?;
        Ok(Arc::new(tree))
    }

    /// Discard the bulk-build keys. A tree emptied during a statement stays
    /// mutable until the statement ends, so replacements can reuse a leaf.
    pub(crate) fn install_writer_gist(&mut self, tree: Arc<crate::gist::GistTree>) {
        self.rows = PMap::new();
        self.disk_gist = None;
        self.resident_gist = (!tree.is_empty()).then_some(tree);
    }

    fn edit_gist(&mut self, key: &[u8], insert: bool, meter: &mut Meter) -> Result<bool> {
        let mut tree = if let Some(disk) = &self.disk_gist {
            crate::gist::GistTree::from_disk(disk.clone())
        } else {
            self.resident_gist
                .as_deref()
                .expect("GiST edit without a root")
                .clone()
        };
        if !tree.edit(key, insert, meter, self.cap)? {
            return Ok(false);
        }
        self.resident_gist = Some(Arc::new(tree));
        self.disk_gist = None;
        Ok(true)
    }

    pub(crate) fn publish_gist(&mut self, tree: Arc<crate::gist::disk::DiskGist>) {
        self.rows = PMap::new();
        self.resident_gist = None;
        self.disk_gist = Some(tree);
    }

    /// An established GiST root takes a metered path edit. A first fill
    /// collects flat entries for the bulk build, like an ordinary index.
    pub(crate) fn insert_index_entry(&mut self, key: Vec<u8>, meter: &mut Meter) -> Result<bool> {
        if self.disk_gist.is_none() && self.resident_gist.is_none() {
            return self.insert(key, Vec::new());
        }
        let (_, stored) = self.weight(&key, &Vec::new());
        let inserted = self.edit_gist(&key, true, meter)?;
        if inserted {
            self.stage(&key, stored);
        }
        Ok(inserted)
    }

    pub(crate) fn remove_index_entry(&mut self, key: &[u8], meter: &mut Meter) -> Result<bool> {
        if self.disk_gist.is_none() && self.resident_gist.is_none() {
            return self.remove(key);
        }
        let removed = self.edit_gist(key, false, meter)?;
        if removed {
            self.unstage(key);
        }
        Ok(removed)
    }

    /// Insert a row under its encoded key. Returns `Ok(false)` if the key already exists
    /// (primary-key uniqueness); the caller decides how to surface that. May fault the target leaf
    /// through the buffer pool (an I/O error then propagates).
    pub fn insert(&mut self, key: Vec<u8>, row: Row) -> Result<bool> {
        debug_assert!(self.disk_gist.is_none() && self.resident_gist.is_none());
        let (w, stored) = self.weight(&key, &row);
        // The tree takes the key; staging names it only while staged keys are recorded.
        let staged_key = self.net.then(|| Arc::from(key.as_slice()));
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        let _memo = self.lend_memo();
        // One descent both finds an existing key and inserts an absent one.
        if !self
            .rows
            .insert_absent(key, row, w, self.cap, &self.shape, src_ref)?
        {
            return Ok(false);
        }
        drop(src);
        self.stage_owned(staged_key, stored);
        Ok(true)
    }

    /// The net stored bytes of the versions written since this store was last published (memory.md
    /// §7).
    pub(crate) fn staged_bytes(&self) -> i64 {
        self.staged
    }

    /// Record (or stop recording) staged keys for the writes that follow (memory.md §7.1).
    pub(crate) fn set_net_staging(&mut self, net: bool) {
        self.net = net;
    }

    /// Lend the writing transaction's compression memo to the writes that follow, and to the
    /// commit that encodes them ([`crate::compress_memo`]).
    pub(crate) fn set_compress_memo(&mut self, memo: Weak<CompressMemo>) {
        self.memo = memo;
    }

    /// The compression memo the store's writer lent it, while that transaction lives.
    pub(crate) fn compress_memo(&self) -> Option<Arc<CompressMemo>> {
        self.memo.upgrade()
    }

    /// Whether the store changed since publication (it holds staging state to clear).
    pub(crate) fn has_staging(&self) -> bool {
        self.staged != 0 || !self.staged_keys.is_empty()
    }

    /// Forget the staged bytes — the store is being published by a commit (memory.md §7).
    pub(crate) fn clear_staged(&mut self) {
        self.staged = 0;
        self.staged_keys.clear();
    }

    /// Forget which staged version each key holds, keeping the balance (memory.md §7.2): a savepoint
    /// frame now shares those versions, so a later rewrite or delete cannot release them.
    pub(crate) fn forget_staged_keys(&mut self) {
        self.staged_keys.clear();
    }

    /// Whether the store records any staged key.
    pub(crate) fn has_staged_keys(&self) -> bool {
        !self.staged_keys.is_empty()
    }

    /// Record `key`'s new version as staged with `stored` bytes, returning the bytes of the staged
    /// version it displaces, if any (memory.md §7.1): the pending bytes are net.
    fn stage(&mut self, key: &[u8], stored: i64) {
        self.stage_owned(self.net.then(|| Arc::from(key)), stored);
    }

    /// An unlimited write counts its bytes without remembering the key.
    fn stage_owned(&mut self, key: Option<Arc<[u8]>>, stored: i64) {
        let old = key.and_then(|k| self.staged_keys.insert(k, stored));
        self.staged = self.staged.saturating_add(stored) - old.unwrap_or(0);
    }

    /// Return the bytes of `key`'s staged version, if it has one (memory.md §7.1).
    fn unstage(&mut self, key: &[u8]) {
        self.staged -= self.staged_keys.remove(key).unwrap_or(0);
    }

    /// Allocate the next monotonic rowid (for a table with no primary key) and
    /// advance the counter. Never returns a previously-issued value.
    pub fn alloc_rowid(&mut self) -> i64 {
        let r = self.next_rowid;
        self.next_rowid += 1;
        r
    }

    /// Ensure the rowid counter is at least `n` (used on load to set it past every
    /// rowid already present, so future inserts don't collide).
    pub fn bump_rowid_to(&mut self, n: i64) {
        if n > self.next_rowid {
            self.next_rowid = n;
        }
    }

    pub(crate) fn next_rowid(&self) -> i64 {
        self.next_rowid
    }

    /// Replace the row stored at an existing key (UPDATE). The key is unchanged, so
    /// key order and the rowid counter are untouched. The caller only replaces keys it
    /// just found, so the overwrite always lands on a present key. May fault the target leaf.
    pub fn replace(&mut self, key: &[u8], row: Row) -> Result<()> {
        self.resident_gist = None;
        let (w, stored) = self.weight(key, &row);
        self.stage(key, stored);
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        let _memo = self.lend_memo();
        // The replaced row is not used, so the leaf need not decode it.
        self.rows
            .put(key.to_vec(), row, w, self.cap, &self.shape, src_ref)?;
        Ok(())
    }

    /// Remove the row at `key` (DELETE). Returns whether a row was present. May fault leaves the
    /// delete descends into / rebalances against.
    pub fn remove(&mut self, key: &[u8]) -> Result<bool> {
        debug_assert!(self.disk_gist.is_none() && self.resident_gist.is_none());
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        let _memo = self.lend_memo();
        let removed = self.rows.delete(key, self.cap, &self.shape, src_ref)?;
        if removed {
            self.unstage(key);
        }
        Ok(removed)
    }

    /// Borrow the table or ordinary index selection. A miss consumes one
    /// probe and leaves the pending-write ledger alone.
    pub(crate) fn remove_keys<T>(
        &mut self,
        mut keys: &[(Vec<u8>, T)],
        meter: &mut Meter,
    ) -> Result<()> {
        if keys.is_empty() {
            return Ok(());
        }
        if keys.len() == 1 {
            self.remove(&keys[0].0)?;
            return Ok(());
        }
        let _memo = self.lend_memo();
        while let Some(((key, _), rest)) = keys.split_first() {
            let src = make_src(&self.paging, &self.shape);
            let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
            let mut more = rest.iter().map(|(k, _)| k.as_slice());
            let count =
                self.rows
                    .remove_mode(key, None, &mut more, self.cap, &self.shape, src_ref)?;
            if !self.staged_keys.is_empty() {
                for (k, _) in &keys[..count] {
                    self.unstage(k);
                }
            }
            keys = &keys[count.max(1)..];
            if !keys.is_empty() {
                meter.checkpoint()?;
            }
        }
        Ok(())
    }

    /// Apply sorted shrinking GIN edits or one replacement (gin.md §5.2).
    /// Scalar edits run within the caller's existing checkpoint. No
    /// replacement in this set is visited by any later edit. Record the
    /// pending versions in order before handing the keys to the tree.
    /// Both the ledger and tree belong to the statement's private state.
    pub(crate) fn edit_index_keys(
        &mut self,
        mut edits: &mut [IndexEdit],
        meter: Option<&Meter>,
    ) -> Result<()> {
        debug_assert_eq!(self.shape.k(), 0);
        debug_assert!(meter.is_some() || edits.len() == 1);
        let unstage = self.has_staged_keys();
        for part in edits.chunks(256) {
            if let Some(meter) = meter {
                meter.checkpoint()?;
            }
            for edit in part {
                if unstage {
                    self.unstage(&edit.old);
                }
                if let Some(new) = &edit.new {
                    // A key-only index has no value or overflow chain.
                    self.stage(new, new.len() as i64);
                }
            }
        }
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        while !edits.is_empty() {
            if let Some(meter) = meter {
                meter.checkpoint()?;
            }
            let consumed = self
                .rows
                .edit_index_leaf(edits, self.cap, &self.shape, src_ref)?;
            if consumed == 0 {
                // The replacement grows too far or crosses a leaf extremum.
                // Do both ordinary tree operations with staging already
                // accounted for, then descend from the new root.
                let edit = &mut edits[0];
                let key = edit
                    .new
                    .take()
                    .expect("only a replacement can fail the leaf checks");
                self.rows
                    .delete(&edit.old, self.cap, &self.shape, src_ref)?;
                let weight = key.len() as u32;
                self.rows
                    .insert_absent(key, Vec::new(), weight, self.cap, &self.shape, src_ref)?;
                edits = &mut edits[1..];
            } else {
                edits = &mut edits[consumed..];
            }
        }
        Ok(())
    }

    /// Put `row` at `key` without staging it: an edit of the catalog tree, which a commit makes
    /// while it plans and which is no transaction's pending write (format.rs `catalog_tree`).
    pub(crate) fn put_unstaged(&mut self, key: Vec<u8>, row: Row) -> Result<()> {
        self.resident_gist = None;
        let (w, _) = self.weight(&key, &row);
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        let _memo = self.lend_memo();
        self.rows.put(key, row, w, self.cap, &self.shape, src_ref)?;
        Ok(())
    }

    /// Delete `key` without touching the staged bytes ([`put_unstaged`](Self::put_unstaged)).
    pub(crate) fn delete_unstaged(&mut self, key: &[u8]) -> Result<()> {
        self.resident_gist = None;
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        let _memo = self.lend_memo();
        self.rows.delete(key, self.cap, &self.shape, src_ref)?;
        Ok(())
    }

    /// Replace the tree's root with a node holding the same entries (the catalog tree's migration
    /// copies a path of interiors). The row count is unchanged.
    pub(crate) fn replace_tree_root(&mut self, root: Arc<Node>) {
        self.rows.replace_root(root);
    }

    /// Look up a row by its exact encoded key. Returns an **owned** row — under demand paging the
    /// holding leaf may live only in the buffer pool (spec/design/pager.md §4, [`PMap::get`]).
    pub fn get(&self, key: &[u8]) -> Result<Option<Row>> {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.rows.get(key, src_ref)
    }

    /// All rows in primary-key (encoded byte) order, as **owned** rows (spec/design/pager.md §4,
    /// [`PMap::iter`]). Eager: leaves fault through the pool during the walk and are dropped as their
    /// rows are copied out, so the resident leaf set stays bounded by the pool, not the table.
    pub fn iter_in_key_order(&self) -> Result<Vec<Row>> {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        Ok(self
            .rows
            .iter(src_ref)?
            .into_iter()
            .map(|(_, v)| v)
            .collect())
    }

    /// The number of B-tree nodes (pages) in this store — the `page_read` count a full scan
    /// charges (spec/design/cost.md §3 "page_read"). `0` for an empty table.
    pub fn node_count(&self) -> usize {
        self.rows.node_count()
    }

    pub(crate) fn column_type(&self, column: usize) -> &ColType {
        &self.col_types[column]
    }

    pub(crate) fn statistics_scan_units(
        &self,
        key: &[u8],
        row: &Row,
        column: usize,
    ) -> crate::format::ScanUnits {
        let mut mask = vec![false; self.col_types.len()];
        mask[column] = true;
        crate::format::record_scan_units(&self.shape, key, row, self.cap, &mask)
    }

    pub(crate) fn height(&self) -> usize {
        self.rows.height()
    }

    /// The `index_fetch` a PK point descent into this tree charges (cost.md §3 "`index_fetch`"):
    /// 1 when the tree has an interior level, 0 when its root is its only leaf (or it is empty) —
    /// that descent reads the one page a full scan reads, with a binary search in place of the
    /// scan's per-row work.
    pub(crate) fn descent_fetches(&self) -> usize {
        if self.rows.height() >= 2 { 1 } else { 0 }
    }

    /// The `index_fetch` count a scan of `bound` over this tree charges: [`Self::descent_fetches`]
    /// for a whole-key point, else 0 (a range walks its rows on one descent).
    pub(crate) fn point_fetches(&self, bound: &KeyBound) -> usize {
        if bound.is_point() {
            self.descent_fetches()
        } else {
            0
        }
    }

    /// All `(encoded key, row)` pairs in key order, as **owned** pairs (spec/design/pager.md §4,
    /// [`PMap::iter`]). Used by the executor's UPDATE/DELETE scan and the on-disk free-list rowid
    /// reconstruction (spec/fileformat/format.md). Eager; bounded resident leaves as `iter_in_key_order`.
    pub fn iter_entries(&self) -> Result<Vec<(Vec<u8>, Row)>> {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.rows.iter(src_ref)
    }

    /// The `(encoded key, row)` pairs whose primary key lies within the bound, in key order (the
    /// mutation paths need the keys to remove/replace).
    pub(crate) fn range_entries(&self, b: &KeyBound) -> Result<Vec<(Vec<u8>, Row)>> {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.rows.range_entries(b, src_ref)
    }

    /// The number of B-tree nodes a bounded scan over `b` visits — the `page_read` it charges
    /// (cost.md §3). Equals `node_count` for the unbounded bound.
    pub(crate) fn overlap_node_count(&self, b: &KeyBound) -> usize {
        self.rows.overlap_node_count(b)
    }

    /// The up-front cost block a **full scan** of this store charges, as
    /// `(page_read, value_decompress)` units: every B-tree node plus — for the query's **touched
    /// columns** (`mask`, cost.md §3 "The touched set") — one `page_read` per overflow chain page
    /// and `ceil(raw/C)` `value_decompress` slabs per compressed stored value
    /// (spec/design/large-values.md §8/§12/§14). Equals `(node_count, 0)` when no touched record
    /// spills or compresses — and the row walk is skipped entirely when no touched column type
    /// can spill, so fixed-width tables and untouching queries pay nothing extra.
    pub fn scan_units(&self, mask: &[bool]) -> Result<(usize, usize)> {
        let mut pages = self.node_count();
        let mut slabs = 0usize;
        if crate::format::any_spillable_masked(&self.col_types, mask) {
            let (chain, decompress) = self.large_value_units(&KeyBound::unbounded(), mask)?;
            pages += chain;
            slabs += decompress;
        }
        Ok((pages, slabs))
    }

    /// The large-value units — `(chain pages, decompress slabs)` — of the records within `b`, for
    /// the touched columns `mask`. Walks the bound reading each record's units off its leaf
    /// ([`crate::pmap::Node::record_scan_units`]: a Packed leaf's stored tags, a Decoded leaf's row)
    /// without reconstructing a row: the numbers the row walk reads off the same records' deferred
    /// references (cost.md §3).
    fn large_value_units(&self, b: &KeyBound, mask: &[bool]) -> Result<(usize, usize)> {
        let mut pages = 0usize;
        let mut slabs = 0usize;
        let mut visit = |node: &crate::pmap::Node, i: usize| -> Result<()> {
            let u = node.record_scan_units(i, &self.shape, self.cap, mask);
            pages += u.pages;
            slabs += u.decompress;
            Ok(())
        };
        let (_, _, walked) = self.fold_scan_masked(b, &mut visit);
        walked?;
        Ok((pages, slabs))
    }

    /// The up-front cost block a **bounded scan** over `b` charges, as
    /// `(page_read, value_decompress)` units: the nodes the bound's key range intersects plus the
    /// chain pages and decompress slabs of the records the bound admits (cost.md §3;
    /// spec/design/large-values.md §8/§12/§13). An empty bound or a point-lookup miss admits no
    /// record and adds nothing beyond the path nodes.
    pub(crate) fn overlap_scan_units(&self, b: &KeyBound, mask: &[bool]) -> Result<(usize, usize)> {
        let mut pages = self.overlap_node_count(b);
        let mut slabs = 0usize;
        if crate::format::any_spillable_masked(&self.col_types, mask) {
            let (chain, decompress) = self.large_value_units(b, mask)?;
            pages += chain;
            slabs += decompress;
        }
        Ok((pages, slabs))
    }

    /// Fused single-descent bounded scan: the admitted `(key, row)` entries PLUS the
    /// `(page_read, value_decompress)` cost block the bound charges — exactly
    /// [`range_entries`](TableStore::range_entries) + [`overlap_scan_units`](TableStore::overlap_scan_units),
    /// computed in ONE B-tree traversal instead of three (the windowed walk visits precisely the
    /// nodes `overlap_node_count` counts, and the per-admitted-record spill/compress units are
    /// computed inline from the entries it collects). Byte-identical cost and rows by construction.
    /// Fused single-descent bounded scan (whole-row and touched-column feeds alike — the old
    /// masked/unmasked reconstruction split is collapsed, bplus-reshape.md B4: reconstruction is
    /// uniformly lazy, so there is nothing left to mask). `mask` is the cost touched set (which
    /// columns' spill/compress to charge — a §8 byte contract).
    pub(crate) fn range_scan_with_units(
        &self,
        b: &KeyBound,
        mask: &[bool],
    ) -> Result<(Vec<(Vec<u8>, Row)>, usize, usize)> {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        let (entries, mut pages) = self.rows.range_entries_counted(b, src_ref)?;
        let mut slabs = 0usize;
        if crate::format::any_spillable_masked(&self.col_types, mask) {
            for (k, row) in &entries {
                let u = crate::format::record_scan_units(&self.shape, k, row, self.cap, mask);
                pages += u.pages;
                slabs += u.decompress;
            }
        }
        Ok((entries, pages, slabs))
    }

    /// Fused single-descent full scan: every `(key, row)` entry PLUS the full-scan cost block —
    /// [`iter_entries`](TableStore::iter_entries) + [`scan_units`](TableStore::scan_units) in one
    /// traversal (the unbounded bound visits every node, so the count equals `node_count`).
    pub(crate) fn scan_with_units(
        &self,
        mask: &[bool],
    ) -> Result<(Vec<(Vec<u8>, Row)>, usize, usize)> {
        self.range_scan_with_units(&KeyBound::unbounded(), mask)
    }

    /// The columnar lanes' walk (packed-leaf.md §11 Tracks A2–A4): visits the bounded scan calling
    /// `visit(node, i)` per admitted row — which reads only the touched columns (their values via
    /// [`crate::pmap::Node::col_at`], or their stored bytes) — so a lane never materializes a full-width
    /// row. Returns `(row_count, node_count)` — the same node visits as the row feed, so the caller
    /// charges the same `page_read` / `storage_row_read`, adding each admitted record's large-value
    /// units itself.
    pub(crate) fn fold_scan_masked(
        &self,
        b: &KeyBound,
        visit: &mut dyn FnMut(&crate::pmap::Node, usize) -> Result<()>,
    ) -> (usize, usize, Result<()>) {
        self.fold_ranges(b, &mut |n, i, _| {
            visit(n, i)?;
            Ok(1)
        })
    }

    pub(crate) fn fold_ranges(
        &self,
        b: &KeyBound,
        visit: &mut dyn FnMut(&Node, usize, usize) -> Result<usize>,
    ) -> (usize, usize, Result<()>) {
        let scanned = ScanState::default();
        let src = scan_src(&self.paging, &self.shape, &scanned);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.rows.fold_scan(b, src_ref, visit)
    }

    /// Fused single-descent point lookup: the row at `key` (if any) PLUS the
    /// `(page_read, value_decompress)` block its point bound charges — the index fetch path's
    /// [`get`](TableStore::get) + [`overlap_scan_units`](TableStore::overlap_scan_units) in one
    /// descent.
    pub(crate) fn get_with_units(
        &self,
        key: &[u8],
        mask: &[bool],
    ) -> Result<(Option<Row>, usize, usize)> {
        self.get_with_units_inner(key, mask, false)
    }

    /// [`get_with_units`](Self::get_with_units) for a reader whose `mask` is its touched set — every
    /// column it reads (cost.md §3): only those columns are read from the page, and the others are
    /// NULL, as the masked scans hold them.
    pub(crate) fn get_with_units_touched(
        &self,
        key: &[u8],
        mask: &[bool],
    ) -> Result<(Option<Row>, usize, usize)> {
        self.get_with_units_inner(key, mask, true)
    }

    /// Every hit still pays a logical table descent in this snapshot.
    pub(crate) fn index_slots(&self) -> IndexSlots<'_> {
        IndexSlots {
            rows: &self.rows,
            src: make_src(&self.paging, &self.shape),
            leaf: None,
            base: 0,
            misses: 0,
        }
    }

    pub(crate) fn index_probes(&self) -> IndexProbes<'_> {
        IndexProbes {
            store: self,
            height: self.height(),
            last: None,
        }
    }

    pub(crate) fn gin_slots<'a>(&'a self, mask: &'a [bool], reverse: bool) -> GinSlots<'a> {
        GinSlots {
            slots: self.index_slots(),
            store: self,
            height: self.height(),
            spillable: self.any_spillable_touched(mask).then_some(mask),
            reverse,
        }
    }

    pub(crate) fn integer_index_slots(&self, width: usize) -> IntegerIndexSlots<'_> {
        let max_bytes = self
            .paging
            .as_ref()
            .map_or(0, |p| p.capacity() / 16 / INTEGER_HINTS);
        let hints = if width >= 2 && max_bytes >= self.cap.c {
            vec![None; INTEGER_HINTS]
        } else {
            Vec::new()
        };
        IntegerIndexSlots {
            slots: self.index_slots(),
            hints,
            max_bytes,
            misses: 0,
        }
    }

    fn get_with_units_inner(
        &self,
        key: &[u8],
        mask: &[bool],
        touched_only: bool,
    ) -> Result<(Option<Row>, usize, usize)> {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        let (row, mut pages, _rows_reconstructed) =
            self.rows
                .get_counted_masked(key, src_ref, touched_only.then_some(mask))?;
        let mut slabs = 0usize;
        if let Some(row) = &row
            && crate::format::any_spillable_masked(&self.col_types, mask)
        {
            let units = crate::format::record_scan_units(&self.shape, key, row, self.cap, mask);
            pages += units.pages;
            slabs = units.decompress;
        }
        Ok((row, pages, slabs))
    }

    /// The logical `page_read` count for a point probe before touching its leaf. A non-empty tree
    /// visits exactly one node per level, hit or miss; used to preserve lazy first-pull timing for
    /// fixed-width point cursors.
    pub(crate) fn point_node_count(&self) -> usize {
        self.rows.height()
    }

    pub(crate) fn any_spillable_touched(&self, mask: &[bool]) -> bool {
        crate::format::any_spillable_masked(&self.col_types, mask)
    }

    /// The `value_compress` slabs storing this record costs — one `ceil(raw/C)` block per
    /// disposition-plan compression attempt (cost.md §3; large-values.md §13). Charged by the
    /// executor once per stored row version at the INSERT/UPDATE write site. Zero whenever the
    /// record fits inline-plain (no attempt runs), so existing costs do not move.
    /// `memo` is the writing transaction's compression memo: the store may be the committed one a
    /// transaction's first statement reads, which holds no memo of its own.
    pub(crate) fn write_compress_units(
        &self,
        key: &[u8],
        row: &Row,
        memo: Option<&CompressMemo>,
    ) -> usize {
        if !crate::format::any_spillable(&self.col_types) {
            return 0;
        }
        crate::format::record_compress_units(&self.shape, key, row, self.cap, memo)
    }

    /// Whether `row` holds an unfetched large-value reference in any column `mask` selects —
    /// the cheap gate before [`resolve_columns`](TableStore::resolve_columns) clones/faults.
    pub(crate) fn needs_resolution(row: &Row, mask: &[bool]) -> bool {
        row.iter()
            .zip(mask.iter())
            .any(|(v, &m)| m && matches!(v, Value::Unfetched(_)))
    }

    /// Materialize the unfetched values in the columns `mask` selects, in place, through this
    /// store's pager (spec/design/large-values.md §14). The scan layer calls this per admitted
    /// row with the query's touched-set mask — the same static set the cost block charges
    /// (cost.md §3), so the physical chain reads / decompressions are exactly what the
    /// `page_read`/`value_decompress` units metered. Resolution mutates only the scan's owned
    /// copy, never the shared tree, so repeated scans re-read (and are re-charged) consistently.
    pub(crate) fn resolve_columns(&self, row: &mut Row, mask: &[bool]) -> Result<()> {
        for (i, v) in row.iter_mut().enumerate() {
            if !mask[i] {
                continue;
            }
            if let Value::Unfetched(u) = v {
                *v = self.resolve_value(i, u)?;
            }
        }
        Ok(())
    }

    /// [`resolve_columns`](TableStore::resolve_columns) for an eager-lane relation buffer
    /// (spec/design/large-values.md §16): a column `buffer` marks keeps a large `text`, `bytea`, or
    /// `json` value (stored out of line or compressed) by reference, marked buffered, instead of
    /// resolving it. `buffer` is `None`, or marks columns of `mask`. The other touched columns
    /// resolve in the same order as `resolve_columns`. `row` is the scan's own copy, so marking it
    /// never touches the shared leaf's reference.
    pub(crate) fn resolve_columns_buffering(
        &self,
        row: &mut Row,
        mask: &[bool],
        buffer: Option<&[bool]>,
    ) -> Result<()> {
        let Some(buffer) = buffer else {
            return self.resolve_columns(row, mask);
        };
        for (i, v) in row.iter_mut().enumerate() {
            if !mask[i] {
                continue;
            }
            if let Value::Unfetched(u) = v {
                if buffer[i]
                    && u.is_large_form()
                    && crate::format::string_payload(&self.col_types[i])
                {
                    u.mark_buffered();
                    continue;
                }
                *v = self.resolve_value(i, u)?;
            }
        }
        Ok(())
    }

    /// Materialize one deferred value of column `col` through this store's pager.
    pub(crate) fn resolve_value(&self, col: usize, u: &Unfetched) -> Result<Value> {
        let paging = self
            .paging
            .as_ref()
            .expect("an unfetched value implies a paged store");
        crate::format::resolve_paged(&self.col_types[col], u, paging)
    }

    /// Settle the deferred values an UPDATE's new row carries over (spec/design/large-values.md
    /// §15): one stays deferred only where the row's disposition plan, under its storage `key`,
    /// stores it in its stored form — so the commit writes it from its stored bytes and keeps its
    /// chain. Any other is resolved (unmetered, part of the rewrite), so a stored row's deferred
    /// values always equal its own plan's output — the invariant the scan cost walk and the
    /// commit encoder rely on.
    /// `memo` is the writing transaction's compression memo, as for
    /// [`write_compress_units`](TableStore::write_compress_units).
    pub(crate) fn settle_carried(
        &self,
        key: &[u8],
        row: &mut Row,
        memo: Option<&CompressMemo>,
    ) -> Result<()> {
        if !row.iter().any(|v| matches!(v, Value::Unfetched(_))) {
            return Ok(());
        }
        let kept = crate::format::deferred_in_stored_form(&self.shape, key, row, self.cap, memo);
        for (i, v) in row.iter_mut().enumerate() {
            if let Value::Unfetched(u) = v
                && !kept[i]
            {
                let resolved = self.resolve_value(i, u)?;
                *v = resolved;
            }
        }
        Ok(())
    }

    /// Settle the deferred values of a row a table rewrite copied (ALTER TABLE; large-values.md
    /// §15.2), as [`settle_carried`](TableStore::settle_carried) does an UPDATE's: a large value of a
    /// column outside the new primary key `pk` stays deferred where the row's plan under the new
    /// stored `shape` and storage `key` stores it in its stored form; any other deferred value is
    /// resolved through its own handles, unmetered. `memo` is the writing transaction's compression
    /// memo, as for [`write_compress_units`](TableStore::write_compress_units).
    pub(crate) fn settle_rewritten(
        shape: &crate::format::LeafShape,
        pk: &[usize],
        key: &[u8],
        row: &mut Row,
        cap: crate::format::Cap,
        memo: Option<&CompressMemo>,
    ) -> Result<()> {
        let mut deferred = false;
        for (i, v) in row.iter_mut().enumerate() {
            let Value::Unfetched(u) = v else {
                continue;
            };
            if matches!(u, Unfetched::Inline { .. }) || pk.contains(&i) {
                let resolved = crate::format::resolve_unfetched_self(u)?;
                *v = resolved;
                continue;
            }
            deferred = true;
        }
        if !deferred {
            return Ok(());
        }
        let kept = crate::format::deferred_in_stored_form(shape, key, row, cap, memo);
        for (i, v) in row.iter_mut().enumerate() {
            if let Value::Unfetched(u) = v
                && !kept[i]
            {
                let resolved = crate::format::resolve_unfetched_self(u)?;
                *v = resolved;
            }
        }
        Ok(())
    }

    /// The old row a rewrite keeps until its maintenance runs (index entries, foreign-key actions,
    /// RETURNING old.*): `resolved`, except that each column whose `stored` value is a large form
    /// (out of line or compressed) returns to that stored, deferred form unless `keep` marks it.
    /// That is the picture the maintenance paths already handle (a DELETE's matched rows, a key
    /// column always inline — [`resolve_inline_columns`](TableStore::resolve_inline_columns)), so
    /// the statement holds each large value decoded only while it builds the row's new version.
    /// `stored` is the row as scanned, before the touched set resolved it (`None` when it held no
    /// large form); `keep` is `None` to keep nothing resolved.
    pub(crate) fn retained_old_row(
        mut resolved: Row,
        stored: Option<&Row>,
        keep: Option<&[bool]>,
    ) -> Row {
        let Some(stored) = stored else {
            return resolved;
        };
        for (i, sv) in stored.iter().enumerate() {
            if let Value::Unfetched(u) = sv
                && u.is_large_form()
                && !matches!(resolved[i], Value::Unfetched(_))
                && !keep.is_some_and(|k| k[i])
            {
                resolved[i] = sv.clone();
            }
        }
        resolved
    }

    /// Materialize **every** unfetched value in `row` (all columns). The mutation path uses this
    /// on a row it is about to re-store (UPDATE), so the stored row is fully resident and its
    /// weight/disposition re-plan exactly like an eager writer's (large-values.md §14).
    pub(crate) fn resolve_all(&self, row: &mut Row) -> Result<()> {
        let all = vec![true; self.col_types.len()];
        self.resolve_columns(row, &all)
    }

    /// Materialize only the **inline-deferred** values in `row` — the `Unfetched::Inline` form L2
    /// introduces (spec/design/lazy-record.md §5b) — leaving the large-value forms (External /
    /// InlineComp / ExternalComp) deferred for the §14 touched-set path. The internal
    /// index/FK-maintenance write paths read a faulted row's *key* columns directly (not via a
    /// touched-set mask); a key column is always inline (a value too large to be a key cannot be
    /// one), so this restores exactly the pre-L2 picture those paths were written against — inline
    /// values resident, large values deferred. It is **cost-free**: an inline value's bytes are
    /// already owned, so resolution reads no overflow page and decompresses nothing, and inline
    /// values carry no metered units (cost.md §3). Used in place of [`resolve_all`], which would
    /// instead read an untouched *spilled* column's chain (unmetered I/O the §14 contract forbids
    /// on these paths).
    pub(crate) fn resolve_inline_columns(&self, row: &mut Row) -> Result<()> {
        for (i, v) in row.iter_mut().enumerate() {
            if matches!(v, Value::Unfetched(Unfetched::Inline { .. }))
                && let Value::Unfetched(u) = v
            {
                // An inline form reads no overflow pages — the fetch is never invoked.
                let fetch = |_p: crate::format::PageRef| -> Result<Vec<u8>> {
                    unreachable!("inline-deferred resolution reads no overflow pages")
                };
                *v = crate::format::resolve_unfetched(&self.col_types[i], u, &fetch, self.cap)?;
            }
        }
        Ok(())
    }

    /// Single-key seek within one posting list.
    pub(crate) fn first_key_at_or_after(
        &self,
        probe: &[u8],
        prefix: &[u8],
    ) -> Result<Option<Vec<u8>>> {
        Ok(self
            .seek_index_key(probe, prefix, &mut IndexCursor::default())?
            .map(|(key, _)| key))
    }

    pub(crate) fn seek_index_key(
        &self,
        probe: &[u8],
        prefix: &[u8],
        cursor: &mut IndexCursor,
    ) -> Result<Option<(Vec<u8>, usize)>> {
        let src = make_src(&self.paging, &self.shape);
        self.rows.first_key_at_or_after(
            probe,
            prefix,
            cursor,
            src.as_ref().map(|s| s as &dyn LeafSource),
        )
    }

    /// Stream the rows whose primary key lies within `b` to `visit`, in key order, stopping (without
    /// faulting further leaves) the moment `visit` returns `Ok(false)` — the genuine LIMIT
    /// short-circuit (spec/design/cost.md §3 "LIMIT short-circuit").
    pub(crate) fn scan_range(
        &self,
        b: &KeyBound,
        visit: &mut dyn FnMut(&[u8], &Row) -> Result<bool>,
    ) -> Result<()> {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.rows.scan_range(b, src_ref, visit)
    }

    /// Like [`scan_range`](TableStore::scan_range) but yields the in-bound rows in **descending**
    /// key order — a `DESC` reverse scan (spec/design/cost.md §3), stopping the same way on a false
    /// `visit` so a reverse top-N short-circuits from the high end.
    pub(crate) fn scan_range_rev(
        &self,
        b: &KeyBound,
        visit: &mut dyn FnMut(&[u8], &Row) -> Result<bool>,
    ) -> Result<()> {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.rows.scan_range_rev(b, src_ref, visit)
    }

    /// A **pull** scan cursor over this store's `(key, row)` pairs within `b`, in ascending
    /// (`reverse = false`) or descending (`reverse = true`) key order — the pull-model equivalent of
    /// [`scan_range`](TableStore::scan_range) (spec/design/streaming.md §4/§5, the S3 streaming
    /// cursor). It **owns an O(1) snapshot clone** of this store (the persistent map shares
    /// structure, so the clone pins the root and keeps its pages alive for the cursor's life —
    /// transactions.md §5), and rebuilds the leaf source per [`next`](StoreScan::next) call from that
    /// owned snapshot's paging context, so the returned `StoreScan` borrows nothing and is `'static`.
    /// This is what lets a streaming `Rows` cursor outlive the handle that produced it.
    pub(crate) fn store_scan(&self, b: KeyBound, reverse: bool) -> StoreScan {
        StoreScan {
            scanned: ScanState::default(),
            cursor: self.rows.range_cursor(b, reverse),
            store: self.clone(),
        }
    }

    pub(crate) fn point_scan_deferred(&self, key: Vec<u8>) -> PointStoreScan {
        PointStoreScan {
            store: self.clone(),
            state: PointState::Deferred(key),
        }
    }

    pub(crate) fn point_scan_prefetched(&self, row: Option<Row>) -> PointStoreScan {
        PointStoreScan {
            store: self.clone(),
            state: PointState::Prefetched(row),
        }
    }

    /// The root B-tree node of this table's store, for the page-backed serializer
    /// (spec/fileformat/format.md). `None` for an empty table.
    pub(crate) fn tree_root(&self) -> Option<&Arc<Node>> {
        self.rows.root()
    }

    /// Deferral (deferred-interior.md §9.4): fold this store's stale interiors ([`PMap::unstale`]).
    pub(crate) fn unstale(&mut self, parents: &std::collections::HashSet<u32>) {
        self.rows.unstale(parents);
    }

    /// Demote this store's clean, persisted resident leaves to `OnDisk` references — the
    /// post-commit residency flip (bplus-reshape.md B4; [`crate::pmap::PMap::demote_clean_leaves`]).
    /// A no-op for a store whose nodes were never persisted (a GiST leaf-key store — its on-disk
    /// form is the R-tree, so its `PMap` nodes keep page 0 — or a bare scratch engine). A store
    /// created in-session bound the domain pager at creation (`Snapshot::store_paging`), so it flips
    /// like a loaded one; the flipped leaves fault back through the pool.
    ///
    /// A root leaf has no parent to hold an `OnDisk` reference, so it stays in the tree, re-faulted
    /// from the page the commit just wrote: its rows become the stored forms on disk, so the next
    /// commit that rewrites the leaf writes them from their stored bytes and keeps their chains
    /// (large-values.md §15.2), as it does for any other leaf. A resident root would instead re-plan
    /// its values and write them to fresh chains. When the commit resolved unfetched overflow
    /// references to re-encode the root's rows, it wrote those values into fresh chains and the old
    /// chains joined the free list (§14), so the resident rows' references would point at pages the
    /// next commit may reuse: if that re-fault fails the pager is poisoned, and no later commit can
    /// reuse the old chains, which stay intact until reopen. Any other failed re-fault keeps the root
    /// as it is, and a later read reports the page.
    pub(crate) fn demote_clean_leaves(&mut self) {
        let Some(paging) = self.paging.clone() else {
            return;
        };
        self.rows.demote_clean_leaves();
        let Some(root) = self.rows.root() else {
            return;
        };
        let page = root.page_ref();
        if !root.is_leaf() || page.page == 0 || root.packed.is_some() {
            return;
        }
        let lazy_root = root.lazy.is_some();
        // must: the root's rows hold references the commit may have invalidated.
        let must = root_references_chains(root);
        match paging.fault_leaf(page, &self.shape) {
            Ok(fresh) => {
                self.rows.replace_root(fresh);
                return;
            }
            Err(_) if must => {
                paging.pager().poison();
                return;
            }
            Err(_) => {}
        }
        if lazy_root {
            // A lazy root whose page just written does not read back keeps its rows decoded from
            // its old page, which it holds.
            let root = self.rows.root().expect("the root checked above");
            match root.decoded_leaf_copy() {
                Ok(copy) => self.rows.replace_root(Arc::new(copy)),
                Err(_) => paging.pager().poison(),
            }
        }
    }

    /// Test: [`PMap::check_packed_leaves`] over this store's tree.
    #[cfg(test)]
    pub(crate) fn check_packed_leaves(&self) -> usize {
        let src = make_src(&self.paging, &self.shape);
        let src_ref = src.as_ref().map(|s| s as &dyn LeafSource);
        self.rows
            .check_packed_leaves(src_ref, &self.shape, self.cap)
    }

    /// Fault the clean leaf at `page` through this store's pool — the whole-image serializer's
    /// `OnDisk`-child materialization (format.rs `serialize_node`; under B3 every database is
    /// demand-paged, in-memory included). A store with no paging context cannot hold an `OnDisk`
    /// child, so the expect is an internal wiring invariant.
    pub(crate) fn fault_leaf(&self, page: crate::format::PageRef) -> Result<Arc<Node>> {
        let paging = self
            .paging
            .as_ref()
            .expect("an OnDisk leaf implies a paged store");
        paging.fault_leaf(page, &self.shape)
    }

    /// The table's resolved column types — the value codec's input on every serialize/decode path
    /// (spec/design/composite.md §4). Empty for an index store (records are the key alone).
    pub(crate) fn col_types(&self) -> &[ColType] {
        &self.col_types
    }

    /// The tree's leaf shape: its column types and the key facts the leaf layout follows.
    pub(crate) fn shape(&self) -> &Arc<crate::format::LeafShape> {
        &self.shape
    }

    /// The page payload capacity `C` — the divisor of the per-record large-value scan units
    /// (chain pages, decompress slabs; cost.md §3).
    pub(crate) fn cap(&self) -> crate::format::Cap {
        self.cap
    }

    /// Whether this store is file-backed (has a demand-paging pool) — the gate for the Track A2/A3
    /// columnar gather (packed-leaf.md §11): an in-memory store's Decoded leaves already share their
    /// rows zero-copy on the row path, so a lane gather would only add allocation with no packed-leaf
    /// win to offset it.
    pub(crate) fn is_file_backed(&self) -> bool {
        self.paging.is_some()
    }

    /// Install a disk-loaded B+tree skeleton as this store's contents (format.rs `read_skeleton`).
    /// Tables pass the exact v28 catalog row count; index stores pass `None`.
    pub(crate) fn set_skeleton(&mut self, root: Option<Arc<Node>>, count: Option<i64>) {
        self.resident_gist = None;
        self.rows = PMap::from_skeleton(root, count);
    }

    /// The exact nonnegative row count, or `None` for an index skeleton whose count is not persisted.
    pub fn count(&self) -> Option<i64> {
        if self.disk_gist.is_some() || self.resident_gist.is_some() {
            return self.is_empty().then_some(0);
        }
        self.rows.count()
    }

    pub fn is_empty(&self) -> bool {
        self.disk_gist.is_none()
            && self
                .resident_gist
                .as_ref()
                .map_or_else(|| self.rows.is_empty(), |tree| tree.is_empty())
    }
}

/// Whether a persisted root leaf's rows hold an unfetched reference to an overflow chain: the
/// rows it holds, and a lazy root's untouched rows on its base page. A lazy root whose rows cannot
/// be decoded counts as holding one, so it is re-faulted.
fn root_references_chains(root: &crate::pmap::Node) -> bool {
    let base_chains = root
        .lazy
        .as_deref()
        .and_then(|lz| lz.base.packed.as_ref())
        .is_some_and(|p| p.has_chains());
    if !base_chains {
        return rows_reference_chains(&root.vals);
    }
    match root.decoded_rows() {
        Ok(rows) => rows_reference_chains(&rows),
        Err(_) => true,
    }
}

/// Whether any value is an unfetched reference to an overflow chain.
fn rows_reference_chains(rows: &[Row]) -> bool {
    rows.iter().flatten().any(|v| {
        matches!(
            v,
            Value::Unfetched(Unfetched::External { .. } | Unfetched::ExternalComp { .. })
        )
    })
}
