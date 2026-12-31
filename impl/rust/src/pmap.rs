//! Persistent (copy-on-write) ordered map — the page-backed **B+tree** (decision **B1**,
//! spec/design/bplus-reshape.md; spec/design/transactions.md §3; spec/fileformat/format.md "The
//! per-table data B+tree").
//!
//! Keyed by the encoded key bytes (`Vec<u8>`, whose `Ord` is lexicographic = the
//! order-preserving key encoding's memcmp contract, spec/design/encoding.md). A mutation path-copies
//! every node that is shared or published; uniquely owned dirty nodes may instead be edited in place.
//! Either way every prior root is provably unchanged, so a snapshot is an O(1) `Arc` clone and a
//! commit is a pointer swap (transactions.md §2/§3).
//!
//! **This is the on-disk B+tree, node-for-page (v24).** Records live **only in leaves**; an
//! interior node is a record-free routing skeleton — separator keys + child pointers. A separator
//! is a **copy of a boundary key** (a leaf split copies the right half's first key up; an interior
//! split pushes its median separator up) and may go stale after deletes — it keeps routing
//! (left < sep ≤ right holds forever). Fan-out is **size-driven**: a node holds as many entries as
//! fit a page payload `cap` (= `page_size − 16`) and **splits when it would overflow** — so the
//! node boundaries, and therefore the serialized bytes, are a §8 byte contract (format.md). The
//! caller supplies each leaf entry's on-disk **weight** (its record size) so this map can sum leaf
//! payloads without knowing the value codec; interior payloads come from the separators
//! themselves. `cap` and the leaf's column-class `shape` are passed per call (properties of the
//! database's page size and the table's column types, held by [`crate::storage::TableStore`]).
//!
//! Each [`Node`] also carries a set-once on-disk **page id** (`0` = dirty/unpersisted): an
//! incremental commit writes only the dirty nodes a mutation introduced (format.rs / file.rs).
//! Copy-on-write builds every new node dirty; Rust may edit such a node in place only when
//! [`Arc::get_mut`] also proves it uniquely owned. A clean node is never edited, even when unique,
//! and a shared dirty node takes the ordinary path-copy fallback. A node persisted once is never
//! rewritten. `AtomicU32` keeps the shared tree `Send + Sync` (P5.3b) under a relaxed set-once
//! store; published nodes remain immutable.
//!
//! Boring and explicit (CLAUDE.md §10): one `Node` type (a leaf has no children; an interior has
//! no vals/weights), recursive insert with split-on-overflow (leaf copy-up / interior push-up,
//! format.md "Fan-out"), recursive delete with **merge-then-maybe-split** rebalancing (no borrow —
//! merge subsumes it; an interior merge whose result cannot 2-way split is **abandoned**,
//! format.md "Delete").

use std::borrow::Cow;
use std::sync::atomic::{AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard};

use crate::catalog::ColType;
use crate::error::{EngineError, Result};
use crate::format::{
    ArrayFit, Cap, DistinctGroup, LazyView, LeafScan, LeafShape, LeafSizes, PackedLeaf, PageRef,
    SplitFacts, leaf_base, leaf_prefix_saving,
};
use crate::leaf_vec::LeafVec;
use crate::storage::Row;
use crate::value::Value;

/// Test switch: every use of a leaf's kept size facts compares them with a fresh measurement of
/// the same rows. Per thread, so tests running beside the one that sets it are not slowed.
#[cfg(test)]
pub(crate) mod leaf_sizes_check {
    use std::cell::Cell;

    thread_local! {
        static ON: Cell<bool> = const { Cell::new(false) };
    }

    pub(crate) fn set(on: bool) {
        ON.with(|c| c.set(on));
    }

    pub(crate) fn on() -> bool {
        ON.with(Cell::get)
    }
}

/// Whether a write to a packed leaf makes a lazy leaf ([`LazyLeaf`]) rather than decoding every
/// row. Always on outside tests; a test turns it off (per thread) to run the eager paths.
pub(crate) mod leaf_lazy {
    #[cfg(test)]
    use std::cell::Cell;

    #[cfg(test)]
    thread_local! {
        static ON: Cell<bool> = const { Cell::new(true) };
    }

    #[cfg(test)]
    pub(crate) fn set(on: bool) {
        ON.with(|c| c.set(on));
    }

    #[cfg(test)]
    pub(crate) fn on() -> bool {
        ON.with(Cell::get)
    }

    #[cfg(not(test))]
    pub(crate) fn on() -> bool {
        true
    }
}

/// The undecoded part of a **lazy leaf**: a dirty leaf made by editing a packed leaf, which keeps
/// the rows it has not replaced as that leaf's page stores them (leaf_lazy.rs).
#[derive(Clone)]
pub(crate) struct LazyLeaf {
    /// The packed leaf the rows come from. It pins the page block, which is never written again.
    pub(crate) base: Arc<Node>,
    /// A nonnegative entry borrows that record of `base`. For replacements
    /// only, a negative entry encodes the private slot as `!at[i]`. After
    /// a structural edit private records occupy their logical slot `i`.
    pub(crate) at: LeafVec<i32>,
    /// Private records are packed together until a row is inserted or
    /// deleted. A GIN run can change its key without moving any slot.
    compact: bool,
    /// The leaf's keys are exactly `base`'s, in order: row `i` is
    /// record `i` of the page or replaces it.
    pub(crate) same_rows: bool,
    /// Every record of the page and every row written since is stored all-inline.
    pub(crate) patch_ok: bool,
    /// While `same_rows`: per column, whether some replaced row stores a value that differs from
    /// the page's. Empty once a row was inserted or removed.
    pub(crate) col_dirty: Vec<bool>,
    /// Optional fit proof, valid only for inline replacements.
    array_fit: Option<ArrayFit>,
}

impl LazyLeaf {
    #[inline]
    pub(crate) fn private_slot(&self, i: usize) -> usize {
        debug_assert!(self.at[i] < 0);
        if self.compact {
            !self.at[i] as usize
        } else {
            i
        }
    }

    /// Store a replacement once, updating its existing slot on a later write.
    fn replace(
        &mut self,
        i: usize,
        keys: &mut NodeKeys,
        vals: &mut LeafVec<Row>,
        key: Vec<u8>,
        val: Row,
    ) {
        if self.compact && self.at[i] >= 0 {
            self.at[i] = !(vals.len() as i32);
            keys.push(key);
            vals.push(val);
        } else {
            if !self.compact {
                self.at[i] = -1;
            }
            let slot = self.private_slot(i);
            keys[slot] = key;
            vals[slot] = val;
        }
    }

    fn packed(&self) -> &PackedLeaf {
        self.base
            .packed
            .as_ref()
            .expect("a lazy leaf's base is a packed leaf")
    }
}

/// A B+tree node's reference to one child. Under demand paging (P6.4b, spec/design/pager.md §4) a
/// clean leaf need not be resident: an interior node keeps `OnDisk(page_id)` for such a child and
/// the read path faults it through the buffer pool on access. A `Resident` child is an in-memory
/// node — a dirty/uncommitted node, a resident interior skeleton node (interior nodes are *always*
/// resident, §1), or a leaf currently materialized. Because only **leaves** are paged, an `OnDisk`
/// child is always a leaf — which is exactly what lets `node_count` (cost §5) be computed without
/// loading any leaf. Since B3 every host demand-pages — an in-memory database's committed
/// leaves demote to `OnDisk` children too, faulting back through its pinned pool.
#[derive(Clone)]
pub(crate) enum Child {
    Resident(Arc<Node>),
    /// A clean leaf on disk: its page and the tag its parent binds (spec/fileformat/encrypted.md §2;
    /// zero in a plaintext file).
    OnDisk(PageRef),
}

impl Child {
    /// The resident node behind this child. For the fully-resident paths only — interior children
    /// (always resident, §1) and in-memory databases. The read/mutation path resolves a possibly-
    /// `OnDisk` child through [`child`] (which faults via the pool); panicking on `OnDisk` here would
    /// be a paging bug, never reachable for a fully-resident tree.
    fn resident(&self) -> &Arc<Node> {
        match self {
            Child::Resident(n) => n,
            Child::OnDisk(p) => {
                unreachable!("OnDisk child page {} accessed without faulting", p.page)
            }
        }
    }
}

/// Source for faulting a clean **leaf** page to a resident node on demand (spec/design/pager.md §4) —
/// the buffer pool, behind the table's column types. Defined here so the B+tree traversal can fault
/// without depending on the storage/format layers (they implement it); a fully-resident in-memory
/// database passes `None` and never faults.
pub(crate) trait LeafSource {
    fn load_leaf(&self, page: PageRef) -> Result<Arc<Node>>;
    /// Whether [`prefetch`](Self::prefetch) does anything: only a store that fetches several pages
    /// in one request (a page client, spec/design/page-service.md §5.3) benefits from read-ahead.
    fn prefetches(&self) -> bool {
        false
    }
    /// A hint that the scan will fault these leaf pages next, in this order: a source that batches
    /// reads brings the ones not already resident in with one request. Errors are left for the
    /// fault that follows. Invisible to cost, which counts logical page reads (cost.md).
    fn prefetch(&self, _pages: &[PageRef]) {}
}

/// The most leaves one read-ahead hint names.
const READ_AHEAD_MAX: usize = 64;

/// A scan's read-ahead (spec/design/page-service.md §5.3): when the traversal descends into a leaf
/// of an interior node it already holds, it hints that leaf together with the next leaves of that
/// node it will visit, within the scan's bounds. The window starts at one leaf (no read-ahead, so
/// a scan stopped by LIMIT after one leaf fetches nothing extra) and doubles with each hint up to
/// [`READ_AHEAD_MAX`], so a long scan fetches its leaves in batches of 64 — every leaf of a
/// subtree in one request when it has at most that many.
pub(crate) struct ReadAhead {
    window: usize,
}

impl ReadAhead {
    pub(crate) fn new() -> ReadAhead {
        ReadAhead { window: 1 }
    }

    /// Hint the descent into `positions.next()` of `node` and the descents after it (`positions`
    /// in visit order). Returns how many of those descents the hint covers, the current one
    /// included: the caller hints again after that many.
    fn hint(
        &mut self,
        node: &Node,
        positions: impl Iterator<Item = usize>,
        src: Option<&dyn LeafSource>,
    ) -> usize {
        let Some(src) = src.filter(|s| s.prefetches()) else {
            return usize::MAX;
        };
        let taken: Vec<usize> = positions.take(self.window).collect();
        let pages: Vec<PageRef> = taken
            .iter()
            .filter_map(|&i| match &node.children[i] {
                Child::OnDisk(page) => Some(*page),
                Child::Resident(_) => None,
            })
            .collect();
        if pages.is_empty() {
            return taken.len().max(1);
        }
        self.window = (self.window * 2).min(READ_AHEAD_MAX);
        if pages.len() > 1 {
            src.prefetch(&pages);
        }
        taken.len().max(1)
    }
}

/// Resolve child `i` to a resident node, faulting an `OnDisk` leaf through `src` (the buffer pool).
/// A `Resident` child returns its `Arc` directly (a cheap bump); an `OnDisk` leaf with no source is a
/// bug — an in-memory tree constructs no `OnDisk` child, and every file-backed traversal supplies one.
fn child(node: &Node, i: usize, src: Option<&dyn LeafSource>) -> Result<Arc<Node>> {
    match &node.children[i] {
        Child::Resident(n) => Ok(n.clone()),
        Child::OnDisk(p) => match src {
            Some(s) => s.load_leaf(*p),
            // An `OnDisk` child only exists in a file-backed store, which always supplies a source —
            // an internal wiring invariant, not a data or user condition, so this is unreachable.
            None => unreachable!(
                "demand-paged leaf {} reached with no buffer-pool source",
                p.page
            ),
        },
    }
}

/// A path copy shares only the separator directory, never the old subtree.
/// Leaf keys stay inline and use the ordinary shorter-side edit buffer.
#[derive(Clone)]
pub(crate) enum NodeKeys {
    Leaf(LeafVec<Vec<u8>>),
    Separators(Arc<LeafVec<Vec<u8>>>),
}

impl NodeKeys {
    fn separators(keys: Vec<Vec<u8>>) -> Self {
        Self::Separators(Arc::new(keys.into()))
    }

    fn into_vec(self) -> Vec<Vec<u8>> {
        match self {
            Self::Leaf(keys) => keys.into_vec(),
            Self::Separators(keys) => Arc::unwrap_or_clone(keys).into_vec(),
        }
    }
}

impl Default for NodeKeys {
    fn default() -> Self {
        Self::Leaf(LeafVec::new())
    }
}

impl std::ops::Deref for NodeKeys {
    type Target = LeafVec<Vec<u8>>;
    fn deref(&self) -> &Self::Target {
        match self {
            Self::Leaf(keys) => keys,
            Self::Separators(keys) => keys,
        }
    }
}

impl std::ops::DerefMut for NodeKeys {
    fn deref_mut(&mut self) -> &mut Self::Target {
        match self {
            Self::Leaf(keys) => keys,
            Self::Separators(keys) => Arc::make_mut(keys),
        }
    }
}

/// One B+tree node. A **decoded leaf** has no children and
/// `keys.len() == vals.len() == weights.len()`; a **packed leaf** keeps all three in its page-backed
/// `packed` representation and leaves those vectors empty; a **lazy leaf** (`lazy`) is a dirty
/// leaf that still reads the rows it has not replaced from the packed leaf it was copied from. An
/// **interior** node has `children.len() == keys.len() + 1` and **empty** `vals`/`weights` — its keys are the routing separators, its
/// payload is derived from the separator bytes themselves (v24, record-free). Nodes are shared
/// behind `Arc`; a mutation clones the shared/published portion of the root→leaf path, may edit a
/// unique dirty suffix in place, and shares every untouched subtree.
pub(crate) struct Node {
    pub(crate) keys: NodeKeys,
    /// The decoded value rows, one per private key (compact or parallel
    /// according to [`LazyLeaf`]) — populated for a
    /// **Decoded leaf** (a writer's
    /// transient materialize-mutate-repack buffer; the post-commit residency flip demotes it once
    /// persisted, so Decoded survives a commit only in a root leaf, a GiST leaf-key store, or a
    /// bare scratch engine), **empty** for a **Packed** leaf (which reconstructs on demand from
    /// `packed`) and for every **interior** node (record-free, v24). Read only through the
    /// [`row_at`](Node::row_at) / [`col_at`](Node::col_at) / [`with_row`](Node::with_row) /
    /// [`decoded_rows`](Node::decoded_rows) seam on leaves, never indexed directly.
    pub(crate) vals: LeafVec<Row>,
    /// Each decoded-leaf record's on-disk size (`format::record_size`) — the size-driven split
    /// weight. Empty for packed leaves (derived from the PAX directories) and interior nodes.
    pub(crate) weights: LeafVec<u32>,
    pub(crate) children: Vec<Child>,
    /// The **Packed** (block-backed) resident form of a demand-paged clean leaf (packed-leaf.md §5):
    /// the page block + the PAX directories, from which `vals` are reconstructed on demand. `None` for
    /// a Decoded node — an in-memory/`from_image` leaf, any dirty (mutated) leaf (mutation
    /// materializes Packed→Decoded first, §7), and every interior node. A Packed leaf is always
    /// clean (`page` ≠ `0`), so it is never serialized.
    pub(crate) packed: Option<PackedLeaf>,
    /// On-disk page index, or `0` when dirty (never persisted / changed since). Set once by the
    /// incremental commit that first persists this node (format.rs `serialize_dirty`, P6.1 part B);
    /// page 0 is a meta slot, never a node, so it doubles as the dirty sentinel. A clean node lets an
    /// incremental commit skip its whole (unchanged) subtree.
    pub(crate) page: AtomicU32,
    /// A dirty decoded leaf's content-dependent size facts (format.md "Leaf payload"), kept so an
    /// insert, delete or row replacement measures one row rather than the leaf. `None` until an
    /// insert needs them, and again after a change they cannot follow exactly. Behind a lock
    /// because reading the saving may first rescan a column whose range a removal left stale
    /// ([`LeafSizes::refresh`]) — a change to the cache only, never to the facts' meaning.
    sizes: Mutex<Option<Box<LeafSizes>>>,
    /// Set on a lazy leaf: the rows it still reads from the page it was copied from.
    pub(crate) lazy: Option<Box<LazyLeaf>>,
    /// `Σ weights` of a decoded or lazy leaf, kept by the in-place edits (0 otherwise).
    wsum: usize,
    /// The tag of the page at `page` (spec/fileformat/encrypted.md §2), stored as two words; zero in
    /// a plaintext file and while the node is dirty. Set with the page id by the commit that seals
    /// the node, so a parent written later binds it.
    tag: [AtomicU64; 2],
    /// Deferral (spec/design/deferred-interior.md §9.4): the persisted page a dirty interior replaces
    /// one for one in its parent's slot ([`PageRef::NONE`]: none -- a split or merge product, or a
    /// leaf, whose origin no decision reads), and whether its separators are still that page's, so
    /// only its child pointers differ. Inherited through every copy; any separator edit clears
    /// `same_keys`. Mirrors the Go core's `origin` / `sameKeys` site for site, because the commit's
    /// retention decision -- and so its bytes -- depends on them.
    pub(crate) origin: PageRef,
    pub(crate) same_keys: bool,
}

fn tag_words(tag: &crate::crypto::Tag) -> [AtomicU64; 2] {
    [
        AtomicU64::new(u64::from_be_bytes(tag[..8].try_into().unwrap())),
        AtomicU64::new(u64::from_be_bytes(tag[8..].try_into().unwrap())),
    ]
}

impl Node {
    /// A fresh **dirty leaf** (page `0`) — every copy-on-write leaf rebuild goes through here.
    fn new_leaf(keys: Vec<Vec<u8>>, vals: Vec<Row>, weights: Vec<u32>) -> Arc<Node> {
        Arc::new(Node {
            keys: NodeKeys::Leaf(keys.into()),
            vals: vals.into(),
            wsum: weights.iter().map(|&w| w as usize).sum(),
            weights: weights.into(),
            children: Vec::new(),
            packed: None,
            lazy: None,
            sizes: Mutex::new(None),
            page: AtomicU32::new(0),
            tag: tag_words(&crate::crypto::NO_TAG),
            origin: PageRef::NONE,
            same_keys: false,
        })
    }

    /// [`new_leaf`](Node::new_leaf) for a leaf whose content-dependent size facts were measured
    /// while it was built (`sizes` covers exactly these rows).
    fn new_leaf_sized(
        keys: Vec<Vec<u8>>,
        vals: Vec<Row>,
        weights: Vec<u32>,
        sizes: Option<LeafSizes>,
    ) -> Arc<Node> {
        let mut leaf = Node::new_leaf(keys, vals, weights);
        if let Some(sz) = sizes {
            debug_assert_eq!(
                sz.len(),
                leaf.keys.len(),
                "size facts cover the leaf's rows"
            );
            let node = Arc::get_mut(&mut leaf).expect("a fresh leaf is unshared");
            *node.sizes_mut() = Some(Box::new(sz));
        }
        leaf
    }

    /// A fresh **dirty interior** node (page `0`) — separators + children, no records (v24).
    fn new_interior(keys: Vec<Vec<u8>>, children: Vec<Child>) -> Arc<Node> {
        Arc::new(Node::interior(NodeKeys::separators(keys), children))
    }

    /// A fresh dirty interior with no origin -- what the deferred-interior fold writes in place of a
    /// stale page and each of its ancestors (format.rs `remap::unstale`).
    pub(crate) fn new_interior_fresh(keys: Vec<Vec<u8>>, children: Vec<Child>) -> Arc<Node> {
        Node::new_interior(keys, children)
    }

    /// A dirty interior copy of `from` with these children and `from`'s separators, inheriting its
    /// origin: the copy the catalog tree's migration makes of each ancestor of the node it moves
    /// (format.rs `catalog_tree::cat_migrate`).
    pub(crate) fn copy_with_children(from: &Node, children: Vec<Child>) -> Arc<Node> {
        Arc::new(Node::copy_interior(from, from.keys.clone(), children, true))
    }

    /// The bare dirty interior behind [`Node::new_interior`], for a caller that edits it before
    /// sharing it (the delete path-copy rebalances the rebuilt parent in place).
    fn interior(keys: NodeKeys, children: Vec<Child>) -> Node {
        debug_assert_eq!(children.len(), keys.len() + 1, "interior child count");
        Node {
            keys,
            vals: LeafVec::new(),
            weights: LeafVec::new(),
            children,
            packed: None,
            lazy: None,
            wsum: 0,
            sizes: Mutex::new(None),
            page: AtomicU32::new(0),
            tag: tag_words(&crate::crypto::NO_TAG),
            origin: PageRef::NONE,
            same_keys: false,
        }
    }

    /// A leaf reconstructed from disk at `page` (format.rs `read_tree`), already persisted and
    /// fully decoded (the in-memory eager load).
    pub(crate) fn loaded(
        keys: Vec<Vec<u8>>,
        vals: Vec<Row>,
        weights: Vec<u32>,
        children: Vec<Child>,
        page: PageRef,
    ) -> Arc<Node> {
        Arc::new(Node {
            keys: NodeKeys::Leaf(keys.into()),
            vals: vals.into(),
            wsum: weights.iter().map(|&w| w as usize).sum(),
            weights: weights.into(),
            children,
            packed: None,
            lazy: None,
            sizes: Mutex::new(None),
            page: AtomicU32::new(page.page),
            tag: tag_words(&page.tag),
            origin: PageRef::NONE,
            same_keys: false,
        })
    }

    /// An interior node reconstructed from disk at `page` (format.rs `read_tree` /
    /// `read_skeleton_node`): the record-free separators + children skeleton (v24). Children may be
    /// `Resident` (the fully-resident in-memory load) or `OnDisk` (the demand-paged skeleton load).
    pub(crate) fn loaded_interior(
        keys: Vec<Vec<u8>>,
        children: Vec<Child>,
        page: PageRef,
    ) -> Arc<Node> {
        Self::persisted_interior(NodeKeys::separators(keys), children, page)
    }

    fn persisted_interior(keys: NodeKeys, children: Vec<Child>, page: PageRef) -> Arc<Node> {
        debug_assert_eq!(children.len(), keys.len() + 1, "interior child count");
        Arc::new(Node {
            keys,
            vals: LeafVec::new(),
            weights: LeafVec::new(),
            children,
            packed: None,
            lazy: None,
            wsum: 0,
            sizes: Mutex::new(None),
            page: AtomicU32::new(page.page),
            tag: tag_words(&page.tag),
            origin: PageRef::NONE,
            same_keys: false,
        })
    }

    /// A **Packed** leaf reconstructed from disk at `page` for the demand-paging fault path
    /// (format.rs `decode_leaf_node`, packed-leaf.md §5). Keys, weights, and rows remain in the
    /// retained page block and are accessed through the accessor seam. Returns the bare `Node` —
    /// the buffer pool wraps it in an `Arc` (paging.rs). A leaf has no children.
    pub(crate) fn leaf_loaded_packed(packed: PackedLeaf, page: PageRef) -> Node {
        Node {
            keys: NodeKeys::default(),
            vals: LeafVec::new(),
            weights: LeafVec::new(),
            children: Vec::new(),
            packed: Some(packed),
            lazy: None,
            wsum: 0,
            sizes: Mutex::new(None),
            page: AtomicU32::new(page.page),
            tag: tag_words(&page.tag),
            origin: PageRef::NONE,
            same_keys: false,
        }
    }

    /// Deferral (deferred-interior.md §9.4): the persisted page a copy of this node replaces, and
    /// whether the copy's separators are still that page's -- this node's own page when it is
    /// persisted, else what it inherited. The Go core's `originOf`.
    pub(crate) fn origin_of(&self) -> (PageRef, bool) {
        let r = self.page_ref();
        if r.page != 0 {
            (r, true)
        } else {
            (self.origin, self.same_keys)
        }
    }

    /// A dirty interior copy of `from` with these separators and children, inheriting its origin;
    /// `same_keys` is kept only when the separators are `from`'s unchanged.
    fn copy_interior(
        from: &Node,
        keys: NodeKeys,
        children: Vec<Child>,
        keys_unchanged: bool,
    ) -> Node {
        let mut n = Node::interior(keys, children);
        let (origin, same) = from.origin_of();
        n.origin = origin;
        n.same_keys = same && keys_unchanged;
        n
    }

    /// This node's page and tag ([`PageRef::NONE`] while dirty).
    pub(crate) fn page_ref(&self) -> PageRef {
        let mut tag = crate::crypto::NO_TAG;
        tag[..8].copy_from_slice(&self.tag[0].load(Ordering::Acquire).to_be_bytes());
        tag[8..].copy_from_slice(&self.tag[1].load(Ordering::Acquire).to_be_bytes());
        PageRef {
            page: self.page.load(Ordering::Acquire),
            tag,
        }
    }

    /// Record the page a commit wrote this node to (the tag first, so a reader that sees the page
    /// sees its tag), or clear it ([`PageRef::NONE`]) for a discarded plan.
    pub(crate) fn set_page_ref(&self, page: PageRef) {
        self.tag[0].store(
            u64::from_be_bytes(page.tag[..8].try_into().unwrap()),
            Ordering::Release,
        );
        self.tag[1].store(
            u64::from_be_bytes(page.tag[8..].try_into().unwrap()),
            Ordering::Release,
        );
        self.page.store(page.page, Ordering::Release);
        if page.page != 0 && self.is_leaf() {
            // A clean leaf is never edited in place: its size facts have no further use.
            *self.sizes_lock() = None;
        }
    }

