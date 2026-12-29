//! GiST access method — the operation-deterministic R-tree (spec/design/gist.md).
//!
//! A GiST index covers **one or more columns** (gist.md §4/§7), each with its own opclass — the
//! type-specific part is the *only* part that differs. The opclasses this feature ships:
//!   * **`range_ops`** (GX1) — over a `range` column, accelerating overlap `&&` and containment
//!     `@>`. Its component bound is the row's exact range (leaf) / the covering union (interior),
//!     stored as the decodable `encode_range_body` value codec.
//!   * **scalar `=`** (GX2, the in-core `btree_gist` equivalent) — over a fixed-width keyable
//!     scalar column, accelerating `=`. Its component bound is `[min, max]` over the
//!     **order-preserving key encoding** (gist.md §6): the executor encodes a value to its key
//!     bytes, and the tree only ever *compares* those bytes — no value decode, no per-type
//!     comparator, no collation (text/bytea/decimal/interval are a deferred follow-on, gist.md §11).
//!
//! A **multi-column** GiST index (GX3, the backing structure of an `EXCLUDE` constraint, gist.md §7)
//! carries one component bound per indexed column — its tree bound is the *tuple* of per-column
//! bounds, compared lexicographically, unioned componentwise, and descended/rechecked by the
//! conjunction (descend iff EVERY column's component is consistent). A single-column index is the
//! degenerate one-component case, and its on-disk bytes are unchanged by this generalization (a
//! one-element tuple encodes to exactly the single component's bytes — the GX1/GX2 goldens hold).
//!
//! This module is the self-contained core — the in-memory R-tree (build / penalty / split),
//! the on-disk node codec (the §4.1 byte layout, page types 5/6), and the consistent-descent
//! search. Catalog/format integration (`IndexKind::Gist`, the grammar, `format_version` 20/21, the
//! planner gather, the exclusion probe) is wired separately and reuses these primitives.
//!
//! Determinism (gist.md §3): every operation is a pure function of its inputs, so the identical
//! mutation sequence every core replays builds the byte-identical tree. Equal interior bounds keep
//! their slot order, so an edit never has to fault untouched children to break a tie.

pub(crate) mod disk;
mod edit;
pub(crate) mod nearest;

use crate::error::{EngineError, Result};
use crate::format::{Cap, DecodeMode, PageRef, encode_range_body, read_range_body};
use crate::host_type::HostGistEntry;
use crate::range::{cmp_bound, range_contains, range_overlaps, range_total_cmp};
use crate::sqlstate::SqlState;
use crate::types::Type;
use crate::value::{RangeVal, Value};
use std::borrow::Cow;
use std::cmp::Ordering;
use std::collections::HashSet;
use std::sync::Arc;

/// An interior entry's child pointer, counted at its encrypted width in every file.
const CHILD_PTR: usize = 4 + crate::crypto::TAG_LEN;

impl Cap {
    /// The bytes of entries a GiST node holds (gist.md §4.1): the payload of an encrypted page, with
    /// every child pointer counted at its encrypted width. A plaintext tree therefore has the shape of
    /// its encrypted copy, and a rekey can rewrite it node for node.
    pub(crate) fn gist_node(self) -> usize {
        if self.encrypted_variant() {
            self.c
        } else {
            self.c - crate::crypto::RESERVE
        }
    }
}

/// The longest covering bound an interior entry may hold: two entries fit any node, so every level of
/// a tree is smaller than the one below it.
pub(crate) fn max_cover(node_cap: usize) -> usize {
    node_cap / 2 - 2 - CHILD_PTR
}

/// Every persisted node has an entry. The page's payload bounds the count from above.
pub(crate) fn check_item_count(n: u32) -> Result<()> {
    if n == 0 {
        return Err(corrupt("a GiST node has no entries"));
    }
    Ok(())
}

/// GiST page types (gist.md §4.1, format.md *Page header*).
pub const PAGE_GIST_LEAF: u8 = 5;
pub const PAGE_GIST_INTERIOR: u8 = 6;

/// The query operators the GiST opclasses serve. `range_ops` accelerates **`Overlaps`** (`&&`) and
/// **`Contains`** (`@>`) — the positional operators (`<<`/`>>`/`&<`/`&>`/`-|-`), `<@`, and the
/// empty-query edge cases stay full-scan (gist.md §5/§11). The scalar `=` opclass accelerates
/// **`Equal`** (`=`). For a multi-column probe (an `EXCLUDE` conjunction, gist.md §7) one strategy
/// is supplied per column.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum GistStrategy {
    /// `col && Q` — the range overlap operator.
    Overlaps,
    /// `col @> Q` — `col` contains the query range/element.
    Contains,
    /// `col = q` — scalar equality (the scalar `=` opclass, gist.md §6).
    Equal,
    /// A host opclass's operator (host-types.md §7): the query carries the symbol, and descent and
    /// the leaf both ask the opclass's `consistent`; the scan's residual filter rechecks.
    Host,
}

/// The operator class of one indexed column — the only type-specific part of a GiST index
/// (gist.md §2). `Range` is `range_ops` over a range column whose element is the `RangeElem`;
/// `Scalar` is the `=` opclass over a fixed-width keyable scalar column (whose bound is opaque key
/// bytes the executor produces, so the variant carries no type — the tree never encodes a value,
/// only compares bytes). A multi-column index threads one opclass per column.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum GistOpclass {
    /// `range_ops` — the component bound is the range value codec over this range's element.
    Range(crate::range::RangeElem),
    /// scalar `=` — the component bound is `[min, max]` over the order-preserving key encoding.
    Scalar,
    /// A host type's opclass (host-types.md §7): the component bound is `u16 len ‖ bytes`, the
    /// opaque bytes its leaf key / union produce.
    Host(Arc<HostGistEntry>),
}

/// One column's bounding key. `range_ops` carries the exact range (leaf) / covering union
/// (interior); the scalar `=` opclass carries `[min, max]` over the order-preserving KEY encoding
/// (byte-comparable, so ordering / union / descent are raw byte operations — gist.md §6). A leaf's
/// scalar component is the degenerate `[v, v]`. A tree bound is a `Vec<GistBoundKey>` — one
/// component per indexed column (length 1 for the GX1/GX2 single-column indexes).
#[derive(Clone, Debug, PartialEq, Eq)]
enum GistBoundKey {
    Range(RangeVal),
    Scalar { min: Vec<u8>, max: Vec<u8> },
    Host(Arc<HostGistEntry>, Vec<u8>),
}

/// One column's search operand: a range constant for `&&`/`@>`, or a scalar equality constant's
/// order-preserving KEY bytes for `=` (the executor encodes it; the tree only compares). A
/// multi-column probe supplies one per column.
pub enum GistQuery {
    Range(RangeVal),
    Scalar(Vec<u8>),
    /// No constraint on this column: every component is consistent and every leaf matches. A
    /// multi-column read bound uses it for a `col @> 'empty'` component (TRUE for every non-NULL
    /// range, gist.md §5.2), whose overlap descent would wrongly prune.
    Any,
    /// One predicate's prepared bound test. A declined test admits every bound.
    Predicate(Option<crate::HostGistTest>),
    /// A host opclass query `col symbol q` (strategy `Host`).
    Host {
        symbol: String,
        query: Value,
    },
}

