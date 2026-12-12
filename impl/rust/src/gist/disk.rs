//! Snapshot-bound GiST roots and authenticated page walks (gist.md §4.1).
use super::*;
use crate::catalog::{IndexDef, IndexKind, Table};
use crate::format::{Cap, PageRef};
use crate::paging::SharedPaging;
use std::collections::{HashMap, HashSet};

/// The tree visible at the start of a statement. A writer's edits are private
/// until its new canonical tree replaces this entry at statement end.
#[derive(Clone)]
pub(crate) enum GistIndex {
    Resident(Arc<GistTree>),
    Paged(Arc<DiskGist>),
}

/// One immutable catalog root. Child references bind the same pager and key.
pub(crate) struct DiskGist {
    pub(crate) root: PageRef,
    /// In-session temp budget. File opens need no per-entry accounting.
    pub(crate) stored_bytes: u64,
    paging: Arc<SharedPaging>,
    page_count: u32,
    ops: Vec<GistOpclass>,
}

/// All GiST roots of the pending version. A missing root clears any
/// candidate references when the last entry of an index is removed.
pub(crate) type GistRoots = Vec<(String, Option<Arc<DiskGist>>)>;

/// Captured only by restoring a committed index for editing. Clones and
/// savepoints share the immutable lookup tables, never the pages themselves.
pub(crate) struct GistHints {
    source: Arc<DiskGist>,
    leaves: HashMap<Vec<u8>, PageRef>,
    interiors: HashMap<u32, PageRef>,
}

/// The commit's reuse decision is separate from the snapshot's immutable hints.
pub(crate) struct Reuse<'a> {
    hints: &'a GistHints,
    kept: &'a mut HashSet<u32>,
}

impl GistHints {
    pub(crate) fn for_commit<'a>(
        &'a self,
        destination: &Arc<SharedPaging>,
        kept: &'a mut HashSet<u32>,
    ) -> Option<Reuse<'a>> {
        self.source
            .on_pager(destination)
            .then_some(Reuse { hints: self, kept })
    }
}

impl Reuse<'_> {
    pub(super) fn leaf(
        &mut self,
        key: &[u8],
        count: usize,
        payload: &[u8],
    ) -> Result<Option<PageRef>> {
        let candidate = self.hints.leaves.get(key).copied();
        self.compare(candidate, PAGE_GIST_LEAF, count, payload)
    }

    pub(super) fn interior(
        &mut self,
        first_child: u32,
        count: usize,
        payload: &[u8],
    ) -> Result<Option<PageRef>> {
        let candidate = self.hints.interiors.get(&first_child).copied();
        self.compare(candidate, PAGE_GIST_INTERIOR, count, payload)
    }

    /// Equal count plus identical encoded entries (including every child
    /// tag) excludes all differences except padding and the old page header.
    fn compare(
        &mut self,
        candidate: Option<PageRef>,
        kind: u8,
        count: usize,
        payload: &[u8],
    ) -> Result<Option<PageRef>> {
        let Some(page) = candidate else {
            return Ok(None);
        };
        let raw = crate::format::integrity_read_page(&self.hints.source.paging, page)?;
        if raw.page_type != kind
            || raw.item_count as usize != count
            || !raw.content.starts_with(payload)
        {
            return Ok(None);
        }
        if !self.kept.insert(page.page) {
            return Err(corrupt("GiST page reused twice"));
        }
        Ok(Some(page))
    }
}

/// Never interpret stored host bounds with a different class or version.
pub(crate) fn gist_ops(table: &Table, idx: &IndexDef) -> Vec<GistOpclass> {
    if idx.kind != IndexKind::Gist {
        return Vec::new();
    }
    let current = crate::executor::opclass_deps_current(&table.columns, idx);
    idx.column_ordinals()
        .expect("GiST has column keys")
        .iter()
        .map(|&ci| match opclass_for(&table.columns[ci].ty) {
            GistOpclass::Host(_) if !current => {
                GistOpclass::Host(crate::host_type::missing_host_gist())
            }
            op => op,
        })
        .collect()
}