    pub(crate) fn is_leaf(&self) -> bool {
        self.children.is_empty()
    }

    /// Logical key count. Packed leaves derive it from their PAX directory and deliberately keep
    /// no per-record key objects in the node.
    pub(crate) fn len(&self) -> usize {
        if let Some(lz) = &self.lazy {
            return lz.at.len();
        }
        self.packed
            .as_ref()
            .map_or(self.keys.len(), PackedLeaf::len)
    }

    /// The packed leaf holding row `i`'s stored bytes and the row's index there: the node's own
    /// page, or a lazy leaf's base page for a row it has not replaced.
    /// `None` when a private slot holds the row.
    #[inline]
    fn stored(&self, i: usize) -> Option<(&PackedLeaf, usize)> {
        if let Some(p) = &self.packed {
            return Some((p, i));
        }
        match &self.lazy {
            Some(lz) if lz.at[i] >= 0 => Some((lz.packed(), lz.at[i] as usize)),
            _ => None,
        }
    }

    #[inline]
    fn private_slot(&self, i: usize) -> usize {
        self.lazy.as_ref().map_or(i, |lz| lz.private_slot(i))
    }

    /// Borrow an inline UTF-8 slot for this leaf only. A deferred, invalid
    /// or reconstructed span needs the ordinary checked decoder.
    pub(crate) fn text_at(&self, i: usize, c: usize) -> std::result::Result<Option<&str>, ()> {
        match self.stored(i) {
            Some((p, at)) => match p.value_span(c, at) {
                None => Ok(None),
                Some(Cow::Borrowed(span)) => {
                    let bytes = crate::format::inline_string_payload(span).ok_or(())?;
                    std::str::from_utf8(bytes).map(Some).map_err(|_| ())
                }
                Some(Cow::Owned(_)) => Err(()),
            },
            None => match &self.vals[self.private_slot(i)][c] {
                Value::Text(s) => Ok(Some(s)),
                Value::Null => Ok(None),
                _ => Err(()),
            },
        }
    }

    /// Borrow the body of a class-equality byte column while the leaf
    /// is pinned. Reconstructed and deferred slots use the checked reader.
    #[inline]
    pub(crate) fn bytes_at(
        &self,
        i: usize,
        c: usize,
        fixed: bool,
    ) -> std::result::Result<Option<&[u8]>, ()> {
        match self.stored(i) {
            Some((p, at)) => match p.value_span(c, at) {
                None => Ok(None),
                Some(Cow::Borrowed(span)) if fixed => Ok(Some(span)),
                Some(Cow::Borrowed(span)) => {
                    Ok(Some(crate::format::inline_string_payload(span).ok_or(())?))
                }
                Some(Cow::Owned(_)) => Err(()),
            },
            None => match &self.vals[self.private_slot(i)][c] {
                Value::Null => Ok(None),
                Value::Uuid(b) => Ok(Some(b)),
                Value::Bytea(b) => Ok(Some(b)),
                v => v.host_body().map(Some).ok_or(()),
            },
        }
    }

    /// Read the signed coefficient at the bound fixed decimal's storage scale.
    pub(crate) fn decimal_at(
        &self,
        i: usize,
        c: usize,
        scale: i16,
    ) -> std::result::Result<Option<i128>, ()> {
        match self.stored(i) {
            Some((p, at)) => Ok(p
                .value_span(c, at)
                .map(|b| crate::format::fixed_decimal_unscaled(&b))),
            None => match &self.vals[self.private_slot(i)][c] {
                Value::Decimal(d) => d.unscaled_i128(i32::from(scale)).map(Some).ok_or(()),
                Value::Null => Ok(None),
                _ => Err(()),
            },
        }
    }

    /// A bound floating operand may be on a clean or partially edited
    /// page. Keep its stored width and sign bits until typed evaluation.
    #[inline]
    pub(crate) fn float_bits_at(&self, i: usize, c: usize) -> std::result::Result<Option<i64>, ()> {
        match self.stored(i) {
            Some((p, at)) => Ok(p.float_column(c).ok_or(())?.bits(at)),
            None => match self.vals[self.private_slot(i)][c] {
                Value::Float32(x) => Ok(Some(i64::from(x.to_bits()))),
                Value::Float64(x) => Ok(Some(x.to_bits() as i64)),
                Value::Null => Ok(None),
                _ => Err(()),
            },
        }
    }

    /// Read a bound integer column without constructing a Value.
    pub(crate) fn integer_at(
        &self,
        i: usize,
        c: usize,
        ty: crate::types::ScalarType,
    ) -> Option<i64> {
        match self.stored(i) {
            Some((p, at)) => p.integer_slot(c, at, ty),
            None => match self.vals[self.private_slot(i)][c] {
                Value::Int(x) => Some(x),
                Value::Host(ref h) => Some(h.as_int().expect("integer class")),
                Value::Null => None,
                _ => unreachable!("integer column"),
            },
        }
    }

    /// Key `i`: a borrowed span (a Packed leaf's into its retained page block), or a key built for
    /// the caller when the page stores a shared prefix — the leaf keeps no rebuilt keys. A reader
    /// that only compares uses [`cmp_key_at`](Self::cmp_key_at); one that only borrows each key in
    /// turn uses [`key_into`](Self::key_into).
    pub(crate) fn key_at(&self, i: usize) -> Cow<'_, [u8]> {
        match self.stored(i) {
            None => Cow::Borrowed(&self.keys[self.private_slot(i)]),
            Some((p, at)) => p.key(at),
        }
    }

    /// Key `i` as a span: borrowed, or — under a shared prefix — built into `buf`.
    pub(crate) fn key_into<'a>(&'a self, i: usize, buf: &'a mut Vec<u8>) -> &'a [u8] {
        match self.stored(i) {
            None => &self.keys[self.private_slot(i)],
            Some((p, at)) => p.key_into(at, buf),
        }
    }

    /// A private slot holds a complete key. A lazy slot may still
    /// borrow both pieces from the original page.
    #[inline]
    pub(crate) fn key_parts(&self, i: usize) -> (&[u8], &[u8]) {
        match self.stored(i) {
            None => (&[], &self.keys[self.private_slot(i)]),
            Some((p, at)) => p.key_parts(at),
        }
    }

    /// `key_at(i).cmp(probe)` without building a prefixed leaf's key.
    pub(crate) fn cmp_key_at(&self, i: usize, probe: &[u8]) -> std::cmp::Ordering {
        match self.stored(i) {
            None => self.keys[self.private_slot(i)].as_slice().cmp(probe),
            Some((p, at)) => p.cmp_key(at, probe),
        }
    }

    /// Record `i`'s serialized weight. Packed leaves derive it from key and PAX column spans.
    fn weight_at(&self, i: usize) -> u32 {
        match &self.packed {
            None => self.weights[i],
            Some(p) => p.record_weight(i),
        }
    }

    fn total_weight(&self) -> usize {
        match &self.packed {
            None => {
                #[cfg(test)]
                if leaf_sizes_check::on() {
                    assert_eq!(
                        self.wsum,
                        self.weights.iter().map(|&w| w as usize).sum::<usize>(),
                        "BUG: a leaf's running weight and its weights disagree"
                    );
                }
                self.wsum
            }
            Some(p) => (0..self.len()).map(|i| p.record_weight(i) as usize).sum(),
        }
    }

    /// A lazy leaf's rows, for the page-reading size and encode paths (leaf_lazy.rs).
    fn lazy_view<'a>(&'a self, lz: &'a LazyLeaf) -> LazyView<'a> {
        LazyView {
            base: lz.packed(),
            at: &lz.at,
            keys: &self.keys,
            vals: &self.vals,
            lazy: Some(lz),
        }
    }

    /// This node's serialized payload size (format.md): a leaf is `Σ weights +
    /// leaf_overhead(N, shape) − saving` (v52 "Leaf payload"); an interior node is `ptr·(N+1) + 4·N +
    /// Σ sep_len` (child pointers + separator directory + key blob — record-free, v24; `ptr` is 4,
    /// or 20 with an encrypted file's tags — encrypted.md §2).
    fn payload(&self, cap: Cap, shape: &LeafShape) -> usize {
        if !self.is_leaf() {
            return interior_payload(cap, &self.keys);
        }
        match &self.packed {
            // A clean leaf's size is the content length its page records.
            Some(p) => p.payload_len(),
            None => self.plain_payload(shape) - self.content_saving(cap, shape),
        }
    }

    /// A leaf's payload before its content-dependent savings.
    fn plain_payload(&self, shape: &LeafShape) -> usize {
        leaf_base(self.total_weight(), self.len(), shape)
    }

    /// The bytes a **decoded** leaf's content-dependent encodings save: the shared key prefix and
    /// its regions' base-plus-offsets, dictionary and packed-array forms. The kept size facts are
    /// used when they cover the leaf's rows; a dirty leaf measured here keeps them.
    fn content_saving(&self, cap: Cap, shape: &LeafShape) -> usize {
        let n = self.len();
        if n == 0 {
            return 0;
        }
        let prefix = leaf_prefix_saving(n, &self.key_at(0), &self.key_at(n - 1));
        if !shape.content_cols() {
            return prefix;
        }
        if let Some(lz) = &self.lazy {
            return prefix + self.lazy_saving(lz, cap, shape);
        }
        let mut sizes = self.sizes_lock();
        if sizes.as_ref().is_none_or(|sz| sz.len() != n) {
            let mut measured =
                LeafSizes::measure(shape, cap, n, &|i| &self.keys[i], &|i| &self.vals[i]);
            if self.page.load(Ordering::Relaxed) != 0 {
                return prefix + measured.saving(shape);
            }
            // A dirty leaf's rows change only with its facts (`node_insert`, `node_remove`), so it
            // keeps them: the deletes and replacements that follow take one row out of them.
            *sizes = Some(Box::new(measured));
        }
        let sz = sizes.as_mut().expect("measured above");
        sz.refresh(shape, &|i| &self.vals[i]);
        let regions = sz.saving(shape);
        #[cfg(test)]
        if leaf_sizes_check::on() {
            let fresh = LeafSizes::measure(shape, cap, n, &|i| &self.keys[i], &|i| &self.vals[i])
                .saving(shape);
            assert_eq!(
                regions, fresh,
                "BUG: a leaf's kept size facts and a fresh measurement disagree"
            );
        }
        prefix + regions
    }

    /// [`content_saving`](Self::content_saving)'s region part for a lazy leaf: its facts come from
    /// the page (frozen columns) and from stored spans, with no value decoded.
    fn lazy_saving(&self, lz: &LazyLeaf, cap: Cap, shape: &LeafShape) -> usize {
        let view = self.lazy_view(lz);
        let n = self.len();
        let mut sizes = self.sizes_lock();
        let regions = if sizes.as_ref().is_some_and(|sz| sz.len() == n)
            || self.page.load(Ordering::Relaxed) == 0
        {
            if sizes.as_ref().is_none_or(|sz| sz.len() != n) {
                // A dirty leaf's rows change only with its facts, so it keeps them.
                *sizes = Some(Box::new(LeafSizes::measure_lazy(shape, cap, &view)));
            }
            let sz = sizes.as_mut().expect("measured above");
            sz.refresh_lazy(shape, &view);
            sz.saving(shape)
        } else {
            LeafSizes::measure_lazy(shape, cap, &view).saving(shape)
        };
        #[cfg(test)]
        if leaf_sizes_check::on() {
            let rows = self.decoded_rows().expect("a lazy leaf's rows decode");
            let keys: Vec<Cow<'_, [u8]>> = (0..n).map(|i| self.key_at(i)).collect();
            let fresh =
                LeafSizes::measure(shape, cap, n, &|i| &keys[i], &|i| &rows[i]).saving(shape);
            assert_eq!(
                regions,
                fresh,
                "BUG: a lazy leaf's size facts ({} columns frozen) and a fresh measurement disagree",
                sizes.as_ref().map_or(0, |sz| sz.frozen()),
            );
        }
        regions
    }

    /// The kept size facts. A panic while they were held leaves nothing half-written that a later
    /// reader would trust (the cross-check panics before any use), so a poisoned lock is entered.
    fn sizes_lock(&self) -> MutexGuard<'_, Option<Box<LeafSizes>>> {
        self.sizes.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// The kept size facts of a leaf the caller owns.
    fn sizes_mut(&mut self) -> &mut Option<Box<LeafSizes>> {
        self.sizes.get_mut().unwrap_or_else(|e| e.into_inner())
    }

    /// A threshold proof for a lazy leaf. A replacement retains the
    /// savings of untouched offset columns. For deletes, bound savings
    /// from above instead (leaf-write-cost.md §10).
    fn lazy_threshold(&self, plain: usize, limit: usize, shape: &LeafShape) -> Option<bool> {
        let lz = self.lazy.as_ref()?;
        let n = self.len();
        if n < 2 || !shape.content_cols() {
            return None;
        }
        let base = lz.packed();
        let mut bytes = plain - leaf_prefix_saving(n, &self.key_at(0), &self.key_at(n - 1));
        if lz.same_rows {
            for fc in &shape.for_cols {
                if !lz.col_dirty[fc.col] {
                    bytes -= base.region_saving(fc.col);
                }
            }
            if bytes > limit
                && let Some(estimate) = &lz.array_fit
            {
                let spans = self
                    .wsum
                    .checked_sub(n * (shape.key_len + shape.fixed_bytes))?;
                bytes = bytes.saturating_sub(estimate.saving_floor(n, spans));
            }
            return (bytes <= limit).then_some(true);
        }
        if n >= base.len() {
            return None;
        }
        for fc in &shape.for_cols {
            bytes = bytes.saturating_sub(n * fc.w);
        }
        if bytes <= limit
            || (shape.item_cols.iter().any(|ic| ic.arr_w == 0)
                && (base.len() > 256 || lz.at.iter().any(|&at| at < 0)))
        {
            return None;
        }
        for ic in &shape.item_cols {
            let upper = if ic.arr_w != 0 {
                // Fixed keys and one variable region let us bound the
                // element count without walking the surviving slots.
                if shape.key_len != 0
                    && shape.var == 1
                    && let Some(spans) = self
                        .wsum
                        .checked_sub(n * (shape.key_len + shape.fixed_bytes))
                    && let Some(saving) =
                        base.sampled_array_saving_bound(ic.col, ic.arr_w, &lz.at, spans)
                    && bytes.saturating_sub(saving) > limit
                {
                    return Some(false);
                }
                base.array_saving_bound(ic.col, ic.arr_w, &lz.at)?
            } else {
                // A deletion increases dictionary savings by at most one byte.
                base.region_saving(ic.col) + (base.len() - n)
            };
            bytes = bytes.saturating_sub(upper);
        }
        (bytes > limit).then_some(false)
    }

    /// Whether a leaf's payload is below `limit`. The content-dependent saving is computed only
    /// when the size without it does not already decide.
    fn leaf_payload_below(&self, limit: usize, cap: Cap, shape: &LeafShape) -> bool {
        match &self.packed {
            Some(p) => p.payload_len() < limit,
            None => {
                let plain = self.plain_payload(shape);
                if plain < limit {
                    return true;
                }
                if let Some(fits) = self.lazy_threshold(plain, limit - 1, shape) {
                    #[cfg(test)]
                    if leaf_sizes_check::on() {
                        assert_eq!(fits, plain - self.content_saving(cap, shape) < limit);
                    }
                    return fits;
                }
                // A stale range overstates the saving: when even that leaves the leaf at or above
                // the limit, the columns need no rescan.
                let n = self.len();
                let upper = match self.sizes_lock().as_deref_mut() {
                    Some(sz) if sz.stale() && sz.len() == n && n > 0 => Some(
                        sz.saving(shape)
                            + leaf_prefix_saving(n, &self.key_at(0), &self.key_at(n - 1)),
                    ),
                    _ => None,
                };
                if upper.is_some_and(|upper| plain.saturating_sub(upper) >= limit) {
                    return false;
                }
                plain - self.content_saving(cap, shape) < limit
            }
        }
    }

    /// Binary-search a **leaf**'s keys: `Ok(i)` if `key` sits at index `i`, else `Err(i)` for the
    /// insertion slot. `Vec<u8>::cmp` is lexicographic (memcmp) — the key contract. A Packed leaf
    /// compares the probe with its shared key prefix once and then with the stored suffixes.
    pub(crate) fn search(&self, key: &[u8]) -> std::result::Result<usize, usize> {
        if let Some(p) = &self.packed {
            return p.search(key);
        }
        if let Some(lz) = self.lazy.as_deref().filter(|lz| lz.same_rows) {
            return lz.packed().search(key); // the page's keys, in order
        }
        let mut lo = 0usize;
        let mut hi = self.len();
        while lo < hi {
            let mid = (lo + hi) / 2;
            match self.cmp_key_at(mid, key) {
                std::cmp::Ordering::Less => lo = mid + 1,
                std::cmp::Ordering::Greater => hi = mid,
                std::cmp::Ordering::Equal => return Ok(mid),
            }
        }
        Err(lo)
    }

    /// The child an **interior** descent takes for `key`: `partition_point(sep ≤ key)` — a key
    /// equal to a separator lies in the **right** subtree (the copy-up separator is the right
    /// half's first key; format.md "Interior node").
    fn child_slot(&self, key: &[u8]) -> usize {
        self.keys.partition_point(|k| k.as_slice() <= key)
    }

    /// Reconstruct value row `i` as an owned [`Row`] — the value-read seam (packed-leaf.md §4), on
    /// a **leaf**. A **Decoded** leaf clones `vals[i]`; a **Packed** leaf reconstructs the whole row
    /// from the retained PAX directories on demand. Fallible so the Packed reconstruction can
    /// surface a corrupt *touched* inline body (`XX001`, packed-leaf.md §8); the Decoded path never
    /// errors.
    pub(crate) fn row_at(&self, i: usize) -> Result<Row> {
        match self.stored(i) {
            None => Ok(self.vals[self.private_slot(i)].clone()),
            Some((p, at)) => p.row(at),
        }
    }

    /// [`row_at`](Self::row_at) reading only the columns `mask` touches from a page; the others are
    /// NULL ([`PackedLeaf::row_masked`]). A Decoded leaf clones its row.
    pub(crate) fn row_at_masked(&self, i: usize, mask: &[bool]) -> Result<Row> {
        match self.stored(i) {
            None => Ok(self.vals[self.private_slot(i)].clone()),
            Some((p, at)) => p.row_masked(at, mask),
        }
    }

    /// [`row_at`](Self::row_at) into a caller-owned buffer, reusing its allocation (the read-ahead
    /// window's recycled rows, extensibility.md §4.2.1). On error `out` holds a partial row the caller
    /// must discard.
    pub(crate) fn row_at_into(&self, i: usize, out: &mut Row) -> Result<()> {
        match self.stored(i) {
            None => {
                out.clone_from(&self.vals[self.private_slot(i)]);
                Ok(())
            }
            Some((p, at)) => p.row_into(at, out),
        }
    }

    /// Reconstruct **only** column `c` of row `i` — the touched-column path (packed-leaf.md §4/§6,
    /// the `OP_Column`/`slot_getsomeattrs` model PAX's column regions make O(1)). A **Decoded** leaf
    /// clones `vals[i][c]`; a **Packed** leaf decodes the single column span and reads no other column.
    pub(crate) fn col_at(&self, i: usize, c: usize) -> Result<Value> {
        match self.stored(i) {
            None => Ok(self.vals[self.private_slot(i)][c].clone()),
            Some((p, at)) => p.value(c, at),
        }
    }

    /// [`col_at`](Self::col_at) with a deferred value resolved — for a reader that uses the value
    /// now. A Packed leaf decodes an inline body straight from its page
    /// ([`PackedLeaf::value_resolved`](crate::format::PackedLeaf::value_resolved)); a Decoded leaf
    /// resolves a held deferred value without cloning its handle.
    pub(crate) fn col_at_resolved(&self, i: usize, c: usize) -> Result<Value> {
        match self.stored(i) {
            None => match &self.vals[self.private_slot(i)][c] {
                Value::Unfetched(u) => crate::format::resolve_unfetched_self(u),
                v => Ok(v.clone()),
            },
            Some((p, at)) => p.value_resolved(c, at),
        }
    }

    /// Whether column `c` of row `i` is NULL, without reconstructing the value (packed-leaf.md §11
    /// Track A4): the PAX null bitmap / zero-length span on a Packed leaf. A deferred large value is
    /// never NULL.
    pub(crate) fn col_is_null(&self, i: usize, c: usize) -> bool {
        match self.stored(i) {
            None => matches!(self.vals[self.private_slot(i)][c], Value::Null),
            Some((p, at)) => p.is_null(c, at),
        }
    }

    /// Original byte count for a bound string operand. A decoded slot is
    /// borrowed, and a packed inline block is never cloned or decompressed.
    pub(crate) fn string_octets(&self, i: usize, c: usize) -> Result<Option<i64>> {
        if let Some((p, at)) = self.stored(i) {
            return p.string_octets(c, at, None);
        }
        let v = &self.vals[self.private_slot(i)][c];
        let resolved;
        let v = if let Value::Unfetched(u) = v {
            if u.stored_type().is_some()
                && let Some(n) = u.string_octets()
            {
                return Ok(Some(n));
            }
            resolved = crate::format::resolve_unfetched_self(u)?;
            &resolved
        } else {
            v
        };
        match v {
            Value::Text(s) | Value::Bpchar(s) => Ok(Some(s.len() as i64)),
            Value::Bytea(b) => Ok(Some(b.len() as i64)),
            Value::Null => Ok(None),
            _ => unreachable!("string length requires a string column"),
        }
    }

    /// A known length (including NULL) without cloning a decoded value or
    /// expanding a packed integer array. Other spans need a checked read.
    pub(crate) fn array_length(&self, i: usize, c: usize) -> Option<Option<usize>> {
        if let Some((p, at)) = self.stored(i) {
            let n = p.integer_array_counts(c)?[at];
            return Some((n != u8::MAX).then_some(n as usize));
        }
        match &self.vals[self.private_slot(i)][c] {
            Value::Array(a) => Some(Some(a.elements.len())),
            Value::Null => Some(None),
            _ => None,
        }
    }

    /// Encoded elements of a present packed array.
    pub(crate) fn integer_array(
        &self,
        i: usize,
        c: usize,
    ) -> Option<impl ExactSizeIterator<Item = u64> + Clone + '_> {
        let (p, at) = self.stored(i)?;
        p.integer_array(c, at)
    }

    /// The stored bytes of column `c` of row `i`, borrowed from a Packed leaf's page (Track A4):
    /// `Some(None)` for NULL, `Some(Some(span))` for the tagged codec bytes. `None` on a Decoded leaf,
    /// which holds values rather than stored bytes.
    pub(crate) fn col_span(&self, i: usize, c: usize) -> Option<Option<Cow<'_, [u8]>>> {
        self.stored(i).map(|(p, at)| p.value_span(c, at))
    }

    /// The large-value scan units (chain pages, decompress slabs) record `i` adds for the touched
    /// columns `mask` — on a Packed leaf read off each touched variable column's stored tag
    /// ([`crate::format::span_scan_units`]), on a Decoded leaf the row path's
    /// [`crate::format::record_scan_units`] over the row (Track A4; cost.md §3).
    pub(crate) fn record_scan_units(
        &self,
        i: usize,
        shape: &LeafShape,
        cap: Cap,
        mask: &[bool],
    ) -> crate::format::ScanUnits {
        let col_types: &[ColType] = &shape.col_types;
        match self.stored(i) {
            None => crate::format::record_scan_units(
                shape,
                &self.key_at(i),
                &self.vals[self.private_slot(i)],
                cap,
                mask,
            ),
            Some((p, i)) => {
                let mut units = crate::format::ScanUnits {
                    pages: 0,
                    decompress: 0,
                };
                for (c, ty) in col_types.iter().enumerate() {
                    if mask[c]
                        && crate::format::fixed_value_width(ty).is_none()
                        && let Some(span) = p.chain_span(c, i)
                    {
                        crate::format::span_scan_units(span, cap, &mut units);
                    }
                }
                units
            }
        }
    }

    /// Borrow leaf row `i` for the duration of `f`, avoiding an owned clone on the Decoded hot
    /// path (the scan/visit callbacks that only need a `&Row`) — the "materialize-then-lend"
    /// borrow helper (packed-leaf.md §4). The old two-form masked/unmasked reconstruction seam is
    /// **collapsed** (bplus-reshape.md B4): a Packed leaf's reconstruction is uniformly lazy
    /// (fixed-width columns decode eagerly, variable columns defer as self-resolving `Unfetched`),
    /// so a reconstruction mask no longer exists — the query's touched set survives as the cost
    /// basis + the scan layer's resolve prefetch, and a missed value resolves on touch (the
    /// demand-fault backstop).
    fn with_row<R>(&self, i: usize, f: impl FnOnce(&Row) -> Result<R>) -> Result<R> {
        match self.stored(i) {
            None => f(&self.vals[self.private_slot(i)]),
            Some((p, at)) => f(&p.row(at)?),
        }
    }

    /// Every value row of a **leaf**, owned — the mutation-descent materialization
    /// (packed-leaf.md §7). A **Decoded** leaf clones `vals`; a **Packed** leaf reconstructs every
    /// row so the rebuilt node is Decoded (`build_leaf`/`node_insert`/`node_remove`/`merge_at` then
    /// run unchanged).
    pub(crate) fn decoded_rows(&self) -> Result<Vec<Row>> {
        if self.packed.is_none() && self.lazy.is_none() {
            return Ok(self.vals.to_vec());
        }
        (0..self.len()).map(|i| self.row_at(i)).collect()
    }

    /// Materialize a leaf's keys, rows, and weights together at the Packed→Decoded mutation
    /// boundary. This is the only place a clean leaf creates owned per-record keys/weights.
    fn decoded_parts(&self) -> Result<(Vec<Vec<u8>>, Vec<Row>, Vec<u32>)> {
        if self.packed.is_none() && self.lazy.is_none() {
            return Ok((
                self.keys.to_vec(),
                self.vals.to_vec(),
                self.weights.to_vec(),
            ));
        }
        let n = self.len();
        let mut keys = Vec::with_capacity(n);
        let mut vals = Vec::with_capacity(n);
        let mut weights = Vec::with_capacity(n);
        for i in 0..n {
            // Each key is assembled from the leaf's shared prefix and its stored suffix, without
            // rebuilding the leaf's keys as one buffer first.
            keys.push(match self.stored(i) {
                Some((p, at)) => p.key_owned(at),
                None => self.keys[self.private_slot(i)].clone(),
            });
            vals.push(self.row_at(i)?);
            weights.push(self.weight_at(i));
        }
        Ok((keys, vals, weights))
    }
    /// This leaf as an ordinary decoded leaf with the same page: every row decoded, its keys
    /// copied. For a persisted lazy root that is not re-faulted (storage.rs
    /// `demote_clean_leaves`).
    pub(crate) fn decoded_leaf_copy(&self) -> Result<Node> {
        let (keys, vals, weights) = self.decoded_parts()?;
        let wsum = weights.iter().map(|&w| w as usize).sum();
        let out = Node {
            keys: NodeKeys::Leaf(keys.into()),
            vals: vals.into(),
            weights: weights.into(),
            children: Vec::new(),
            packed: None,
            lazy: None,
            wsum,
            sizes: Mutex::new(None),
            page: AtomicU32::new(0),
            tag: tag_words(&crate::crypto::NO_TAG),
            origin: PageRef::NONE,
            same_keys: false,
        };
        out.set_page_ref(self.page_ref());
        Ok(out)
    }

    /// A dirty copy of leaf `node` with no row decoded: `node` is a packed leaf, or a dirty lazy
    /// leaf another holder still shares.
    ///
    /// The copy holds no keys or rows of its own until the first put. Untouched records
    /// continue to read from the page through
    /// [`stored`](Self::stored). A split or merge copies the keys and rows out first
    /// ([`materialize`](Self::materialize), [`decoded_parts`](Self::decoded_parts)).
    fn lazy_copy(node: &Arc<Node>) -> Node {
        let mut out = Node {
            keys: NodeKeys::default(),
            vals: LeafVec::new(),
            weights: LeafVec::new(),
            children: Vec::new(),
            packed: None,
            lazy: None,
            wsum: 0,
            sizes: Mutex::new(None),
            page: AtomicU32::new(0),
            tag: tag_words(&crate::crypto::NO_TAG),
            origin: PageRef::NONE,
            same_keys: false,
        };
        if let Some(p) = &node.packed {
            let n = p.len();
            let (weights, wsum) = p.record_weights();
            let patch_ok = p.inline_only();
            out.weights = weights.into();
            out.wsum = wsum;
            out.lazy = Some(Box::new(LazyLeaf {
                base: Arc::clone(node),
                at: (0..n as i32).collect(),
                compact: true,
                same_rows: true,
                patch_ok,
                // A record of the page with a large-value form has a plan that can change with
                // any column, so every column then counts as changed from the first replacement.
                col_dirty: vec![!patch_ok; p.shape().k()],
                array_fit: if patch_ok { ArrayFit::new(p) } else { None },
            }));
            return out;
        }
        out.keys = node.keys.clone();
        out.vals = node.vals.clone();
        out.weights = node.weights.clone();
        out.wsum = node.wsum;
        out.lazy = node.lazy.clone();
        *out.sizes_mut() = node.sizes_lock().clone();
        out
    }

    /// Expand compact replacements before moving any logical slots.
    /// If no private records exist, a deletion still needs no vectors.
    fn prepare_lazy_slots(&mut self, needs_private: bool) {
        let Some(lz) = self.lazy.as_deref_mut() else {
            return;
        };
        if lz.compact && !self.keys.is_empty() {
            let mut keys = vec![Vec::new(); lz.at.len()];
            let mut vals = vec![Vec::new(); lz.at.len()];
            for (i, &at) in lz.at.iter().enumerate() {
                if at < 0 {
                    let slot = lz.private_slot(i);
                    keys[i] = std::mem::take(&mut self.keys[slot]);
                    vals[i] = std::mem::take(&mut self.vals[slot]);
                }
            }
            self.keys = NodeKeys::Leaf(keys.into());
            self.vals = vals.into();
        } else if needs_private && self.keys.is_empty() {
            self.keys = NodeKeys::Leaf(vec![Vec::new(); lz.at.len()].into());
            self.vals = vec![Vec::new(); lz.at.len()].into();
        }
        lz.compact = false;
        lz.same_rows = false;
        lz.col_dirty.clear();
        lz.array_fit = None;
    }

    /// Decode every row a lazy leaf still reads from its page and copy its keys, making it an
    /// ordinary decoded leaf. Nothing is changed when a row fails to decode.
    fn materialize(&mut self) -> Result<()> {
        let Some(lz) = self.lazy.as_deref() else {
            return Ok(());
        };
        let base = lz.packed();
        let mut decoded = Vec::new();
        for (i, &at) in lz.at.iter().enumerate() {
            if at >= 0 {
                decoded.push((i, base.key_owned(at as usize), base.row(at as usize)?));
            }
        }
        self.prepare_lazy_slots(true);
        for (i, key, row) in decoded {
            self.keys[i] = key;
            self.vals[i] = row;
        }
        self.lazy = None;
        *self.sizes_mut() = None; // the builder measures the rows
        Ok(())
    }

    /// Insert or replace a row in a dirty leaf the caller owns, then split it if it no longer
    /// fits. `found` is [`search`](Self::search)'s answer for `key`.
    #[allow(clippy::too_many_arguments)]
    fn leaf_put(
        &mut self,
        found: std::result::Result<usize, usize>,
        key: Vec<u8>,
        val: Row,
        weight: u32,
        old: &mut OldRow,
        cap: Cap,
        shape: &LeafShape,
    ) -> Result<Ins> {
        debug_assert!(self.packed.is_none(), "a dirty leaf is not packed");
        if found.is_err() || self.lazy.as_ref().is_some_and(|lz| !lz.compact) {
            self.prepare_lazy_slots(true);
        }
        let i = match found {
            Ok(i) => {
                if self.lazy.is_some() {
                    if old.want {
                        old.row = Some(self.row_at(i)?);
                    }
                    self.replace_lazy_row(i, key, val, weight, cap, shape);
                } else {
                    // The facts follow the row: the old one out, the new one in.
                    let n = self.len();
                    let sizes = self.sizes.get_mut().unwrap_or_else(|e| e.into_inner());
                    if let Some(sz) = sizes {
                        // Facts with a dictionary kept as distinct cannot take a row: they are
                        // dropped, and the leaf is measured again only if its plain size no
                        // longer decides.
                        if !sz.distinct()
                            && sz.len() == n
                            && sz.remove_row(shape, cap, &key, &self.vals[i])
                        {
                            sz.add_row(shape, cap, &key, &val);
                        } else {
                            *sizes = None;
                        }
                    }
                    let prev = std::mem::replace(&mut self.vals[i], val);
                    if old.want {
                        old.row = Some(prev);
                    }
                    self.wsum = self.wsum + weight as usize - self.weights[i] as usize;
                    self.weights[i] = weight;
                }
                old.replaced = true;
                i
            }
            Err(i) => {
                if let Some(lz) = self.lazy.as_deref_mut() {
                    lz.at.insert(i, -1);
                    if lz.patch_ok && !crate::format::row_all_inline(shape, cap, &key, &val) {
                        lz.patch_ok = false;
                    }
                    // Frozen facts hold only for the page's rows.
                    let sizes = self.sizes.get_mut().unwrap_or_else(|e| e.into_inner());
                    if sizes.as_ref().is_some_and(|sz| sz.frozen() > 0) {
                        *sizes = None;
                    }
                }
                let sizes = self.sizes.get_mut().unwrap_or_else(|e| e.into_inner());
                if let Some(sz) = sizes {
                    // Facts with a dictionary kept as distinct cannot take a row.
                    if sz.distinct() {
                        *sizes = None;
                    } else {
                        sz.add_row(shape, cap, &key, &val);
                    }
                }
                self.keys.insert(i, key);
                self.vals.insert(i, val);
                self.weights.insert(i, weight);
                self.wsum += weight as usize;
                i
            }
        };
        let plain = self.plain_payload(shape);
        if plain <= cap.c || self.len() < 2 {
            return Ok(Ins::Kept);
        }
        if self.lazy_threshold(plain, cap.c, shape) == Some(true) {
            #[cfg(test)]
            if leaf_sizes_check::on() {
                assert!(plain - self.content_saving(cap, shape) <= cap.c);
            }
            return Ok(Ins::Kept);
        }
        // Past its plain capacity the leaf fits only by its content-dependent savings. Keep
        // their facts with the node, so the inserts that follow add one row to them. (A lazy
        // leaf measures itself from its page.)
        let n = self.len();
        if self.lazy.is_none() && self.sizes_mut().as_ref().is_none_or(|sz| sz.len() != n) {
            let measured =
                LeafSizes::measure(shape, cap, n, &|i| &self.keys[i], &|i| &self.vals[i]);
            *self.sizes_mut() = Some(Box::new(measured));
        }
        if plain - self.content_saving(cap, shape) <= cap.c {
            return Ok(Ins::Kept);
        }
        // A split needs every row.
        self.materialize()?;
        // The same builder chooses the exact split point and separator bytes. Move the edited
        // vectors out rather than cloning them; the returned nodes replace this emptied one.
        let keys = std::mem::take(&mut self.keys).into_vec();
        let vals = std::mem::take(&mut self.vals).into_vec();
        let weights = std::mem::take(&mut self.weights).into_vec();
        self.wsum = 0;
        build_leaf(keys, vals, weights, cap, shape, Some(i))
    }

    /// Replace row `i` of a lazy leaf the caller owns.
    fn replace_lazy_row(
        &mut self,
        i: usize,
        key: Vec<u8>,
        val: Row,
        weight: u32,
        cap: Cap,
        shape: &LeafShape,
    ) {
        let Node {
            keys,
            vals,
            weights,
            lazy,
            sizes,
            wsum,
            ..
        } = self;
        let lz = lazy.as_deref_mut().expect("a lazy leaf");
        let base = lz
            .base
            .packed
            .as_ref()
            .expect("a lazy leaf's base is a packed leaf");
        let was_lazy = lz.at[i] >= 0;
        let mut changed = Vec::new();
        if lz.same_rows {
            // Row `i` is the page's record `i`. Which columns does the new row store differently?
            changed.reserve(shape.k());
            let inline =
                crate::format::replaced_columns(base, shape, cap, i, &key, &val, &mut changed);
            // Past RECORD_MAX the record's disposition plan decides each value's form, so no
            // column is known unchanged and the leaf is not built from its page.
            if !inline {
                lz.patch_ok = false;
                lz.array_fit = None;
            }
            if let Some(bound) = lz.array_fit {
                let prior = (!was_lazy).then(|| &vals[lz.private_slot(i)]);
                lz.array_fit = bound.replace(base, i, prior, &val);
            }
            for (c, changed) in changed.iter_mut().enumerate() {
                *changed |= !lz.patch_ok;
                lz.col_dirty[c] |= *changed;
            }
        } else if lz.patch_ok && !crate::format::row_all_inline(shape, cap, &key, &val) {
            lz.patch_ok = false;
        }
        let sizes = sizes.get_mut().unwrap_or_else(|e| e.into_inner());
        let mut redo = None;
        if let Some(sz) = sizes.as_deref_mut() {
            let view = LazyView {
                base,
                at: &lz.at,
                keys: &keys[..],
                vals: &vals[..],
                lazy: Some(lz),
            };
            let kept = if sz.len() != lz.at.len() {
                false
            } else if lz.same_rows {
                redo = sz.replace_cols(shape, cap, &view, i, &key, &val, &changed, was_lazy);
                redo.is_some()
            } else {
                // No column is frozen once a row was inserted or removed: the old row out, the
                // new one in.
                match view.row(i) {
                    Ok(old) if sz.remove_row(shape, cap, &key, &old) => {
                        sz.add_row(shape, cap, &key, &val);
                        true
                    }
                    _ => false,
                }
            };
            if !kept {
                *sizes = None;
            }
        }
        lz.replace(i, keys, vals, key, val);
        *wsum = *wsum + weight as usize - weights[i] as usize;
        weights[i] = weight;
        if let (Some(redo), Some(sz)) = (redo, sizes.as_deref_mut()) {
            let view = LazyView {
                base: lz.packed(),
                at: &lz.at,
                keys: &keys[..],
                vals: &vals[..],
                lazy: Some(lz),
            };
            sz.remeasure(shape, cap, &view, redo);
        }
    }

    /// Remove consecutive hits without decoding the surviving packed rows.
    fn remove_span(&mut self, i: usize, count: usize) {
        *self.sizes_mut() = None;
        let end = i + count;
        self.prepare_lazy_slots(false);
        if let Some(lz) = self.lazy.as_deref_mut() {
            lz.at.drain(i..end);
        }
        if !self.keys.is_empty() {
            self.keys.drain(i..end);
            self.vals.drain(i..end);
        }
        for weight in self.weights.drain(i..end) {
            self.wsum -= weight as usize;
        }
    }

    /// Remove row `i` of a dirty leaf the caller owns; the removed row goes to `out` when the
    /// caller wants it.
    fn leaf_delete(
        &mut self,
        i: usize,
        key: &[u8],
        out: Option<&mut Option<Row>>,
        cap: Cap,
        shape: &LeafShape,
    ) -> Result<()> {
        debug_assert!(self.packed.is_none(), "a dirty leaf is not packed");
        let n = self.len();
        if self.lazy.is_some() {
            // Kept facts follow the row out; frozen ones hold only for the page's rows.
            let exact = self
                .sizes_mut()
                .as_ref()
                .is_some_and(|sz| sz.frozen() == 0 && sz.len() == n);
            let removed = if out.is_some() || exact {
                Some(self.row_at(i)?)
            } else {
                None
            };
            let sizes = self.sizes.get_mut().unwrap_or_else(|e| e.into_inner());
            if let Some(sz) = sizes
                && !(exact
                    && sz.remove_row(shape, cap, key, removed.as_ref().expect("read when exact")))
            {
                *sizes = None;
            }
            self.prepare_lazy_slots(false);
            let lz = self.lazy.as_deref_mut().expect("a lazy leaf");
            lz.at.remove(i);
            self.wsum -= self.weights[i] as usize;
            if !self.keys.is_empty() {
                self.keys.remove(i);
                self.vals.remove(i);
            }
            self.weights.remove(i);
            if let Some(out) = out {
                *out = removed;
            }
            return Ok(());
        }
        let sizes = self.sizes.get_mut().unwrap_or_else(|e| e.into_inner());
        if let Some(sz) = sizes
            && !(sz.len() == n && sz.remove_row(shape, cap, key, &self.vals[i]))
        {
            *sizes = None;
        }
        self.wsum -= self.weights[i] as usize;
        self.keys.remove(i);
        self.weights.remove(i);
        let removed = self.vals.remove(i);
        if let Some(out) = out {
            *out = Some(removed);
        }
        Ok(())
    }
}