/// One column's leaf-bound input, the executor → tree hand-off when building a row's leaf key
/// (gist.md §4.1). The executor knows the value; the tree owns the byte layout. A `Range` carries
/// its range's element (for `encode_range_body`); a `Scalar` carries the value's already-encoded
/// order-preserving KEY bytes (gist.rs never encodes a value).
pub enum GistLeafComp<'a> {
    Range(crate::range::RangeElem, &'a RangeVal),
    Scalar(&'a [u8]),
    /// A host opclass's leaf bound (its `leaf_key` of the row body).
    Host(&'a [u8]),
}

/// The opclass for a GiST index column of type `ty` (gist.md §5/§6): `range_ops` for a range
/// column, the scalar `=` opclass otherwise. The CREATE INDEX / EXCLUDE gate guarantees a supported
/// column type, so a non-range column here is a fixed-width keyable scalar.
pub fn opclass_for(ty: &Type, name: Option<&str>) -> GistOpclass {
    if let Type::Host(h) = ty
        && !h.gist_scalar()
    {
        // A host type with its own opclass, or of class varbytes, keeps the host bound codec
        // (u16 len ‖ bytes); one of a constant-width class without one takes the scalar `=`
        // opclass (host-types.md §4, §8). An unavailable host type keeps its bound codec through a
        // placeholder opclass with no routines (host-types.md §9).
        let g = h.entry.as_ref().and_then(|e| e.gist_named(name)).cloned();
        return GistOpclass::Host(g.unwrap_or_else(crate::host_type::missing_host_gist));
    }
    match ty
        .range_element()
        .and_then(crate::range::RangeElem::of_type)
    {
        Some(elem) => GistOpclass::Range(elem),
        None => GistOpclass::Scalar,
    }
}

impl GistOpclass {
    /// Serialize one component bound to its self-delimiting bytes (no outer length prefix — the
    /// node codec adds the `bound_len` framing over the whole tuple, gist.md §4.1).
    fn encode_comp(&self, b: &GistBoundKey) -> Vec<u8> {
        match (self, b) {
            (GistOpclass::Range(e), GistBoundKey::Range(rv)) => encode_range_body(e.col(), rv),
            (GistOpclass::Scalar, GistBoundKey::Scalar { min, max }) => {
                // `[min, max]`, each a length-prefixed key blob — self-delimiting and width-agnostic
                // (so the deferred variable-width keyables slot in unchanged, gist.md §11).
                let mut out = Vec::with_capacity(4 + min.len() + max.len());
                out.extend_from_slice(&(min.len() as u16).to_be_bytes());
                out.extend_from_slice(min);
                out.extend_from_slice(&(max.len() as u16).to_be_bytes());
                out.extend_from_slice(max);
                out
            }
            (GistOpclass::Host(_), GistBoundKey::Host(_, hb)) => host_comp_bytes(hb),
            _ => panic!("BUG: gist opclass / bound-key kind mismatch"),
        }
    }

    /// The length of [`encode_comp`](Self::encode_comp)'s bytes.
    fn comp_size(&self, b: &GistBoundKey) -> usize {
        match (self, b) {
            (GistOpclass::Range(_), GistBoundKey::Range(rv)) if rv.empty => 1,
            (GistOpclass::Range(e), GistBoundKey::Range(rv)) => {
                1 + end_size(*e, rv.lower.as_deref()) + end_size(*e, rv.upper.as_deref())
            }
            (GistOpclass::Scalar, GistBoundKey::Scalar { min, max }) => 4 + min.len() + max.len(),
            (GistOpclass::Host(_), GistBoundKey::Host(_, hb)) => 2 + hb.len(),
            _ => panic!("BUG: gist opclass / bound-key kind mismatch"),
        }
    }

    /// Read one self-delimiting component bound starting at `pos`, advancing it past the bound.
    fn read_comp(&self, buf: &[u8], pos: &mut usize) -> Result<GistBoundKey> {
        match self {
            GistOpclass::Range(e) => {
                match read_range_body(e.col(), buf, pos, DecodeMode::Construct)? {
                    Value::Range(rv) => Ok(GistBoundKey::Range(rv)),
                    _ => Err(corrupt("gist: bound is not a range")),
                }
            }
            GistOpclass::Scalar => {
                let mlen = rd_u16(buf, pos)? as usize;
                let min = rd_bytes(buf, pos, mlen)?;
                let xlen = rd_u16(buf, pos)? as usize;
                let max = rd_bytes(buf, pos, xlen)?;
                Ok(GistBoundKey::Scalar { min, max })
            }
            GistOpclass::Host(g) => {
                let n = rd_u16(buf, pos)? as usize;
                let hb = rd_bytes(buf, pos, n)?;
                Ok(GistBoundKey::Host(g.clone(), hb))
            }
        }
    }
}

/// The bytes one finite or infinite end takes in a range body.
fn end_size(elem: crate::range::RangeElem, v: Option<&Value>) -> usize {
    let Some(v) = v else { return 0 };
    crate::format::fixed_value_width(elem.col()).unwrap_or_else(|| {
        let one = RangeVal {
            empty: false,
            lower: Some(Box::new(v.clone())),
            upper: None,
            lower_inc: true,
            upper_inc: false,
        };
        encode_range_body(elem.col(), &one).len() - 1
    })
}

fn bound_size(ops: &[GistOpclass], bound: &[GistBoundKey]) -> usize {
    ops.iter().zip(bound).map(|(op, b)| op.comp_size(b)).sum()
}

/// A host component bound's bytes: `u16 len ‖ bytes` (host-types.md §7.1).
fn host_comp_bytes(hb: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(2 + hb.len());
    out.extend_from_slice(&(hb.len() as u16).to_be_bytes());
    out.extend_from_slice(hb);
    out
}

/// Serialize a whole tuple bound (one component per opclass) — the components concatenated in
/// column order. For a single-column index this is exactly the one component's bytes (the GX1/GX2
/// goldens are unchanged by the multi-column generalization).
fn encode_bound(ops: &[GistOpclass], bound: &[GistBoundKey]) -> Vec<u8> {
    debug_assert_eq!(ops.len(), bound.len());
    let mut out = Vec::new();
    for (op, b) in ops.iter().zip(bound) {
        out.extend_from_slice(&op.encode_comp(b));
    }
    out
}

/// Read a whole tuple bound (one component per opclass) starting at `pos`.
fn read_bound(ops: &[GistOpclass], buf: &[u8], pos: &mut usize) -> Result<Vec<GistBoundKey>> {
    let mut comps = Vec::with_capacity(ops.len());
    for op in ops {
        comps.push(op.read_comp(buf, pos)?);
    }
    Ok(comps)
}

/// A leaf entry: the row's tuple bound plus its storage key.
#[derive(Clone, Debug)]
struct LeafEntry {
    bound: Vec<GistBoundKey>,
    skey: Vec<u8>,
}

/// An interior entry: the tuple bound covering a child subtree, plus the child node. Unlike the
/// ordered B-tree, an interior holds **one bound per child** (N bounds, N children), not N
/// separators between N+1 children.
#[derive(Clone, Debug)]
struct ChildEntry {
    bound: Vec<GistBoundKey>,
    node: Link,
}

/// A GiST tree node — a leaf of row entries or an interior of child entries (each carrying its
/// subtree's covering union as its bound).
#[derive(Clone, Debug)]
enum GistNode {
    Leaf(Vec<LeafEntry>),
    Interior(Vec<ChildEntry>),
}

/// An unmodified branch needs only its authenticated page pointer. A private
/// node may remember the page it replaced for reuse if an edit is reversed.
#[derive(Clone, Debug)]
struct Link {
    page: PageRef,
    node: Option<Arc<GistNode>>,
}

impl Link {
    fn resident(node: GistNode) -> Self {
        Self {
            page: PageRef::NONE,
            node: Some(Arc::new(node)),
        }
    }

    fn paged(page: PageRef) -> Self {
        Self { page, node: None }
    }

    // For new or path-copied links, and standalone codec tests.
    fn resident_node(&self) -> &GistNode {
        self.node
            .as_deref()
            .expect("GiST node must already be resident")
    }
}

/// A private R-tree over freshly built nodes or path copies of a published tree.
#[derive(Clone)]
pub struct GistTree {
    pub(crate) ops: Vec<GistOpclass>,
    root: Link,
    source: Option<Arc<disk::DiskGist>>,
}

impl Default for GistTree {
    fn default() -> Self {
        Self::new()
    }
}

impl GistTree {
    /// An empty tree (an empty leaf root).
    pub fn new() -> Self {
        GistTree {
            ops: Vec::new(),
            root: Link::resident(GistNode::Leaf(Vec::new())),
            source: None,
        }
    }

    pub fn is_empty(&self) -> bool {
        matches!(self.root.node.as_deref(), Some(GistNode::Leaf(v)) if v.is_empty())
    }

    /// Consistent-descent search: every storage key whose row satisfies the per-column query under
    /// the matching per-column strategy (a conjunction — descend iff EVERY component is consistent;
    /// recheck the exact operators at the leaf). `query` and `strats` are one entry per indexed
    /// column. Returns the storage keys, the nodes visited (the `page_read` charge) and the entry
    /// bounds tested in them (the `gist_descent` charge, spec/design/gist.md §9).
    #[cfg(test)]
    pub fn search(
        &self,
        query: &[GistQuery],
        strats: &[GistStrategy],
    ) -> (Vec<Vec<u8>>, usize, usize) {
        disk::GistIndex::Resident(Arc::new(self.clone()))
            .search(query, strats, None)
            .unwrap()
    }
}

/// The canonical total order over one column's component bound (gist.md §3): `range_total_cmp` for
/// ranges; the `[min, max]` key bytes lexicographically for scalars (the order-preserving key
/// encoding makes raw byte order reproduce value order).
fn comp_total_cmp(a: &GistBoundKey, b: &GistBoundKey) -> Ordering {
    match (a, b) {
        (GistBoundKey::Range(x), GistBoundKey::Range(y)) => range_total_cmp(x, y),
        (GistBoundKey::Scalar { min: a0, max: a1 }, GistBoundKey::Scalar { min: b0, max: b1 }) => {
            a0.cmp(b0).then_with(|| a1.cmp(b1))
        }
        (GistBoundKey::Host(_, x), GistBoundKey::Host(_, y)) => x.cmp(y),
        _ => panic!("BUG: gist bound-key kind mismatch"),
    }
}

/// The canonical total order over a tuple bound: lexicographic over its components.
fn bound_total_cmp(a: &[GistBoundKey], b: &[GistBoundKey]) -> Ordering {
    for (x, y) in a.iter().zip(b) {
        let c = comp_total_cmp(x, y);
        if c != Ordering::Equal {
            return c;
        }
    }
    Ordering::Equal
}

/// The covering union of component bounds, accumulated without copying them: the convex hull for
/// ranges, `[min(min), max(max)]` over the key bytes for scalars, the class's union for a host type.
enum Cover<'a> {
    Range(Hull<'a>),
    Scalar(&'a [u8], &'a [u8]),
    Host(&'a Arc<HostGistEntry>, Cow<'a, [u8]>),
}

#[derive(Clone, Copy)]
struct Hull<'a> {
    empty: bool,
    lower: (Option<&'a Value>, bool),
    upper: (Option<&'a Value>, bool),
}

impl<'a> Cover<'a> {
    fn of(b: &'a GistBoundKey) -> Self {
        match b {
            GistBoundKey::Range(r) => Cover::Range(Hull::of(r)),
            GistBoundKey::Scalar { min, max } => Cover::Scalar(min, max),
            GistBoundKey::Host(g, hb) => Cover::Host(g, Cow::Borrowed(hb)),
        }
    }

    fn add(&mut self, b: &'a GistBoundKey) {
        match (self, b) {
            (Cover::Range(hull), GistBoundKey::Range(r)) => {
                let r = Hull::of(r);
                if r.empty {
                } else if hull.empty {
                    *hull = r;
                } else {
                    if cmp_end(r.lower, hull.lower, true).is_lt() {
                        hull.lower = r.lower;
                    }
                    if cmp_end(r.upper, hull.upper, false).is_gt() {
                        hull.upper = r.upper;
                    }
                }
            }
            (Cover::Scalar(min, max), GistBoundKey::Scalar { min: m, max: x }) => {
                *min = (*min).min(m);
                *max = (*max).max(x);
            }
            (Cover::Host(g, hb), GistBoundKey::Host(_, b)) => {
                *hb = Cow::Owned(g.union_bounds(hb, b));
            }
            _ => panic!("BUG: gist bound-key kind mismatch"),
        }
    }

    fn into_bound(self) -> GistBoundKey {
        match self {
            Cover::Range(h) => GistBoundKey::Range(RangeVal {
                empty: h.empty,
                lower: h.lower.0.map(|v| Box::new(v.clone())),
                upper: h.upper.0.map(|v| Box::new(v.clone())),
                lower_inc: h.lower.1,
                upper_inc: h.upper.1,
            }),
            Cover::Scalar(min, max) => GistBoundKey::Scalar {
                min: min.to_vec(),
                max: max.to_vec(),
            },
            Cover::Host(g, hb) => GistBoundKey::Host(g.clone(), hb.into_owned()),
        }
    }

    /// Order two merged covers, the tighter first (gist.md §3): the greater lower end, then the
    /// lesser upper end, an empty cover the tightest; for a host class, the greater union bytes.
    fn cmp_tight(&self, other: &Self) -> Ordering {
        match (self, other) {
            (Cover::Range(a), Cover::Range(b)) if a.empty || b.empty => b.empty.cmp(&a.empty),
            (Cover::Range(a), Cover::Range(b)) => {
                cmp_end(b.lower, a.lower, true).then_with(|| cmp_end(a.upper, b.upper, false))
            }
            (Cover::Scalar(a0, a1), Cover::Scalar(b0, b1)) => b0.cmp(a0).then_with(|| a1.cmp(b1)),
            (Cover::Host(_, a), Cover::Host(_, b)) => b.cmp(a),
            _ => panic!("BUG: gist bound-key kind mismatch"),
        }
    }
}

impl<'a> Hull<'a> {
    fn of(r: &'a RangeVal) -> Self {
        Hull {
            empty: r.empty,
            lower: (r.lower.as_deref(), r.lower_inc),
            upper: (r.upper.as_deref(), r.upper_inc),
        }
    }
}

fn cmp_end(a: (Option<&Value>, bool), b: (Option<&Value>, bool), lower: bool) -> Ordering {
    cmp_bound(a.0, a.1, b.0, b.1, lower)
}

/// Whether a component cover already holds an entry. A host class covers it when the union returns the
/// old bytes.
fn comp_covers(cover: &GistBoundKey, entry: &GistBoundKey, merged: &Cover) -> bool {
    match (cover, merged) {
        (GistBoundKey::Host(_, old), Cover::Host(_, new)) => old.as_slice() == new.as_ref(),
        _ => contains_bound(std::slice::from_ref(cover), std::slice::from_ref(entry)),
    }
}

/// Choose the child to descend on insert (gist.md §3 `penalty`), comparing the children column by
/// column: a cover that already holds the entry first, then the tighter merged cover. Ties take the
/// higher slot, where a split puts its new sibling: a run of equal bounds then grows at its end.
fn choose_child(children: &[ChildEntry], bound: &[GistBoundKey]) -> usize {
    let mut best = 0;
    let mut top: Vec<(bool, Cover)> = Vec::new();
    let mut next: Vec<(bool, Cover)> = Vec::with_capacity(bound.len());
    for (i, child) in children.iter().enumerate() {
        next.clear();
        let mut order = Ordering::Equal;
        for (k, (cover, entry)) in child.bound.iter().zip(bound).enumerate() {
            let mut merged = Cover::of(cover);
            merged.add(entry);
            let covers = comp_covers(cover, entry, &merged);
            if order.is_eq() && i > 0 {
                order = top[k]
                    .0
                    .cmp(&covers)
                    .then_with(|| merged.cmp_tight(&top[k].1));
            }
            next.push((covers, merged));
        }
        if order.is_le() {
            best = i;
            std::mem::swap(&mut top, &mut next);
        }
    }
    best
}

/// Divide an overfull node, in slot order, into nodes that fit (gist.md §4.1, the split point of
/// format.md's "Fan-out"). `last_edit` marks a new last entry on the tree's right edge, and the bulk
/// build: each left node then stays full. Otherwise the halves are even.
fn split(node: GistNode, ops: &[GistOpclass], node_cap: usize, last_edit: bool) -> Vec<GistNode> {
    // The bytes each entry takes in its page, a child pointer at its encrypted width.
    let sizes: Vec<usize> = match &node {
        GistNode::Leaf(entries) => entries
            .iter()
            .map(|e| 4 + bound_size(ops, &e.bound) + e.skey.len())
            .collect(),
        GistNode::Interior(children) => children
            .iter()
            .map(|c| 2 + bound_size(ops, &c.bound) + CHILD_PTR)
            .collect(),
    };
    let mut right: usize = sizes.iter().sum();
    let mut counts = Vec::new();
    let mut at = 0;
    // A lone entry stays: only a damaged file holds one over node_cap.
    while right > node_cap && at + 1 < sizes.len() {
        // m entries go left: at least one, and as many as leave the rest one.
        let (total, mut left, mut m) = (right, 0, 0);
        while at + m < sizes.len() - 1 {
            let next = left + sizes[at + m];
            let even = !last_edit && 2 * left >= total && total - left <= node_cap;
            if m > 0 && (next > node_cap || even) {
                break;
            }
            left = next;
            m += 1;
        }
        counts.push(m);
        at += m;
        right -= left;
    }
    counts.push(sizes.len() - at);
    fn cut<T>(items: Vec<T>, counts: &[usize], node: fn(Vec<T>) -> GistNode) -> Vec<GistNode> {
        let mut items = items.into_iter();
        let part = |&n| node(items.by_ref().take(n).collect());
        counts.iter().map(part).collect()
    }
    match node {
        node if counts.len() == 1 => vec![node],
        GistNode::Leaf(entries) => cut(entries, &counts, GistNode::Leaf),
        GistNode::Interior(children) => cut(children, &counts, GistNode::Interior),
    }
}

/// The covering tuple union of a node's entries, folded in slot order. The node must be non-empty (the
/// empty tree's root leaf is never unioned).
fn node_union(node: &GistNode) -> Vec<GistBoundKey> {
    fn fold<'a>(mut bounds: impl Iterator<Item = &'a Vec<GistBoundKey>>) -> Vec<GistBoundKey> {
        let first = bounds.next().expect("node_union of an empty node");
        let mut covers: Vec<Cover> = first.iter().map(Cover::of).collect();
        for bound in bounds {
            for (cover, b) in covers.iter_mut().zip(bound) {
                cover.add(b);
            }
        }
        covers.into_iter().map(Cover::into_bound).collect()
    }
    match node {
        GistNode::Leaf(entries) => fold(entries.iter().map(|e| &e.bound)),
        GistNode::Interior(children) => fold(children.iter().map(|c| &c.bound)),
    }
}

/// Give resident nodes their covers, refusing one so long that a node could not hold two of them.
fn cover_nodes(ops: &[GistOpclass], node_cap: usize, nodes: Vec<Link>) -> Result<Vec<ChildEntry>> {
    nodes
        .into_iter()
        .map(|node| {
            let bound = node_union(node.resident_node());
            check_size(bound_size(ops, &bound), max_cover(node_cap))?;
            Ok(ChildEntry { bound, node })
        })
        .collect()
}

/// `54000` for a bound of `size` bytes over `limit`.
pub(crate) fn check_size(size: usize, limit: usize) -> Result<()> {
    if size > limit {
        return Err(EngineError::new(
            SqlState::ProgramLimitExceeded,
            format!("index row size {size} exceeds maximum {limit} for index"),
        ));
    }
    Ok(())
}

/// Put interiors over the nodes of one level until a single root is left.
fn root_over(
    ops: &[GistOpclass],
    node_cap: usize,
    mut nodes: Vec<Link>,
    bulk: bool,
) -> Result<Link> {
    while nodes.len() > 1 {
        let mut children = cover_nodes(ops, node_cap, nodes)?;
        sort_children(&mut children);
        let level = split(GistNode::Interior(children), ops, node_cap, bulk);
        nodes = level.into_iter().map(Link::resident).collect();
    }
    Ok(nodes.remove(0))
}

/// Admit a row's bound only if no union with other admitted bounds can be too long for an interior
/// entry, so an edit never fails on a cover: each column has an equal share of the longest cover, and a
/// range counts its longer end twice. The leaf entry itself must fit a node.
fn check_row(
    ops: &[GistOpclass],
    bound: &[GistBoundKey],
    skey_len: usize,
    node_cap: usize,
) -> Result<()> {
    let limit = max_cover(node_cap) / ops.len();
    for (op, b) in ops.iter().zip(bound) {
        let size = match (op, b) {
            (GistOpclass::Range(e), GistBoundKey::Range(r)) if !r.empty => {
                1 + 2 * end_size(*e, r.lower.as_deref()).max(end_size(*e, r.upper.as_deref()))
            }
            _ => op.comp_size(b),
        };
        check_size(size, limit)?;
    }
    check_size(4 + bound_size(ops, bound) + skey_len, node_cap)
}

fn sort_leaf(entries: &mut [LeafEntry]) {
    entries.sort_by(|a, b| bound_total_cmp(&a.bound, &b.bound).then_with(|| a.skey.cmp(&b.skey)));
}

/// Slots order by bound, equal bounds keeping their order.
fn sort_children(children: &mut [ChildEntry]) {
    children.sort_by(|a, b| bound_total_cmp(&a.bound, &b.bound));
}

/// The conservative interior descend predicate for one column (gist.md §5). For `&&`/`@>`, a
/// matching row must overlap the query, and every row is contained in its subtree's union, so a
/// non-overlapping union can hold no match — `overlaps` prunes safely. For `=`, a matching value
/// must lie within the subtree's `[min, max]`, so a query key outside it prunes safely.
fn descend_comp(union: &GistBoundKey, query: &GistQuery, strat: GistStrategy) -> bool {
    match (union, query, strat) {
        (_, GistQuery::Any, _) => true,
        (GistBoundKey::Range(u), GistQuery::Range(q), GistStrategy::Overlaps)
        | (GistBoundKey::Range(u), GistQuery::Range(q), GistStrategy::Contains) => {
            range_overlaps(u, q)
        }
        (GistBoundKey::Scalar { min, max }, GistQuery::Scalar(q), GistStrategy::Equal) => {
            min.as_slice() <= q.as_slice() && q.as_slice() <= max.as_slice()
        }
        (GistBoundKey::Host(_, u), GistQuery::Predicate(test), GistStrategy::Host) => {
            u.is_empty() || test.as_ref().is_none_or(|f| f(u))
        }
        (GistBoundKey::Host(g, u), GistQuery::Host { symbol, query }, GistStrategy::Host) => {
            // An unavailable host class can leave an opaque, empty interior bound.
            u.is_empty() || g.consistent(u, symbol, query)
        }
        _ => panic!("BUG: gist strategy / bound-key / query kind mismatch"),
    }
}

/// Descend into a child iff EVERY column's component is consistent with its query (a conjunction —
/// the exclusion-probe and single-column descent are the one- and many-column cases of this).
fn descend(union: &[GistBoundKey], query: &[GistQuery], strats: &[GistStrategy]) -> bool {
    union
        .iter()
        .zip(query)
        .zip(strats)
        .all(|((u, q), &s)| descend_comp(u, q, s))
}

/// The exact operator for one column, applied at the leaf to keep only true matches.
fn leaf_match_comp(bound: &GistBoundKey, query: &GistQuery, strat: GistStrategy) -> bool {
    match (bound, query, strat) {
        (_, GistQuery::Any, _) => true,
        (GistBoundKey::Range(b), GistQuery::Range(q), GistStrategy::Overlaps) => {
            range_overlaps(b, q)
        }
        (GistBoundKey::Range(b), GistQuery::Range(q), GistStrategy::Contains) => {
            range_contains(b, q)
        }
        // A leaf's scalar component is the degenerate `[v, v]`, so equality is `min == query key`.
        (GistBoundKey::Scalar { min, .. }, GistQuery::Scalar(q), GistStrategy::Equal) => {
            min.as_slice() == q.as_slice()
        }
        // A leaf bound may be lossy: `consistent` admits, the scan's residual filter rechecks.
        (GistBoundKey::Host(_, b), GistQuery::Predicate(test), GistStrategy::Host) => {
            test.as_ref().is_none_or(|f| f(b))
        }
        (GistBoundKey::Host(g, b), GistQuery::Host { symbol, query }, GistStrategy::Host) => {
            g.consistent(b, symbol, query)
        }
        _ => panic!("BUG: gist strategy / bound-key / query kind mismatch"),
    }
}

/// A leaf row matches iff EVERY column's exact operator is TRUE (the full conjunction). For a
/// single-column index this is the lone operator; for an `EXCLUDE` probe it is the whole
/// `(expr_i op_i)` conjunction, so a leaf hit IS a conflicting row (gist.md §7).
fn leaf_matches(bound: &[GistBoundKey], query: &[GistQuery], strats: &[GistStrategy]) -> bool {
    bound
        .iter()
        .zip(query)
        .zip(strats)
        .all(|((b, q), &s)| leaf_match_comp(b, q, s))
}

// ---- integrity check (spec/design/integrity-check.md §3.2, §3.4) -----------------------------

/// A tuple bound decoded under an index's opclasses, for the integrity check's containment and
/// descent tests.
pub(crate) struct DecodedBound(Vec<GistBoundKey>);

impl DecodedBound {
    /// Decode a tuple bound's bytes `raw` under `ops`, consuming them exactly (trailing bytes are
    /// `XX001`).
    pub(crate) fn decode(ops: &[GistOpclass], raw: &[u8]) -> Result<DecodedBound> {
        let mut pos = 0usize;
        let bound = read_bound(ops, raw, &mut pos)?;
        if pos != raw.len() {
            return Err(corrupt("gist: bound has trailing bytes"));
        }
        Ok(DecodedBound(bound))
    }

    /// Whether this bound contains `inner`, per component (integrity-check.md §3.2): range `@>`
    /// (anything contains `empty`, `empty` contains only `empty`); scalar `[min, max]` bytewise.
    pub(crate) fn contains(&self, inner: &DecodedBound) -> bool {
        contains_bound(&self.0, &inner.0)
    }
}

fn contains_bound(outer: &[GistBoundKey], inner: &[GistBoundKey]) -> bool {
    outer.iter().zip(inner).all(|(a, b)| match (a, b) {
        (GistBoundKey::Range(a), GistBoundKey::Range(b)) => range_contains(a, b),
        (GistBoundKey::Scalar { min: a0, max: a1 }, GistBoundKey::Scalar { min: b0, max: b1 }) => {
            a0 <= b0 && b1 <= a1
        }
        // Host checks depend on the operation. covers() replays the child
        // page's union, while may_contain_leaf() can use canonical unions.
        (GistBoundKey::Host(..), GistBoundKey::Host(..)) => true,
        _ => false,
    })
}

// ---- on-disk node codec (gist.md §4.1) -------------------------------------------------------

/// One serialized GiST node page: its page number, type (leaf 5 / interior 6), the entry count
/// (the page header's `item_count`), and the payload bytes that follow the standard 16-byte page
/// header. Allocate changed pages post-order (children before parent, the root last). `item_count` is load-bearing: a file page is padded to
/// `page_size`, so the loader parses exactly `item_count` entries rather than to the buffer end.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct GistPage {
    pub page_no: u32,
    pub page_type: u8,
    pub item_count: u32,
    pub payload: Vec<u8>,
}

/// Serialize the whole tree to its node pages in canonical post-order (children before parent, the
/// root last). `alloc` hands out the next page number — a contiguous counter for the from-scratch
/// image, or the free-list allocator for an incremental commit — so GiST pages interleave with the
/// rest of the file's pages. Returns the pages (each with its allocated number) and the root page.
pub fn serialize_tree<A>(
    tree: &GistTree,
    ops: &[GistOpclass],
    alloc: &mut A,
) -> (Vec<GistPage>, u32)
where
    A: FnMut() -> u32,
{
    let mut pages = Vec::new();
    let (root, _) = serialize_tree_to(tree, ops, 0, None, alloc, &mut |p| {
        pages.push(p);
        Ok(crate::crypto::NO_TAG)
    })
    .expect("collecting pages cannot fail");
    (pages, root)
}

/// [`serialize_tree`], handing each page to `emit` as soon as it is encoded (the same pages, in the
/// same order), so a caller that writes pages out — host compaction's image stream — never holds the
/// index's pages at once. `emit` returns the tag of the page it stored, which an interior entry
/// carries after its child page when `tag_len` is 16 (an encrypted file — spec/fileformat/encrypted.md
/// §2). Returns the root page and its tag, or `emit`'s first error.
pub(crate) fn serialize_tree_to<A, E>(
    tree: &GistTree,
    ops: &[GistOpclass],
    tag_len: usize,
    reuse: Option<(&Arc<crate::paging::SharedPaging>, &mut HashSet<u32>)>,
    alloc: &mut A,
    emit: &mut E,
) -> Result<(u32, crate::crypto::Tag)>
where
    A: FnMut() -> u32,
    E: FnMut(GistPage) -> Result<crate::crypto::Tag>,
{
    let source = tree.source.as_deref();
    let kept = reuse.and_then(|(paging, kept)| source?.on_pager(paging).then_some(kept));
    let mut writer = Writer {
        ops,
        source,
        kept,
        tag_len,
        seen: HashSet::new(),
    };
    let root = writer.serialize(&tree.root, None, 1, alloc, emit)?;
    Ok((root.page, root.tag))
}

/// Clean subtrees cost no reads during an incremental commit. Only a
/// copied path can name old candidate pages for byte comparisons. A full
/// copy visits clean children as well and rewrites addresses and tags.
struct Writer<'a> {
    ops: &'a [GistOpclass],
    source: Option<&'a disk::DiskGist>,
    kept: Option<&'a mut HashSet<u32>>,
    tag_len: usize,
    seen: HashSet<u32>,
}