impl GistIndex {
    pub(crate) fn search(
        &self,
        query: &[GistQuery],
        strats: &[GistStrategy],
        meter: Option<&mut crate::cost::Meter>,
    ) -> Result<(Vec<Vec<u8>>, usize, usize)> {
        let mut probe = Probe {
            query,
            strats,
            hits: Vec::new(),
            nodes: 0,
            interior: 0,
            budget: meter.map(|m| (m.state_charge(), m)),
        };
        match self {
            Self::Resident(tree) => probe.resident(&tree.root)?,
            Self::Paged(tree) => probe.paged(tree, tree.root, 1, None, &mut HashSet::new())?,
        }
        Ok((probe.hits, probe.nodes, probe.interior))
    }
}

struct Probe<'a> {
    query: &'a [GistQuery],
    strats: &'a [GistStrategy],
    hits: Vec<Vec<u8>>,
    nodes: usize,
    interior: usize,
    budget: Option<(crate::cost::StateCharge, &'a mut crate::cost::Meter)>,
}

impl Probe<'_> {
    // Pin the same memory bound on either backing. The StateCharge drops on
    // return, including a failed page fault, cancellation or budget refusal.
    fn visit(&mut self) -> Result<()> {
        if let Some((charge, meter)) = &mut self.budget {
            charge.reserve(meter, crate::costs::MEMORY_ENTRY + 4)?;
        }
        self.nodes += 1;
        Ok(())
    }

    fn resident(&mut self, node: &GistNode) -> Result<()> {
        self.visit()?;
        match node {
            GistNode::Leaf(entries) => {
                for e in entries {
                    if leaf_matches(&e.bound, self.query, self.strats) {
                        self.hits.push(e.skey.clone());
                    }
                }
            }
            GistNode::Interior(children) => {
                self.interior += 1;
                for c in children {
                    if descend(&c.bound, self.query, self.strats) {
                        self.resident(&c.node)?;
                    }
                }
            }
        }
        Ok(())
    }

    fn paged(
        &mut self,
        tree: &DiskGist,
        page: PageRef,
        depth: usize,
        parent: Option<&DecodedBound>,
        seen: &mut HashSet<u32>,
    ) -> Result<()> {
        self.visit()?;
        let items = tree.read(page, depth, parent, seen)?;
        if matches!(items[0].target, GistTarget::Child(_)) {
            self.interior += 1;
        }
        for item in items {
            match item.target {
                GistTarget::Leaf(key) => {
                    if leaf_matches(&item.bound.0, self.query, self.strats) {
                        self.hits.push(key);
                    }
                }
                GistTarget::Child(child) => {
                    if descend(&item.bound.0, self.query, self.strats) {
                        self.paged(tree, child, depth + 1, Some(&item.bound), seen)?;
                    }
                }
            }
        }
        Ok(())
    }
}

impl DiskGist {
    pub(crate) fn new(
        paging: Arc<SharedPaging>,
        root: PageRef,
        page_count: u32,
        ops: Vec<GistOpclass>,
        stored_bytes: u64,
    ) -> Arc<Self> {
        Arc::new(Self {
            paging,
            root,
            page_count,
            ops,
            stored_bytes,
        })
    }

    pub(crate) fn on_pager(&self, paging: &Arc<SharedPaging>) -> bool {
        Arc::ptr_eq(&self.paging, paging)
    }

    pub(crate) fn usable(&self) -> bool {
        self.ops
            .iter()
            .all(|op| !matches!(op,GistOpclass::Host(g) if !g.usable()))
    }

