//! Snapshot-bound GiST roots and authenticated page walks (gist.md §4.1).
use super::*;
use crate::catalog::{IndexDef, IndexKind, Table};
use crate::format::{Cap, PageRef};
use crate::paging::SharedPaging;

/// The tree visible at the start of a statement. A writer's edits are private
/// until the new root replaces this entry at statement end.
#[derive(Clone)]
pub(crate) enum GistIndex {
    Resident(Arc<GistTree>),
    Paged(Arc<DiskGist>),
}

/// One immutable catalog root. Child references bind the same pager and key.
pub(crate) struct DiskGist {
    pub(crate) root: PageRef,
    pub(super) paging: Arc<SharedPaging>,
    page_count: u32,
    pub(super) ops: Vec<GistOpclass>,
}

/// All GiST roots of the pending version. A missing root clears any
/// candidate references when the last entry of an index is removed.
pub(crate) type GistRoots = Vec<(String, Option<Arc<DiskGist>>)>;

/// Decode only the requested node. Interior entries keep their original
/// references until selected by a probe, a writer or a full image copy.
impl Link {
    pub(super) fn load(
        &self,
        source: Option<&DiskGist>,
        parent: Option<&[GistBoundKey]>,
        depth: usize,
        seen: &mut HashSet<u32>,
    ) -> Result<Arc<GistNode>> {
        if depth > crate::format::MAX_TREE_DEPTH {
            return Err(corrupt("invalid GiST depth"));
        }
        if let Some(node) = &self.node {
            return Ok(node.clone());
        }
        let source = source.ok_or_else(|| corrupt("missing GiST page source"))?;
        let parent = parent.map(|p| DecodedBound(p.to_vec()));
        let items = source.read(self.page, depth, parent.as_ref(), seen)?;
        let mut entries = Vec::new();
        let mut children = Vec::new();
        for item in items {
            let bound = item.bound.0;
            match item.target {
                GistTarget::Leaf(skey) => entries.push(LeafEntry { bound, skey }),
                GistTarget::Child(page) => children.push(ChildEntry {
                    bound,
                    node: Link::paged(page),
                }),
            }
        }
        Ok(Arc::new(if children.is_empty() {
            GistNode::Leaf(entries)
        } else {
            GistNode::Interior(children)
        }))
    }
}

/// Never interpret stored host bounds with a different class or version.
pub(crate) fn gist_ops(table: &Table, idx: &IndexDef) -> Vec<GistOpclass> {
    if idx.kind != IndexKind::Gist {
        return Vec::new();
    }
    let current = crate::executor::opclass_deps_current(&table.columns, idx);
    idx.keys
        .iter()
        .zip(idx.gist_key_names(&table.columns))
        .map(
            |(key, name)| match opclass_for(key.gist_type(&table.columns), name) {
                GistOpclass::Host(_) if !current => {
                    GistOpclass::Host(crate::host_type::missing_host_gist())
                }
                op => op,
            },
        )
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
            seen: HashSet::new(),
            nodes: 0,
            tested: 0,
            budget: meter.map(|m| (m.state_charge(), m)),
        };
        match self {
            Self::Resident(tree) => probe.search(&tree.root, tree.source.as_deref(), 1, None)?,
            Self::Paged(tree) => probe.search(&Link::paged(tree.root), Some(tree), 1, None)?,
        }
        Ok((probe.hits, probe.nodes, probe.tested))
    }
}

struct Probe<'a> {
    query: &'a [GistQuery],
    strats: &'a [GistStrategy],
    hits: Vec<Vec<u8>>,
    seen: HashSet<u32>,
    nodes: usize,
    tested: usize,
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

    fn search(
        &mut self,
        link: &Link,
        source: Option<&DiskGist>,
        depth: usize,
        parent: Option<&[GistBoundKey]>,
    ) -> Result<()> {
        self.visit()?;
        let node = link.load(source, parent, depth, &mut self.seen)?;
        match node.as_ref() {
            GistNode::Leaf(entries) => {
                self.tested += entries.len();
                for e in entries {
                    if leaf_matches(&e.bound, self.query, self.strats) {
                        self.hits.push(e.skey.clone());
                    }
                }
            }
            GistNode::Interior(children) => {
                self.tested += children.len();
                for c in children {
                    if descend(&c.bound, self.query, self.strats) {
                        self.search(&c.node, source, depth + 1, Some(&c.bound))?;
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
    ) -> Arc<Self> {
        Arc::new(Self {
            paging,
            root,
            page_count,
            ops,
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
                let mut union = Cover::of(&items[0].bound.0[col]);
                for item in &items[1..] {
                    union.add(&item.bound.0[col]);
                }
                if union.into_bound() != *outer {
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
    // The shortest entry is a leaf's two lengths and one byte of each.
    let most = (payload.len() / 6).min(raw.item_count as usize);
    let mut items: Vec<GistItem> = Vec::with_capacity(most);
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