/// What a write reports about the row it replaced.
#[derive(Default)]
struct OldRow {
    /// The caller uses the previous row: without it, a row a lazy leaf has not decoded stays
    /// undecoded.
    want: bool,
    replaced: bool,
    row: Option<Row>,
}

/// The result of inserting into a subtree: either the rebuilt subtree, or a node that overflowed
/// and split into `left`, a **separator key** for the parent, and `right`. A leaf split **copies**
/// the right leaf's first key up (no record leaves the leaf level); an interior split **pushes**
/// its median separator up (format.md "Fan-out"). A multi-way split (format.md "Multi-way split")
/// carries its further nodes in `more`, each with the separator before it.
enum Ins {
    /// The uniquely owned dirty node passed to `node_insert` was edited in place. Its parent/root
    /// already points at the result, so no replacement `Arc` is needed.
    Kept,
    /// The key is already present and the caller asked to keep it: nothing was changed.
    Exists,
    Whole(Arc<Node>),
    Split {
        left: Arc<Node>,
        sep: Vec<u8>,
        right: Arc<Node>,
        /// The further nodes of a multi-way split, each with the separator that precedes it. Empty
        /// for a two-way split.
        more: Vec<(Vec<u8>, Arc<Node>)>,
    },
}

/// Prepend `left` and `sep` to a build of the remaining entries (format.md "Multi-way split").
fn join_split(left: Arc<Node>, sep: Vec<u8>, rest: Ins) -> Ins {
    match rest {
        Ins::Whole(right) => Ins::Split {
            left,
            sep,
            right,
            more: Vec::new(),
        },
        Ins::Split {
            left: rleft,
            sep: rsep,
            right: rright,
            more: rmore,
        } => {
            let mut more = Vec::with_capacity(1 + rmore.len());
            more.push((rsep, rright));
            more.extend(rmore);
            Ins::Split {
                left,
                sep,
                right: rleft,
                more,
            }
        }
        Ins::Kept | Ins::Exists => unreachable!("fresh builders never edit an existing node"),
    }
}

/// Replace child `i` of an interior's vectors with the nodes of a child's split and insert its
/// separators, in order. Returns the index of the last separator inserted — the edited position
/// the interior's own split uses (format.md "Multi-way split").
fn absorb_split(
    keys: &mut LeafVec<Vec<u8>>,
    children: &mut Vec<Child>,
    i: usize,
    left: Arc<Node>,
    sep: Vec<u8>,
    right: Arc<Node>,
    more: Vec<(Vec<u8>, Arc<Node>)>,
) -> usize {
    let edited = i + more.len();
    keys.insert(i, sep);
    children[i] = Child::Resident(left);
    children.insert(i + 1, Child::Resident(right));
    for (j, (s, n)) in more.into_iter().enumerate() {
        keys.insert(i + 1 + j, s);
        children.insert(i + 2 + j, Child::Resident(n));
    }
    edited
}

/// What a leaf of some records does under a page capacity ([`leaf_split_point`]).
#[derive(Clone, Copy, PartialEq, Eq)]
enum LeafSplit {
    /// It fits, or no left run of it fits (a single over-cap record): one leaf.
    Whole,
    /// It overflows and splits two-way at this index.
    Two(usize),
    /// It overflows with no two fitting halves: the left leaf takes `[0, m_max)` and the remainder
    /// is built again (format.md "Multi-way split").
    Multi(usize),
}

/// The kind-shared split decision (format.md "Split point"): given the per-boundary
/// `leftpayload`/`rightpayload` functions over `m` in `[m_lo, m_hi]`, pick
/// `m = right_edge ? m_max : clamp(min(m_balanced, m_max), m_min, m_max)`, or `None` when no `m`
/// in the range keeps both sides fitting (the interior merge-abandon case — unreachable on the
/// insert path, format.md "Why the record cap").
fn split_point(
    m_lo: usize,
    m_hi: usize,
    payload: usize,
    cap_bytes: usize,
    right_edge: bool,
    leftpayload: impl Fn(usize) -> usize,
    rightpayload: impl Fn(usize) -> usize,
) -> Option<usize> {
    debug_assert!(m_lo <= m_hi);
    // leftpayload is nondecreasing in m and rightpayload nonincreasing, so both bounds
    // binary-search cleanly; the ranges are tiny (page fan-out), so a linear scan is clearer.
    let mut m_max = None;
    for m in m_lo..=m_hi {
        if leftpayload(m) <= cap_bytes {
            m_max = Some(m);
        } else {
            break;
        }
    }
    let m_max = m_max?;
    let mut m_min = None;
    for m in (m_lo..=m_hi).rev() {
        if rightpayload(m) <= cap_bytes {
            m_min = Some(m);
        } else {
            break;
        }
    }
    let m_min = m_min?;
    if m_min > m_max {
        return None;
    }
    if right_edge {
        return Some(m_max);
    }
    let mut m_balanced = m_max;
    for m in m_lo..=m_hi {
        if 2 * leftpayload(m) >= payload {
            m_balanced = m;
            break;
        }
    }
    Some(m_balanced.min(m_max).max(m_min))
}

/// Whether a leaf split compares its running split point and scanned size facts with the tabled
/// split point and a fresh measurement: with debug assertions, and under the test switch.
fn leaf_split_check() -> bool {
    #[cfg(test)]
    if leaf_sizes_check::on() {
        return true;
    }
    cfg!(debug_assertions)
}

/// [`leaf_split_point`]'s decision, with the size facts it measured on the way: the whole leaf's
/// when it stays whole, each half's when it splits two-way and no dictionary payload repeats.
struct LeafPlan {
    split: LeafSplit,
    whole: Option<LeafSizes>,
    halves: Option<(LeafSizes, LeafSizes)>,
}

impl LeafPlan {
    fn whole(sizes: Option<LeafSizes>) -> LeafPlan {
        LeafPlan {
            split: LeafSplit::Whole,
            whole: sizes,
            halves: None,
        }
    }
}

/// The leaf split decision (format.md "Leaf payload", "Leaf split", "Multi-way split"): whether a
/// leaf of these records fits `cap` (or has a single record — left whole, the oversize surfacing as
/// `0A000` at serialize), splits two-way at `m`, or has no two fitting halves. A leaf's size depends on
/// its keys and rows, so each candidate half is measured with its own key prefix, value spans and
/// dictionaries. Shared by [`build_leaf`] and the delete path's merge pre-check, so both see the
/// same separator.
///
/// The rows are classified and their dictionary columns hashed once ([`LeafScan`]): the whole
/// leaf's facts, the two-way split point and the halves' facts follow from that scan. Only a leaf
/// with no two fitting halves builds the per-boundary tables ([`SplitFacts`]).
///
/// `group` is set when the rows come from leaves of one distinct group ([`shared_group`]): no
/// dictionary payload repeats among them, so the scan hashes nothing. The facts handed back carry
/// the group, or a new one when a full scan found no repeat.
fn leaf_split_point<'a>(
    weights: &[u32],
    key: &dyn Fn(usize) -> &'a [u8],
    row: &dyn Fn(usize) -> &'a [Value],
    cap: Cap,
    shape: &LeafShape,
    edited: Option<usize>,
    group: Option<DistinctGroup>,
) -> LeafPlan {
    let n = weights.len();
    let plain = leaf_base(weights.iter().map(|&w| w as usize).sum::<usize>(), n, shape);
    if plain <= cap.c || n < 2 {
        return LeafPlan::whole(None);
    }
    let check = leaf_split_check();
    let fresh = |lo: usize, hi: usize| {
        LeafSizes::measure(shape, cap, hi - lo, &|i| key(lo + i), &|i| row(lo + i)).saving(shape)
    };
    // Measured whole first: a half is measured only for a leaf that does split.
    let scan = match group {
        Some(_) => {
            if check {
                assert!(
                    !LeafScan::new(shape, cap, n, key, row).dups(),
                    "BUG: a repeated payload in a distinct group"
                );
            }
            LeafScan::distinct(shape, cap, n, key, row)
        }
        None => LeafScan::new(shape, cap, n, key, row),
    };
    let group = match group {
        None if !scan.dups() => Some(DistinctGroup::new()),
        g => g,
    };
    let mut sizes = scan.sizes(shape, row, 0, n);
    sizes.set_group(group);
    if check {
        assert_eq!(
            sizes.saving(shape),
            fresh(0, n),
            "BUG: a leaf's scanned size facts and a fresh measurement disagree"
        );
    }
    let payload = plain - leaf_prefix_saving(n, key(0), key(n - 1)) - sizes.saving(shape);
    // A leaf with no content-dependent column has no facts worth keeping.
    let keep = shape.content_cols();
    if payload <= cap.c {
        return LeafPlan::whole(keep.then_some(sizes));
    }
    let prefix: Vec<usize> = std::iter::once(0)
        .chain(weights.iter().scan(0usize, |acc, &w| {
            *acc += w as usize;
            Some(*acc)
        }))
        .collect();
    let total = prefix[n];
    let right_edge = edited == Some(n - 1);
    let running = scan.split_point(shape, cap.c, key, row, &prefix, payload, right_edge);
    if let (Some(m), false) = (running, check) {
        return LeafPlan {
            split: LeafSplit::Two(m),
            whole: None,
            halves: leaf_half_sizes(&scan, shape, row, m, n, keep, group),
        };
    }
    let facts = SplitFacts::new(shape, cap, n, key, row);
    // Both stay monotone in `m`: a record added to a half adds at least its stored bytes, the
    // half's key prefix can only shorten, an offset width only widen, and a region's size is the
    // smallest of nondecreasing sizes (for kind 6 too: format.md "Leaf split (copy-up)").
    let leftpayload = |m: usize| leaf_base(prefix[m], m, shape) - facts.left(shape, m);
    let rightpayload =
        |m: usize| leaf_base(total - prefix[m], n - m, shape) - facts.right(shape, m);
    let tabled = split_point(
        1,
        n - 1,
        payload,
        cap.c,
        right_edge,
        leftpayload,
        rightpayload,
    );
    assert_eq!(
        running, tabled,
        "BUG: the running split point and the tabled one disagree"
    );
    if let Some(m) = tabled {
        let mut halves = leaf_half_sizes(&scan, shape, row, m, n, keep, group);
        if let Some((left, right)) = &mut halves {
            assert_eq!(
                (left.saving(shape), right.saving(shape)),
                (fresh(0, m), fresh(m, n)),
                "BUG: a split half's scanned size facts and a fresh measurement disagree"
            );
        }
        return LeafPlan {
            split: LeafSplit::Two(m),
            whole: None,
            halves,
        };
    }
    // No two fitting halves: one changed record can widen a whole leaf's encodings. The left leaf
    // takes the largest fitting run and the rest splits again.
    let m_max = (1..n).take_while(|&m| leftpayload(m) <= cap.c).last();
    LeafPlan {
        split: match m_max {
            Some(m) => LeafSplit::Multi(m),
            // A single record that does not fit: leave the node whole (0A000 at serialize).
            None => LeafSplit::Whole,
        },
        whole: None,
        halves: None,
    }
}

