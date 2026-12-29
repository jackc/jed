package jed

// A published disk root belongs to one snapshot. Its descendants carry the same
// address space and opclasses, including the expected authentication tags.
// Faults decode just one page. A traversal can drop it as soon as it has chosen
// its children. Concurrent readers share no mutable node state.
type gistDiskSource struct {
	paging    *sharedPaging
	ops       []gistOpclass
	pageCount uint32
}

type gistDiskNode struct {
	source *gistDiskSource
	ref    pageRef
	depth  int
	parent []gistBound // persisted covering bound, checked when this child is visited
}

func (s *gistDiskSource) node(ref pageRef, depth int) *gistNode {
	return &gistNode{disk: &gistDiskNode{source: s, ref: ref, depth: depth}}
}

func newDiskGistTree(paging *sharedPaging, ops []gistOpclass, root pageRef, pageCount uint32) *gistTree {
	if root.page == 0 {
		tree := newGistTree()
		tree.ops = ops
		return tree
	}
	source := &gistDiskSource{paging: paging, ops: ops, pageCount: pageCount}
	return &gistTree{root: source.node(root, 1), ops: ops, len: -1}
}

func (n *gistNode) load() (*gistNode, error) {
	d := n.disk
	if d == nil {
		return n, nil
	}
	if d.depth > maxTreeDepth || d.ref.page < d.source.paging.cap().firstBody() || d.ref.page >= d.source.pageCount {
		return nil, newError(DataCorrupted, "invalid GiST page reference or depth")
	}
	block, err := d.source.paging.readBody(d.ref)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(block)
	if err != nil {
		return nil, err
	}
	items, known, err := parseIntegrityGist(pg, d.source.paging.cap(), d.source.ops)
	if err != nil {
		return nil, err
	}
	if !known {
		return nil, newError(DataCorrupted, "expected a GiST node page")
	}
	if d.parent != nil && !validGistChildBounds(d.parent, items) {
		return nil, newError(DataCorrupted, "GiST child outside parent bound")
	}
	if pg.pageType == pageGistLeaf {
		out := &gistNode{leaf: true, entries: make([]gistLeafEntry, len(items))}
		for i, it := range items {
			out.entries[i] = gistLeafEntry{bound: it.bound, skey: it.skey}
		}
		return out, nil
	}
	out := &gistNode{children: make([]gistChildEntry, len(items))}
	for i, it := range items {
		child := d.source.node(it.child, d.depth+1)
		child.disk.parent = it.bound
		out.children[i] = gistChildEntry{bound: it.bound, node: child}
	}
	return out, nil
}

// loadOnce rejects cycles and aliases before their second visit. The set belongs
// to this traversal, so partial probes do not retain prior queries' pages.
func (n *gistNode) loadOnce(seen map[uint32]bool) (*gistNode, error) {
	if d := n.disk; d != nil {
		if seen[d.ref.page] {
			return nil, newError(DataCorrupted, "GiST page reached twice")
		}
		seen[d.ref.page] = true
	}
	return n.load()
}

// A query owns its visited-page set and releases its work-memory reservation at
// the end of the probe. A full walk for a host integrity/backup operation has
// its own physical page accounting.
type gistProbe struct {
	seen   map[uint32]bool
	meter  *costMeter
	charge *stateCharge
}

func newGistProbe(m *costMeter) gistProbe {
	p := gistProbe{seen: map[uint32]bool{}, meter: m}
	if m != nil {
		p.charge = m.stateCharge()
	}
	return p
}

func (p *gistProbe) load(n *gistNode) (*gistNode, error) {
	// The logical charge is independent of residency, including when
	// reading the current transaction's private tree.
	if err := p.charge.reserve(p.meter, memoryEntry+4); err != nil {
		return nil, err
	}
	return n.loadOnce(p.seen)
}

func (n *gistNode) walk(seen, skip map[uint32]bool, page func(pageRef, *gistNode) error, leaf func(gistLeafEntry) error) error {
	if d := n.disk; d != nil && skip[d.ref.page] {
		return nil
	}
	node, err := n.loadOnce(seen)
	if err != nil {
		return err
	}
	if d := n.disk; d != nil && page != nil {
		if err := page(d.ref, node); err != nil {
			return err
		}
	}
	if leaf != nil {
		for _, e := range node.entries {
			if err := leaf(e); err != nil {
				return err
			}
		}
	}
	for _, c := range node.children {
		if err := c.node.walk(seen, skip, page, leaf); err != nil {
			return err
		}
	}
	return nil
}

// installGist discards the bulk-build scratch store once a statement tree
// is available. An empty index starts its next statement in bulk mode.
func (s *tableStore) installGist(tree *gistTree) {
	s.rows = pMap{}
	s.gist = tree
	if tree.isEmpty() {
		s.gist = nil
	}
}

// Set disk references only after a successful publication. A pinned reader
// continues to use the old snapshot and its reuse-generation gate.
func (s *snapshot) publishGistRoots(roots map[string]*gistTree) {
	for name, tree := range roots {
		store := s.indexStores[name]
		store.installGist(tree)
		if gistOpsUsable(tree.ops) {
			s.gistTrees[name] = tree
		}
	}
}

// walkDiskGist visits pages of committed indexes, or the roots prepared by
// the current write for a pre-publication reachability check. When retiring
// pages from the previous snapshot, skip each retained subtree wholesale.
func (s *snapshot) walkDiskGist(pending map[string]*gistTree, skip map[uint32]bool, visit func(uint32)) error {
	seen := map[uint32]bool{}
	for name, store := range s.indexStores {
		tree := store.gist
		if pending != nil {
			tree = pending[name]
		}
		if tree == nil || tree.root.disk == nil {
			continue
		}
		if err := tree.root.walk(seen, skip, func(ref pageRef, _ *gistNode) error { visit(ref.page); return nil }, nil); err != nil {
			return err
		}
	}
	return nil
}
