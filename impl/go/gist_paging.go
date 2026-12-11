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
	out := &gistNode{leaf: pg.pageType == pageGistLeaf}
	for _, it := range items {
		if out.leaf {
			out.entries = append(out.entries, gistLeafEntry{bound: it.bound, skey: it.skey})
		} else {
			child := d.source.node(it.child, d.depth+1)
			child.disk.parent = it.bound
			out.children = append(out.children, gistChildEntry{bound: it.bound, node: child})
		}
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
	// reading the current transaction's private canonical tree.
	if err := p.charge.reserve(p.meter, memoryEntry+4); err != nil {
		return nil, err
	}
	return n.loadOnce(p.seen)
}

func (n *gistNode) walk(seen, skip map[uint32]bool, page func(uint32), leaf func(gistLeafEntry) error) error {
	if d := n.disk; d != nil {
		if skip[d.ref.page] {
			return nil
		}
		if page != nil {
			page(d.ref.page)
		}
	}
	node, err := n.loadOnce(seen)
	if err != nil {
		return err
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

func (d *gistDiskNode) walkPages(skip map[uint32]bool, visit func(uint32)) error {
	return (&gistNode{disk: d}).walk(map[uint32]bool{}, skip, visit, nil)
}

// Canonical, set-ordered indexes use the flat leaf store during mutations.
// Recreate it only in a private writer or scratch store. An untouched disk
// index never needs this second representation during a probe.
func (s *tableStore) restoreCanonicalGistStore() error {
	if s.gist == nil || s.rows.rootNode() != nil || s.gist.isEmpty() {
		return nil
	}
	tree := s.gist
	fresh := newTableStore(s.cap, nil)
	if err := tree.root.walk(map[uint32]bool{}, nil, nil, func(e gistLeafEntry) error {
		ok, err := fresh.Insert(gistLeafKey(tree.ops, e.bound, e.skey), nil)
		if err == nil && !ok {
			return newError(DataCorrupted, "duplicate GiST leaf key")
		}
		return err
	}); err != nil {
		return err
	}
	s.rows, s.gist = fresh.rows, nil
	return nil
}

// Set disk references only after a successful publication. A pinned reader
// continues to use the old snapshot and its reuse-generation gate.
func (s *snapshot) publishGistRoots(roots map[string]*gistTree) {
	for name, tree := range roots {
		store := s.indexStores[name]
		store.rows = pMap{}
		store.gist = tree
		if gistOpsUsable(tree.ops) {
			s.gistTrees[name] = tree
		}
	}
}

func (lc liveCount) walkLoadedGist(visit func(uint32)) error {
	seen := map[uint32]bool{}
	for _, root := range lc.diskGist {
		if err := (&gistNode{disk: root}).walk(seen, nil, visit, nil); err != nil {
			return err
		}
	}
	return nil
}