/// The size facts of the halves `[0, m)` and `[m, n)` of a scanned leaf. With no payload repeated
/// in the leaf none is in a half, so each half's facts are counted without a lookup; otherwise
/// (or when the shape has nothing to keep) the halves are measured when first needed. The halves
/// are one distinct group (`group`): a later merge of the two hashes nothing.
fn leaf_half_sizes<'a>(
    scan: &LeafScan<'a>,
    shape: &LeafShape,
    row: &dyn Fn(usize) -> &'a [Value],
    m: usize,
    n: usize,
    keep: bool,
    group: Option<DistinctGroup>,
) -> Option<(LeafSizes, LeafSizes)> {
    (keep && !scan.dups()).then(|| {
        let mut left = scan.sizes(shape, row, 0, m);
        let mut right = scan.sizes(shape, row, m, n);
        left.set_group(group);
        right.set_group(group);
        (left, right)
    })
}

/// The distinct group two leaves both belong to with exact facts, if any.
fn shared_group(left: &Node, right: &Node) -> Option<DistinctGroup> {
    let exact = |node: &Node| {
        let sizes = node.sizes_lock();
        let sz = sizes.as_ref()?;
        (sz.len() == node.len() && sz.frozen() == 0)
            .then(|| sz.group())
            .flatten()
    };
    let group = exact(left)?;
    (exact(right)? == group).then_some(group)
}

/// Only a leaf contributes a new routing boundary. Interior promotions
/// and stale separators already contain the appropriate prefix.
fn leaf_separator<'a>(shape: &LeafShape, key: &'a [u8]) -> Result<&'a [u8]> {
    if shape.gin {
        crate::gin_runs::separator(key)
    } else {
        Ok(key)
    }
}

/// Build a leaf from its parts; if its payload overflows `cap`, split it 2-way **copy-up**
/// (format.md "Leaf split"): the left leaf keeps records `[0, m)`, the right leaf `[m, N)`, and
/// [`leaf_separator`] copies the routing bytes from the right leaf's first key. `edited` is
/// the index of the just-inserted/replaced record (`None` for the delete path's merge-overflow,
/// which splits balanced). With no two fitting halves the split is multi-way (format.md "Multi-way
/// split"): the left leaf takes the largest fitting run and the remainder is built the same way. A
/// leaf with a single over-cap record is left whole (the oversize surfaces as `0A000` when
/// serialized).
fn build_leaf(
    keys: Vec<Vec<u8>>,
    vals: Vec<Row>,
    weights: Vec<u32>,
    cap: Cap,
    shape: &LeafShape,
    edited: Option<usize>,
) -> Result<Ins> {
    let plan = leaf_split_point(
        &weights,
        &|i| &keys[i],
        &|i| &vals[i],
        cap,
        shape,
        edited,
        None,
    );
    let (m, multi) = match plan.split {
        LeafSplit::Whole => {
            return Ok(Ins::Whole(Node::new_leaf_sized(
                keys, vals, weights, plan.whole,
            )));
        }
        LeafSplit::Two(m) => (m, false),
        LeafSplit::Multi(m) => (m, true),
    };

    let mut keys = keys;
    let mut vals = vals;
    let mut weights = weights;
    let rkeys = keys.split_off(m);
    let rvals = vals.split_off(m);
    let rweights = weights.split_off(m);
    let sep = leaf_separator(shape, &rkeys[0])?.to_vec();
    if multi {
        let left = Node::new_leaf(keys, vals, weights);
        let edited = edited.and_then(|e| e.checked_sub(m));
        let rest = build_leaf(rkeys, rvals, rweights, cap, shape, edited)?;
        return Ok(join_split(left, sep, rest));
    }
    let (lsizes, rsizes) = plan.halves.unzip();
    Ok(Ins::Split {
        left: Node::new_leaf_sized(keys, vals, weights, lsizes),
        sep,
        right: Node::new_leaf_sized(rkeys, rvals, rweights, rsizes),
        more: Vec::new(),
    })
}

/// An interior node's payload for these separators (format.md "Interior node"; encrypted.md §2).
fn interior_payload(cap: Cap, keys: &[Vec<u8>]) -> usize {
    cap.ptr() * (keys.len() + 1) + 4 * keys.len() + keys.iter().map(Vec::len).sum::<usize>()
}

/// Build an interior node from its parts; if its payload overflows `cap`, split it 2-way
/// **push-up** (format.md "Interior split"): the left node keeps separators `[0, m)` + children
/// `[0, m]`, separator `m` moves up, the right node keeps `[m+1, N)` + children `[m+1, N]`. With
/// `N = 2` (only reachable with near-cap separators) the split is pinned to `m = 1`, producing a
/// legal `N = 0` right interior (the degenerate fan-out contract). Returns `None` when the node
/// overflows, no valid two-way split point exists and `multi` is false — the caller (the interior
/// **merge** path) abandons the merge. With `multi` (the insert path) such a node splits multi-way
/// (format.md "Multi-way split") and the result is always `Some`.
fn build_interior(
    keys: Vec<Vec<u8>>,
    children: Vec<Child>,
    cap: Cap,
    edited: Option<usize>,
    multi: bool,
) -> Option<Ins> {
    let n = keys.len();
    let payload = interior_payload(cap, &keys);
    if payload <= cap.c || n < 2 {
        return Some(Ins::Whole(Node::new_interior(keys, children)));
    }
    let m = if n == 2 {
        // The degenerate pin (format.md "Interior split"): the left keeps sep[0] (fits, by the
        // minimum-fanout invariant), sep[1] moves up, the right is the legal N = 0 interior.
        1
    } else {
        let prefix: Vec<usize> = std::iter::once(0)
            .chain(keys.iter().scan(0usize, |acc, k| {
                *acc += k.len();
                Some(*acc)
            }))
            .collect();
        let total = prefix[n];
        let ptr = cap.ptr();
        let leftpayload = |m: usize| (ptr + 4) * m + ptr + prefix[m];
        let rightpayload = |m: usize| (ptr + 4) * (n - 1 - m) + ptr + (total - prefix[m + 1]);
        let right_edge = edited == Some(n - 1);
        let two = split_point(
            1,
            n - 2,
            payload,
            cap.c,
            right_edge,
            leftpayload,
            rightpayload,
        );
        match two {
            Some(m) => m,
            None if !multi => return None,
            None => {
                // Multi-way: the left node takes the largest fitting run, its next separator moves
                // up, and the rest splits again.
                let m_max = (1..=n - 2).take_while(|&m| leftpayload(m) <= cap.c).last();
                let Some(m) = m_max else {
                    // One separator that does not fit: leave the node whole (0A000 at serialize).
                    return Some(Ins::Whole(Node::new_interior(keys, children)));
                };
                let mut keys = keys;
                let mut children = children;
                let rkeys = keys.split_off(m + 1);
                let sep = keys.pop().expect("split point m ≥ 1 leaves a separator");
                let rchildren = children.split_off(m + 1);
                let left = Node::new_interior(keys, children);
                let edited = edited.and_then(|e| e.checked_sub(m + 1));
                let rest = build_interior(rkeys, rchildren, cap, edited, true)?;
                return Some(join_split(left, sep, rest));
            }
        }
    };

    let mut keys = keys;
    let mut children = children;
    let rkeys = keys.split_off(m + 1);
    let sep = keys.pop().expect("split point m ≥ 1 leaves a separator");
    let rchildren = children.split_off(m + 1);
    Some(Ins::Split {
        left: Node::new_interior(keys, children),
        sep,
        right: Node::new_interior(rkeys, rchildren),
        more: Vec::new(),
    })
}

/// Lower bound for sorted probes of an unmodified GIN index. A search
/// that lands on a different term must leave that slot available.
#[derive(Default)]
pub(crate) struct IndexCursor {
    leaf: Option<Arc<Node>>,
    slot: usize,
}

/// A sorted, key-only index edit (gin.md §5.2). A replacement stays
/// between neighboring records. Only a standalone edit may grow.
pub(crate) struct IndexEdit {
    pub(crate) old: Vec<u8>,
    pub(crate) new: Option<Vec<u8>>,
    pub(crate) slot: usize,
}

/// A persistent ordered map from encoded key to [`Row`]. `Clone` is O(1) (an `Arc` bump on the root
/// plus a length copy) and yields an independent snapshot: mutating the clone leaves this map
/// untouched.
///
/// `count` is the exact nonnegative row count **when known** (`Some`): table maps are built from
/// empty or restored with their v28 catalog count and maintain it across insert/remove. Index maps
/// loaded from a disk skeleton still carry `None` because index cardinality is not a plan input and
/// is not persisted. `is_empty` never consults it: it derives emptiness from the root (an empty map
/// has no root), which is exact and O(1) whether or not the count is known.
#[derive(Clone, Default)]
pub struct PMap {
    root: Option<Arc<Node>>,
    count: Option<i64>,
}

/// A contiguous range of encoded keys — the form a primary-key predicate pushes down to a bounded
/// B+tree scan (spec/design/cost.md §3 "bounded scan / point lookup", encoding.md). `lo`/`hi` are
/// encoded key bytes; `None` is open on that side (−∞ / +∞), and the `_inc` flags say whether the
/// endpoint key itself is included. Because the key encoding is order-preserving (`[u8]::cmp` = value
/// order), a byte range is a value range. A bounded scan visits exactly the nodes whose key span
/// intersects this bound, so its `page_read` cost is proportional to what it touches, not the whole
/// tree — and the unbounded bound (−∞..+∞) degenerates to the full scan, so existing full-scan costs
/// do not move (overlap_node_count then equals node_count).
#[derive(Clone, Default)]
pub(crate) struct KeyBound {
    pub(crate) lo: Option<Vec<u8>>,
    pub(crate) lo_inc: bool,
    pub(crate) hi: Option<Vec<u8>>,
    pub(crate) hi_inc: bool,
}

/// A route proven to visit exactly one leaf. Its fences borrow the
/// immutable interior directory, including ancestor separators when
/// the chosen child is first or last. Resolving the leaf is separate
/// so the caller can charge the descent before a possible page fault.
pub(crate) struct LeafRoute<'a> {
    low: Option<&'a [u8]>,
    high: Option<&'a [u8]>,
    node: &'a Arc<Node>,
    slot: Option<usize>,
}

impl LeafRoute<'_> {
    pub(crate) fn contains(&self, b: &KeyBound) -> bool {
        self.low
            .is_none_or(|lo| b.lo.as_deref().is_some_and(|x| x >= lo))
            && self.high.is_none_or(|hi| {
                b.hi.as_deref()
                    .is_some_and(|x| x < hi || (!b.hi_inc && x == hi))
            })
    }

    pub(crate) fn load(&self, src: Option<&dyn LeafSource>) -> Result<Arc<Node>> {
        match self.slot {
            Some(i) => child(self.node, i, src),
            None => Ok(self.node.clone()),
        }
    }
}

impl KeyBound {
    /// The full-table bound (−∞..+∞): every node overlaps it, reproducing the full scan exactly.
    pub(crate) fn unbounded() -> Self {
        KeyBound::default()
    }

    /// Whether this bound is one whole storage key (`lo = hi`, both inclusive). Read on a table's
    /// own B-tree it is a PK point descent, which charges `TableStore::descent_fetches` (cost.md §3
    /// "`index_fetch`"); a range or a composite-PK prefix is never one.
    pub(crate) fn is_point(&self) -> bool {
        self.lo_inc && self.hi_inc && self.lo.is_some() && self.lo == self.hi
    }

    /// The contiguous window `[first ..= last]` of an **interior** node's child indices whose key
    /// span can overlap the bound. Child `i` spans `[sep[i−1], sep[i])` (v24 — a key equal to a
    /// separator lies right), so child `i` is pruned iff `sep[i] ≤ lo` (entirely at/below lo) or
    /// `sep[i−1]` is at/above hi — `> hi` for an inclusive hi (a child whose low separator equals
    /// `hi` can still hold `hi` itself), `≥ hi` for an exclusive one. The separators are sorted, so
    /// the surviving children are contiguous. `range_entries`
    /// (descends) and `overlap_node_count` (counts) window identically, so they visit the SAME node
    /// set — the §8 determinism the `page_read` cost depends on — decided from resident separators
    /// WITHOUT faulting an OnDisk leaf.
    fn child_window(&self, node: &Node) -> (usize, usize) {
        let first = match &self.lo {
            None => 0,
            Some(lo) => node.keys.partition_point(|k| k.as_slice() <= lo.as_slice()),
        };
        let Some(hi) = &self.hi else {
            return (first, node.keys.len());
        };
        // Most probes stay in one child. Only search beyond it if the
        // separator to its right can itself be in range.
        let inside = |k: &Vec<u8>| k < hi || (self.hi_inc && k == hi);
        let tail = &node.keys[first..];
        if tail.first().is_none_or(|k| !inside(k)) {
            return (first, first);
        }
        (first, first + 1 + tail[1..].partition_point(inside))
    }

    /// The contiguous half-open window `[first .. last)` of a **leaf**'s record indices whose keys
    /// lie within the bound — the binary-searched equivalent of testing `contains` per key,
    /// honoring the endpoint inclusivity flags.
    fn entry_window(&self, node: &Node) -> (usize, usize) {
        // Packed leaves compare their shared prefix once per search.
        let edge = |key: &[u8], after: bool| match node.search(key) {
            Ok(i) => i + usize::from(after),
            Err(i) => i,
        };
        let first = self.lo.as_ref().map_or(0, |lo| edge(lo, !self.lo_inc));
        self.end_from(node, first)
    }

    /// Neighboring intervals often start where the previous one ended.
    /// Repeated intervals can instead reuse both cuts, even on a miss.
    /// Verify the adjacent keys on both sides of every reused cut.
    pub(crate) fn probe_window(&self, node: &Node, prev: (usize, usize)) -> (usize, usize) {
        let Some(lo) = &self.lo else {
            return self.entry_window(node);
        };
        let cut = |i: usize, key: &[u8], after: bool| {
            let before = |j| {
                let cmp = node.cmp_key_at(j, key);
                cmp.is_lt() || (after && cmp.is_eq())
            };
            (i == 0 || before(i - 1)) && (i == node.len() || !before(i))
        };
        if cut(prev.1, lo, !self.lo_inc) {
            return self.end_from(node, prev.1);
        }
        if prev.0 != prev.1 && cut(prev.0, lo, !self.lo_inc) {
            if self
                .hi
                .as_ref()
                .is_some_and(|hi| cut(prev.1, hi, self.hi_inc))
            {
                return prev;
            }
            return self.end_from(node, prev.0);
        }
        self.entry_window(node)
    }

    fn end_from(&self, node: &Node, first: usize) -> (usize, usize) {
        let Some(hi) = &self.hi else {
            return (first, node.len());
        };
        // A miss or short run needs no second binary search.
        for i in first..node.len().min(first + 3) {
            let cmp = node.cmp_key_at(i, hi);
            if !cmp.is_lt() {
                return (first, i + usize::from(cmp.is_eq() && self.hi_inc));
            }
        }
        let last = if first + 3 >= node.len() {
            node.len()
        } else {
            match node.search(hi) {
                Ok(i) => i + usize::from(self.hi_inc),
                Err(i) => i,
            }
        };
        (first, last)
    }
}

impl PMap {
    pub fn new() -> Self {
        PMap {
            root: None,
            count: Some(0),
        }
    }

    /// The exact nonnegative row count, or `None` for an index skeleton whose count is not persisted.
    pub fn count(&self) -> Option<i64> {
        self.count
    }

    pub fn is_empty(&self) -> bool {
        self.root.is_none()
    }

    /// The root node, for the serializer (format.rs). `None` for an empty map.
    pub(crate) fn root(&self) -> Option<&Arc<Node>> {
        self.root.as_ref()
    }

    /// Deferral (deferred-interior.md §9.4): the fold -- replace the root with a copy whose stale
    /// interiors and their ancestors are dirty, when any is stale.
    pub(crate) fn unstale(&mut self, parents: &std::collections::HashSet<u32>) {
        if let Some(r) = self
            .root
            .as_ref()
            .and_then(|root| crate::format::remap::unstale(root, parents))
        {
            self.root = Some(r);
        }
    }

    /// Replace the root with an equivalent node — the same page, freshly faulted
    /// ([`crate::storage::TableStore::demote_clean_leaves`]). The row count is unchanged.
    pub(crate) fn replace_root(&mut self, root: Arc<Node>) {
        self.root = Some(root);
    }

    /// Reconstruct a map from a disk-loaded skeleton root (format.rs `read_skeleton`). Table maps
    /// receive the exact v28 catalog count; index maps pass `None`.
    pub(crate) fn from_skeleton(root: Option<Arc<Node>>, count: Option<i64>) -> Self {
        PMap { root, count }
    }

    /// Look up the row at `key`, or `None` — a root→leaf descent (interior nodes only route, v24).
    /// Returns an **owned** row: under demand paging (P6.4b) the leaf holding it may live only in
    /// the buffer pool, not the resident tree, so a borrow could not outlive the pool lock — the
    /// read path clones the row out (spec/design/pager.md §4). `src` faults an `OnDisk` leaf on the
    /// descent (`None` for a fully-resident in-memory tree).
    pub(crate) fn get(&self, key: &[u8], src: Option<&dyn LeafSource>) -> Result<Option<Row>> {
        Ok(self.get_counted(key, src)?.0)
    }

    /// Direct point lookup plus the number of B+tree nodes visited. Counts during the same
    /// root→leaf descent and reconstructs the matching row once; it builds no range bound and emits
    /// no storage key.
    pub(crate) fn get_counted(
        &self,
        key: &[u8],
        src: Option<&dyn LeafSource>,
    ) -> Result<(Option<Row>, usize, usize)> {
        self.get_counted_masked(key, src, None)
    }

    /// [`get_counted`](Self::get_counted) reading, from a page, only the columns `mask` touches
    /// ([`Node::row_at_masked`]); `None` reads the whole row.
    pub(crate) fn get_counted_masked(
        &self,
        key: &[u8],
        src: Option<&dyn LeafSource>,
        mask: Option<&[bool]>,
    ) -> Result<(Option<Row>, usize, usize)> {
        let (slot, nodes) = self.point_slot(key, src)?;
        let Some((leaf, i)) = slot else {
            return Ok((None, nodes, 0));
        };
        let row = match mask {
            None => leaf.row_at(i)?,
            Some(mask) => leaf.row_at_masked(i, mask)?,
        };
        Ok((Some(row), nodes, 1))
    }

    /// Keep a faulted page alive through the caller's read.
    pub(crate) fn point_slot(
        &self,
        key: &[u8],
        src: Option<&dyn LeafSource>,
    ) -> Result<(Option<(Arc<Node>, usize)>, usize)> {
        let Some(mut cur) = self.root.clone() else {
            return Ok((None, 0));
        };
        let mut nodes = 1;
        while !cur.is_leaf() {
            cur = child(&cur, cur.child_slot(key), src)?;
            nodes += 1;
        }
        Ok((cur.search(key).ok().map(|i| (cur, i)), nodes))
    }

    /// Seek successive runs without constructing rows. After consuming
    /// one run, the next probe can only match a later slot (gin.md §5.2).
    pub(crate) fn first_key_at_or_after(
        &self,
        probe: &[u8],
        prefix: &[u8],
        cursor: &mut IndexCursor,
        src: Option<&dyn LeafSource>,
    ) -> Result<Option<(Vec<u8>, usize)>> {
        fn seek(
            node: &Arc<Node>,
            probe: &[u8],
            prefix: &[u8],
            src: Option<&dyn LeafSource>,
        ) -> Result<Option<(Arc<Node>, usize)>> {
            if node.is_leaf() {
                let (Ok(i) | Err(i)) = node.search(probe);
                return Ok((i < node.len()).then(|| (node.clone(), i)));
            }
            let first = node.child_slot(probe);
            for i in first..node.children.len() {
                // A stale separator may route us just before a leaf
                // boundary. Only cross it while still inside the prefix.
                if i > first && !node.keys[i - 1].starts_with(prefix) {
                    break;
                }
                let next = child(node, i, src)?;
                if let Some(key) = seek(&next, probe, prefix, src)? {
                    return Ok(Some(key));
                }
            }
            Ok(None)
        }
        debug_assert!(probe.starts_with(prefix));
        if let Some(leaf) = &cursor.leaf {
            if cursor.slot < leaf.len() && leaf.cmp_key_at(cursor.slot, probe).is_lt() {
                let (Ok(i) | Err(i)) = leaf.search(probe);
                cursor.slot = i;
            }
            if cursor.slot == leaf.len() {
                cursor.leaf = None;
            }
        }
        if cursor.leaf.is_none() {
            let Some(root) = self.root.as_ref() else {
                return Ok(None);
            };
            let Some((leaf, slot)) = seek(root, probe, prefix, src)? else {
                return Ok(None);
            };
            cursor.leaf = Some(leaf);
            cursor.slot = slot;
        }
        let slot = cursor.slot;
        let key = cursor.leaf.as_ref().unwrap().key_at(slot);
        if !key.starts_with(prefix) {
            return Ok(None);
        }
        cursor.slot += 1;
        Ok(Some((key.into_owned(), slot)))
    }

    /// Insert or overwrite `key` with `val` (whose on-disk record size is `weight`); `cap` is the
    /// page payload capacity and `shape` the leaf's column-class shape. Returns the previous row if
    /// `key` was present (an overwrite), else `None` (a new insert, which grows `len`). An
    /// overwrite can change the weight, so it too may overflow and split.
    pub(crate) fn insert(
        &mut self,
        key: Vec<u8>,
        val: Row,
        weight: u32,
        cap: Cap,
        shape: &LeafShape,
        src: Option<&dyn LeafSource>,
    ) -> Result<Option<Row>> {
        let (_, old) = self.insert_mode(key, val, weight, cap, shape, src, false, true)?;
        Ok(old)
    }

    /// [`Self::insert`] for a caller that does not use the previous row: a row a lazy leaf has
    /// not decoded stays undecoded. Returns whether `key` was present.
    pub(crate) fn put(
        &mut self,
        key: Vec<u8>,
        val: Row,
        weight: u32,
        cap: Cap,
        shape: &LeafShape,
        src: Option<&dyn LeafSource>,
    ) -> Result<bool> {
        let (inserted, _) = self.insert_mode(key, val, weight, cap, shape, src, false, false)?;
        Ok(!inserted)
    }

    /// Insert `key` only if it is absent, in one descent. Returns whether it was inserted; a
    /// present key leaves the map untouched.
    pub(crate) fn insert_absent(
        &mut self,
        key: Vec<u8>,
        val: Row,
        weight: u32,
        cap: Cap,
        shape: &LeafShape,
        src: Option<&dyn LeafSource>,
    ) -> Result<bool> {
        let (inserted, _) = self.insert_mode(key, val, weight, cap, shape, src, true, false)?;
        Ok(inserted)
    }

