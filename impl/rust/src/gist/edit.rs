//! Private path copies for incremental GiST edits (gist.md §4.1).
use super::*;
use crate::cost::{Meter, StateCharge};
use crate::costs::{COSTS, MEMORY_ENTRY};

impl GistTree {
    pub(crate) fn from_disk(tree: Arc<disk::DiskGist>) -> Self {
        Self {
            ops: tree.ops.clone(),
            root: Link::paged(tree.root),
            source: Some(tree),
        }
    }

    /// Build the changed path in isolation. A failed read, missing delete
    /// or duplicate insert leaves even the writer's old path untouched.
    pub(crate) fn edit(
        &mut self,
        key: &[u8],
        insert: bool,
        meter: &mut Meter,
        cap: Cap,
    ) -> Result<bool> {
        let (bound, skey) = decode_leaf_key(&self.ops, key)?;
        if insert {
            check_row(&self.ops, &bound, skey.len(), cap.gist_node())?;
        }
        let mut edit = Edit {
            tree: self,
            entry: LeafEntry { bound, skey },
            insert,
            seen: HashSet::new(),
            seen_charge: meter.state_charge(),
            meter,
            cap,
        };
        let Some(nodes) = edit.visit(&self.root, None, 1, true)? else {
            return Ok(false);
        };
        let mut root = root_over(&self.ops, cap.gist_node(), nodes, false)?;
        if !insert {
            // Unary nodes below the root keep all leaves at the same
            // depth. Promote the only surviving root child until it has
            // siblings or is a leaf. Verify a promoted page's old cover.
            edit.seen.clear();
            edit.seen_charge.release_all();
            let mut node = root.node.clone().expect("edited root is resident");
            for depth in 2.. {
                let GistNode::Interior(children) = node.as_ref() else {
                    break;
                };
                match children.as_slice() {
                    [] => {
                        root = Link::resident(GistNode::Leaf(Vec::new()));
                        break;
                    }
                    [child] => {
                        root = child.node.clone();
                        let (promoted, _frame) = edit.load(&root, Some(&child.bound), depth)?;
                        node = promoted;
                    }
                    _ => break,
                }
            }
        }
        self.root = root;
        Ok(true)
    }
}

/// Test native components first. A host can also rule out a subtree if
/// adding any descendant leaf is guaranteed to preserve the cover's bytes.
fn may_contain_leaf(cover: &[GistBoundKey], leaf: &[GistBoundKey]) -> bool {
    if !contains_bound(cover, leaf) {
        return false;
    }
    for (outer, inner) in cover.iter().zip(leaf) {
        if let (GistBoundKey::Host(class, bound), GistBoundKey::Host(_, key)) = (outer, inner)
            && class.canonical_union
            && !bound.is_empty()
            && class.union_bounds(bound, key) != *bound
        {
            return false;
        }
    }
    true
}

struct Edit<'a> {
    tree: &'a GistTree,
    entry: LeafEntry,
    insert: bool,
    seen: HashSet<u32>,
    seen_charge: StateCharge,
    meter: &'a mut Meter,
    cap: Cap,
}

impl Edit<'_> {
    /// The page reservation lives through the recursive visit. The logical
    /// visited set spans all branches of this search, even for resident links.
    fn load(
        &mut self,
        at: &Link,
        parent: Option<&[GistBoundKey]>,
        depth: usize,
    ) -> Result<(Arc<GistNode>, StateCharge)> {
        self.meter.charge(COSTS.page_read);
        self.meter.checkpoint()?;
        let mut frame = self.meter.state_charge();
        frame.reserve(self.meter, self.cap.c as i64)?;
        self.seen_charge.reserve(self.meter, MEMORY_ENTRY + 4)?;
        let node = at.load(self.tree.source.as_deref(), parent, depth, &mut self.seen)?;
        if let GistNode::Interior(children) = node.as_ref() {
            self.meter
                .charge(COSTS.gist_descent * children.len() as i64);
            self.meter.checkpoint()?;
        }
        Ok((node, frame))
    }

    /// None means unchanged. A changed node returns its replacement
    /// (possibly empty on delete) and any new right siblings. `edge` says the
    /// descent has taken the last slot of every node above.
    fn visit(
        &mut self,
        at: &Link,
        parent: Option<&[GistBoundKey]>,
        depth: usize,
        mut edge: bool,
    ) -> Result<Option<Vec<Link>>> {
        let (mut node, _frame) = self.load(at, parent, depth)?;
        match node.as_ref() {
            GistNode::Leaf(entries) => {
                let slot = entries.binary_search_by(|e| {
                    bound_total_cmp(&e.bound, &self.entry.bound)
                        .then_with(|| e.skey.cmp(&self.entry.skey))
                });
                if self.insert == slot.is_ok() {
                    return Ok(None);
                }
                let GistNode::Leaf(entries) = Arc::make_mut(&mut node) else {
                    unreachable!()
                };
                match slot {
                    Err(i) => {
                        edge &= i == entries.len();
                        entries.insert(i, self.entry.clone());
                    }
                    Ok(i) => {
                        entries.remove(i);
                    }
                }
            }
            GistNode::Interior(children) => {
                let target = self
                    .insert
                    .then(|| choose_child(children, &self.entry.bound));
                edge &= target == Some(children.len() - 1);
                // An opaque cover can require several attempts. Keep the
                // entire search read-only until one child changes.
                let mut change = None;
                for (i, child) in children.iter().enumerate() {
                    let candidate = match target {
                        Some(slot) => i == slot,
                        None => may_contain_leaf(&child.bound, &self.entry.bound),
                    };
                    if candidate
                        && let Some(nodes) =
                            self.visit(&child.node, Some(&child.bound), depth + 1, edge)?
                    {
                        change = Some((i, nodes));
                        break;
                    }
                }
                let Some((i, nodes)) = change else {
                    return Ok(None);
                };
                let GistNode::Interior(children) = Arc::make_mut(&mut node) else {
                    unreachable!()
                };
                if nodes[0].resident_node().empty() {
                    children.remove(i);
                } else {
                    // The first node keeps the slot. New siblings go after
                    // every other slot.
                    edge &= nodes.len() > 1;
                    let mut nodes =
                        cover_nodes(&self.tree.ops, self.cap.gist_node(), nodes)?.into_iter();
                    children[i] = nodes.next().expect("an edit returns a node");
                    children.extend(nodes);
                    let last = |c: &[ChildEntry]| {
                        c.last().and_then(|c| c.node.node.as_ref().map(Arc::as_ptr))
                    };
                    let sibling = last(children);
                    sort_children(children);
                    edge &= last(children) == sibling;
                }
            }
        }
        // A shrunken cover can take more bytes, so a removal can also split.
        let node = Arc::unwrap_or_clone(node);
        let mut nodes: Vec<Link> = split(node, &self.tree.ops, self.cap.gist_node(), edge)
            .into_iter()
            .map(Link::resident)
            .collect();
        nodes[0].page = at.page;
        Ok(Some(nodes))
    }
}

impl GistNode {
    fn empty(&self) -> bool {
        match self {
            Self::Leaf(entries) => entries.is_empty(),
            Self::Interior(children) => children.is_empty(),
        }
    }
}