    fn read(
        &self,
        page: PageRef,
        depth: usize,
        parent: Option<&DecodedBound>,
        seen: &mut HashSet<u32>,
    ) -> Result<Vec<GistItem>> {
        let cap = self.paging.cap();
        if depth > crate::format::MAX_TREE_DEPTH
            || page.page < cap.first_body()
            || page.page >= self.page_count
        {
            return Err(corrupt("invalid GiST page reference or depth"));
        }
        if !seen.insert(page.page) {
            return Err(corrupt("GiST page reached twice"));
        }
        let raw = crate::format::integrity_read_page(&self.paging, page)?;
        let items = gist_items(&raw, &self.ops, cap)?
            .ok_or_else(|| corrupt("expected a GiST node page"))?;
        if let Some(parent) = parent
            && !parent.covers(&items)
        {
            return Err(corrupt("GiST child outside parent bound"));
        }
        Ok(items)
    }

    /// A complete post-order traversal. The callback returns the page's new
    /// address for a copy, or the old one for a read-only walk.
    fn walk<F>(
        &self,
        page: PageRef,
        depth: usize,
        parent: Option<&DecodedBound>,
        seen: &mut HashSet<u32>,
        kept: Option<&HashSet<u32>>,
        f: &mut F,
    ) -> Result<PageRef>
    where
        F: FnMut(PageRef, Vec<GistItem>) -> Result<PageRef>,
    {
        if kept.is_some_and(|k| k.contains(&page.page)) {
            return Ok(page);
        }
        let mut items = self.read(page, depth, parent, seen)?;
        for i in &mut items {
            if let GistTarget::Child(child) = &mut i.target {
                *child = self.walk(*child, depth + 1, Some(&i.bound), seen, kept, f)?;
            }
        }
        f(page, items)
    }

    pub(crate) fn pages(
        &self,
        seen: &mut HashSet<u32>,
        kept: Option<&HashSet<u32>>,
        mut visit: impl FnMut(u32),
    ) -> Result<()> {
        self.walk(self.root, 1, None, seen, kept, &mut |page, _| {
            visit(page.page);
            Ok(page)
        })?;
        Ok(())
    }

    /// Restore private keys and collect reuse candidates during the same walk.
    pub(crate) fn restore(
        self: &Arc<Self>,
        mut put: impl FnMut(Vec<u8>) -> Result<()>,
    ) -> Result<Arc<GistHints>> {
        let mut hints = GistHints {
            source: self.clone(),
            leaves: HashMap::new(),
            interiors: HashMap::new(),
        };
        self.walk(
            self.root,
            1,
            None,
            &mut HashSet::new(),
            None,
            &mut |page, items| {
                // Every node is nonempty. A storage key occurs at only one leaf,
                // and each child belongs to exactly one parent in this index.
                let duplicate = match &items[0].target {
                    GistTarget::Leaf(key) => hints.leaves.insert(key.clone(), page),
                    GistTarget::Child(child) => hints.interiors.insert(child.page, page),
                };
                if duplicate.is_some() {
                    return Err(corrupt("duplicate first entry in GiST tree"));
                }
                for item in items {
                    if let GistTarget::Leaf(key) = item.target {
                        let mut entry = item.raw;
                        entry.extend_from_slice(&key);
                        put(entry)?;
                    }
                }
                Ok(page)
            },
        )?;
        Ok(Arc::new(hints))
    }