    /// [`Self::insert`], or [`Self::insert_absent`] when `keep_existing`: whether a new key was
    /// inserted, and the row an overwrite replaced (when `want_old`).
    #[allow(clippy::too_many_arguments)]
    fn insert_mode(
        &mut self,
        key: Vec<u8>,
        val: Row,
        weight: u32,
        cap: Cap,
        shape: &LeafShape,
        src: Option<&dyn LeafSource>,
        keep_existing: bool,
        want_old: bool,
    ) -> Result<(bool, Option<Row>)> {
        let mut old = OldRow {
            want: want_old,
            ..OldRow::default()
        };
        match self.root.as_mut() {
            None => self.root = Some(Node::new_leaf(vec![key], vec![val], vec![weight])),
            Some(root) => {
                let mut out = node_insert(
                    root,
                    key,
                    val,
                    weight,
                    &mut old,
                    src,
                    cap,
                    shape,
                    keep_existing,
                )?;
                // A split root grows the tree by one level. A multi-way split hands up several
                // separators, and the new root is built like any interior (it may split in turn).
                loop {
                    match out {
                        Ins::Exists => return Ok((false, None)),
                        Ins::Kept => break,
                        Ins::Whole(n) => {
                            self.root = Some(n);
                            break;
                        }
                        Ins::Split {
                            left,
                            sep,
                            right,
                            more,
                        } => {
                            let mut keys = Vec::with_capacity(1 + more.len());
                            let mut children = Vec::with_capacity(2 + more.len());
                            keys.push(sep);
                            children.push(Child::Resident(left));
                            children.push(Child::Resident(right));
                            for (s, n) in more {
                                keys.push(s);
                                children.push(Child::Resident(n));
                            }
                            out = build_interior(keys, children, cap, None, true)
                                .expect("a multi-way interior build always yields nodes");
                        }
                    }
                }
            }
        }
        if !old.replaced {
            // Maintain the count only when it is known (`Some`). A disk-loaded index skeleton stays
            // `None`; table skeletons receive the exact v28 base count.
            self.count = self.count.map(|n| {
                n.checked_add(1)
                    .expect("row count remains within nonnegative i64")
            });
        }
        Ok((!old.replaced, old.row))
    }

    /// Remove `key`. Returns the removed row, or `None` if absent (then `self` is unchanged). `src`
    /// faults `OnDisk` leaves the delete descends into / rebalances against (spec/design/pager.md §4).
    pub(crate) fn remove(
        &mut self,
        key: &[u8],
        cap: Cap,
        shape: &LeafShape,
        src: Option<&dyn LeafSource>,
    ) -> Result<Option<Row>> {
        let mut row = None;
        self.remove_mode(
            key,
            Some(&mut row),
            &mut std::iter::empty(),
            cap,
            shape,
            src,
        )?;
        Ok(row)
    }

    /// [`Self::remove`] for a caller that does not use the removed row (see [`Self::put`]).
    /// Returns whether `key` was present.
    pub(crate) fn delete(
        &mut self,
        key: &[u8],
        cap: Cap,
        shape: &LeafShape,
        src: Option<&dyn LeafSource>,
    ) -> Result<bool> {
        Ok(self.remove_mode(key, None, &mut std::iter::empty(), cap, shape, src)? != 0)
    }

    /// Remove one key or a run of adjacent DELETE hits. Only the returned
    /// count advances the caller's selection, even if we peeked at a gap.
    pub(crate) fn remove_mode<'a>(
        &mut self,
        key: &[u8],
        out: Option<&mut Option<Row>>,
        more: &mut dyn Iterator<Item = &'a [u8]>,
        cap: Cap,
        shape: &LeafShape,
        src: Option<&dyn LeafSource>,
    ) -> Result<usize> {
        let Some(root) = self.root.as_mut() else {
            return Ok(0);
        };
        // `node_remove` leaves `root` untouched when the key is absent, else points it at the
        // post-delete subtree (edited in place when uniquely owned and dirty, else path-copied).
        let edit = LeafRemoval::Rows { key, out, more };
        let removed = node_remove(root, edit, src, cap, shape)?;
        if removed != 0 {
            self.finish_removal(removed, src)?;
        }
        Ok(removed)
    }

    /// Apply the longest admissible prefix in the current leaf. Zero
    /// means the first replacement must use the ordinary delete/insert.
    pub(crate) fn edit_index_leaf(
        &mut self,
        edits: &mut [IndexEdit],
        cap: Cap,
        shape: &LeafShape,
        src: Option<&dyn LeafSource>,
    ) -> Result<usize> {
        debug_assert_eq!(shape.k(), 0);
        let Some(root) = self.root.as_mut() else {
            return Err(missing_index_key());
        };
        let n = node_remove(root, LeafRemoval::Index(edits), src, cap, shape)?;
        if n != 0 {
            let deleted = edits[..n].iter().filter(|e| e.new.is_none()).count();
            self.finish_removal(deleted, src)?;
        }
        Ok(n)
    }

    fn finish_removal(&mut self, removed: usize, src: Option<&dyn LeafSource>) -> Result<()> {
        // The root may have drained: an empty leaf becomes the empty map; a 0-key interior
        // root hands the root down a level (height shrinks). The root is exempt from the
        // underfull rule, so no rebalance here. A root reached by a removal is decoded (a
        // dirty leaf or an interior), so `keys` is its true key list.
        while let Some(root) = self.root.as_ref().filter(|n| n.len() == 0) {
            self.root = if root.is_leaf() {
                None
            } else {
                Some(child(root, 0, src)?)
            };
        }
        self.count = self.count.map(|n| {
            n.checked_sub(removed as i64)
                .expect("a removed row implies a positive row count")
        });
        Ok(())
    }

    /// Demote every **clean, persisted** resident leaf to its `Child::OnDisk(page)` reference —
    /// the post-commit residency flip (bplus-reshape.md B4): after a commit assigns page ids to the
    /// dirty nodes it wrote, the committed tree sheds its leaf payloads and becomes the skeletal
    /// `interior nodes + OnDisk leaves` shape every load already produces, so reads everywhere go
    /// through the one Packed pool path and `Decoded` survives only inside an uncommitted writer.
    /// A **root** leaf stays resident (the `PMap` root is always a node — the open/load convention);
    /// an unpersisted (page 0) leaf is left alone (defensive — a bare scratch engine that never
    /// persists). Rebuilds only the interior spine above changed children; an unchanged subtree
    /// keeps its `Arc` (and its set-once page id), so the flip is O(interior nodes) and the flipped
    /// tree stays clean for the next incremental commit.
    pub(crate) fn demote_clean_leaves(&mut self) {
        fn demote(node: &Arc<Node>) -> Option<Arc<Node>> {
            if node.is_leaf() {
                return None; // handled by the parent (a root leaf stays resident)
            }
            let mut changed = false;
            let mut children = Vec::with_capacity(node.children.len());
            for c in &node.children {
                let new_child = match c {
                    Child::OnDisk(p) => Child::OnDisk(*p),
                    Child::Resident(n) => {
                        if n.is_leaf() {
                            let page = n.page_ref();
                            if page.page != 0 {
                                changed = true;
                                Child::OnDisk(page)
                            } else {
                                Child::Resident(n.clone())
                            }
                        } else {
                            match demote(n) {
                                Some(rebuilt) => {
                                    changed = true;
                                    Child::Resident(rebuilt)
                                }
                                None => Child::Resident(n.clone()),
                            }
                        }
                    }
                };
                children.push(new_child);
            }
            if !changed {
                return None;
            }
            // The rebuilt interior keeps its keys AND its page id — its serialized bytes are
            // unchanged (children reference the same pages), so it must stay clean or the next
            // incremental commit would rewrite the whole spine every time.
            Some(Node::persisted_interior(
                node.keys.clone(),
                children,
                node.page_ref(),
            ))
        }
        if let Some(root) = &self.root
            && let Some(rebuilt) = demote(root)
        {
            self.root = Some(rebuilt);
        }
    }

    /// The number of B+tree nodes (pages) in this tree — the `page_read` count a full scan
    /// charges (spec/design/cost.md §3 "page_read"). A scan walks every node, so this is the
    /// structural node count (interior + leaf); `0` for an empty map. Deterministic and
    /// byte-identical across cores (the node boundaries are a §8 byte contract — format.md).
    ///
    /// All leaves sit at one depth (format.md "Fan-out"; the invariant open's skeleton load already
    /// uses), so an interior's children are all leaves or all interiors. A leaf parent therefore
    /// contributes its child count without visiting the children, and the walk is O(interior
    /// nodes) rather than O(leaves): the planner calls it per statement. An `OnDisk` child is
    /// always a clean leaf and is counted without loading it.
    pub fn node_count(&self) -> usize {
        fn count(node: &Node) -> usize {
            match node.children.first() {
                None => 1,
                Some(Child::OnDisk(_)) => 1 + node.children.len(),
                Some(Child::Resident(first)) if first.is_leaf() => 1 + node.children.len(),
                Some(Child::Resident(_)) => {
                    1 + node
                        .children
                        .iter()
                        .map(|c| match c {
                            Child::Resident(n) => count(n),
                            Child::OnDisk(_) => 1,
                        })
                        .sum::<usize>()
                }
            }
        }
        self.root.as_deref().map(count).unwrap_or(0)
    }

    /// Root-to-leaf node count (`0` empty, `1` root leaf). Every leaf is at the same depth, so the
    /// first-child path is the height; an `OnDisk` child is always a leaf, so this never faults a
    /// page.
    pub(crate) fn height(&self) -> usize {
        let mut height = 0;
        let mut node = self.root.as_deref();
        while let Some(n) = node {
            height += 1;
            node = match n.children.first() {
                None => None,
                Some(Child::OnDisk(_)) => {
                    height += 1;
                    None
                }
                Some(Child::Resident(child)) => Some(child),
            };
        }
        height
    }

    /// Iterate `(key, row)` pairs in ascending key order, yielding **owned** pairs. Eagerly walks
    /// the tree into a vector (the cost contract charges per row in the executor loop, not here —
    /// cost.md). Owned, not borrowed, because under demand paging (P6.4b) a leaf may be faulted in
    /// from the buffer pool only for the duration of this walk: the row is cloned out and the leaf
    /// node is free to be evicted, so the resident *node* set stays bounded by the pool even though
    /// the executor materializes the rows it scans (streaming the rows themselves is a deferred,
    /// out-of-scope follow-on — spec/design/pager.md §4/§6).
    pub(crate) fn iter(&self, src: Option<&dyn LeafSource>) -> Result<Vec<(Vec<u8>, Row)>> {
        let mut out = Vec::with_capacity(
            self.count
                .and_then(|n| usize::try_from(n).ok())
                .unwrap_or(0),
        );
        if let Some(root) = &self.root {
            collect(root, src, &mut out)?;
        }
        Ok(out)
    }

    /// `(key, row)` pairs whose key lies within the bound, in ascending key order — a bounded
    /// in-order traversal that prunes a child subtree whose separator span cannot overlap the bound
    /// ([`KeyBound::child_window`]), so only overlapping leaves fault through `src`. The unbounded
    /// bound walks the whole tree (identical to [`iter`]). Owned pairs, like `iter`, so a faulted leaf
    /// can be evicted after the walk.
    pub(crate) fn range_entries(
        &self,
        b: &KeyBound,
        src: Option<&dyn LeafSource>,
    ) -> Result<Vec<(Vec<u8>, Row)>> {
        Ok(self.range_entries_counted(b, src)?.0)
    }

    /// [`range_entries`](PMap::range_entries) plus the number of B+tree nodes the bounded traversal
    /// visits — the `page_read` count [`overlap_node_count`](PMap::overlap_node_count) would return,
    /// observed during the ONE windowed walk instead of a second counting descent (the visited sets
    /// are identical by construction: both window with [`KeyBound::child_window`]).
    pub(crate) fn range_entries_counted(
        &self,
        b: &KeyBound,
        src: Option<&dyn LeafSource>,
    ) -> Result<(Vec<(Vec<u8>, Row)>, usize)> {
        let mut out = Vec::new();
        let mut nodes = 0usize;
        if let Some(root) = &self.root {
            collect_range(root, b, src, &mut out, &mut nodes)?;
        }
        Ok((out, nodes))
    }

    /// The columnar lanes' walk (packed-leaf.md §11 Tracks A2–A4): the same windowed walk as
    /// [`range_entries_counted`](PMap::range_entries_counted) (identical visited-node set → identical
    /// `page_read`), calling `visit(node, first, end)` for the remaining leaf range.
    /// The callback reports how many records it consumed from that range.
    /// Preserves partial counts on error for cancellation accounting.
    pub(crate) fn fold_scan(
        &self,
        b: &KeyBound,
        src: Option<&dyn LeafSource>,
        visit: &mut dyn FnMut(&Node, usize, usize) -> Result<usize>,
    ) -> (usize, usize, Result<()>) {
        let mut row_count = 0usize;
        let mut nodes = 0usize;
        let result = if let Some(root) = &self.root {
            let mut ahead = ReadAhead::new();
            fold_walk(root, b, src, &mut ahead, visit, &mut row_count, &mut nodes)
        } else {
            Ok(())
        };
        (row_count, nodes, result)
    }

    /// The number of B+tree nodes a bounded scan over `b` visits — the `page_read` it charges
    /// (cost.md §3). Mirrors `range_entries`' traversal exactly (same `child_window` prune, root
    /// always visited), counting an `OnDisk` leaf as one node WITHOUT faulting it (pager.md §5). The
    /// unbounded bound returns `node_count()`, so a full scan's cost is unchanged.
    pub(crate) fn overlap_node_count(&self, b: &KeyBound) -> usize {
        fn count(node: &Node, b: &KeyBound) -> usize {
            if node.is_leaf() {
                return 1;
            }
            let mut total = 1;
            let (first, last) = b.child_window(node);
            for i in first..=last {
                match &node.children[i] {
                    Child::Resident(n) => total += count(n, b),
                    Child::OnDisk(_) => total += 1,
                }
            }
            total
        }
        self.root.as_deref().map(|r| count(r, b)).unwrap_or(0)
    }

    /// Any split in the ordinary overlap traversal needs the full cursor.
    pub(crate) fn single_leaf(&self, b: &KeyBound) -> Option<LeafRoute<'_>> {
        let mut node = self.root.as_ref()?;
        let (mut low, mut high) = (None, None);
        let slot = loop {
            if node.is_leaf() {
                break None;
            }
            let (i, last) = b.child_window(node);
            if i != last {
                return None;
            }
            if i > 0 {
                low = Some(node.keys[i - 1].as_slice());
            }
            if i < node.keys.len() {
                high = Some(node.keys[i].as_slice());
            }
            match &node.children[i] {
                Child::OnDisk(_) => break Some(i),
                Child::Resident(next) => node = next,
            }
        };
        Some(LeafRoute {
            low,
            high,
            node,
            slot,
        })
    }

    /// Visit the `(key, row)` pairs within the bound, in ascending key order, calling `visit` per
    /// in-bound row. `visit` returns `Ok(false)` to STOP the traversal — and because a leaf is faulted
    /// only when descended into, leaves past the stop point are never faulted (the genuine LIMIT
    /// short-circuit — spec/design/cost.md §3 "LIMIT short-circuit"). Streams one row at a time (no
    /// `Vec`), so a bounded result holds ~one leaf resident.
    pub(crate) fn scan_range(
        &self,
        b: &KeyBound,
        src: Option<&dyn LeafSource>,
        visit: &mut dyn FnMut(&[u8], &Row) -> Result<bool>,
    ) -> Result<()> {
        if let Some(root) = &self.root {
            walk_range_visit(root, b, src, &mut ReadAhead::new(), visit)?;
        }
        Ok(())
    }

    /// Like [`scan_range`](PMap::scan_range) but visits the in-bound rows in **descending** key
    /// order — the exact reverse of the forward traversal's row sequence — for a `DESC` reverse
    /// scan (spec/design/cost.md §3 "ORDER BY satisfied by primary-key order"). It windows with the
    /// same `child_window`/`entry_window` prune (so the visited-node set and `page_read` cost are
    /// identical), and stops the moment `visit` returns `Ok(false)` without faulting leaves past the
    /// stop point — so a reverse top-N faults from the high end.
    pub(crate) fn scan_range_rev(
        &self,
        b: &KeyBound,
        src: Option<&dyn LeafSource>,
        visit: &mut dyn FnMut(&[u8], &Row) -> Result<bool>,
    ) -> Result<()> {
        if let Some(root) = &self.root {
            walk_range_visit_rev(root, b, src, &mut ReadAhead::new(), visit)?;
        }
        Ok(())
    }

    /// A **pull** cursor over the `(key, row)` pairs within `b`, in ascending (`reverse = false`) or
    /// descending (`reverse = true`) key order — the pull-model equivalent of
    /// [`scan_range`](PMap::scan_range) / [`scan_range_rev`](PMap::scan_range_rev) (the S2 pull
    /// B+tree scan cursor, spec/design/streaming.md §3/§5). It owns the moved `b` and the `Arc<Node>`
    /// frames it descends into, so it borrows nothing and is `'static` — the leaf source is supplied
    /// **per [`next`](RangeCursor::next) call** (rebuilt cheaply by the caller from its own paging
    /// context, storage.rs), which lets a streaming cursor own its snapshot and outlive the handle
    /// (streaming.md §5). The first node on the stack is the root (always resident). See
    /// [`RangeCursor`].
    pub(crate) fn range_cursor(&self, b: KeyBound, reverse: bool) -> RangeCursor {
        let mut stack = Vec::new();
        if let Some(root) = &self.root {
            stack.push(ScanFrame::new(root.clone(), &b));
        }
        RangeCursor {
            stack,
            bound: b,
            reverse,
            ahead: ReadAhead::new(),
        }
    }
}

#[cfg(test)]
impl PMap {
    /// Test: for every packed leaf of the tree, the size facts read from its page — measured in
    /// full from stored spans, and as the page shows them — equal a measurement of the decoded
    /// rows. Returns the leaves checked.
    pub(crate) fn check_packed_leaves(
        &self,
        src: Option<&dyn LeafSource>,
        shape: &LeafShape,
        cap: Cap,
    ) -> usize {
        fn walk(
            node: &Node,
            src: Option<&dyn LeafSource>,
            shape: &LeafShape,
            cap: Cap,
            leaves: &mut usize,
        ) {
            if !node.is_leaf() {
                for i in 0..node.children.len() {
                    walk(&child(node, i, src).unwrap(), src, shape, cap, leaves);
                }
                return;
            }
            let Some(p) = &node.packed else {
                return;
            };
            *leaves += 1;
            let (keys, rows, _) = node.decoded_parts().unwrap();
            let want = LeafSizes::measure(shape, cap, keys.len(), &|i| &keys[i], &|i| &rows[i])
                .saving(shape);
            let got = LeafSizes::measure_packed(shape, cap, p).saving(shape);
            assert_eq!(got, want, "a leaf measured from its page and from its rows");
            let cols = shape.for_cols.iter().map(|fc| fc.col);
            let cols = cols.chain(shape.item_cols.iter().map(|ic| ic.col));
            let shown: usize = cols.map(|c| p.region_saving(c)).sum();
            assert_eq!(
                shown, want,
                "the saving a leaf's page shows and its rows measure"
            );
        }
        let mut leaves = 0;
        if let Some(root) = &self.root {
            walk(root, src, shape, cap, &mut leaves);
        }
        leaves
    }
}

/// One node on a [`RangeCursor`]'s explicit traversal stack: the node and the half-open span
/// `[lo, hi)` of positions still to process. A **leaf**'s positions are its in-bound record
/// indices (its entry window). An **interior** node's positions are its overlapping child indices
/// (its child window) — interior nodes emit nothing (records are leaf-only, v24), so the frame
/// only descends. Reversal consumes `[lo, hi)` from the back, with no separate forward/reverse
/// logic.
struct ScanFrame {
    node: Arc<Node>,
    is_leaf: bool,
    lo: usize,
    hi: usize,
    /// Descents into this interior's children still covered by its last read-ahead hint.
    hinted: usize,
}

impl ScanFrame {
    fn new(node: Arc<Node>, b: &KeyBound) -> ScanFrame {
        let (lo, hi) = if node.is_leaf() {
            b.entry_window(&node)
        } else {
            let (cf, cl) = b.child_window(&node);
            (cf, cl + 1)
        };
        ScanFrame {
            is_leaf: node.is_leaf(),
            node,
            lo,
            hi,
            hinted: 0,
        }
    }
}

/// A **pull** (stateful) cursor over a [`PMap`]'s `(key, row)` pairs within a [`KeyBound`] — the
/// pull-model equivalent of [`PMap::scan_range`] (spec/design/streaming.md §3/§5, the S2 pull
/// B+tree scan cursor). Where `scan_range` *pushes* each row to a `visit` callback and owns the
/// control flow, this cursor lets the **caller** own it: each [`next`](RangeCursor::next) yields the
/// next in-bound pair, advancing an explicit frame stack over the persistent map. That is the
/// VDBE-forward shape (streaming.md §3): a stateful `OP_Next`/`OP_Rewind`-style cursor a future
/// bytecode VM can drive, where a push callback cannot.
///
/// It yields the **exact same sequence** as `scan_range` (`reverse = false`) / `scan_range_rev`
/// (`reverse = true`) — same rows, same order, faulting a clean leaf through `src` only when the
/// traversal descends into it, so a caller that stops pulling early (drops the cursor) faults no
/// leaves past where it stopped (the genuine LIMIT short-circuit, cost.md §3). It clones each
/// `(key, row)` out (owned), like [`PMap::iter`], because under demand paging a faulted leaf may be
/// evicted between `next` calls (pager.md §4).
pub(crate) struct RangeCursor {
    stack: Vec<ScanFrame>,
    bound: KeyBound,
    reverse: bool,
    ahead: ReadAhead,
}

impl RangeCursor {
    /// The next in-bound `(key, row)` pair, or `None` when the traversal is exhausted. Each call
    /// advances the frame stack until it emits a leaf row, descends into (and faults `src`) a child,
    /// or pops an exhausted frame. `src` is supplied per call (rebuilt cheaply by the caller) so the
    /// cursor itself borrows nothing — see [`RangeCursor`].
    pub(crate) fn next(&mut self, src: Option<&dyn LeafSource>) -> Result<Option<(Vec<u8>, Row)>> {
        self.advance(src, |node, p| {
            Ok((node.key_at(p).into_owned(), node.row_at(p)?))
        })
    }

    /// Row-only pull used by SELECT. It follows the same frame transitions as [`next`](Self::next)
    /// but does not copy the leaf's storage key merely to discard it in the executor.
    pub(crate) fn next_row(&mut self, src: Option<&dyn LeafSource>) -> Result<Option<Row>> {
        self.advance(src, |node, p| node.row_at(p))
    }

    /// [`next_row`](Self::next_row) into a caller-owned buffer, reusing its allocation: `false` at the
    /// end (`out` untouched). On error `out` holds a partial row the caller must discard.
    pub(crate) fn next_row_into(
        &mut self,
        src: Option<&dyn LeafSource>,
        out: &mut Row,
    ) -> Result<bool> {
        Ok(self
            .advance(src, |node, p| node.row_at_into(p, out))?
            .is_some())
    }

    fn advance<T>(
        &mut self,
        src: Option<&dyn LeafSource>,
        emit: impl FnOnce(&Node, usize) -> Result<T>,
    ) -> Result<Option<T>> {
        let reverse = self.reverse;
        let Some(frame) = self.next_leaf(src)? else {
            return Ok(None);
        };
        let p = if reverse {
            frame.hi -= 1;
            frame.hi
        } else {
            let p = frame.lo;
            frame.lo += 1;
            p
        };
        emit(&frame.node, p).map(Some)
    }

    /// Borrow one position without constructing a row. A declined position
    /// remains the next input for the ordinary cursor. False also ends a scan.
    pub(crate) fn try_slot(
        &mut self,
        src: Option<&dyn LeafSource>,
        visit: impl FnOnce(&Node, usize) -> Result<bool>,
    ) -> Result<bool> {
        let reverse = self.reverse;
        let Some(frame) = self.next_leaf(src)? else {
            return Ok(false);
        };
        let i = if reverse { frame.hi - 1 } else { frame.lo };
        if !visit(&frame.node, i)? {
            return Ok(false);
        }
        if reverse {
            frame.hi = i;
        } else {
            frame.lo = i + 1;
        }
        Ok(true)
    }

    /// Commit only accepted leaf ranges. The visitor traverses each range
    /// in scan order (high to low for reverse scans). A declined range is
    /// still the next input for the ordinary row cursor.
    pub(crate) fn fold_prefix(
        &mut self,
        src: Option<&dyn LeafSource>,
        width: usize,
        visit: &mut dyn FnMut(&Node, std::ops::Range<usize>) -> Result<bool>,
    ) -> Result<()> {
        let reverse = self.reverse;
        while let Some(frame) = self.next_leaf(src)? {
            let range = if reverse {
                frame.lo.max(frame.hi.saturating_sub(width))..frame.hi
            } else {
                frame.lo..frame.hi.min(frame.lo + width)
            };
            if !visit(&frame.node, range.clone())? {
                break;
            }
            if reverse {
                frame.hi = range.start;
            } else {
                frame.lo = range.end;
            }
        }
        Ok(())
    }

    fn next_leaf(&mut self, src: Option<&dyn LeafSource>) -> Result<Option<&mut ScanFrame>> {
        let reverse = self.reverse;
        loop {
            let frame = match self.stack.last_mut() {
                Some(f) => f,
                None => return Ok(None),
            };
            if frame.lo >= frame.hi {
                self.stack.pop();
                continue;
            }
            if frame.is_leaf {
                return Ok(self.stack.last_mut());
            }
            let p = if reverse {
                frame.hi -= 1;
                frame.hi
            } else {
                let x = frame.lo;
                frame.lo += 1;
                x
            };
            if frame.hinted == 0 {
                frame.hinted = if reverse {
                    self.ahead.hint(&frame.node, (frame.lo..=p).rev(), src)
                } else {
                    self.ahead.hint(&frame.node, p..frame.hi, src)
                };
            }
            frame.hinted -= 1;
            let ch = child(&frame.node, p, src)?;
            self.stack.push(ScanFrame::new(ch, &self.bound));
        }
    }
}