impl Writer<'_> {
    fn serialize<A, E>(
        &mut self,
        link: &Link,
        parent: Option<&[GistBoundKey]>,
        depth: usize,
        alloc: &mut A,
        emit: &mut E,
    ) -> Result<PageRef>
    where
        A: FnMut() -> u32,
        E: FnMut(GistPage) -> Result<crate::crypto::Tag>,
    {
        if let Some(kept) = &mut self.kept
            && link.node.is_none()
        {
            if !kept.insert(link.page.page) {
                return Err(corrupt("GiST page retained twice"));
            }
            return Ok(link.page);
        }
        let node = link.load(self.source, parent, depth, &mut self.seen)?;
        let mut payload = Vec::new();
        let (page_type, count) = match node.as_ref() {
            GistNode::Leaf(entries) => {
                for e in entries {
                    let b = encode_bound(self.ops, &e.bound);
                    payload.extend_from_slice(&(b.len() as u16).to_be_bytes());
                    payload.extend_from_slice(&b);
                    payload.extend_from_slice(&(e.skey.len() as u16).to_be_bytes());
                    payload.extend_from_slice(&e.skey);
                }
                (PAGE_GIST_LEAF, entries.len())
            }
            GistNode::Interior(children) => {
                for c in children {
                    let child = self.serialize(&c.node, Some(&c.bound), depth + 1, alloc, emit)?;
                    let b = encode_bound(self.ops, &c.bound);
                    payload.extend_from_slice(&(b.len() as u16).to_be_bytes());
                    payload.extend_from_slice(&b);
                    payload.extend_from_slice(&child.page.to_be_bytes());
                    payload.extend_from_slice(&child.tag[..self.tag_len]);
                }
                (PAGE_GIST_INTERIOR, children.len())
            }
        };
        let item_count = count as u32;
        if let (Some(source), Some(kept)) = (self.source, &mut self.kept)
            && link.page.page != 0
        {
            let raw = crate::format::integrity_read_page(&source.paging, link.page)?;
            // Entries are self-delimiting. Once the count and bytes agree,
            // any trailing bytes are padding. Child tags participate too.
            if raw.page_type == page_type
                && raw.item_count == item_count
                && raw.content.starts_with(&payload)
            {
                if !kept.insert(link.page.page) {
                    return Err(corrupt("GiST page retained twice"));
                }
                return Ok(link.page);
            }
        }
        let page = alloc();
        let tag = emit(GistPage {
            page_no: page,
            page_type,
            item_count,
            payload,
        })?;
        Ok(PageRef { page, tag })
    }
}

