package jed

// Writers path-copy established GiST trees (gist.md §4.1). The store holds
// the current private root. The statement-visible root, savepoints and older
// snapshots keep their immutable nodes until the writer publishes its root.

import (
	"bytes"
	"slices"
)

func (s *tableStore) editGist(key []byte, insert bool, meter *costMeter) (bool, error) {
	next := *s.gist
	bound, skey, err := decodeGistLeafKey(next.ops, key)
	if err != nil {
		return false, err
	}
	entry := gistLeafEntry{bound: bound, skey: skey}
	work := gistEditWork{gistProbe: newGistProbe(meter), pageBytes: int64(s.cap.c)}
	var changed bool
	if insert {
		changed, err = next.insert(entry, &work)
	} else {
		changed, err = next.remove(entry, &work)
	}
	work.charge.releaseAll()
	if err != nil || !changed {
		return false, err
	}
	// Charge exactly the logical leaf version staged by the old flat store.
	// A faulted page and the copied ancestors are never staged index records.
	if insert {
		_, stored := s.weight(key, nil)
		err = s.stage(key, stored)
	} else {
		err = s.unstage(key)
	}
	if err != nil {
		return false, err
	}
	s.gist = &next
	return true, nil
}

// The visited set lives for a descent. Each active node holds an additional
// page payload until the caller leaves it, including for resident nodes.
type gistEditWork struct {
	gistProbe
	pageBytes int64
}

func (w *gistEditWork) visit(ref *gistNode) (*gistNode, error) {
	w.meter.Charge(costs.PageRead)
	if err := w.meter.Checkpoint(); err != nil {
		return nil, err
	}
	if err := w.meter.reserveQuery(w.pageBytes); err != nil {
		return nil, err
	}
	node, err := w.load(ref)
	if err == nil && !node.leaf {
		w.meter.Charge(costs.GistDescent)
		err = w.meter.Checkpoint()
	}
	if err != nil {
		w.leave()
		return nil, err
	}
	return node, nil
}

func (w *gistEditWork) leave() {
	w.meter.releaseQuery(w.pageBytes)
}

// A page decoded by loadOnce already belongs to this descent. A resident
// node can be visible to other snapshots, so copy just its slots. Children
// and the bound and key bytes are immutable.
func (ref *gistNode) writable(node *gistNode) *gistNode {
	if ref.disk != nil {
		node.origin = ref.disk
		return node
	}
	out := *node
	out.entries = slices.Clone(node.entries)
	out.children = slices.Clone(node.children)
	return &out
}

// A nil workspace denotes the initial, exclusively owned bulk build. It can
// mutate nodes in place and uses the canonical subtree-minimum tiebreak.
func (t *gistTree) insert(entry gistLeafEntry, work *gistEditWork) (bool, error) {
	left, right, err := gistInsertNode(t.root, t.ops, entry, work)
	if err != nil || left == nil {
		return false, err
	}
	t.root = left
	if right != nil {
		children := []gistChildEntry{{bound: gistNodeUnion(left), node: left}, *right}
		gistSortChildren(children, work == nil)
		t.root = &gistNode{children: children}
	}
	if t.len >= 0 {
		t.len++
	}
	return true, nil
}

// Return the changed node plus any new right sibling. A duplicate entry
// reports no change. The insertion path depends only on the child covers.
func gistInsertNode(ref *gistNode, ops []gistOpclass, entry gistLeafEntry, work *gistEditWork) (*gistNode, *gistChildEntry, error) {
	node := ref
	if work != nil {
		loaded, err := work.visit(ref)
		if err != nil {
			return nil, nil, err
		}
		defer work.leave()
		node = ref.writable(loaded)
	}
	if node.leaf {
		i, found := slices.BinarySearchFunc(node.entries, entry, gistLeafCmp)
		if found {
			return nil, nil, nil
		}
		node.entries = slices.Insert(node.entries, i, entry)
	} else {
		i := gistChooseChild(node.children, ops, entry.bound)
		left, right, err := gistInsertNode(node.children[i].node, ops, entry, work)
		if err != nil || left == nil {
			return nil, nil, err
		}
		node.children[i] = gistChildEntry{bound: gistNodeUnion(left), node: left}
		if right != nil {
			node.children = append(node.children, *right)
		}
		gistSortChildren(node.children, work == nil)
	}
	return node, gistSplitIfOverflow(node), nil
}

func (t *gistTree) remove(entry gistLeafEntry, work *gistEditWork) (bool, error) {
	root, err := gistRemoveNode(t.root, entry, work)
	if err != nil || root == nil {
		return false, err
	}
	// Empty leaves disappear, but a singleton interior below the root
	// must keep its level. Promote the only child of a unary root, even
	// across multiple levels. Preserve the promoted clean page reference.
	if len(root.entries) == 0 && len(root.children) == 0 {
		root.leaf = true
		t.len = 0
	} else {
		if t.len > 0 {
			t.len--
		}
		// A promoted child may have been visited by the preceding search.
		work.charge.releaseAll()
		clear(work.seen)
		for node := root; !node.leaf && len(node.children) == 1; {
			root = node.children[0].node
			node, err = work.visit(root)
			if err != nil {
				return false, err
			}
			work.leave()
		}
	}
	t.root = root
	return true, nil
}

// A changed canonical union disproves containment. An equal union says
// only to keep looking, as do opaque classes and empty host covers.
func gistMayContainLeaf(cover, leaf []gistBound) bool {
	if !nativeGistBoundsContain(cover, leaf) {
		return false
	}
	for i := range cover {
		c := &cover[i]
		if c.host == nil || !c.host.canonicalUnion || len(c.hb) == 0 {
			continue
		}
		if !bytes.Equal(c.host.union(c.hb, leaf[i].hb), c.hb) {
			return false
		}
	}
	return true
}

// A nil result means the entry was absent. An empty node asks the caller
// to drop that slot. Overlapping covers can require multiple descents, but
// only the successful path acquires private copies.
func gistRemoveNode(ref *gistNode, entry gistLeafEntry, work *gistEditWork) (*gistNode, error) {
	node, err := work.visit(ref)
	if err != nil {
		return nil, err
	}
	defer work.leave()
	if node.leaf {
		i, found := slices.BinarySearchFunc(node.entries, entry, gistLeafCmp)
		if !found {
			return nil, nil
		}
		next := ref.writable(node)
		next.entries = slices.Delete(next.entries, i, i+1)
		return next, nil
	}
	for i, c := range node.children {
		if !gistMayContainLeaf(c.bound, entry.bound) {
			continue
		}
		child, err := gistRemoveNode(c.node, entry, work)
		if err != nil {
			return nil, err
		}
		if child == nil {
			continue
		}
		next := ref.writable(node)
		if len(child.entries) == 0 && len(child.children) == 0 {
			next.children = slices.Delete(next.children, i, i+1)
		} else {
			next.children[i] = gistChildEntry{bound: gistNodeUnion(child), node: child}
			gistSortChildren(next.children, false)
		}
		return next, nil
	}
	return nil, nil
}