/// The room a sibling needs to take part in evening out: `C / LEAF_EVEN_ROOM` bytes free (format.md
/// "Evening out with a sibling").
const LEAF_EVEN_ROOM: usize = 8;

/// Whether writing `key` into `leaf` is a **right-edge edit** (format.md "Split point"): the written
/// record is the leaf's last, because `key` replaces its last key or sorts after it.
fn at_right_edge(leaf: &Node, key: &[u8]) -> bool {
    leaf.is_leaf() && leaf.len() > 0 && leaf.cmp_key_at(leaf.len() - 1, key).is_le()
}

/// The two leaves and separator that replace children `j`, `j + 1` and separator `j` of a parent.
type Evened = (usize, Arc<Node>, Vec<u8>, Arc<Node>);

/// Try to even the overflowing leaf child `i` of `node` out with an adjacent sibling instead of
/// splitting it (format.md "Evening out with a sibling"). `left` / `right` are the leaf's own
/// two-way split halves. The right sibling is tried, then the left one; a right-edge edit tries the
/// right one only, so an append to the tree's last leaf splits as it always did and reads no other
/// leaf. A sibling takes part when its payload is at most `C − C / LEAF_EVEN_ROOM`; the two leaves'
/// records are then split in two by the balanced rule, as the delete path's merge-overflow does
/// ([`merge_at`]). A candidate fails when the pair has no two-way split that fits — it would have
/// to go multi-way, which the parent's key count cannot absorb here — or when the new separator
/// would overflow `node` ([`merge_at`]'s second abandon rule).
///
/// `node` is not modified. The halves give up their vectors only once a candidate has succeeded, so
/// `None` leaves them as they were.
#[allow(clippy::too_many_arguments)]
fn even_leaves(
    node: &Node,
    i: usize,
    left: &mut Arc<Node>,
    right: &mut Arc<Node>,
    right_edge: bool,
    src: Option<&dyn LeafSource>,
    cap: Cap,
    shape: &LeafShape,
) -> Result<Option<Evened>> {
    let limit = cap.c - cap.c / LEAF_EVEN_ROOM;
    for s in [Some(i + 1), i.checked_sub(1)].into_iter().flatten() {
        if s >= node.children.len() || (s < i && right_edge) {
            continue;
        }
        let sib = child(node, s, src)?;
        if !sib.leaf_payload_below(limit + 1, cap, shape) {
            continue;
        }
        let (mut sk, mut sv, sw) = sib.decoded_parts()?;
        let own_left = left.keys.len();
        let own = own_left + right.keys.len();
        // The sibling's records come before the leaf's when it is the left one.
        let before = if s < i { sk.len() } else { 0 };
        let total = own + sk.len();
        let mut weights: Vec<u32> = Vec::with_capacity(total);
        if s < i {
            weights.extend_from_slice(&sw);
        }
        weights.extend_from_slice(&left.weights);
        weights.extend_from_slice(&right.weights);
        if s > i {
            weights.extend_from_slice(&sw);
        }
        let split = {
            let key = |x: usize| -> &[u8] {
                if x < before {
                    &sk[x]
                } else if x < before + own_left {
                    &left.keys[x - before]
                } else if x < before + own {
                    &right.keys[x - before - own_left]
                } else {
                    &sk[x - own]
                }
            };
            let row = |x: usize| -> &[Value] {
                if x < before {
                    &sv[x]
                } else if x < before + own_left {
                    &left.vals[x - before]
                } else if x < before + own {
                    &right.vals[x - before - own_left]
                } else {
                    &sv[x - own]
                }
            };
            // The pair overflows, because the leaf alone does: `Whole` means a single record that
            // fits no leaf, and `Multi` that no two halves fit. Either way the leaf splits.
            let plan = leaf_split_point(&weights, &key, &row, cap, shape, None, None);
            match plan.split {
                LeafSplit::Two(m) => Some((m, leaf_separator(shape, key(m))?.len(), plan.halves)),
                LeafSplit::Whole | LeafSplit::Multi(_) => None,
            }
        };
        let Some((m, sep_len, halves)) = split else {
            continue;
        };
        let j = i.min(s);
        if interior_payload(cap, &node.keys) - node.keys[j].len() + sep_len > cap.c {
            continue;
        }
        let l = Arc::get_mut(left).expect("a fresh split half is uniquely owned");
        let r = Arc::get_mut(right).expect("a fresh split half is uniquely owned");
        let mut keys = Vec::with_capacity(total);
        let mut vals = Vec::with_capacity(total);
        if s < i {
            keys.append(&mut sk);
            vals.append(&mut sv);
        }
        keys.extend(std::mem::take(&mut l.keys).into_vec());
        vals.extend(std::mem::take(&mut l.vals));
        keys.extend(std::mem::take(&mut r.keys).into_vec());
        vals.extend(std::mem::take(&mut r.vals));
        if s > i {
            keys.append(&mut sk);
            vals.append(&mut sv);
        }
        let rkeys = keys.split_off(m);
        let rvals = vals.split_off(m);
        let rweights = weights.split_off(m);
        let sep = rkeys[0][..sep_len].to_vec();
        // The halves were measured as the split point was chosen, so neither is measured again.
        let (lsizes, rsizes) = halves.unzip();
        return Ok(Some((
            j,
            Node::new_leaf_sized(keys, vals, weights, lsizes),
            sep,
            Node::new_leaf_sized(rkeys, rvals, rweights, rsizes),
        )));
    }
    Ok(None)
}

/// Recursive insert. Descends to the holding leaf (interior nodes route via
/// [`Node::child_slot`]); on overwrite, sets `*old` and rebuilds with the value+weight replaced
/// (which may now overflow). Splits propagate back up: a leaf split copies its boundary key up, an
/// interior receiving a separator may push-split in turn. With `keep_existing`, a key already
/// present returns [`Ins::Exists`] and nothing on the path is changed.
#[allow(clippy::too_many_arguments)]
fn node_insert(
    node: &mut Arc<Node>,
    key: Vec<u8>,
    val: Row,
    weight: u32,
    old: &mut OldRow,
    src: Option<&dyn LeafSource>,
    cap: Cap,
    shape: &LeafShape,
    keep_existing: bool,
) -> Result<Ins> {
    if node.is_leaf() {
        let found = node.search(&key);
        if keep_existing && found.is_ok() {
            return Ok(Ins::Exists);
        }
        // A dirty node has never been published. When this Arc is also unique, editing its vectors
        // cannot affect a snapshot/cursor/read pin. Clean nodes stay immutable even if unique so
        // incremental serialization and the publication invariant remain obvious.
        let dirty = node.page.load(Ordering::Relaxed) == 0;
        if dirty && let Some(leaf) = Arc::get_mut(node) {
            return leaf.leaf_put(found, key, val, weight, old, cap, shape);
        }
        // A packed leaf, or a dirty lazy leaf something else still holds, is copied without
        // decoding its rows, and the copy is edited as an owned dirty leaf is (leaf_lazy.rs).
        if leaf_lazy::on() && (node.packed.is_some() || (dirty && node.lazy.is_some())) {
            let mut copy = Node::lazy_copy(node);
            return Ok(
                match copy.leaf_put(found, key, val, weight, old, cap, shape)? {
                    Ins::Kept => Ins::Whole(Arc::new(copy)),
                    out => out,
                },
            );
        }
        let (mut keys, mut vals, mut weights) = node.decoded_parts()?;
        let i = match found {
            Ok(i) => {
                let prev = std::mem::replace(&mut vals[i], val);
                if old.want {
                    old.row = Some(prev);
                }
                old.replaced = true;
                weights[i] = weight;
                i
            }
            Err(i) => {
                keys.insert(i, key);
                vals.insert(i, val);
                weights.insert(i, weight);
                i
            }
        };
        return build_leaf(keys, vals, weights, cap, shape, Some(i));
    }
    // Fault the target child (a `Resident` interior, or an `OnDisk` leaf brought in for
    // mutation — it becomes a dirty resident node on the rebuilt path).
    let i = node.child_slot(&key);
    if node.page.load(Ordering::Relaxed) == 0
        && let Some(node) = Arc::get_mut(node)
    {
        let right_edge;
        let sub = match &mut node.children[i] {
            Child::Resident(c) => {
                right_edge = at_right_edge(c, &key);
                node_insert(c, key, val, weight, old, src, cap, shape, keep_existing)?
            }
            Child::OnDisk(page) => {
                let mut c = match src {
                    Some(s) => s.load_leaf(*page)?,
                    None => {
                        unreachable!(
                            "demand-paged leaf {} reached with no buffer-pool source",
                            page.page
                        )
                    }
                };
                right_edge = at_right_edge(&c, &key);
                match node_insert(
                    &mut c,
                    key,
                    val,
                    weight,
                    old,
                    src,
                    cap,
                    shape,
                    keep_existing,
                )? {
                    // A loaded leaf is clean (and the pool also retains it), so this is defensive.
                    Ins::Kept => Ins::Whole(c),
                    out => out,
                }
            }
        };
        return match sub {
            Ins::Kept => Ok(Ins::Kept),
            Ins::Exists => Ok(Ins::Exists),
            Ins::Whole(c) => {
                node.children[i] = Child::Resident(c);
                Ok(Ins::Kept)
            }
            Ins::Split {
                mut left,
                sep,
                mut right,
                more,
            } => {
                // Even a leaf out with a sibling before accepting its two-way split.
                if left.is_leaf()
                    && more.is_empty()
                    && let Some((j, l, even_sep, r)) =
                        even_leaves(node, i, &mut left, &mut right, right_edge, src, cap, shape)?
                {
                    node.keys[j] = even_sep;
                    node.same_keys = false;
                    node.children[j] = Child::Resident(l);
                    node.children[j + 1] = Child::Resident(r);
                    return Ok(Ins::Kept);
                }
                let edited = absorb_split(
                    &mut node.keys,
                    &mut node.children,
                    i,
                    left,
                    sep,
                    right,
                    more,
                );
                node.same_keys = false;
                let payload = interior_payload(cap, &node.keys);
                if payload <= cap.c || node.keys.len() < 2 {
                    Ok(Ins::Kept)
                } else {
                    let keys = std::mem::take(&mut node.keys).into_vec();
                    let children = std::mem::take(&mut node.children);
                    Ok(build_interior(keys, children, cap, Some(edited), true)
                        .expect("insert-path interior split always has a valid split point"))
                }
            }
        };
    }
    let mut c = child(node, i, src)?;
    let right_edge = at_right_edge(&c, &key);
    match node_insert(
        &mut c,
        key,
        val,
        weight,
        old,
        src,
        cap,
        shape,
        keep_existing,
    )? {
        // The local Arc clone means a resident child cannot be unique here. Keep this arm
        // defensive for a future child representation: rebuilding the parent preserves its link.
        Ins::Exists => Ok(Ins::Exists),
        Ins::Kept => {
            let mut children = node.children.clone();
            children[i] = Child::Resident(c);
            Ok(Ins::Whole(Arc::new(Node::copy_interior(
                node,
                node.keys.clone(),
                children,
                true,
            ))))
        }
        Ins::Whole(c) => {
            // This node's separators are unchanged, so it cannot overflow — rebuild whole.
            let mut children = node.children.clone();
            children[i] = Child::Resident(c);
            Ok(Ins::Whole(Arc::new(Node::copy_interior(
                node,
                node.keys.clone(),
                children,
                true,
            ))))
        }
        Ins::Split {
            mut left,
            sep,
            mut right,
            more,
        } => {
            let mut keys = node.keys.clone();
            let mut children = node.children.clone();
            if left.is_leaf()
                && more.is_empty()
                && let Some((j, l, even_sep, r)) =
                    even_leaves(node, i, &mut left, &mut right, right_edge, src, cap, shape)?
            {
                keys[j] = even_sep;
                children[j] = Child::Resident(l);
                children[j + 1] = Child::Resident(r);
                return Ok(Ins::Whole(Arc::new(Node::copy_interior(
                    node, keys, children, false,
                ))));
            }
            let edited = absorb_split(&mut keys, &mut children, i, left, sep, right, more);
            let mut out = build_interior(keys.into_vec(), children, cap, Some(edited), true)
                .expect("insert-path interior split always has a valid split point");
            // A rebuild that did not split still replaces this node one for one, with new separators.
            if let Ins::Whole(w) = &mut out {
                Arc::get_mut(w)
                    .expect("a fresh interior is unshared")
                    .origin = node.origin_of().0;
            }
            Ok(out)
        }
    }
}

/// A non-root node is **underfull** when its payload is below half a page (`cap/2`), the threshold
/// at which delete rebalances it (format.md "Delete"). The root is exempt.
fn underfull(node: &Node, cap: Cap, shape: &LeafShape) -> bool {
    if node.is_leaf() {
        return node.leaf_payload_below(cap.c / 2, cap, shape);
    }
    node.payload(cap, shape) < cap.c / 2
}

/// Deletions and bounded index edits share the copy-on-write descent
/// and rebalance. A growing replacement must prove it fits the leaf.
enum LeafRemoval<'a, 'b> {
    Rows {
        key: &'a [u8],
        out: Option<&'a mut Option<Row>>,
        more: &'a mut dyn Iterator<Item = &'b [u8]>,
    },
    Index(&'a mut [IndexEdit]),
}

fn missing_index_key() -> EngineError {
    EngineError::data_corrupted("index record disappeared during maintenance")
}

/// The bounds must be those of the original leaf, even if the first
/// edit removes an extremum. They keep every new key inside the leaf's
/// routing fences without reducing its shared prefix (gin.md §5.2).
fn edit_index_leaf(
    node: &mut Arc<Node>,
    edits: &mut [IndexEdit],
    cap: Cap,
    shape: &LeafShape,
) -> Result<usize> {
    let last = node.len().checked_sub(1).ok_or_else(missing_index_key)?;
    let single = edits.len() == 1;
    let mut count = 0;
    let mut first = 0;
    let mut replacements = 0;
    for edit in edits.iter_mut() {
        // A previous group can shift slots or move keys between leaves.
        // Check the full key before trusting the hint in the current leaf.
        if first > last {
            break;
        }
        let mut slot = edit.slot;
        if slot < first || slot > last || !node.cmp_key_at(slot, &edit.old).is_eq() {
            match node.search(&edit.old) {
                Ok(i) if i >= first => slot = i,
                Err(i) if count > 0 && i > last => break,
                _ => return Err(missing_index_key()),
            }
        }
        if let Some(new) = &edit.new {
            // Disjoint posting ranges keep interior replacements ordered.
            if (slot == 0 && node.cmp_key_at(0, new).is_gt())
                || (slot == last && node.cmp_key_at(last, new).is_lt())
            {
                break;
            }
            // A growing run must fit with the original prefix savings,
            // even if the final contents could compress further.
            if new.len() > edit.old.len()
                && (!single || node.payload(cap, shape) + (new.len() - edit.old.len()) > cap.c)
            {
                break;
            }
            replacements += 1;
        }
        edit.slot = slot;
        first = slot + 1;
        count += 1;
    }
    if count == 0 {
        return Ok(0);
    }
    if replacements == 0 && count == node.len() {
        *node = Node::new_leaf(Vec::new(), Vec::new(), Vec::new());
        return Ok(count);
    }
    let dirty = node.page.load(Ordering::Relaxed) == 0;
    if !dirty || Arc::get_mut(node).is_none() {
        if leaf_lazy::on() && (node.packed.is_some() || (dirty && node.lazy.is_some())) {
            *node = Arc::new(Node::lazy_copy(node));
        } else {
            let (keys, vals, weights) = node.decoded_parts()?;
            *node = Node::new_leaf(keys, vals, weights);
        }
    }
    let leaf = Arc::get_mut(node).expect("exclusive dirty index leaf");
    *leaf.sizes_mut() = None;
    if replacements == count
        && let Some(lz) = &mut leaf.lazy
        && lz.compact
    {
        // The slots stay in place, but comparisons and commit must use
        // the new run keys instead of the packed key section.
        lz.same_rows = false;
    } else {
        leaf.prepare_lazy_slots(replacements != 0);
    }
    let mut start = 0;
    let mut gap = 0;
    for edit in &mut edits[..count] {
        shift_index_slots(leaf, start, edit.slot, gap);
        start = edit.slot + 1;
        leaf.wsum -= leaf.weights[edit.slot] as usize;
        if let Some(new) = &mut edit.new {
            // Index rows contain only a key. No value needs decoding
            // and its weight is exactly the encoded key length.
            let dst = edit.slot - gap;
            leaf.wsum += new.len();
            leaf.weights[dst] = new.len() as u32;
            let key = std::mem::take(new);
            if let Some(lz) = &mut leaf.lazy {
                lz.replace(dst, &mut leaf.keys, &mut leaf.vals, key, Vec::new());
            } else {
                leaf.keys[dst] = key;
            }
        } else {
            gap += 1;
        }
    }
    if gap > 0 {
        shift_index_slots(leaf, start, last + 1, gap);
        let n = last + 1 - gap;
        leaf.weights.truncate(n);
        leaf.keys.truncate(n);
        leaf.vals.truncate(n);
        if let Some(lz) = &mut leaf.lazy {
            lz.at.truncate(n);
        }
    }
    Ok(count)
}

/// Move untouched slots at most once regardless of how many deletions
/// precede them. Every value row is empty on a key-only index.
fn shift_index_slots(leaf: &mut Node, start: usize, end: usize, gap: usize) {
    if gap == 0 || start == end {
        return;
    }
    leaf.weights.copy_within(start..end, start - gap);
    if let Some(lz) = &mut leaf.lazy {
        lz.at.copy_within(start..end, start - gap);
    }
    if !leaf.keys.is_empty() {
        for i in start..end {
            leaf.keys[i - gap] = std::mem::take(&mut leaf.keys[i]);
        }
    }
}

/// Recursive delete. Descends to the holding **leaf** (a separator equal to the key routes right and
/// is never itself deleted — separators may go stale, format.md "Delete"). When the key is absent,
/// `node` is left untouched and `false` is returned. Otherwise `node` ends up pointing at the
/// post-delete subtree (possibly underfull — the caller rebalances it) and the removed row is
/// handed to `out`, when the caller wants it; the touched child is rebalanced via
/// [`rebalance_child`].
///
/// A node that is dirty (`page == 0`) **and** uniquely owned ([`Arc::get_mut`]) is edited in place;
/// any other node is path-copied, exactly as the INSERT path does ([`node_insert`]). Both forms run
/// the same removal, merge, and split decisions on the same entry lists, so the resulting tree —
/// its node boundaries, separators, and therefore its serialized bytes — is identical; only the
/// number of node copies differs.
fn node_remove(
    node: &mut Arc<Node>,
    edit: LeafRemoval<'_, '_>,
    src: Option<&dyn LeafSource>,
    cap: Cap,
    shape: &LeafShape,
) -> Result<usize> {
    if node.is_leaf() {
        let (key, mut out, more) = match edit {
            LeafRemoval::Rows { key, out, more } => (key, out, more),
            LeafRemoval::Index(edits) => return edit_index_leaf(node, edits, cap, shape),
        };
        let Ok(i) = node.search(key) else {
            return Ok(0);
        };
        let mut count = 1;
        let len = node.len();
        while out.is_none() && len >= 16 && count < 512 && i + count < len {
            let Some(next) = more.next() else { break };
            if !node.cmp_key_at(i + count, next).is_eq() {
                break;
            }
            count += 1;
        }
        if count > 1 && count == len {
            *node = Node::new_leaf(Vec::new(), Vec::new(), Vec::new());
            return Ok(count);
        }
        let dirty = node.page.load(Ordering::Relaxed) == 0;
        if !dirty || Arc::get_mut(node).is_none() {
            if leaf_lazy::on() && (node.packed.is_some() || (dirty && node.lazy.is_some())) {
                *node = Arc::new(Node::lazy_copy(node));
            } else {
                let (mut keys, mut vals, mut weights) = node.decoded_parts()?;
                if let Some(out) = out.as_deref_mut() {
                    *out = Some(vals.remove(i));
                } else {
                    vals.drain(i..i + count);
                }
                keys.drain(i..i + count);
                weights.drain(i..i + count);
                *node = Node::new_leaf(keys, vals, weights);
                return Ok(count);
            }
        }
        let leaf = Arc::get_mut(node).expect("exclusive dirty leaf");
        if count > 1 {
            leaf.remove_span(i, count);
        } else {
            leaf.leaf_delete(i, key, out, cap, shape)?;
        }
        return Ok(count);
    }
    let i = node.child_slot(match &edit {
        LeafRemoval::Rows { key, .. } => key,
        LeafRemoval::Index(edits) => &edits[0].old,
    });
    if node.page.load(Ordering::Relaxed) == 0
        && let Some(parent) = Arc::get_mut(node)
    {
        let removed = match &mut parent.children[i] {
            Child::Resident(c) => node_remove(c, edit, src, cap, shape)?,
            Child::OnDisk(page) => {
                // Fault the untouched leaf; it becomes a resident (rebuilt, dirty) child only when
                // the key was actually there.
                let mut c = match src {
                    Some(s) => s.load_leaf(*page)?,
                    None => {
                        unreachable!(
                            "demand-paged leaf {} reached with no buffer-pool source",
                            page.page
                        )
                    }
                };
                let removed = node_remove(&mut c, edit, src, cap, shape)?;
                if removed != 0 {
                    parent.children[i] = Child::Resident(c);
                }
                removed
            }
        };
        if removed != 0 {
            rebalance_child(parent, i, removed > 1, src, cap, shape)?;
        }
        return Ok(removed);
    }
    // Shared or published: path-copy. The local `Arc` clone keeps a resident child from looking
    // unique, so the whole remaining path below a shared node is copied too.
    let mut c = child(node, i, src)?;
    let removed = node_remove(&mut c, edit, src, cap, shape)?;
    if removed == 0 {
        return Ok(0);
    }
    let mut children = node.children.clone();
    children[i] = Child::Resident(c);
    let mut rebuilt = Node::copy_interior(node, node.keys.clone(), children, true);
    rebalance_child(&mut rebuilt, i, removed > 1, src, cap, shape)?;
    *node = Arc::new(rebuilt);
    Ok(removed)
}

/// If `node.children[i]` is underfull, merge it with an adjacent sibling (prefer the right one),
/// then split the merged node back if it overflows — the unified rebalance (no borrow). Edits the
/// (uniquely owned, dirty) parent `node`, which may itself lose a key and become underfull — its own
/// parent handles that as the recursion unwinds.
fn rebalance_child(
    node: &mut Node,
    i: usize,
    bulk: bool,
    src: Option<&dyn LeafSource>,
    cap: Cap,
    shape: &LeafShape,
) -> Result<()> {
    // `children[i]` was just rebuilt resident by `node_remove`, so inspecting it faults nothing.
    if !underfull(node.children[i].resident(), cap, shape) {
        return Ok(());
    }
    if node.children.len() < 2 {
        // A 0-key interior (one child, the degenerate max-separator shape) has no sibling to merge
        // with — its own parent merges *it* away; the root case collapses in `PMap::remove`.
        return Ok(());
    }
    let child = node.children[i].resident();
    if (bulk || !child.is_leaf()) && empty_unary_subtree(child) {
        node.same_keys = false;
        let j = i.min(node.keys.len() - 1);
        node.keys.remove(j);
        node.children.remove(i);
        return Ok(());
    }
    let j = if i + 1 < node.children.len() {
        i
    } else {
        i - 1
    };
    merge_at(node, j, src, cap, shape)
}

/// An empty leaf below zero-key interiors has no same-parent sibling. Remove
/// its unary subtree at the first branching ancestor instead of pulling a
/// separator down and retaining an empty descendant through another split.
fn empty_unary_subtree(mut node: &Node) -> bool {
    while node.children.len() == 1 && node.keys.is_empty() {
        match &node.children[0] {
            Child::Resident(child) => node = child,
            Child::OnDisk(_) => return false,
        }
    }
    node.is_leaf() && node.len() == 0
}

/// A merge operand's leaf entries. A uniquely owned dirty resident leaf gives its vectors up
/// (`Take`) — it is about to be replaced — while any other leaf is copied out (`Copy`).
enum LeafParts {
    Take,
    Copy((Vec<Vec<u8>>, Vec<Row>, Vec<u32>)),
}

/// Resolve merge operand `slot` without consuming it: a uniquely owned dirty resident leaf is
/// `Take`n later; any other leaf (shared, clean, or the just-faulted `loaded`) is decoded now.
fn leaf_parts(slot: &mut Child, loaded: Option<&Arc<Node>>) -> Result<LeafParts> {
    if let Child::Resident(n) = slot
        && n.page.load(Ordering::Relaxed) == 0
        && Arc::get_mut(n).is_some()
    {
        return Ok(LeafParts::Take);
    }
    let n = match (slot, loaded) {
        (Child::Resident(n), _) => n,
        (Child::OnDisk(_), Some(n)) => n,
        (Child::OnDisk(p), None) => {
            unreachable!("OnDisk merge operand {} was not faulted", p.page)
        }
    };
    Ok(LeafParts::Copy(n.decoded_parts()?))
}

/// Move a `Take` operand's vectors out of its (uniquely owned, dirty) node, or return the copy.
fn into_parts(slot: &mut Child, parts: LeafParts) -> (Vec<Vec<u8>>, Vec<Row>, Vec<u32>) {
    match parts {
        LeafParts::Copy(p) => p,
        LeafParts::Take => {
            let Child::Resident(n) = slot else {
                unreachable!("a Take operand is resident")
            };
            let n = Arc::get_mut(n).expect("a Take operand stays uniquely owned");
            n.wsum = 0;
            (
                std::mem::take(&mut n.keys).into_vec(),
                std::mem::take(&mut n.vals).into_vec(),
                std::mem::take(&mut n.weights).into_vec(),
            )
        }
    }
}

/// Merge `children[j]` and `children[j+1]` into one node `M` (format.md "Delete"): a **leaf**
/// merge concatenates the two record lists and the parent separator `j` is **removed** (it was a
/// routing copy — nothing comes down); an **interior** merge **pulls the separator down** between
/// the two key lists (the merged children need a routing key between them). If `M` fits, it
/// replaces the pair (the parent loses one key); if it overflows, it is split 2-way by the
/// balanced rule and the halves + the new separator replace the pair (the parent's key count is
/// unchanged). The merge is **abandoned** — the parent is left unchanged, the underfull child
/// tolerated — in two deterministic cases (format.md "Delete", the abandon rules): an **interior**
/// `M` that overflows but admits no valid split (near-cap separators), and a split whose new
/// separator is longer than the parent separator it would replace by enough to overflow the
/// **parent** (the key count is unchanged, the byte size is not; nothing on the delete path splits
/// an interior, so an over-cap parent would be unserializable).
///
/// The parent is edited in place. A merged leaf takes a uniquely owned dirty operand's vectors
/// instead of copying them; every fallible step (faulting, decoding) runs before any vector moves,
/// so an error leaves the tree intact.
fn merge_at(
    node: &mut Node,
    j: usize,
    src: Option<&dyn LeafSource>,
    cap: Cap,
    shape: &LeafShape,
) -> Result<()> {
    // Fault both children — the underfull child (just rebuilt resident) and its sibling, which may
    // still be an `OnDisk` leaf the delete never touched — in left-then-right order.
    let fault = |slot: &Child| -> Result<Option<Arc<Node>>> {
        match slot {
            Child::Resident(_) => Ok(None),
            Child::OnDisk(p) => match src {
                Some(s) => Ok(Some(s.load_leaf(*p)?)),
                None => unreachable!(
                    "demand-paged leaf {} reached with no buffer-pool source",
                    p.page
                ),
            },
        }
    };
    let lloaded = fault(&node.children[j])?;
    let rloaded = fault(&node.children[j + 1])?;
    let left_is_leaf = match (&node.children[j], &lloaded) {
        (Child::Resident(n), _) => n.is_leaf(),
        (Child::OnDisk(_), _) => true,
    };

    // The parent payload the merge's replacement separator `sep` would leave (the parent keeps its
    // key count; separator `j` is replaced), against which the second abandon rule tests.
    let parent_with =
        |sep_len: usize| interior_payload(cap, &node.keys) - node.keys[j].len() + sep_len;

    let merged = if left_is_leaf {
        // The pre-check: a leaf merge takes a dirty operand's vectors, so decide before any move. A
        // leaf's size depends on its keys and rows (format.md "Leaf payload"), so the decision
        // reads both operands' records: a Decoded operand lends its vectors, a Packed one is
        // decoded here, once, and that copy then becomes its part of the merged leaf.
        let mut ldec = None;
        let mut rdec = None;
        let (weights, plan, sep_len) = {
            let operand = |slot: &Child, loaded: &Option<Arc<Node>>| -> Arc<Node> {
                match (slot, loaded) {
                    (Child::Resident(n), _) => Arc::clone(n),
                    (Child::OnDisk(_), Some(n)) => Arc::clone(n),
                    (Child::OnDisk(p), None) => {
                        unreachable!("OnDisk merge operand {} was not faulted", p.page)
                    }
                }
            };
            let lnode = operand(&node.children[j], &lloaded);
            let rnode = operand(&node.children[j + 1], &rloaded);
            // A lazy operand is decoded like a packed one: a merge needs every row.
            if lnode.packed.is_some() || lnode.lazy.is_some() {
                ldec = Some(lnode.decoded_parts()?);
            }
            if rnode.packed.is_some() || rnode.lazy.is_some() {
                rdec = Some(rnode.decoded_parts()?);
            }
            type View<'v> = (&'v [Vec<u8>], &'v [Row], &'v [u32]);
            fn view<'v>(
                node: &'v Node,
                dec: &'v Option<(Vec<Vec<u8>>, Vec<Row>, Vec<u32>)>,
            ) -> View<'v> {
                match dec {
                    Some((k, v, w)) => (k, v, w),
                    None => (&node.keys, &node.vals, &node.weights),
                }
            }
            let (lk, lv, lw) = view(&lnode, &ldec);
            let (rk, rv, rw) = view(&rnode, &rdec);
            let ln = lk.len();
            let mut weights: Vec<u32> = Vec::with_capacity(ln + rk.len());
            weights.extend_from_slice(lw);
            weights.extend_from_slice(rw);
            let key = |i: usize| -> &[u8] { if i < ln { &lk[i] } else { &rk[i - ln] } };
            let row = |i: usize| -> &[Value] { if i < ln { &lv[i] } else { &rv[i - ln] } };
            let group = shared_group(&lnode, &rnode);
            let plan = leaf_split_point(&weights, &key, &row, cap, shape, None, group);
            let sep_len = match plan.split {
                LeafSplit::Whole => 0,
                LeafSplit::Two(m) => {
                    let len = leaf_separator(shape, key(m))?.len();
                    // Abandon the merge when its new separator would overflow the parent.
                    if parent_with(len) > cap.c {
                        return Ok(());
                    }
                    len
                }
                // Unreachable: splitting between the two leaves gives two fitting halves. Abandon
                // the merge rather than hand the parent more than two nodes.
                LeafSplit::Multi(_) => return Ok(()),
            };
            (weights, plan, sep_len)
        };
        let (lslot, rslot) = node.children.split_at_mut(j + 1);
        let (lslot, rslot) = (&mut lslot[j], &mut rslot[0]);
        let lparts = match ldec {
            Some(parts) => LeafParts::Copy(parts),
            None => leaf_parts(lslot, lloaded.as_ref())?,
        };
        let rparts = match rdec {
            Some(parts) => LeafParts::Copy(parts),
            None => leaf_parts(rslot, rloaded.as_ref())?,
        };
        let (lkeys, lvals, _) = into_parts(lslot, lparts);
        let (rkeys, rvals, _) = into_parts(rslot, rparts);
        merged_leaf(lkeys, lvals, rkeys, rvals, weights, plan, sep_len)
    } else {
        // Interior operands are always resident. Their separator/child lists are copied (cheap
        // `Arc` bumps): an abandoned merge must leave both exactly as they were.
        let left = node.children[j].resident();
        let right = node.children[j + 1].resident();
        let mut mkeys = left.keys.to_vec();
        mkeys.push(node.keys[j].clone());
        mkeys.extend(right.keys.iter().cloned());
        let mut mchildren = left.children.clone();
        mchildren.extend(right.children.iter().cloned());
        match build_interior(mkeys, mchildren, cap, None, false) {
            // The pushed-up median would overflow the parent: abandon the merge (the interior
            // operands were only copied, so nothing is left to restore).
            Some(Ins::Split { ref sep, .. }) if parent_with(sep.len()) > cap.c => return Ok(()),
            Some(ins) => ins,
            // No valid 2-way split point (near-cap separators): abandon the merge — the two
            // children and the parent separator stay exactly as they were (underfull tolerated).
            None => return Ok(()),
        }
    };

    // Past every abandon rule: the parent's separators change.
    node.same_keys = false;
    match merged {
        Ins::Kept | Ins::Exists => unreachable!("fresh merge builders never edit an existing node"),
        Ins::Whole(m) => {
            node.keys.remove(j);
            node.children[j] = Child::Resident(m);
            node.children.remove(j + 1);
        }
        Ins::Split {
            left,
            sep,
            right,
            more,
        } => {
            debug_assert!(more.is_empty(), "a merge splits two-way or is abandoned");
            node.keys[j] = sep;
            node.children[j] = Child::Resident(left);
            node.children[j + 1] = Child::Resident(right);
        }
    }
    Ok(())
}