/// Rebuild a tree from its node pages, starting at `root_page`. `fetch` returns the [`GistPage`] for
/// a page number — the format layer reads it on demand from the pager (header `page_type` +
/// `item_count`, payload after the 16-byte header), so the tree need not be materialized as a map.
/// `ops` is the per-column opclass list for decoding bounds.
pub fn load_tree<F>(ops: &[GistOpclass], root_page: u32, fetch: &F) -> Result<GistTree>
where
    F: Fn(u32) -> Result<GistPage>,
{
    let root = load_node(ops, root_page, fetch)?;
    Ok(GistTree {
        ops: ops.to_vec(),
        root: Link::resident(root),
        source: None,
    })
}

fn load_node<F>(ops: &[GistOpclass], page_no: u32, fetch: &F) -> Result<GistNode>
where
    F: Fn(u32) -> Result<GistPage>,
{
    let p = fetch(page_no)?;
    check_item_count(p.item_count)?;
    let buf = &p.payload;
    let mut pos = 0usize;
    match p.page_type {
        PAGE_GIST_LEAF => {
            let mut entries = Vec::with_capacity(p.item_count as usize);
            for _ in 0..p.item_count {
                let bound = read_framed_bound(ops, buf, &mut pos)?;
                let slen = rd_u16(buf, &mut pos)? as usize;
                let skey = rd_bytes(buf, &mut pos, slen)?;
                entries.push(LeafEntry { bound, skey });
            }
            Ok(GistNode::Leaf(entries))
        }
        PAGE_GIST_INTERIOR => {
            let mut children = Vec::with_capacity(p.item_count as usize);
            for _ in 0..p.item_count {
                let bound = read_framed_bound(ops, buf, &mut pos)?;
                let child_page = rd_u32(buf, &mut pos)?;
                let node = Link::resident(load_node(ops, child_page, fetch)?);
                children.push(ChildEntry { bound, node });
            }
            Ok(GistNode::Interior(children))
        }
        other => Err(corrupt(&format!("gist: bad page_type {other}"))),
    }
}

