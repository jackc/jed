package jed

import "bytes"

// A probe belongs to one bound edge on one snapshot. The half-open
// fences borrow immutable interior separators, never the seek buffer.
// The same fences prove both a point miss and a complete interval.
type probeLeaf struct {
	leaf   *pnode
	lo, hi []byte
	pages  int
}

// Return the logical descent length even on a hit in the previous
// leaf. A zero length asks the range caller to use the ordinary walk.
// Only the final child can be on disk.
func (p *probeLeaf) locate(tree *pMap, src leafSource, b keyBound) (int, error) {
	if p.leaf != nil && (p.lo == nil || b.lo != nil && bytes.Compare(b.lo, p.lo) >= 0) &&
		(p.hi == nil || b.hi != nil && (bytes.Compare(b.hi, p.hi) < 0 || !b.hiInc && bytes.Equal(b.hi, p.hi))) {
		return p.pages, nil
	}
	n := tree.root
	if n == nil {
		return 0, nil
	}
	pages := 1
	var low, high []byte
	for !n.isLeaf() {
		first, last := b.childWindow(n)
		if first != last {
			return 0, nil
		}
		if first > 0 {
			low = n.keys[first-1]
		}
		if first < len(n.keys) {
			high = n.keys[first]
		}
		pages++
		child, err := resolveChild(n.children[first], src)
		if err != nil {
			return pages, err
		}
		n = child
	}
	*p = probeLeaf{leaf: n, lo: low, hi: high, pages: pages}
	return pages, nil
}

// Equality probes often repeat, or start exactly where their
// predecessor ended. Keep only a bounded copy of a short prefix and
// its slot limits. The same key has the same prefix successor.
type probeWindow struct {
	probeLeaf
	key                 [32]byte
	length, first, last int
}

// Point and range windows belong to different bound readers. Keep a
// previous point miss as well as a hit. Only navigation is reused.
func (p *probeWindow) point(tree *pMap, src leafSource, key []byte) (*pnode, int, int, error) {
	if p.length != 0 && bytes.Equal(p.key[:p.length], key) {
		return p.leaf, p.first, p.pages, nil
	}
	pages, err := p.locate(tree, src, pointBound(key))
	if pages == 0 || err != nil {
		return nil, -1, pages, err
	}
	i, ok := p.leaf.search(key)
	if !ok {
		i = -1
	}
	p.length = 0
	if len(key) <= len(p.key) {
		p.length = copy(p.key[:], key)
		p.first = i
	}
	return p.leaf, i, pages, nil
}

func (p *probeWindow) entries(b keyBound, equality bool) (int, int) {
	if !equality || len(b.lo) == 0 || len(b.lo) > len(p.key) {
		p.length = 0
		return b.entryWindow(p.leaf)
	}
	if p.length != 0 && bytes.Equal(p.key[:p.length], b.lo) {
		return p.first, p.last
	}
	n := p.leaf
	i := p.last
	// Prove that i is the first slot >= the new lower bound, including
	// the insertion position of a missing key.
	if p.length == 0 || i > 0 && n.compareKeyAt(i-1, b.lo) >= 0 || i < n.keyLen() && n.compareKeyAt(i, b.lo) < 0 {
		i, _ = n.search(b.lo)
	}
	p.first, p.last = i, b.endSlot(n, i)
	p.length = copy(p.key[:], b.lo)
	return p.first, p.last
}