/// The leaf (or, split at `split`, the two leaves) holding the left operand's records then the
/// right's — [`build_leaf`] over their concatenation, with `weights` already concatenated and its
/// split point (`plan`, never multi-way) already found. Each half is assembled once from the two operands' vectors rather than
/// concatenated and then split, so a record's slot is moved once.
fn merged_leaf(
    mut lkeys: Vec<Vec<u8>>,
    mut lvals: Vec<Row>,
    mut rkeys: Vec<Vec<u8>>,
    mut rvals: Vec<Row>,
    mut weights: Vec<u32>,
    plan: LeafPlan,
    sep_len: usize,
) -> Ins {
    let LeafSplit::Two(m) = plan.split else {
        lkeys.append(&mut rkeys);
        lvals.append(&mut rvals);
        return Ins::Whole(Node::new_leaf_sized(lkeys, lvals, weights, plan.whole));
    };
    let (lsizes, rsizes) = plan.halves.unzip();
    let rweights = weights.split_off(m);
    let (left, right) = if m < lkeys.len() {
        // The right half is the left operand's tail, then the whole right operand.
        let mut hkeys = Vec::with_capacity(lkeys.len() - m + rkeys.len());
        let mut hvals = Vec::with_capacity(hkeys.capacity());
        hkeys.extend(lkeys.drain(m..));
        hkeys.append(&mut rkeys);
        hvals.extend(lvals.drain(m..));
        hvals.append(&mut rvals);
        ((lkeys, lvals), (hkeys, hvals))
    } else {
        // The left half is the whole left operand, then the right operand's head.
        let at = m - lkeys.len();
        lkeys.extend(rkeys.drain(..at));
        lvals.extend(rvals.drain(..at));
        ((lkeys, lvals), (rkeys, rvals))
    };
    let sep = right.0[0][..sep_len].to_vec();
    Ins::Split {
        left: Node::new_leaf_sized(left.0, left.1, weights, lsizes),
        sep,
        right: Node::new_leaf_sized(right.0, right.1, rweights, rsizes),
        more: Vec::new(),
    }
}

/// In-order walk — a leaf walk in key order (records are leaf-only, v24). Clones each
/// `(key, row)` out (owned) — see [`PMap::iter`] for why the walk does not borrow. Faults each
/// `OnDisk` leaf through `src`; the faulted `Arc` is dropped as soon as its rows are copied out, so
/// the resident leaf set stays bounded by the pool, not the tree (pager.md §4).
fn collect(node: &Node, src: Option<&dyn LeafSource>, out: &mut Vec<(Vec<u8>, Row)>) -> Result<()> {
    if node.is_leaf() {
        for i in 0..node.len() {
            out.push((node.key_at(i).into_owned(), node.row_at(i)?));
        }
        return Ok(());
    }
    for i in 0..node.children.len() {
        let c = child(node, i, src)?;
        collect(&c, src, out)?;
    }
    Ok(())
}

/// The pruned `collect` for a bounded scan: binary-search the child window (the children whose
/// separator span can overlap the bound — [`KeyBound::child_window`]) and, at each leaf, the
/// in-bound entry window ([`KeyBound::entry_window`]), then walk only those, in order. Mirrors
/// [`PMap::overlap_node_count`]'s traversal so the visited-node set — and the `page_read` cost — is
/// identical. `nodes` counts every node the walk enters — the same total
/// [`PMap::overlap_node_count`] computes, observed for free during the collecting descent.
fn collect_range(
    node: &Node,
    b: &KeyBound,
    src: Option<&dyn LeafSource>,
    out: &mut Vec<(Vec<u8>, Row)>,
    nodes: &mut usize,
) -> Result<()> {
    *nodes += 1;
    if node.is_leaf() {
        let (ef, el) = b.entry_window(node);
        for i in ef..el {
            out.push((node.key_at(i).into_owned(), node.row_at(i)?));
        }
        return Ok(());
    }
    let (cf, cl) = b.child_window(node);
    for i in cf..=cl {
        let ch = child(node, i, src)?;
        collect_range(&ch, b, src, out, nodes)?;
    }
    Ok(())
}

/// The columnar lanes' walk (packed-leaf.md §11 Tracks A2–A4): [`collect_range`]'s windowed walk (so
/// the visited-node set — and `page_read` — is identical), calling `visit(node, i)` per admitted leaf
/// record instead of reconstructing a row. `visit` reads the record's touched columns via
/// [`Node::col_at`] or their stored bytes. `row_count` counts admitted records;
/// `nodes` counts visited nodes.
fn fold_walk(
    node: &Node,
    b: &KeyBound,
    src: Option<&dyn LeafSource>,
    ahead: &mut ReadAhead,
    visit: &mut dyn FnMut(&Node, usize, usize) -> Result<usize>,
    row_count: &mut usize,
    nodes: &mut usize,
) -> Result<()> {
    *nodes += 1;
    if node.is_leaf() {
        let (ef, el) = b.entry_window(node);
        let mut i = ef;
        while i < el {
            let consumed = visit(node, i, el)?;
            debug_assert!(consumed > 0 && consumed <= el - i);
            i += consumed;
            *row_count += consumed;
        }
        return Ok(());
    }
    let (cf, cl) = b.child_window(node);
    // Read ahead exactly as the row walk does ([`walk_range_visit`]): a page client fetches the
    // leaves this walk is about to visit in batches rather than one request each.
    let mut hinted = 0;
    for i in cf..=cl {
        if hinted == 0 {
            hinted = ahead.hint(node, i..=cl, src);
        }
        hinted -= 1;
        let ch = child(node, i, src)?;
        fold_walk(&ch, b, src, ahead, visit, row_count, nodes)?;
    }
    Ok(())
}

/// The early-stoppable, streaming `collect_range`: calls `visit` per in-bound leaf row instead of
/// pushing to a `Vec`, and stops the whole traversal (returning `Ok(false)`) when `visit` does —
/// without faulting any leaf past the stop point. Mirrors `collect_range`'s windowed walk.
fn walk_range_visit(
    node: &Node,
    b: &KeyBound,
    src: Option<&dyn LeafSource>,
    ahead: &mut ReadAhead,
    visit: &mut dyn FnMut(&[u8], &Row) -> Result<bool>,
) -> Result<bool> {
    if node.is_leaf() {
        let (ef, el) = b.entry_window(node);
        let mut buf = Vec::new(); // a prefixed leaf's key, built for each visit in turn
        for i in ef..el {
            if !node.with_row(i, |row| visit(node.key_into(i, &mut buf), row))? {
                return Ok(false);
            }
        }
        return Ok(true);
    }
    let (cf, cl) = b.child_window(node);
    let mut hinted = 0;
    for i in cf..=cl {
        if hinted == 0 {
            hinted = ahead.hint(node, i..=cl, src);
        }
        hinted -= 1;
        let ch = child(node, i, src)?;
        if !walk_range_visit(&ch, b, src, ahead, visit)? {
            return Ok(false);
        }
    }
    Ok(true)
}