// ---- the leaf-key codec + canonical-order build (the executor/serializer API) -----------------

/// Build a row's leaf-store key from one component per indexed column (the GIN `term ‖ skey`
/// pattern): each component's self-delimiting bytes in column order, then the storage key (which
/// makes the entry unique). This is what `index_entry_keys` produces for an `IndexKind::Gist` index,
/// so all existing insert/update/delete maintenance is reused. For a single-column index the bytes
/// equal the one component's encoding (the GX1/GX2 leaf-store form is unchanged).
pub fn leaf_key_multi(comps: &[GistLeafComp], skey: &[u8]) -> Vec<u8> {
    let mut k = Vec::new();
    for c in comps {
        match c {
            GistLeafComp::Range(elem, rv) => {
                let op = GistOpclass::Range(*elem);
                k.extend_from_slice(&op.encode_comp(&GistBoundKey::Range((*rv).clone())));
            }
            GistLeafComp::Scalar(key) => {
                let op = GistOpclass::Scalar;
                k.extend_from_slice(&op.encode_comp(&GistBoundKey::Scalar {
                    min: key.to_vec(),
                    max: key.to_vec(),
                }));
            }
            GistLeafComp::Host(hb) => k.extend_from_slice(&host_comp_bytes(hb)),
        }
    }
    k.extend_from_slice(skey);
    k
}

