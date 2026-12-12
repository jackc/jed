//! Private path copies for incremental GiST edits (gist.md §4.1).
use super::*;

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
    pub(crate) fn edit(&mut self, key: &[u8], insert: bool) -> Result<bool> {
        let (bound, skey) = decode_leaf_key(&self.ops, key)?;
        let mut edit = Edit {
            tree: self,
            entry: LeafEntry { bound, skey },
            insert,
            seen: HashSet::new(),
        };
        let Some((mut root, split)) = edit.visit(&self.root, None, 1)? else {
            return Ok(false);
        };
        if let Some(right) = split {
            let left = ChildEntry {
                bound: node_union(root.resident_node()),
                node: root,
            };
            let mut children = vec![left, right];
            sort_by_bound(&mut children);
            root = Link::resident(GistNode::Interior(children));
        } else if !insert {
            // Unary nodes below the root keep all leaves at the same
            // depth. Promote the only surviving root child until it has
            // siblings or is a leaf. Verify a promoted page's old cover.
            let mut seen = HashSet::new();
            let mut parent = None;
            for depth in 1.. {
                let n = root.load(self.source.as_deref(), parent.as_deref(), depth, &mut seen)?;
                let GistNode::Interior(children) = n.as_ref() else {
                    break;
                };
                match children.as_slice() {
                    [] => {
                        root = Link::resident(GistNode::Leaf(Vec::new()));
                        break;
                    }
                    [child] => {
                        parent = Some(child.bound.clone());
                        root = child.node.clone();
                    }
                    _ => break,
                }
            }
        }
        self.root = root;
        Ok(true)
    }
}

/// Equal covers preserve their previous slot order, with a new sibling
/// appended before sorting. Looking up subtree minima would fault cold pages.
fn sort_by_bound(children: &mut [ChildEntry]) {
    children.sort_by(|a, b| bound_total_cmp(&a.bound, &b.bound));
}

struct Edit<'a> {
    tree: &'a GistTree,
    entry: LeafEntry,
    insert: bool,
    seen: HashSet<u32>,
}

impl Edit<'_> {
    /// None means unchanged. A changed node returns its replacement
    /// (possibly empty on delete) and any new right sibling.
    fn visit(
        &mut self,
        at: &Link,
        parent: Option<&[GistBoundKey]>,
        depth: usize,
    ) -> Result<Option<(Link, Option<ChildEntry>)>> {
        let mut node = at.load(self.tree.source.as_deref(), parent, depth, &mut self.seen)?;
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
                    Err(i) => entries.insert(i, self.entry.clone()),
                    Ok(i) => {
                        entries.remove(i);
                    }
                }
            }
            GistNode::Interior(children) => {
                let target = self
                    .insert
                    .then(|| choose_child(children, &self.tree.ops, &self.entry.bound));
                // An opaque cover can require several attempts. Keep the
                // entire search read-only until one child changes.
                let mut change = None;
                for (i, child) in children.iter().enumerate() {
                    let candidate = match target {
                        Some(slot) => i == slot,
                        None => contains_bound(&child.bound, &self.entry.bound),
                    };
                    if candidate
                        && let Some(result) =
                            self.visit(&child.node, Some(&child.bound), depth + 1)?
                    {
                        change = Some((i, result));
                        break;
                    }
                }
                let Some((i, (replacement, split))) = change else {
                    return Ok(None);
                };
                let GistNode::Interior(children) = Arc::make_mut(&mut node) else {
                    unreachable!()
                };
                if replacement.resident_node().empty() {
                    children.remove(i);
                } else {
                    children[i].bound = node_union(replacement.resident_node());
                    children[i].node = replacement;
                }
                if let Some(right) = split {
                    children.push(right);
                }
                sort_by_bound(children);
            }
        }
        let split = split_if_overflow(Arc::make_mut(&mut node));
        Ok(Some((
            Link {
                page: at.page,
                node: Some(node),
            },
            split,
        )))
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