    /// Copy without rebuilding the tree. Rebind every child address and tag
    /// in the target layout. Opaque host bounds keep their exact bytes.
    pub(crate) fn copy_to<A, E>(&self, cap: Cap, alloc: &mut A, emit: &mut E) -> Result<PageRef>
    where
        A: FnMut() -> u32,
        E: FnMut(GistPage) -> Result<crate::crypto::Tag>,
    {
        self.walk(
            self.root,
            1,
            None,
            &mut HashSet::new(),
            None,
            &mut |_, items| {
                let mut payload = Vec::new();
                let item_count = items.len() as u32;
                let mut page_type = PAGE_GIST_LEAF;
                for item in items {
                    payload.extend_from_slice(&(item.raw.len() as u16).to_be_bytes());
                    payload.extend_from_slice(&item.raw);
                    match item.target {
                        GistTarget::Leaf(key) => {
                            payload.extend_from_slice(&(key.len() as u16).to_be_bytes());
                            payload.extend_from_slice(&key);
                        }
                        GistTarget::Child(child) => {
                            page_type = PAGE_GIST_INTERIOR;
                            child.push(&mut payload, cap);
                        }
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
            },
        )
    }
}

impl DecodedBound {
    /// Native components have containment. A host Union need only cover its
    /// inputs, so replay the writer's fold over the child in original slot order.
    pub(crate) fn covers(&self, items: &[GistItem]) -> bool {
        if !items.iter().all(|item| self.contains(&item.bound)) {
            return false;
        }
        for (col, outer) in self.0.iter().enumerate() {
            if let GistBoundKey::Host(g, bound) = outer {
                if !g.usable() || bound.is_empty() {
                    continue;
                }
                let mut union = items[0].bound.0[col].clone();
                for item in &items[1..] {
                    union = comp_union(&union, &item.bound.0[col]);
                }
                if union != *outer {
                    return false;
                }
            }
        }
        true
    }
}

/// What one GiST entry names: a leaf's storage key, or an interior's child page.
pub(crate) enum GistTarget {
    Leaf(Vec<u8>),
    Child(PageRef),
}

/// One GiST node entry: its bound decoded under the index's opclasses and as stored, and its target.
pub(crate) struct GistItem {
    pub(crate) bound: DecodedBound,
    pub(crate) raw: Vec<u8>,
    pub(crate) target: GistTarget,
}

/// A GiST page's entries (gist.md §4.1), every bound decoded exactly under `ops` (`XX001`
/// otherwise); `None` for another page type.
pub(crate) fn gist_items(
    raw: &crate::format::RawPage,
    ops: &[GistOpclass],
    cap: Cap,
) -> Result<Option<Vec<GistItem>>> {
    let leaf = match raw.page_type {
        crate::gist::PAGE_GIST_LEAF => true,
        crate::gist::PAGE_GIST_INTERIOR => false,
        _ => return Ok(None),
    };
    crate::gist::check_item_count(raw.item_count)?;
    let payload = &raw.content;
    let mut pos = 0usize;
    let take = |pos: &mut usize| -> Result<Vec<u8>> {
        let at = *pos;
        let len = payload
            .get(at..at + 2)
            .map(|b| u16::from_be_bytes([b[0], b[1]]) as usize)
            .ok_or_else(truncated)?;
        let bytes = payload.get(at + 2..at + 2 + len).ok_or_else(truncated)?;
        *pos = at + 2 + len;
        Ok(bytes.to_vec())
    };
    let mut items: Vec<GistItem> = Vec::with_capacity(raw.item_count as usize);
    for _ in 0..raw.item_count {
        let bound_raw = take(&mut pos)?;
        let bound = DecodedBound::decode(ops, &bound_raw)?;
        let target = if leaf {
            GistTarget::Leaf(take(&mut pos)?)
        } else {
            GistTarget::Child(crate::format::integrity_read_ptr(payload, &mut pos, cap)?)
        };
        if let Some(prev) = items.last() {
            let c = bound_total_cmp(&prev.bound.0, &bound.0);
            if c.is_gt()
                || (c.is_eq()
                    && matches!((&prev.target, &target),
                (GistTarget::Leaf(a), GistTarget::Leaf(b)) if a >= b))
            {
                return Err(corrupt("unordered GiST page entries"));
            }
        }
        items.push(GistItem {
            bound,
            raw: bound_raw,
            target,
        });
    }
    Ok(Some(items))
}

fn truncated() -> EngineError {
    EngineError::new(SqlState::DataCorrupted, "truncated GiST node payload")
}