/// Build a single-column `range_ops` leaf-store key (the GX1 convenience over `leaf_key_multi`).
pub fn range_leaf_key(elem: crate::range::RangeElem, rv: &RangeVal, skey: &[u8]) -> Vec<u8> {
    leaf_key_multi(&[GistLeafComp::Range(elem, rv)], skey)
}

/// Build a single-column scalar `=` leaf-store key (the GX2 convenience): the value's
/// order-preserving KEY bytes as the degenerate `[v, v]` bound, then its storage key. `value_key`
/// is `encode_key_value` of the row's scalar value — the executor computes it (gist.rs never
/// encodes a value, only compares bytes).
pub fn scalar_leaf_key(value_key: &[u8], skey: &[u8]) -> Vec<u8> {
    leaf_key_multi(&[GistLeafComp::Scalar(value_key)], skey)
}

/// Split a leaf-store key back into `(tuple bound, storage_key)` — the inverse of the
/// `leaf_key_multi` layout (each component is self-delimiting, so the remainder is the storage key).
fn decode_leaf_key(ops: &[GistOpclass], key: &[u8]) -> Result<(Vec<GistBoundKey>, Vec<u8>)> {
    let mut pos = 0usize;
    let bound = read_bound(ops, key, &mut pos)?;
    Ok((bound, key[pos..].to_vec()))
}

/// Initial build for a new index, a reindex or a first fill: sort the leaf entries, then pack each level
/// full, from the leaves up.
pub(crate) fn build_from_leaf_keys<'a, I>(
    ops: &[GistOpclass],
    node_cap: usize,
    keys: I,
) -> Result<GistTree>
where
    I: IntoIterator<Item = &'a [u8]>,
{
    let mut entries = Vec::new();
    for k in keys {
        let (bound, skey) = decode_leaf_key(ops, k)?;
        check_row(ops, &bound, skey.len(), node_cap)?;
        entries.push(LeafEntry { bound, skey });
    }
    sort_leaf(&mut entries);
    let leaves = split(GistNode::Leaf(entries), ops, node_cap, true);
    let leaves = leaves.into_iter().map(Link::resident).collect();
    Ok(GistTree {
        ops: ops.to_vec(),
        root: root_over(ops, node_cap, leaves, true)?,
        source: None,
    })
}

/// Flatten a fully resident tree for standalone codec tests.
#[cfg(test)]
pub fn leaf_keys(tree: &GistTree, ops: &[GistOpclass]) -> Vec<Vec<u8>> {
    let mut out = Vec::new();
    collect_leaf_keys(tree.root.resident_node(), ops, &mut out);
    out
}

#[cfg(test)]
fn collect_leaf_keys(node: &GistNode, ops: &[GistOpclass], out: &mut Vec<Vec<u8>>) {
    match node {
        GistNode::Leaf(entries) => {
            for e in entries {
                let mut k = encode_bound(ops, &e.bound);
                k.extend_from_slice(&e.skey);
                out.push(k);
            }
        }
        GistNode::Interior(children) => {
            for c in children {
                collect_leaf_keys(c.node.resident_node(), ops, out);
            }
        }
    }
}

/// Read one length-prefixed node bound (`bound_len u16 ‖ tuple bound`) — the §4.1 node framing,
/// which length-delimits the (already self-delimiting) tuple bound so a future non-self-delimiting
/// opclass still parses.
fn read_framed_bound(
    ops: &[GistOpclass],
    buf: &[u8],
    pos: &mut usize,
) -> Result<Vec<GistBoundKey>> {
    let blen = rd_u16(buf, pos)? as usize;
    if *pos + blen > buf.len() {
        return Err(corrupt("gist: truncated bound"));
    }
    let slice = &buf[*pos..*pos + blen];
    let mut bpos = 0usize;
    let bound = read_bound(ops, slice, &mut bpos)?;
    *pos += blen;
    Ok(bound)
}

fn rd_u16(buf: &[u8], pos: &mut usize) -> Result<u16> {
    if *pos + 2 > buf.len() {
        return Err(corrupt("gist: truncated u16"));
    }
    let v = u16::from_be_bytes([buf[*pos], buf[*pos + 1]]);
    *pos += 2;
    Ok(v)
}

fn rd_u32(buf: &[u8], pos: &mut usize) -> Result<u32> {
    if *pos + 4 > buf.len() {
        return Err(corrupt("gist: truncated u32"));
    }
    let v = u32::from_be_bytes([buf[*pos], buf[*pos + 1], buf[*pos + 2], buf[*pos + 3]]);
    *pos += 4;
    Ok(v)
}

fn rd_bytes(buf: &[u8], pos: &mut usize, n: usize) -> Result<Vec<u8>> {
    if *pos + n > buf.len() {
        return Err(corrupt("gist: truncated bytes"));
    }
    let v = buf[*pos..*pos + n].to_vec();
    *pos += n;
    Ok(v)
}

fn corrupt(msg: &str) -> EngineError {
    EngineError::new(SqlState::DataCorrupted, msg.to_string())
}

// Silence the unused-import lint for `Ordering` if the comparator forms change.
const _: fn() -> Ordering = || Ordering::Equal;

#[cfg(test)]
mod tests {
    use super::*;

    /// A capacity of 100 bytes of entries, so a few rows make several levels.
    const CAP: Cap = Cap { c: 140, tag: 0 };

    /// Insert or remove one leaf key through the writer's path-copying edit.
    fn edit(t: &mut GistTree, key: &[u8], insert: bool) -> bool {
        t.edit(key, insert, &mut crate::cost::Meter::new(), CAP)
            .unwrap()
    }

    /// The `i32range` element.
    fn i32_elem() -> crate::range::RangeElem {
        crate::range::RangeElem::named("i32").expect("i32 has a range")
    }
    use std::collections::HashMap;

    fn i32_range_ops() -> Vec<GistOpclass> {
        vec![GistOpclass::Range(i32_elem())]
    }

    /// A canonical discrete `[lo, hi)` i32 range value.
    fn r(lo: i32, hi: i32) -> RangeVal {
        RangeVal {
            empty: false,
            lower: Some(Box::new(Value::Int(lo as i64))),
            upper: Some(Box::new(Value::Int(hi as i64))),
            lower_inc: true,
            upper_inc: false,
        }
    }

    /// A storage key for row id `n` (4-byte big-endian — stands in for the real key encoding).
    fn skey(n: u32) -> Vec<u8> {
        n.to_be_bytes().to_vec()
    }

    fn build(rows: &[(i32, i32, u32)]) -> GistTree {
        let mut t = GistTree::new();
        t.ops = i32_range_ops();
        for &(lo, hi, id) in rows {
            assert!(edit(
                &mut t,
                &range_leaf_key(i32_elem(), &r(lo, hi), &skey(id)),
                true
            ));
        }
        t
    }

    /// Brute-force reference: the exact set of storage keys matching the operator.
    fn brute(rows: &[(i32, i32, u32)], q: &RangeVal, strat: GistStrategy) -> Vec<Vec<u8>> {
        let mut out: Vec<Vec<u8>> = rows
            .iter()
            .filter(|&&(lo, hi, _)| match strat {
                GistStrategy::Overlaps => range_overlaps(&r(lo, hi), q),
                GistStrategy::Contains => range_contains(&r(lo, hi), q),
                GistStrategy::Equal | GistStrategy::Host => unreachable!(),
            })
            .map(|&(_, _, id)| skey(id))
            .collect();
        out.sort();
        out
    }

    fn sorted(mut v: Vec<Vec<u8>>) -> Vec<Vec<u8>> {
        v.sort();
        v
    }

    /// A single-column range query + strategy.
    fn rsearch(t: &GistTree, lo: i32, hi: i32, strat: GistStrategy) -> Vec<Vec<u8>> {
        t.search(&[GistQuery::Range(r(lo, hi))], &[strat]).0
    }

    /// A contiguous page allocator from `base` (mirrors the from-scratch image's counter).
    fn contig(base: u32) -> impl FnMut() -> u32 {
        let mut n = base;
        move || {
            let i = n;
            n += 1;
            i
        }
    }