/// The reverse-order `walk_range_visit`: visits the in-bound leaf rows in **descending** key order,
/// the exact reverse of the forward traversal's sequence (so an `ORDER BY pk DESC` is satisfied by
/// the scan). Stops the whole traversal (returning `Ok(false)`) when `visit` does, without faulting
/// leaves past the stop point.
fn walk_range_visit_rev(
    node: &Node,
    b: &KeyBound,
    src: Option<&dyn LeafSource>,
    ahead: &mut ReadAhead,
    visit: &mut dyn FnMut(&[u8], &Row) -> Result<bool>,
) -> Result<bool> {
    if node.is_leaf() {
        let (ef, el) = b.entry_window(node);
        let mut buf = Vec::new(); // a prefixed leaf's key, built for each visit in turn
        for i in (ef..el).rev() {
            if !node.with_row(i, |row| visit(node.key_into(i, &mut buf), row))? {
                return Ok(false);
            }
        }
        return Ok(true);
    }
    let (cf, cl) = b.child_window(node);
    let mut hinted = 0;
    for i in (cf..=cl).rev() {
        if hinted == 0 {
            hinted = ahead.hint(node, (cf..=i).rev(), src);
        }
        hinted -= 1;
        let ch = child(node, i, src)?;
        if !walk_range_visit_rev(&ch, b, src, ahead, visit)? {
            return Ok(false);
        }
    }
    Ok(true)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::value::Value;

    // A small page cap so a few-thousand-entry map is several levels deep — exercises split,
    // merge-then-split, root growth and collapse (the in-RAM analog of page_size 256).
    const CAP: Cap = Cap { c: 240, tag: 0 };
    /// `row` has one fixed-width value column — the v24 leaf overhead scales with the class mix
    /// (format.md "Leaf node").
    static SHAPE_CELL: std::sync::LazyLock<LeafShape> = std::sync::LazyLock::new(|| {
        LeafShape::plain(vec![ColType::Scalar(crate::types::ScalarType::Int64)])
    });

    fn row(n: i64) -> Row {
        vec![Value::Int(n)]
    }

    fn key(n: u64) -> Vec<u8> {
        n.to_be_bytes().to_vec()
    }

    #[test]
    fn index_cursor_retains_next_term_and_edits_recheck_stale_slots() {
        let shape = crate::format::index_shape();
        let mut tree = PMap::new();
        for key in [b"a1", b"a2", b"c1", b"d1"] {
            tree.insert_absent(key.to_vec(), vec![], 2, CAP, shape, None)
                .unwrap();
        }
        let mut cursor = IndexCursor::default();
        let mut seek = |probe: &[u8]| {
            tree.first_key_at_or_after(probe, &probe[..1], &mut cursor, None)
                .unwrap()
        };
        assert_eq!(seek(b"a2"), Some((b"a2".to_vec(), 1)));
        assert_eq!(seek(b"b1"), None);
        assert_eq!(seek(b"c1"), Some((b"c1".to_vec(), 2)));
        drop(cursor);

        // Simulate a prior rebalance moving records both within this
        // leaf and across its boundary. Neither miss may end the group.
        let mut edits = [
            IndexEdit {
                old: b"a2".to_vec(),
                new: None,
                slot: 0,
            },
            IndexEdit {
                old: b"d1".to_vec(),
                new: None,
                slot: 10,
            },
        ];
        assert_eq!(
            tree.edit_index_leaf(&mut edits, CAP, shape, None).unwrap(),
            2
        );
        assert_eq!(
            tree.iter(None).unwrap(),
            [(b"a1".to_vec(), vec![]), (b"c1".to_vec(), vec![])]
        );
    }

    #[test]
    fn index_replacement_checks_original_payload_and_fences() {
        let shape = crate::format::index_shape();
        let mut tree = PMap::new();
        for key in [b"shared-a", b"shared-b", b"shared-c"] {
            tree.insert_absent(key.to_vec(), vec![], 8, CAP, shape, None)
                .unwrap();
        }
        let saved = tree.clone();
        let size = tree.root.as_ref().unwrap().payload(CAP, shape);
        let mut replace = |slot, old: &[u8], new: &[u8], c| {
            let edit = IndexEdit {
                old: old.to_vec(),
                new: Some(new.to_vec()),
                slot,
            };
            tree.edit_index_leaf(&mut [edit], Cap { c, tag: 0 }, shape, None)
                .unwrap()
        };
        assert_eq!(replace(2, b"shared-c", b"shared-cde", CAP.c), 0);
        assert_eq!(replace(1, b"shared-b", b"shared-bcd", size + 1), 0);
        assert_eq!(replace(1, b"shared-b", b"shared-bcd", size + 2), 1);
        assert_eq!(tree.iter(None).unwrap()[1].0, b"shared-bcd");
        assert_eq!(saved.iter(None).unwrap()[1].0, b"shared-b");
    }

    /// A realistic per-entry weight: 8-byte key + an 8-byte i64 slot = 16 bytes, so a 240-byte
    /// leaf holds ~12 entries before splitting (well under RECORD_MAX).
    const W: u32 = 16;

    /// A deterministic permutation of `0..n` (an LCG-driven shuffle) — no wall-clock / RNG, so the
    /// test is reproducible (CLAUDE.md §10).
    fn shuffled(n: u64) -> Vec<u64> {
        let mut v: Vec<u64> = (0..n).collect();
        let mut state: u64 = 0x9e3779b97f4a7c15;
        for i in (1..v.len()).rev() {
            state = state
                .wrapping_mul(6364136223846793005)
                .wrapping_add(1442695040888963407);
            let j = (state >> 33) as usize % (i + 1);
            v.swap(i, j);
        }
        v
    }

    /// The structural invariants the byte contract relies on (format.md "Fan-out"): every node
    /// fits a page; every leaf is non-empty; an interior node has `N+1` children (`N ≥ 0` only in
    /// the degenerate case — these small-key tests never produce it, so `N ≥ 1` is asserted);
    /// records (vals/weights) live only in leaves; all leaves at the same depth; and every key in
    /// a subtree respects its bounding separators (left < sep ≤ right). Also checks the
    /// leaf-skipping `node_count`/`height` against a full visit.
    fn check_invariants(pm: &PMap) {
        fn walk(
            node: &Node,
            is_root: bool,
            cap: Cap,
            lo: Option<&[u8]>,
            hi: Option<&[u8]>,
        ) -> usize {
            if node.is_leaf() {
                assert!(!node.keys.is_empty() || is_root, "non-root leaf is empty");
                if node.packed.is_none() {
                    assert_eq!(node.keys.len(), node.vals.len());
                }
                assert_eq!(node.keys.len(), node.weights.len());
            } else {
                assert!(
                    !node.keys.is_empty() || is_root,
                    "0-key interior unexpected"
                );
                assert!(node.vals.is_empty(), "interior node carries records");
                assert!(node.weights.is_empty(), "interior node carries weights");
                assert_eq!(
                    node.children.len(),
                    node.keys.len() + 1,
                    "interior child count"
                );
            }
            for w in node.keys.windows(2) {
                assert!(w[0] < w[1], "keys out of order");
            }
            // Subtree keys respect the bounding separators: lo ≤ key < hi (lo inclusive because a
            // separator equals the right subtree's first key at split time).
            for k in node.keys.iter() {
                if let Some(lo) = lo {
                    assert!(k.as_slice() >= lo, "key below its subtree's low separator");
                }
                if let Some(hi) = hi {
                    assert!(
                        k.as_slice() < hi,
                        "key at/above its subtree's high separator"
                    );
                }
            }
            assert!(
                node.payload(cap, &SHAPE_CELL) <= cap.c,
                "node payload {} exceeds cap {}",
                node.payload(cap, &SHAPE_CELL),
                cap.c
            );
            if node.is_leaf() {
                return 1;
            }
            let mut depth = None;
            for (i, c) in node.children.iter().enumerate() {
                let clo = if i == 0 {
                    lo
                } else {
                    Some(node.keys[i - 1].as_slice())
                };
                let chi = if i == node.keys.len() {
                    hi
                } else {
                    Some(node.keys[i].as_slice())
                };
                let d = walk(c.resident(), false, cap, clo, chi);
                match depth {
                    None => depth = Some(d),
                    Some(prev) => assert_eq!(prev, d, "leaves at unequal depth"),
                }
            }
            depth.unwrap() + 1
        }
        // node_count and height skip leaves via the same-depth invariant; they must equal a visit
        // of every node.
        fn all_nodes(node: &Node) -> usize {
            1 + node
                .children
                .iter()
                .map(|c| all_nodes(c.resident()))
                .sum::<usize>()
        }
        let (nodes, height) = match &pm.root {
            Some(root) => (all_nodes(root), walk(root, true, CAP, None, None)),
            None => (0, 0),
        };
        assert_eq!(pm.node_count(), nodes, "node_count vs full visit");
        assert_eq!(pm.height(), height, "height vs walked depth");
    }

    #[test]
    fn insert_get_remove_against_reference() {
        use std::collections::BTreeMap;
        let mut pm = PMap::new();
        let mut bt: BTreeMap<Vec<u8>, Row> = BTreeMap::new();
        let n = 4000;

        for k in shuffled(n) {
            assert_eq!(
                pm.insert(key(k), row(k as i64), W, CAP, &SHAPE_CELL, None)
                    .unwrap(),
                bt.insert(key(k), row(k as i64))
            );
        }
        // An in-memory map (built from empty) tracks its count exactly (`Some`).
        assert_eq!(pm.count(), Some(bt.len() as i64));
        check_invariants(&pm);
        for k in 0..n {
            assert_eq!(pm.get(&key(k), None).unwrap().as_ref(), bt.get(&key(k)));
        }
        let got: Vec<_> = pm.iter(None).unwrap();
        let want: Vec<_> = bt.iter().map(|(k, v)| (k.clone(), v.clone())).collect();
        assert_eq!(got, want);

        // Overwrite returns the old value and does not change the count.
        let before = pm.count();
        assert_eq!(
            pm.insert(key(7), row(777), W, CAP, &SHAPE_CELL, None)
                .unwrap(),
            bt.insert(key(7), row(777))
        );
        assert_eq!(pm.count(), before);
        assert_eq!(pm.get(&key(7), None).unwrap(), Some(row(777)));

        // Interleave removes with invariant checks so merge-then-split is exercised mid-stream.
        for (step, k) in shuffled(n).into_iter().enumerate() {
            assert_eq!(
                pm.remove(&key(k), CAP, &SHAPE_CELL, None).unwrap(),
                bt.remove(&key(k))
            );
            if step % 257 == 0 {
                check_invariants(&pm);
            }
        }
        assert!(pm.is_empty());
        assert_eq!(pm.iter(None).unwrap().len(), 0);
        assert_eq!(pm.remove(&key(123), CAP, &SHAPE_CELL, None).unwrap(), None);
    }

    #[test]
    fn clone_is_an_independent_snapshot() {
        let mut base = PMap::new();
        for k in 0..2000 {
            base.insert(key(k), row(k as i64), W, CAP, &SHAPE_CELL, None)
                .unwrap();
        }
        let snap = base.clone();
        // Capture the complete encoded-key/value sequence before the working clone starts changing.
        // Equality after the churn below is the byte/value alias guard for transient mutation work:
        // an unsafe in-place edit of a shared leaf must make this test fail.
        let snap_before = snap.iter(None).unwrap();

        let mut other = base.clone();
        for k in 0..2000 {
            other
                .insert(key(k), row(-(k as i64)), W, CAP, &SHAPE_CELL, None)
                .unwrap(); // overwrite every value
        }
        for k in 2000..3000 {
            other
                .insert(key(k), row(k as i64), W, CAP, &SHAPE_CELL, None)
                .unwrap(); // and grow it
        }
        for k in 0..500 {
            other.remove(&key(k), CAP, &SHAPE_CELL, None).unwrap(); // and shrink it
        }

        // `snap` still sees the original contents, untouched.
        assert_eq!(snap.count(), Some(2000));
        for k in 0..2000 {
            assert_eq!(snap.get(&key(k), None).unwrap(), Some(row(k as i64)));
        }
        let snap_rows: Vec<_> = snap.iter(None).unwrap();
        assert_eq!(snap_rows, snap_before, "pinned key/value bytes changed");
        assert_eq!(snap_rows.len(), 2000);
        assert_eq!(snap_rows[0], (key(0), row(0)));
        assert_eq!(snap_rows[1999], (key(1999), row(1999)));
        check_invariants(&snap);

        assert_eq!(other.count(), Some(2500));
        assert_eq!(other.get(&key(0), None).unwrap(), None);
        assert_eq!(other.get(&key(1000), None).unwrap(), Some(row(-1000)));
        assert_eq!(other.get(&key(2500), None).unwrap(), Some(row(2500)));
        check_invariants(&other);
    }

    /// Every node's keys (leaf records or interior separators), rows, and weights in preorder —
    /// the full structure the serializer turns into bytes.
    fn shape_dump(pm: &PMap) -> Vec<(bool, Vec<Vec<u8>>, Vec<Row>, Vec<u32>)> {
        fn walk(node: &Node, out: &mut Vec<(bool, Vec<Vec<u8>>, Vec<Row>, Vec<u32>)>) {
            out.push((
                node.is_leaf(),
                node.keys.to_vec(),
                node.vals.to_vec(),
                node.weights.to_vec(),
            ));
            for c in &node.children {
                walk(c.resident(), out);
            }
        }
        let mut out = Vec::new();
        if let Some(r) = pm.root.as_ref() {
            walk(r, &mut out);
        }
        out
    }

    #[test]
    fn remove_in_place_matches_path_copy() {
        // Variable weights make merges overflow and split back, not only collapse. The `copy` map
        // is pinned before every mutation, so each remove path-copies; `edit` is never aliased, so
        // its dirty paths are edited in place. The trees must stay structurally identical.
        let weight = |k: u64| 16 + (k * 7 % 45) as u32;
        let mut edit = PMap::new();
        let mut copy = PMap::new();
        for k in shuffled(3000) {
            edit.insert(key(k), row(k as i64), weight(k), CAP, &SHAPE_CELL, None)
                .unwrap();
            copy.insert(key(k), row(k as i64), weight(k), CAP, &SHAPE_CELL, None)
                .unwrap();
        }
        assert_eq!(shape_dump(&edit), shape_dump(&copy));
        let order = shuffled(3000);
        for (step, &k) in order.iter().enumerate() {
            let pin = copy.clone();
            let a = edit.remove(&key(k), CAP, &SHAPE_CELL, None).unwrap();
            let b = copy.remove(&key(k), CAP, &SHAPE_CELL, None).unwrap();
            assert_eq!(a, b);
            assert_eq!(pin.get(&key(k), None).unwrap(), Some(row(k as i64)));
            drop(pin);
            // Interleave re-inserts (churn) and misses so in-place inserts and removes mix.
            if step % 7 == 0 {
                let r = k + 10_000;
                edit.insert(key(r), row(1), weight(r), CAP, &SHAPE_CELL, None)
                    .unwrap();
                copy.insert(key(r), row(1), weight(r), CAP, &SHAPE_CELL, None)
                    .unwrap();
            }
            assert_eq!(
                edit.remove(&key(99_999), CAP, &SHAPE_CELL, None).unwrap(),
                None
            );
            if step % 97 == 0 || step + 1 == order.len() {
                assert_eq!(shape_dump(&edit), shape_dump(&copy), "step {step}");
                check_invariants(&edit);
            }
            assert_eq!(edit.count(), copy.count());
        }
        assert_eq!(shape_dump(&edit), shape_dump(&copy));
    }

    #[test]
    fn remove_reuses_only_unique_dirty_paths() {
        fn path(pm: &PMap, key: &[u8]) -> Vec<*const Node> {
            let mut node = pm.root.as_ref().expect("nonempty map");
            let mut out = Vec::new();
            loop {
                out.push(Arc::as_ptr(node));
                if node.is_leaf() {
                    return out;
                }
                node = node.children[node.child_slot(key)].resident();
            }
        }
        let mut pm = PMap::new();
        for k in 0..2000 {
            pm.insert(key(k), row(k as i64), W, CAP, &SHAPE_CELL, None)
                .unwrap();
        }
        assert!(pm.height() > 2, "test needs a multi-level dirty path");
        // A full leaf losing one record stays above half a page, so no merge: every node on the
        // unaliased dirty path keeps its address.
        let before = path(&pm, &key(777));
        assert_eq!(
            pm.remove(&key(777), CAP, &SHAPE_CELL, None).unwrap(),
            Some(row(777))
        );
        assert_eq!(path(&pm, &key(778)), before);
        // A snapshot alias forces a path copy and keeps the pinned row.
        let pin = pm.clone();
        let shared_before = path(&pm, &key(778));
        pm.remove(&key(778), CAP, &SHAPE_CELL, None).unwrap();
        assert_ne!(path(&pm, &key(779)), shared_before);
        assert_eq!(pin.get(&key(778), None).unwrap(), Some(row(778)));
        assert_eq!(pm.get(&key(778), None).unwrap(), None);
        drop(pin);
        // A clean root is rebuilt even when unique.
        let mut clean = PMap::new();
        clean
            .insert(key(1), row(1), W, CAP, &SHAPE_CELL, None)
            .unwrap();
        clean
            .insert(key(2), row(2), W, CAP, &SHAPE_CELL, None)
            .unwrap();
        let clean_root = Arc::as_ptr(clean.root.as_ref().unwrap());
        clean
            .root
            .as_ref()
            .unwrap()
            .page
            .store(9, Ordering::Relaxed);
        clean.remove(&key(1), CAP, &SHAPE_CELL, None).unwrap();
        assert_ne!(Arc::as_ptr(clean.root.as_ref().unwrap()), clean_root);
        assert_eq!(clean.get(&key(2), None).unwrap(), Some(row(2)));
        check_invariants(&clean);
    }

    #[test]
    fn insert_reuses_only_unique_dirty_paths() {
        fn path(pm: &PMap, key: &[u8]) -> Vec<*const Node> {
            let mut node = pm.root.as_ref().expect("nonempty map");
            let mut out = Vec::new();
            loop {
                out.push(Arc::as_ptr(node));
                if node.is_leaf() {
                    return out;
                }
                node = node.children[node.child_slot(key)].resident();
            }
        }

        let mut pm = PMap::new();
        for k in 0..2000 {
            pm.insert(key(k), row(k as i64), W, CAP, &SHAPE_CELL, None)
                .unwrap();
        }
        assert!(pm.height() > 2, "test needs a multi-level dirty path");

        // An equal-weight overwrite with a value inside the leaf's value span cannot split (a value
        // outside it could widen the column's offsets — format.md "Leaf payload"). Every node on
        // this unaliased dirty path stays at the same address, proving both the leaf edit and
        // interior child replacement were in place.
        let before = path(&pm, &key(777));
        assert_eq!(
            pm.insert(key(777), row(776), W, CAP, &SHAPE_CELL, None)
                .unwrap(),
            Some(row(777))
        );
        assert_eq!(path(&pm, &key(777)), before);
        assert_eq!(pm.get(&key(777), None).unwrap(), Some(row(776)));

        // A snapshot alias defeats Arc::get_mut. The working map path-copies while the pin retains
        // the old path and value bytes.
        let pin = pm.clone();
        let shared_before = path(&pm, &key(777));
        pm.insert(key(777), row(-778), W, CAP, &SHAPE_CELL, None)
            .unwrap();
        assert_ne!(path(&pm, &key(777)), shared_before);
        assert_eq!(pin.get(&key(777), None).unwrap(), Some(row(776)));
        assert_eq!(pm.get(&key(777), None).unwrap(), Some(row(-778)));
        drop(pin);

        // Page 0 is an independent condition. Simulate a uniquely held persisted root: even though
        // Arc::get_mut would succeed, the clean root is rebuilt and never edited in place.
        let mut clean = PMap::new();
        clean
            .insert(key(1), row(1), W, CAP, &SHAPE_CELL, None)
            .unwrap();
        let clean_root = Arc::as_ptr(clean.root.as_ref().unwrap());
        clean
            .root
            .as_ref()
            .unwrap()
            .page
            .store(9, Ordering::Relaxed);
        clean
            .insert(key(1), row(-1), W, CAP, &SHAPE_CELL, None)
            .unwrap();
        assert_ne!(Arc::as_ptr(clean.root.as_ref().unwrap()), clean_root);
        assert_eq!(clean.get(&key(1), None).unwrap(), Some(row(-1)));
        check_invariants(&clean);
    }

    #[test]
    fn empty_and_single() {
        let mut pm = PMap::new();
        assert!(pm.is_empty());
        assert_eq!(pm.get(&key(1), None).unwrap(), None);
        assert_eq!(pm.remove(&key(1), CAP, &SHAPE_CELL, None).unwrap(), None);
        assert_eq!(
            pm.insert(key(1), row(1), W, CAP, &SHAPE_CELL, None)
                .unwrap(),
            None
        );
        assert_eq!(pm.get(&key(1), None).unwrap(), Some(row(1)));
        assert_eq!(
            pm.remove(&key(1), CAP, &SHAPE_CELL, None).unwrap(),
            Some(row(1))
        );
        assert!(pm.is_empty());
        assert!(pm.root.is_none());
    }

    /// Wide records (near RECORD_MAX) force tiny fan-out — the stress case for the split point and
    /// the fit guarantee. With weight 100 (≤ RECORD_MAX(240, 1) = 106), a two-record leaf fits but
    /// a third overflows.
    #[test]
    fn wide_values_keep_nodes_valid() {
        use std::collections::BTreeMap;
        let mut pm = PMap::new();
        let mut bt: BTreeMap<Vec<u8>, Row> = BTreeMap::new();
        for k in shuffled(300) {
            pm.insert(key(k), row(k as i64), 100, CAP, &SHAPE_CELL, None)
                .unwrap();
            bt.insert(key(k), row(k as i64));
            check_invariants(&pm);
        }
        for k in shuffled(300) {
            pm.remove(&key(k), CAP, &SHAPE_CELL, None).unwrap();
            bt.remove(&key(k));
            check_invariants(&pm);
        }
        assert!(pm.is_empty());
    }

    /// Near-cap KEYS (the max-size-separator case, format.md "Interior node"): separators are key
    /// copies, so two of them overflow an interior node, forcing the pinned degenerate `N = 2 →
    /// m = 1` split and legal 0-key interiors. The map must stay correct through inserts, scans,
    /// and removes (a looser invariant check — 0-key interiors are legal here).
    #[test]
    fn near_cap_keys_degenerate_interior() {
        use std::collections::BTreeMap;
        // Index-tree shape: zero value columns, record = key alone. RECORD_MAX(0) = (240-12)/2
        // = 114; keys of 112 bytes keep records under the cap while two separators (2·112 + 20)
        // overflow an interior.
        let shape = &LeafShape::plain(Vec::new());
        let big_key = |n: u64| {
            let mut k = vec![0xAB; 112];
            k[..8].copy_from_slice(&n.to_be_bytes());
            k
        };
        let mut pm = PMap::new();
        let mut bt: BTreeMap<Vec<u8>, Row> = BTreeMap::new();
        for k in shuffled(60) {
            pm.insert(big_key(k), Vec::new(), 112, CAP, shape, None)
                .unwrap();
            bt.insert(big_key(k), Vec::new());
        }
        assert_eq!(pm.count(), Some(bt.len() as i64));
        // Structure: fits + routing correctness (0-key interiors allowed).
        fn walk(node: &Node, cap: Cap, shape: &LeafShape) {
            assert!(node.payload(cap, shape) <= cap.c, "node overflows its page");
            if node.is_leaf() {
                assert!(node.len() > 0, "empty non-root leaf");
            }
            if !node.is_leaf() {
                assert_eq!(node.children.len(), node.keys.len() + 1);
                for c in &node.children {
                    walk(c.resident(), cap, shape);
                }
            }
        }
        walk(pm.root().unwrap(), CAP, shape);
        let got: Vec<_> = pm.iter(None).unwrap();
        let want: Vec<_> = bt.iter().map(|(k, v)| (k.clone(), v.clone())).collect();
        assert_eq!(got, want);
        for k in 0..60 {
            assert!(pm.get(&big_key(k), None).unwrap().is_some());
        }
        for k in shuffled(60) {
            assert_eq!(
                pm.remove(&big_key(k), CAP, shape, None).unwrap(),
                Some(Vec::new())
            );
            if let Some(root) = pm.root() {
                walk(root, CAP, shape);
            }
        }
        assert!(pm.is_empty());
    }

    #[test]
    fn direct_point_get_counts_one_descent_and_reconstruction() {
        let mut pm = PMap::new();
        for k in 0..2000 {
            pm.insert(key(k), row(k as i64), W, CAP, &SHAPE_CELL, None)
                .unwrap();
        }
        assert!(pm.height() > 1, "test needs a multi-level tree");

        let (hit, hit_nodes, hit_rows) = pm.get_counted(&key(777), None).unwrap();
        assert_eq!(hit, Some(row(777)));
        assert_eq!(hit_nodes, pm.height(), "one root-to-leaf descent");
        assert_eq!(hit_rows, 1, "a hit reconstructs exactly one row");

        let (miss, miss_nodes, miss_rows) = pm.get_counted(&key(3000), None).unwrap();
        assert_eq!(miss, None);
        assert_eq!(miss_nodes, pm.height(), "a miss still descends once");
        assert_eq!(miss_rows, 0, "a miss reconstructs no row");
    }

    #[test]
    fn probe_windows_agree_at_leaf_boundaries() {
        let mut pm = PMap::new();
        for k in shuffled(2000) {
            pm.insert(key(2 * k), row(k as i64), W, CAP, &SHAPE_CELL, None)
                .unwrap();
        }
        assert!(pm.height() > 2, "exercise ancestor separators");
        let mut prev: Option<(LeafRoute<'_>, Arc<Node>, (usize, usize))> = None;
        for i in 0..4002 {
            // Include gaps, repeats, short runs and crossings of both
            // inclusive and exclusive upper endpoints.
            for (len, lo_inc, hi_inc) in [
                (1, true, false),
                (1, true, false),
                (1, false, true),
                (6, true, true),
            ] {
                let bound = KeyBound {
                    lo: Some(key(i)),
                    lo_inc,
                    hi: Some(key(i + len)),
                    hi_inc,
                };
                let single = pm.single_leaf(&bound);
                assert_eq!(
                    single.is_some(),
                    pm.overlap_node_count(&bound) == pm.height()
                );
                if let Some((route, leaf, _)) = &prev {
                    assert_eq!(
                        route.contains(&bound),
                        single
                            .as_ref()
                            .is_some_and(|r| Arc::ptr_eq(leaf, &r.load(None).unwrap()))
                    );
                }
                let Some(route) = single else { continue };
                let leaf = route.load(None).unwrap();
                let hint = prev
                    .as_ref()
                    .filter(|(_, old, _)| Arc::ptr_eq(&leaf, old))
                    .map_or((0, 0), |(_, _, span)| *span);
                let span = bound.probe_window(&leaf, hint);
                assert_eq!(span, bound.entry_window(&leaf));
                prev = Some((route, leaf, span));
            }
        }
    }

    /// The bounded scan yields exactly the in-bound rows, in order, and the counted nodes match
    /// `overlap_node_count`; the pull cursor and the reverse walk agree with it.
    #[test]
    fn bounded_scans_and_cursor_agree() {
        let mut pm = PMap::new();
        for k in shuffled(2000) {
            pm.insert(key(k), row(k as i64), W, CAP, &SHAPE_CELL, None)
                .unwrap();
        }
        let b = KeyBound {
            lo: Some(key(500)),
            lo_inc: true,
            hi: Some(key(1500)),
            hi_inc: false,
        };
        let (entries, nodes) = pm.range_entries_counted(&b, None).unwrap();
        assert_eq!(entries.len(), 1000);
        assert_eq!(entries[0].0, key(500));
        assert_eq!(entries[999].0, key(1499));
        assert_eq!(nodes, pm.overlap_node_count(&b));

        // Push walk agrees.
        let mut push = Vec::new();
        pm.scan_range(&b, None, &mut |k, r| {
            push.push((k.to_vec(), r.clone()));
            Ok(true)
        })
        .unwrap();
        assert_eq!(push, entries);

        // Reverse push walk is the exact reverse.
        let mut rev = Vec::new();
        pm.scan_range_rev(&b, None, &mut |k, r| {
            rev.push((k.to_vec(), r.clone()));
            Ok(true)
        })
        .unwrap();
        let mut expect = entries.clone();
        expect.reverse();
        assert_eq!(rev, expect);

        // Pull cursor agrees, both directions.
        let mut fwd = Vec::new();
        let mut cur = pm.range_cursor(
            KeyBound {
                lo: Some(key(500)),
                lo_inc: true,
                hi: Some(key(1500)),
                hi_inc: false,
            },
            false,
        );
        while let Some(pair) = cur.next(None).unwrap() {
            fwd.push(pair);
        }
        assert_eq!(fwd, entries);

        let mut bwd = Vec::new();
        let mut cur = pm.range_cursor(
            KeyBound {
                lo: Some(key(500)),
                lo_inc: true,
                hi: Some(key(1500)),
                hi_inc: false,
            },
            true,
        );
        while let Some(pair) = cur.next(None).unwrap() {
            bwd.push(pair);
        }
        assert_eq!(bwd, expect);

        // Exclusive lo / inclusive hi.
        let b2 = KeyBound {
            lo: Some(key(500)),
            lo_inc: false,
            hi: Some(key(1500)),
            hi_inc: true,
        };
        let got = pm.range_entries(&b2, None).unwrap();
        assert_eq!(got[0].0, key(501));
        assert_eq!(got.last().unwrap().0, key(1500));
        assert_eq!(got.len(), 1000);
    }
}

#[cfg(test)]
mod leaf_sizes_tests {
    use super::leaf_sizes_check;
    use crate::{Database, MemoryOptions, SessionOptions};

    /// A dirty leaf keeps its content-dependent size facts across inserts, deletes and row
    /// replacements (`LeafSizes::add_row` / `remove_row`). They must equal a fresh measurement at
    /// every use: the split and merge decisions, and so the file's bytes, depend on them.
    #[test]
    fn leaf_size_facts_follow_deletes_and_updates() {
        leaf_sizes_check::set(true);
        let db = Database::create_memory(MemoryOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default()).unwrap();
        let steps = [
            "CREATE TABLE t (id bigint PRIMARY KEY, v bigint, w integer, s text, a bigint[])",
            "CREATE INDEX t_s ON t (s)",
            "INSERT INTO t SELECT x, x * 7, CASE WHEN x % 11 = 0 THEN NULL ELSE x % 100 END, \
             'status-' || (x % 5), ARRAY[x, x + 1, x % 9] FROM generate_series(1, 6000) AS g(x)",
            "DELETE FROM t WHERE id BETWEEN 100 AND 900",
            "UPDATE t SET v = 4000000000000 WHERE id % 97 = 0",
            "UPDATE t SET v = NULL, w = w + 100000 WHERE id % 13 = 0",
            "DELETE FROM t WHERE id % 3 = 0",
            "UPDATE t SET s = 'only-' || id WHERE id % 7 = 0",
            "UPDATE t SET a = ARRAY[id * 1000000000] WHERE id % 5 = 0",
            "UPDATE t SET a = NULL, s = NULL WHERE id % 17 = 0",
            "DELETE FROM t WHERE id > 5000",
            "INSERT INTO t SELECT x, 1, 1, 'status-1', '{}'::bigint[] \
             FROM generate_series(100, 900) AS g(x)",
            "DELETE FROM t WHERE v = 4000000000000",
            "UPDATE t SET v = id, w = 0, s = 'x', a = '{1}'",
            "DELETE FROM t WHERE id % 2 = 0",
            "DELETE FROM t",
        ];
        for sql in steps {
            s.execute(sql, &[])
                .unwrap_or_else(|e| panic!("{sql}: {e:?}"));
        }
        leaf_sizes_check::set(false);
    }

    /// A split or merge classifies its rows once (`LeafScan`): the running split point must equal
    /// the tabled one, and the facts it hands the whole leaf or the halves a fresh measurement.
    /// Text with no repeated value keeps a dictionary as distinct (the facts are dropped when a row
    /// is added); text with repeats is counted into a set.
    #[test]
    fn scanned_leaf_facts_and_running_split_match_the_tables() {
        leaf_sizes_check::set(true);
        for lazy in [true, false] {
            super::leaf_lazy::set(lazy);
            let db = Database::create_memory(MemoryOptions::default()).unwrap();
            let mut s = db.session(SessionOptions::default()).unwrap();
            let steps = [
                "CREATE TABLE u (id bigint PRIMARY KEY, name text, tag text, n bigint, \
                 a bigint[])",
                "INSERT INTO u SELECT x, 'name-' || x, 'tag-' || (x % 7), x % 50, ARRAY[x % 4] \
                 FROM generate_series(1, 8000) AS g(x)",
                // Merges of leaves whose `name` never repeats, then inserts back into them.
                "DELETE FROM u WHERE id % 4 <> 0",
                "INSERT INTO u SELECT x, 'again-' || x, NULL, NULL, NULL \
                 FROM generate_series(1, 8000) AS g(x) WHERE x % 8 = 1",
                // Replacements in leaves a split or merge just built; some make `name` repeat.
                "UPDATE u SET name = 'same' WHERE id % 16 = 0",
                "UPDATE u SET name = repeat('long-', 40) || id WHERE id % 12 = 0",
                "DELETE FROM u WHERE id % 3 = 0",
                "UPDATE u SET name = 'n' || id, tag = 't' || id, n = id, a = ARRAY[id, 1]",
                "DELETE FROM u WHERE id % 5 <> 0",
                "INSERT INTO u SELECT x, 'k', 'k', 1, '{}'::bigint[] \
                 FROM generate_series(8001, 12000) AS g(x)",
                "DELETE FROM u WHERE id % 2 = 0",
                "DELETE FROM u",
                // Range deletes merge a leaf with its sibling again and again. With no repeated
                // text the leaves of each merge are one distinct group: with a packed array the
                // rows are classified but not hashed, without one they are not classified.
                "INSERT INTO u SELECT x, 'name-' || x, 'tag-' || x, x % 50, ARRAY[x % 4] \
                 FROM generate_series(1, 8000) AS g(x)",
                "DELETE FROM u WHERE id BETWEEN 500 AND 6500",
                "CREATE TABLE v (id bigint PRIMARY KEY, name text, tag text, n bigint)",
                "INSERT INTO v SELECT x, 'name-' || x, CASE WHEN x % 9 = 0 THEN NULL \
                 ELSE 'tag-' || x END, x % 50 FROM generate_series(1, 8000) AS g(x)",
                "DELETE FROM v WHERE id BETWEEN 500 AND 6500",
                "DELETE FROM v WHERE id > 7000",
            ];
            for sql in steps {
                s.execute(sql, &[])
                    .unwrap_or_else(|e| panic!("{sql}: {e:?}"));
            }
        }
        super::leaf_lazy::set(true);
        leaf_sizes_check::set(false);
    }
}

/// The buffer pool charges a faulted leaf what it holds ([`PackedLeaf::held`]); the pool caches
/// only faulted leaves, and any other node is charged a page.
impl crate::bufferpool::Weigh for Node {
    fn weigh(&self) -> usize {
        match &self.packed {
            Some(p) => p.held(),
            None => 8 * 1024,
        }
    }
}
