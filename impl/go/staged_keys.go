package jed

import (
	"hash/maphash"
	"maps"
	"sync/atomic"
)

// stagedKeys is the transient per-record ledger of memory.md §7.1.
// There is no traversal or order. A private hash routes to small maps,
// which always compare the full encoded key. Snapshots share the root.
type stagedKeys struct {
	root  *stagedNode
	seed  maphash.Seed
	owner *atomic.Bool // frozen when either side can see the same root
}

type stagedNode struct {
	owner    *atomic.Bool
	entries  map[string]int64
	children *[16]*stagedNode
}

const stagedBucketSize = 64

func (m *stagedKeys) isEmpty() bool { return m.root == nil }

func (m *stagedKeys) clone() stagedKeys {
	if m.owner != nil {
		m.owner.Store(true)
	}
	return stagedKeys{root: m.root, seed: m.seed}
}

// Every mutation of a shared directory copies only the affected path.
// A miss on deletion does not need a private copy, even of the bucket.
func (m *stagedKeys) update(key []byte, stored int64, remove bool) int64 {
	if m.root == nil && remove {
		return 0
	}
	if m.owner == nil || m.owner.Load() {
		m.owner = new(atomic.Bool)
	}
	if m.root == nil {
		m.seed = maphash.MakeSeed()
	}
	var hash uint64
	if m.root != nil && m.root.children != nil {
		hash = maphash.Bytes(m.seed, key)
	}
	var old int64
	m.root, old = m.edit(m.root, key, hash, 0, stored, remove)
	return old
}

func (m *stagedKeys) edit(n *stagedNode, key []byte, hash uint64, shift uint, stored int64, remove bool) (*stagedNode, int64) {
	if n == nil {
		if remove {
			return nil, 0
		}
		n = &stagedNode{owner: m.owner, entries: make(map[string]int64)}
	}
	if n.children != nil {
		slot := (hash >> shift) & 15
		child := n.children[slot]
		next, old := m.edit(child, key, hash, shift+4, stored, remove)
		if next == child {
			return n, old
		}
		if n.owner != m.owner {
			children := *n.children
			n = &stagedNode{owner: m.owner, children: &children}
		}
		n.children[slot] = next
		if next == nil {
			for _, other := range n.children {
				if other != nil {
					return n, old
				}
			}
			return nil, old
		}
		return n, old
	}
	old, ok := n.entries[string(key)]
	if remove {
		if !ok {
			return n, 0
		}
		if len(n.entries) == 1 {
			return nil, old
		}
	} else if ok && old == stored {
		return n, old
	}
	if n.owner != m.owner {
		n = &stagedNode{owner: m.owner, entries: maps.Clone(n.entries)}
	}
	if remove {
		delete(n.entries, string(key))
	} else {
		// Own the key, including when the caller borrows a slice of a page.
		n.entries[string(key)] = stored
		if len(n.entries) > stagedBucketSize && shift < 64 {
			// At full hash depth native maps still resolve collisions by key.
			children := new([16]*stagedNode)
			for k, v := range n.entries {
				i := (maphash.String(m.seed, k) >> shift) & 15
				if children[i] == nil {
					children[i] = &stagedNode{owner: m.owner, entries: make(map[string]int64)}
				}
				children[i].entries[k] = v
			}
			n.entries = nil
			n.children = children
		}
	}
	return n, old
}