    /// A `fetch` closure over an in-memory page map (mirrors the format layer reading pages on
    /// demand). Pages are padded to a page size to exercise the parse-exactly-`item_count` path.
    fn fetcher(pages: Vec<GistPage>) -> impl Fn(u32) -> Result<GistPage> {
        let map: HashMap<u32, GistPage> = pages
            .into_iter()
            .map(|mut p| {
                p.payload.resize(256, 0); // pad like a real page body
                (p.page_no, p)
            })
            .collect();
        move |page_no| {
            map.get(&page_no)
                .cloned()
                .ok_or_else(|| corrupt(&format!("gist: missing page {page_no}")))
        }
    }

    #[test]
    fn empty_tree_searches_to_nothing() {
        let t = GistTree::new();
        let hits = rsearch(&t, 1, 5, GistStrategy::Overlaps);
        assert!(hits.is_empty());
        assert!(t.is_empty());
    }

    #[test]
    fn single_level_overlap_and_contains() {
        // Few enough rows to stay a single leaf (five fit).
        let rows = [(1, 5, 1), (10, 20, 2), (3, 8, 3)];
        let t = build(&rows);
        let q = r(4, 6);
        assert_eq!(
            sorted(rsearch(&t, 4, 6, GistStrategy::Overlaps)),
            brute(&rows, &q, GistStrategy::Overlaps)
        );
        // @> : which rows contain [4,6)?  [3,8) does; [1,5) does not (5 < 6).
        assert_eq!(
            sorted(rsearch(&t, 4, 6, GistStrategy::Contains)),
            brute(&rows, &q, GistStrategy::Contains)
        );
    }

    #[test]
    fn multi_level_tree_matches_brute_force() {
        // Enough rows to force several splits, exercising interior descent.
        let rows: Vec<(i32, i32, u32)> = (0..40).map(|i| (i, i + 3, i as u32)).collect();
        let t = build(&rows);
        // It must have grown past one node.
        assert!(matches!(t.root.resident_node(), GistNode::Interior(_)));
        for &(qlo, qhi) in &[(0, 1), (5, 9), (20, 25), (37, 50), (100, 200)] {
            let q = r(qlo, qhi);
            for strat in [GistStrategy::Overlaps, GistStrategy::Contains] {
                assert_eq!(
                    sorted(rsearch(&t, qlo, qhi, strat)),
                    brute(&rows, &q, strat),
                    "mismatch q=[{qlo},{qhi}) strat={strat:?}"
                );
            }
        }
    }

    /// Inserts in a scattered order leave covers that hardly overlap, so a probe stays on one path, and
    /// removing every row again empties the tree.
    #[test]
    fn scattered_edits_stay_selective() {
        let n = 1000;
        let rows: Vec<(i32, i32, u32)> = (0..n)
            .map(|i| i * 619 % n)
            .map(|i| (i * 10, i * 10 + 5, i as u32))
            .collect();
        let mut t = build(&rows);
        for i in (0..n).step_by(37) {
            let (lo, hi) = (i * 10 + 1, i * 10 + 2);
            let q = [GistQuery::Range(r(lo, hi))];
            let (hits, nodes, _) = t.search(&q, &[GistStrategy::Overlaps]);
            assert_eq!(hits, [skey(i as u32)]);
            assert!(nodes <= 12, "{nodes} nodes visited for one row");
        }
        for &(lo, hi, id) in &rows {
            assert!(edit(
                &mut t,
                &range_leaf_key(i32_elem(), &r(lo, hi), &skey(id)),
                false
            ));
        }
        assert!(t.is_empty());
    }

    #[test]
    fn empty_range_row_never_matches_overlap_or_contains() {
        let mut t = build(&[(1, 5, 1), (10, 20, 2)]);
        edit(
            &mut t,
            &range_leaf_key(i32_elem(), &RangeVal::empty(), &skey(99)),
            true,
        );
        let hits = rsearch(&t, 0, 100, GistStrategy::Overlaps);
        assert!(!sorted(hits).contains(&skey(99)));
    }

    #[test]
    fn serialize_load_round_trips_and_preserves_search() {
        let rows: Vec<(i32, i32, u32)> = (0..30).map(|i| (i * 2, i * 2 + 5, i as u32)).collect();
        let t = build(&rows);
        let ops = i32_range_ops();
        let (pages, root) = serialize_tree(&t, &ops, &mut contig(7));
        // Re-serializing the loaded tree yields identical pages (deterministic codec) — even though
        // load reads padded pages and parses exactly `item_count` entries.
        let loaded = load_tree(&ops, root, &fetcher(pages.clone())).unwrap();
        let (pages2, root2) = serialize_tree(&loaded, &ops, &mut contig(7));
        assert_eq!(root, root2);
        assert_eq!(
            pages, pages2,
            "serialize is not deterministic across round-trip"
        );
        assert_eq!(leaf_keys(&loaded, &ops), leaf_keys(&t, &ops));
        // The loaded tree answers searches identically to the original / brute force.
        for &(qlo, qhi) in &[(0, 1), (10, 14), (40, 60), (200, 300)] {
            let q = r(qlo, qhi);
            for strat in [GistStrategy::Overlaps, GistStrategy::Contains] {
                assert_eq!(
                    sorted(rsearch(&t, qlo, qhi, strat)),
                    sorted(rsearch(&loaded, qlo, qhi, strat))
                );
                assert_eq!(
                    sorted(rsearch(&loaded, qlo, qhi, strat)),
                    brute(&rows, &q, strat)
                );
            }
        }
    }

    #[test]
    fn page_types_and_postorder_allocation() {
        let rows: Vec<(i32, i32, u32)> = (0..12).map(|i| (i, i + 2, i as u32)).collect();
        let t = build(&rows);
        let ops = i32_range_ops();
        let (pages, root) = serialize_tree(&t, &ops, &mut contig(0));
        // Post-order: the root is allocated last (highest page number).
        assert_eq!(root, pages.iter().map(|p| p.page_no).max().unwrap());
        // Page numbers are a contiguous 0..n.
        let mut nums: Vec<u32> = pages.iter().map(|p| p.page_no).collect();
        nums.sort();
        assert_eq!(nums, (0..pages.len() as u32).collect::<Vec<_>>());
        // Only GiST page types appear.
        assert!(
            pages
                .iter()
                .all(|p| p.page_type == PAGE_GIST_LEAF || p.page_type == PAGE_GIST_INTERIOR)
        );
        assert_eq!(
            pages.iter().find(|p| p.page_no == root).unwrap().page_type,
            PAGE_GIST_INTERIOR
        );
    }

    #[test]
    fn leaf_key_round_trips() {
        let ops = i32_range_ops();
        for (b, id) in [(r(1, 5), 1u32), (r(-3, 100), 7), (RangeVal::empty(), 9)] {
            let k = range_leaf_key(i32_elem(), &b, &skey(id));
            let (b2, sk2) = decode_leaf_key(&ops, &k).unwrap();
            assert_eq!(b2, vec![GistBoundKey::Range(b)]);
            assert_eq!(sk2, skey(id));
        }
    }

    #[test]
    fn build_from_leaf_keys_is_order_independent_and_correct() {
        // A bulk build uses the leaf set in canonical order, so two different
        // input orders of the same rows produce byte-identical initial trees.
        let ops = i32_range_ops();
        let rows: Vec<(i32, i32, u32)> = (0..25)
            .map(|i| (i * 3 % 17, i * 3 % 17 + 4, i as u32))
            .collect();
        let keys_fwd: Vec<Vec<u8>> = rows
            .iter()
            .map(|&(lo, hi, id)| range_leaf_key(i32_elem(), &r(lo, hi), &skey(id)))
            .collect();
        let mut keys_rev = keys_fwd.clone();
        keys_rev.reverse();

        let t1 = build_from_leaf_keys(&ops, CAP.gist_node(), keys_fwd.iter().map(|k| k.as_slice()))
            .unwrap();
        let t2 = build_from_leaf_keys(&ops, CAP.gist_node(), keys_rev.iter().map(|k| k.as_slice()))
            .unwrap();
        let (p1, r1) = serialize_tree(&t1, &ops, &mut contig(0));
        let (p2, r2) = serialize_tree(&t2, &ops, &mut contig(0));
        assert_eq!((r1, &p1), (r2, &p2), "build is not order-independent");

        // And it answers searches exactly like brute force.
        for &(qlo, qhi) in &[(0, 2), (5, 9), (14, 20), (100, 200)] {
            let q = r(qlo, qhi);
            for strat in [GistStrategy::Overlaps, GistStrategy::Contains] {
                assert_eq!(
                    sorted(rsearch(&t1, qlo, qhi, strat)),
                    brute(&rows, &q, strat)
                );
            }
        }
    }

    // ---- scalar `=` opclass (GX2) -------------------------------------------------------------

    /// An i32 value's order-preserving key bytes (sign-flip big-endian) — what the executor's
    /// `encode_key_value` produces, reproduced here so the scalar tests are self-contained.
    fn i32_key(v: i32) -> Vec<u8> {
        ((v as i64 as u64) ^ (1u64 << 63)).to_be_bytes()[4..].to_vec()
    }

    fn scalar_ops() -> Vec<GistOpclass> {
        vec![GistOpclass::Scalar]
    }

    fn scalar_build(rows: &[(i32, u32)]) -> GistTree {
        let keys: Vec<Vec<u8>> = rows
            .iter()
            .map(|&(v, id)| scalar_leaf_key(&i32_key(v), &skey(id)))
            .collect();
        build_from_leaf_keys(
            &scalar_ops(),
            CAP.gist_node(),
            keys.iter().map(|k| k.as_slice()),
        )
        .unwrap()
    }

    fn scalar_brute(rows: &[(i32, u32)], q: i32) -> Vec<Vec<u8>> {
        let mut out: Vec<Vec<u8>> = rows
            .iter()
            .filter(|&&(v, _)| v == q)
            .map(|&(_, id)| skey(id))
            .collect();
        out.sort();
        out
    }

    fn scalar_search(t: &GistTree, q: i32) -> Vec<Vec<u8>> {
        t.search(&[GistQuery::Scalar(i32_key(q))], &[GistStrategy::Equal])
            .0
    }

    #[test]
    fn scalar_equal_matches_brute_force_across_splits() {
        // Duplicates (same value, distinct rows) + enough rows to force interior nodes.
        let rows: Vec<(i32, u32)> = (0..40).map(|i| (i % 9, i as u32)).collect();
        let t = scalar_build(&rows);
        assert!(matches!(t.root.resident_node(), GistNode::Interior(_)));
        for q in [-3, 0, 4, 8, 9, 100] {
            assert_eq!(
                sorted(scalar_search(&t, q)),
                scalar_brute(&rows, q),
                "q={q}"
            );
        }
    }

    #[test]
    fn scalar_round_trips_and_is_order_independent() {
        let rows: Vec<(i32, u32)> = (0..30).map(|i| ((i * 7) % 13 - 4, i as u32)).collect();
        let keys_fwd: Vec<Vec<u8>> = rows
            .iter()
            .map(|&(v, id)| scalar_leaf_key(&i32_key(v), &skey(id)))
            .collect();
        let mut keys_rev = keys_fwd.clone();
        keys_rev.reverse();
        let ops = scalar_ops();
        let t1 = build_from_leaf_keys(&ops, CAP.gist_node(), keys_fwd.iter().map(|k| k.as_slice()))
            .unwrap();
        let t2 = build_from_leaf_keys(&ops, CAP.gist_node(), keys_rev.iter().map(|k| k.as_slice()))
            .unwrap();
        let (p1, r1) = serialize_tree(&t1, &ops, &mut contig(0));
        let (p2, r2) = serialize_tree(&t2, &ops, &mut contig(0));
        assert_eq!(
            (r1, &p1),
            (r2, &p2),
            "scalar build is not order-independent"
        );

        // Re-load from pages and confirm searches still match brute force.
        let loaded = load_tree(&ops, r1, &fetcher(p1)).unwrap();
        for q in [-4, -1, 0, 3, 8, 50] {
            assert_eq!(
                sorted(scalar_search(&loaded, q)),
                scalar_brute(&rows, q),
                "q={q}"
            );
        }
    }

    #[test]
    fn scalar_leaf_key_round_trips() {
        let ops = scalar_ops();
        for (v, id) in [(1i32, 1u32), (-7, 7), (12345, 9)] {
            let k = scalar_leaf_key(&i32_key(v), &skey(id));
            let (b, sk) = decode_leaf_key(&ops, &k).unwrap();
            assert_eq!(
                b,
                vec![GistBoundKey::Scalar {
                    min: i32_key(v),
                    max: i32_key(v)
                }]
            );
            assert_eq!(sk, skey(id));
        }
    }

    // ---- multi-column GiST (GX3) — the EXCLUDE backing structure -------------------------------

    /// A two-column `(scalar =, range &&)` index — the canonical `EXCLUDE (a WITH =, r WITH &&)`
    /// shape (gist.md §7). Each row is `(scalar a, range [lo,hi), id)`.
    fn multi_ops() -> Vec<GistOpclass> {
        vec![GistOpclass::Scalar, GistOpclass::Range(i32_elem())]
    }

    fn multi_leaf(a: i32, lo: i32, hi: i32, id: u32) -> Vec<u8> {
        leaf_key_multi(
            &[
                GistLeafComp::Scalar(&i32_key(a)),
                GistLeafComp::Range(i32_elem(), &r(lo, hi)),
            ],
            &skey(id),
        )
    }

    fn multi_build(rows: &[(i32, i32, i32, u32)]) -> GistTree {
        let keys: Vec<Vec<u8>> = rows
            .iter()
            .map(|&(a, lo, hi, id)| multi_leaf(a, lo, hi, id))
            .collect();
        build_from_leaf_keys(
            &multi_ops(),
            CAP.gist_node(),
            keys.iter().map(|k| k.as_slice()),
        )
        .unwrap()
    }

    /// The conjunction probe: which rows have `a = qa AND [lo,hi) && [qlo,qhi)`?
    fn multi_search(t: &GistTree, qa: i32, qlo: i32, qhi: i32) -> Vec<Vec<u8>> {
        t.search(
            &[
                GistQuery::Scalar(i32_key(qa)),
                GistQuery::Range(r(qlo, qhi)),
            ],
            &[GistStrategy::Equal, GistStrategy::Overlaps],
        )
        .0
    }

    fn multi_brute(rows: &[(i32, i32, i32, u32)], qa: i32, qlo: i32, qhi: i32) -> Vec<Vec<u8>> {
        let q = r(qlo, qhi);
        let mut out: Vec<Vec<u8>> = rows
            .iter()
            .filter(|&&(a, lo, hi, _)| a == qa && range_overlaps(&r(lo, hi), &q))
            .map(|&(_, _, _, id)| skey(id))
            .collect();
        out.sort();
        out
    }

    #[test]
    fn multi_column_conjunction_matches_brute_force() {
        // Several `a` buckets, overlapping ranges, enough rows to split.
        let rows: Vec<(i32, i32, i32, u32)> = (0..40)
            .map(|i| (i % 5, i % 11, i % 11 + 3, i as u32))
            .collect();
        let t = multi_build(&rows);
        assert!(matches!(t.root.resident_node(), GistNode::Interior(_)));
        for &(qa, qlo, qhi) in &[(0, 0, 2), (2, 5, 9), (3, 8, 12), (4, 0, 50), (9, 0, 100)] {
            assert_eq!(
                sorted(multi_search(&t, qa, qlo, qhi)),
                multi_brute(&rows, qa, qlo, qhi),
                "q=({qa},[{qlo},{qhi}))"
            );
        }
    }

    #[test]
    fn multi_column_round_trips_and_is_order_independent() {
        let rows: Vec<(i32, i32, i32, u32)> = (0..30)
            .map(|i| ((i * 7) % 6, i % 9, i % 9 + 2, i as u32))
            .collect();
        let keys_fwd: Vec<Vec<u8>> = rows
            .iter()
            .map(|&(a, lo, hi, id)| multi_leaf(a, lo, hi, id))
            .collect();
        let mut keys_rev = keys_fwd.clone();
        keys_rev.reverse();
        let ops = multi_ops();
        let t1 = build_from_leaf_keys(&ops, CAP.gist_node(), keys_fwd.iter().map(|k| k.as_slice()))
            .unwrap();
        let t2 = build_from_leaf_keys(&ops, CAP.gist_node(), keys_rev.iter().map(|k| k.as_slice()))
            .unwrap();
        let (p1, r1) = serialize_tree(&t1, &ops, &mut contig(0));
        let (p2, r2) = serialize_tree(&t2, &ops, &mut contig(0));
        assert_eq!((r1, &p1), (r2, &p2), "multi build is not order-independent");
        // Re-load and confirm the conjunction probe still matches brute force.
        let loaded = load_tree(&ops, r1, &fetcher(p1)).unwrap();
        for &(qa, qlo, qhi) in &[(0, 0, 2), (3, 5, 9), (5, 0, 100)] {
            assert_eq!(
                sorted(multi_search(&loaded, qa, qlo, qhi)),
                multi_brute(&rows, qa, qlo, qhi)
            );
        }
        // `leaf_keys` round-trips the leaf set.
        assert_eq!(leaf_keys(&loaded, &ops).len(), rows.len());
    }
}
