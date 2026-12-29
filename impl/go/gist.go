package jed

// GiST access method — the operation-deterministic R-tree (spec/design/gist.md).
//
// A GiST index covers ONE OR MORE columns (gist.md §4/§7), each with its own opclass. The opclasses
// this feature ships: range_ops (GX1) over a range column accelerating && and @>, and the scalar `=`
// opclass (GX2, the in-core btree_gist equivalent) over a fixed-width keyable scalar column
// accelerating =. A range_ops component bound is the row's exact range (leaf) / covering union
// (interior) via encodeRangeBody; a scalar `=` component bound is [min,max] over the ORDER-PRESERVING
// KEY ENCODING (gist.md §6) — the executor encodes a value to its key bytes and the tree only ever
// COMPARES those bytes (no decode, no per-type comparator, no collation; the fixed-width set).
//
// A MULTI-COLUMN index (GX3, the backing structure of an EXCLUDE constraint, gist.md §7) carries one
// component bound per column — its tree bound is the TUPLE of per-column bounds, compared
// lexicographically, unioned componentwise, and descended/rechecked by the conjunction (descend iff
// EVERY column's component is consistent). A single-column index is the one-component case, and its
// on-disk bytes are unchanged by this generalization (a one-element tuple encodes to exactly the
// single component's bytes — the GX1/GX2 goldens hold).
//
// This file is the self-contained core — the in-memory R-tree (build / penalty / median split), the
// on-disk node codec (the §4.1 byte layout, page types 5/6), and the consistent-descent search.
//
// Bulk builds break ties by subtree-minimum storage key. Subsequent edits
// preserve equal-bound sibling order to avoid reading clean subtrees just
// to break ties. Both rules are deterministic (gist.md §3).

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
)

// A node holds as many entries as fit gistNodeCap (gist.md §4.1), the payload of an encrypted page with
// every child pointer counted at its encrypted width. A plaintext tree therefore has the shape of its
// encrypted copy, and a rekey can rewrite it node for node.
const gistChildPtr = 4 + cryptoTagLen

func (c pageCap) gistNodeCap() int {
	if c.encrypted() {
		return c.c
	}
	return c.c - cryptoReserve
}

// gistMaxCover is the longest covering bound an interior entry may hold: two entries fit any node, so
// every level of a tree is smaller than the one below it.
func gistMaxCover(nodeCap int) int { return nodeCap/2 - 2 - gistChildPtr }

// GiST page types (gist.md §4.1, format.md *Page header*).
const (
	pageGistLeaf     byte = 5
	pageGistInterior byte = 6
)

// gistStrategy is the query operator a GiST opclass serves. range_ops accelerates Overlaps (&&) and
// Contains (@>); the scalar `=` opclass accelerates Equal (=). A multi-column probe (an EXCLUDE
// conjunction) supplies one strategy per column.
type gistStrategy int

const (
	gistOverlaps gistStrategy = iota
	gistContains
	gistEqual
	// gistHost is a host opclass's operator (host-types.md §7): the query carries the symbol, and
	// descent and the leaf both ask the opclass's Consistent; the scan's residual filter rechecks.
	gistHost
)

// gistOpclass is one column's operator class — the only type-specific part (gist.md §2).
// scalar=false is range_ops over a range column whose element ColType is elem; scalar=true is the `=`
// opclass over a fixed-width keyable scalar (whose bound is opaque key bytes the executor produces —
// elem unused). A multi-column index threads one per column.
type gistOpclass struct {
	scalar bool
	elem   colType        // range_ops only
	host   *hostGistEntry // a host type's opclass (host-types.md §7); scalar is false
}

// gistOpclass selects the key's host class, range_ops or the scalar equality class.
func (k indexKey) gistOpclass(ty dataType) gistOpclass {
	if ty.hostPath() && !ty.Host.gistScalar() {
		// An unavailable host type keeps its bound codec (u16 len ‖ bytes) through a placeholder
		// opclass with no routines (host-types.md §9).
		g := ty.Host.entry.gistNamed(k.GistName)
		if g == nil {
			g = missingHostGist
		}
		return gistOpclass{host: g}
	}
	if rt, ok := ty.RangeElement(); ok {
		elem, _ := rangeElemOfType(rt)
		return gistOpclass{scalar: false, elem: *elem.col()}
	}
	return gistOpclass{scalar: true}
}

// gistOps resolves the bound codecs in key order, including repeated columns.
func (d *indexDef) gistOps(columns []catColumn) []gistOpclass {
	if d.Kind != indexGist {
		return nil
	}
	current := opclassDepsCurrent(columns, d)
	ops := make([]gistOpclass, len(d.Keys))
	for i, k := range d.Keys {
		ops[i] = k.gistOpclass(k.gistType(columns))
		// A stale class still uses host framing. Keep the stored bounds opaque.
		if !current && ops[i].host != nil {
			ops[i].host = missingHostGist
		}
	}
	return ops
}

// gistBound is one column's bounding key: a range value (range_ops — rng non-nil) or a [min,max] pair
// over the order-preserving key encoding (scalar `=` — smin/smax, rng nil). A leaf's scalar component
// is the degenerate [v,v]. The kind is dispatched on rng != nil. A tree bound is a []gistBound — one
// component per indexed column (length 1 for the GX1/GX2 single-column indexes).
type gistBound struct {
	rng        *RangeVal // range_ops
	smin, smax []byte    // scalar `=`: order-preserving key bytes
	// A host opclass bound (host-types.md §7.1): the opaque bytes its LeafKey/Union produce.
	host *hostGistEntry
	hb   []byte
}

// gistQuery is one column's search operand: a range constant (rng) for &&/@>, or a scalar equality
// constant's order-preserving KEY bytes (skey) for =. A multi-column probe supplies one per column.
type gistQuery struct {
	rng  *RangeVal
	skey []byte
	// any marks an unconstrained column: every component is consistent and every leaf matches. A
	// multi-column read bound uses it for a `col @> 'empty'` component (gist.md §5.2).
	any bool
	// A host opclass query (strategy gistHost): `col hostSym hostQ`.
	hostSym  string
	hostQ    Value
	hostTest func([]byte) bool // prepared scalar predicate bound
}

// encodeComp serializes one component bound to its self-delimiting bytes (no outer length prefix —
// the node codec adds the bound_len framing over the whole tuple).
func (op gistOpclass) encodeComp(b gistBound) []byte {
	if op.host != nil {
		// A host bound: u16 len ‖ bytes (host-types.md §7.1).
		return append(appendU16(nil, uint16(len(b.hb))), b.hb...)
	}
	if !op.scalar {
		return encodeRangeBody(op.elem, b.rng)
	}
	// [min, max], each a length-prefixed key blob — self-delimiting and width-agnostic.
	out := appendU16(nil, uint16(len(b.smin)))
	out = append(out, b.smin...)
	out = appendU16(out, uint16(len(b.smax)))
	out = append(out, b.smax...)
	return out
}

// compSize is len(encodeComp(b)).
func (op gistOpclass) compSize(b gistBound) int {
	if op.host != nil {
		return 2 + len(b.hb)
	}
	if !op.scalar {
		if b.rng.Empty {
			return 1
		}
		return 1 + gistEndSize(op.elem, b.rng.Lower) + gistEndSize(op.elem, b.rng.Upper)
	}
	return 4 + len(b.smin) + len(b.smax)
}

// readComp reads one self-delimiting component bound starting at *pos, advancing it past the bound.
func (op gistOpclass) readComp(buf []byte, pos *int) (gistBound, error) {
	if op.host != nil {
		n, err := gistReadU16(buf, pos)
		if err != nil {
			return gistBound{}, err
		}
		hb, err := gistTakeBytes(buf, pos, n)
		if err != nil {
			return gistBound{}, err
		}
		return gistBound{host: op.host, hb: hb}, nil
	}
	if !op.scalar {
		v, err := readRangeBody(op.elem, buf, pos, decodeConstruct)
		if err != nil {
			return gistBound{}, err
		}
		if v.kind != ValRange {
			return gistBound{}, newError(DataCorrupted, "gist: bound is not a range")
		}
		return gistBound{rng: v.rangeVal()}, nil
	}
	mlen, err := gistReadU16(buf, pos)
	if err != nil {
		return gistBound{}, err
	}
	min, err := gistTakeBytes(buf, pos, mlen)
	if err != nil {
		return gistBound{}, err
	}
	xlen, err := gistReadU16(buf, pos)
	if err != nil {
		return gistBound{}, err
	}
	max, err := gistTakeBytes(buf, pos, xlen)
	if err != nil {
		return gistBound{}, err
	}
	return gistBound{smin: min, smax: max}, nil
}

// encodeBoundTuple serializes a whole tuple bound (one component per opclass) — the components
// concatenated in column order. For a single-column index this is exactly the one component's bytes.
func encodeBoundTuple(ops []gistOpclass, bound []gistBound) []byte {
	var out []byte
	for i := range ops {
		out = append(out, ops[i].encodeComp(bound[i])...)
	}
	return out
}

// readBoundTuple reads a whole tuple bound (one component per opclass) starting at *pos into bound.
func readBoundTuple(ops []gistOpclass, buf []byte, pos *int, bound []gistBound) error {
	for i := range ops {
		b, err := ops[i].readComp(buf, pos)
		if err != nil {
			return err
		}
		bound[i] = b
	}
	return nil
}

// gistCompTotalCmp is the canonical total order over one component bound (gist.md §3): rangeTotalCmp
// for ranges; the [min,max] key bytes lexicographically for scalars. Dispatches on rng != nil.
func gistCompTotalCmp(a, b gistBound) int {
	if a.host != nil {
		return bytes.Compare(a.hb, b.hb)
	}
	if a.rng != nil {
		return rangeTotalCmp(a.rng, b.rng)
	}
	if c := bytes.Compare(a.smin, b.smin); c != 0 {
		return c
	}
	return bytes.Compare(a.smax, b.smax)
}

// gistTupleCmp is the canonical total order over a tuple bound: lexicographic over its components.
func gistTupleCmp(a, b []gistBound) int {
	for i := range a {
		if c := gistCompTotalCmp(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}

// gistCover accumulates the covering union of component bounds without allocating per bound: the
// convex hull for ranges, [min(min), max(max)] over the key bytes for scalars, the class's union for a
// host type.
type gistCover struct {
	gistBound
	hull RangeVal // the union when rng is set
}

func (c *gistCover) start(b gistBound) {
	c.gistBound = b
	if b.rng != nil {
		c.hull = *b.rng
	}
}

func (c *gistCover) add(b gistBound) {
	switch {
	case c.host != nil:
		c.hb = c.host.union(c.hb, b.hb)
	case c.rng != nil:
		switch r := b.rng; {
		case r.Empty:
		case c.hull.Empty:
			c.hull = *r
		default:
			if cmpBound(r.Lower, r.LowerInc, c.hull.Lower, c.hull.LowerInc, true) < 0 {
				c.hull.Lower, c.hull.LowerInc = r.Lower, r.LowerInc
			}
			if cmpBound(r.Upper, r.UpperInc, c.hull.Upper, c.hull.UpperInc, false) > 0 {
				c.hull.Upper, c.hull.UpperInc = r.Upper, r.UpperInc
			}
		}
	default:
		if bytes.Compare(b.smin, c.smin) < 0 {
			c.smin = b.smin
		}
		if bytes.Compare(b.smax, c.smax) > 0 {
			c.smax = b.smax
		}
	}
}

func (c *gistCover) bound() gistBound {
	if c.rng == nil {
		return c.gistBound
	}
	r := c.hull
	return gistBound{rng: &r}
}

type gistLeafEntry struct {
	bound []gistBound
	skey  []byte
}

type gistChildEntry struct {
	bound []gistBound
	node  *gistNode
}

// gistNode is a leaf of row entries or an interior of child entries (each carrying its subtree's
// covering union as its bound). Unlike the ordered B-tree, an interior holds ONE bound per child.
type gistNode struct {
	disk     *gistDiskNode // clean subtree, decoded on descent
	origin   *gistDiskNode // previous page of a path-copied node, for reuse on commit
	leaf     bool
	entries  []gistLeafEntry  // when leaf
	children []gistChildEntry // when interior
}

// gistTree is an operation-deterministic GiST R-tree over one or more columns.
type gistTree struct {
	root *gistNode
	len  int // -1 for a nonempty disk tree whose count is unknown
	ops  []gistOpclass
}

func newGistTree() *gistTree { return &gistTree{root: &gistNode{leaf: true}, len: 0} }

func (t *gistTree) isEmpty() bool { return t.len == 0 }

// search is the consistent-descent search: every storage key whose row satisfies the per-column
// query under the matching per-column strategy (a conjunction — descend iff EVERY component is
// consistent; recheck the exact operators at the leaf). query and strats are one entry per indexed
// column. Returns the storage keys, the nodes visited (the page_read charge) and the entry bounds
// tested in them (the gist_descent charge, gist.md §9).
func (t *gistTree) search(query []gistQuery, strats []gistStrategy, meter *costMeter) (out [][]byte, nodes, tested int, err error) {
	probe := newGistProbe(meter)
	defer probe.charge.releaseAll()
	err = gistSearchNode(t.root, query, strats, &out, &nodes, &tested, &probe)
	return
}

// gistCandidate is a child's cover merged with a new entry, one column of it.
type gistCandidate struct {
	covers bool // the cover holds the entry already
	merged gistCover
}

// cmp orders one column of two candidates, the better child first (gist.md §3): a cover that needs no
// growth, then the tighter merged cover. Tighter is the greater lower end, then the lesser upper end;
// for a host class, the greater union bytes.
func (a *gistCandidate) cmp(b *gistCandidate) int {
	if a.covers != b.covers {
		if a.covers {
			return -1
		}
		return 1
	}
	x, y := &a.merged, &b.merged
	switch {
	case x.host != nil:
		return bytes.Compare(y.hb, x.hb)
	case x.rng != nil:
		if x.hull.Empty || y.hull.Empty {
			return rangeTotalCmp(&x.hull, &y.hull)
		}
		if c := cmpBound(y.hull.Lower, y.hull.LowerInc, x.hull.Lower, x.hull.LowerInc, true); c != 0 {
			return c
		}
		return cmpBound(x.hull.Upper, x.hull.UpperInc, y.hull.Upper, y.hull.UpperInc, false)
	}
	if c := bytes.Compare(y.smin, x.smin); c != 0 {
		return c
	}
	return bytes.Compare(x.smax, y.smax)
}

func (c *gistCandidate) set(cover, entry gistBound) {
	c.merged.start(cover)
	c.merged.add(entry)
	switch {
	case cover.host != nil:
		c.covers = bytes.Equal(c.merged.hb, cover.hb)
	case cover.rng != nil:
		c.covers = rangeContains(cover.rng, entry.rng)
	default:
		c.covers = bytes.Compare(cover.smin, entry.smin) <= 0 && bytes.Compare(entry.smax, cover.smax) <= 0
	}
}

// gistChooseChild picks the child to descend on insert, comparing the candidates column by column.
// Ties take the higher slot, where a split puts its new sibling: a run of equal bounds then grows at
// its end.
func gistChooseChild(children []gistChildEntry, bound []gistBound) int {
	best := 0
	cands := make([]gistCandidate, 2*len(bound))
	top, next := cands[:len(bound)], cands[len(bound):]
	for i := range children {
		c := 0
		for k := range bound {
			next[k].set(children[i].bound[k], bound[k])
			if c == 0 && i > 0 {
				c = next[k].cmp(&top[k])
			}
		}
		if c <= 0 {
			best = i
			top, next = next, top
		}
	}
	return best
}

// size is the bytes an entry takes in its page, a child pointer at its encrypted width.
func (e *gistLeafEntry) size(ops []gistOpclass) int {
	return 4 + gistTupleSize(ops, e.bound) + len(e.skey)
}

func (e *gistChildEntry) size(ops []gistOpclass) int {
	return 2 + gistTupleSize(ops, e.bound) + gistChildPtr
}

func gistTupleSize(ops []gistOpclass, bound []gistBound) int {
	n := 0
	for i := range ops {
		n += ops[i].compSize(bound[i])
	}
	return n
}

func (n *gistNode) sizes(ops []gistOpclass) (sizes []int, total int) {
	sizes = make([]int, 0, len(n.entries)+len(n.children))
	for i := range n.entries {
		sizes = append(sizes, n.entries[i].size(ops))
	}
	for i := range n.children {
		sizes = append(sizes, n.children[i].size(ops))
	}
	for _, s := range sizes {
		total += s
	}
	return sizes, total
}

// slice is the node of entries [from, to).
func (n *gistNode) slice(from, to int) *gistNode {
	if n.leaf {
		return &gistNode{leaf: true, entries: slices.Clone(n.entries[from:to])}
	}
	return &gistNode{children: slices.Clone(n.children[from:to])}
}

// split divides an overfull node into nodes that fit, in slot order; the first keeps this node's origin
// (gist.md §4.1, the split point of format.md's "Fan-out"). lastEdit marks a new last entry on the tree's
// right edge: the left node then stays full. Otherwise the halves are even.
func (n *gistNode) split(ops []gistOpclass, nodeCap int, lastEdit bool) []*gistNode {
	sizes, right := n.sizes(ops)
	if right <= nodeCap {
		return []*gistNode{n}
	}
	var out []*gistNode
	at := 0
	// A lone entry stays: only a damaged file holds one over nodeCap.
	for right > nodeCap && at < len(sizes)-1 {
		// m entries go left: at least one, and as many as leave the rest one.
		total, left, m := right, 0, 0
		for at+m < len(sizes)-1 {
			next := left + sizes[at+m]
			if m > 0 && (next > nodeCap || (!lastEdit && 2*left >= total && total-left <= nodeCap)) {
				break
			}
			left = next
			m++
		}
		out = append(out, n.slice(at, at+m))
		at += m
		right -= left
	}
	out = append(out, n.slice(at, len(sizes)))
	out[0].origin = n.origin
	return out
}

// gistNodeUnion is the covering union of a node's entries, folded in slot order.
// The node must be non-empty (the empty tree's root leaf is never unioned).
func gistNodeUnion(node *gistNode) []gistBound {
	at := func(i int) []gistBound {
		if node.leaf {
			return node.entries[i].bound
		}
		return node.children[i].bound
	}
	first := at(0)
	covers := make([]gistCover, len(first))
	for k, b := range first {
		covers[k].start(b)
	}
	for i := 1; i < len(node.entries)+len(node.children); i++ {
		for k, b := range at(i) {
			covers[k].add(b)
		}
	}
	out := make([]gistBound, len(first))
	for k := range covers {
		out[k] = covers[k].bound()
	}
	return out
}

func gistLeafCmp(a, b gistLeafEntry) int {
	if c := gistTupleCmp(a.bound, b.bound); c != 0 {
		return c
	}
	return bytes.Compare(a.skey, b.skey)
}

// gistSortChildren orders slots by bound, equal bounds keeping their order.
func gistSortChildren(children []gistChildEntry) {
	slices.SortStableFunc(children, func(a, b gistChildEntry) int { return gistTupleCmp(a.bound, b.bound) })
}

// gistChildren gives nodes their covers, refusing one so long that a node could not hold two of them.
func gistChildren(ops []gistOpclass, nodeCap int, nodes []*gistNode) ([]gistChildEntry, error) {
	out := make([]gistChildEntry, len(nodes))
	for i, n := range nodes {
		out[i] = gistChildEntry{bound: gistNodeUnion(n), node: n}
		if size := gistTupleSize(ops, out[i].bound); size > gistMaxCover(nodeCap) {
			return nil, gistRowSizeErr(size, gistMaxCover(nodeCap))
		}
	}
	return out, nil
}

func gistRowSizeErr(size, limit int) error {
	return newError(ProgramLimitExceeded, fmt.Sprintf("index row size %d exceeds maximum %d for index", size, limit))
}

// gistRoot puts interiors over the nodes of one level until a single root is left.
func gistRoot(ops []gistOpclass, nodeCap int, nodes []*gistNode, bulk bool) (*gistNode, error) {
	for len(nodes) > 1 {
		children, err := gistChildren(ops, nodeCap, nodes)
		if err != nil {
			return nil, err
		}
		gistSortChildren(children)
		nodes = (&gistNode{children: children}).split(ops, nodeCap, bulk)
	}
	return nodes[0], nil
}

// checkGistRow admits a row's bound only if no union with other admitted bounds can be too long for
// an interior entry, so an edit never fails on a cover: each column has an equal share of the longest
// cover, and a range counts its longer end twice. The leaf entry itself must fit a node.
func checkGistRow(ops []gistOpclass, bound []gistBound, skeyLen, nodeCap int) error {
	limit := gistMaxCover(nodeCap) / len(ops)
	for i := range ops {
		size := ops[i].compSize(bound[i])
		if r := bound[i].rng; r != nil && !r.Empty {
			size = 1 + 2*max(gistEndSize(ops[i].elem, r.Lower), gistEndSize(ops[i].elem, r.Upper))
		}
		if size > limit {
			return gistRowSizeErr(size, limit)
		}
	}
	if size := 4 + gistTupleSize(ops, bound) + skeyLen; size > nodeCap {
		return gistRowSizeErr(size, nodeCap)
	}
	return nil
}

func gistEndSize(elem colType, v *Value) int {
	if v == nil {
		return 0
	}
	if w, ok := fixedValueWidth(elem); ok {
		return w
	}
	return len(encodeRangeBody(elem, &RangeVal{Lower: v})) - 1
}

// gistDescendComp is the conservative interior descend predicate for one column (gist.md §5/§6). For
// && and @>, a matching row must overlap the query, and every row is contained in its subtree's
// union, so a non-overlapping union can hold no match. For =, a matching value must lie within the
// subtree's [min,max] key interval.
func gistDescendComp(union gistBound, query gistQuery, strat gistStrategy) bool {
	if query.any {
		return true
	}
	switch strat {
	case gistOverlaps, gistContains:
		return rangeOverlaps(union.rng, query.rng)
	case gistEqual:
		return bytes.Compare(union.smin, query.skey) <= 0 && bytes.Compare(query.skey, union.smax) <= 0
	case gistHost:
		// An opaque interior written without a registered Union has no
		// covering bound. Descend and recheck each leaf.
		return len(union.hb) == 0 || query.matchesHost(union)
	}
	return false
}

func (q gistQuery) matchesHost(bound gistBound) bool {
	if q.hostTest != nil {
		return q.hostTest(bound.hb)
	}
	// A predicate-only or ordering-only class can omit the operator callback.
	return bound.host.consistent == nil || bound.host.consistent(bound.hb, q.hostSym, q.hostQ)
}

// gistDescend descends into a child iff EVERY column's component is consistent with its query (a
// conjunction — the exclusion-probe and single-column descent are the one- and many-column cases).
func gistDescend(union []gistBound, query []gistQuery, strats []gistStrategy) bool {
	for i := range union {
		if !gistDescendComp(union[i], query[i], strats[i]) {
			return false
		}
	}
	return true
}

// gistLeafMatchComp is the exact operator for one column, applied at the leaf. A leaf's scalar
// component is the degenerate [v,v], so equality is min == query key.
func gistLeafMatchComp(bound gistBound, query gistQuery, strat gistStrategy) bool {
	if query.any {
		return true
	}
	switch strat {
	case gistOverlaps:
		return rangeOverlaps(bound.rng, query.rng)
	case gistContains:
		return rangeContains(bound.rng, query.rng)
	case gistEqual:
		return bytes.Equal(bound.smin, query.skey)
	case gistHost:
		// A leaf bound may be lossy: Consistent admits, the scan's residual filter rechecks.
		return query.matchesHost(bound)
	}
	return false
}

// gistLeafMatches: a leaf row matches iff EVERY column's exact operator is TRUE (the full
// conjunction). For a single-column index this is the lone operator; for an EXCLUDE probe it is the
// whole (expr_i op_i) conjunction, so a leaf hit IS a conflicting row (gist.md §7).
func gistLeafMatches(bound []gistBound, query []gistQuery, strats []gistStrategy) bool {
	for i := range bound {
		if !gistLeafMatchComp(bound[i], query[i], strats[i]) {
			return false
		}
	}
	return true
}

func gistSearchNode(ref *gistNode, query []gistQuery, strats []gistStrategy, out *[][]byte, nodes, tested *int, probe *gistProbe) error {
	node, err := probe.load(ref)
	if err != nil {
		return err
	}
	*nodes++
	*tested += len(node.entries) + len(node.children)
	if node.leaf {
		for i := range node.entries {
			if gistLeafMatches(node.entries[i].bound, query, strats) {
				*out = append(*out, node.entries[i].skey)
			}
		}
		return nil
	}
	for i := range node.children {
		if gistDescend(node.children[i].bound, query, strats) {
			if err := gistSearchNode(node.children[i].node, query, strats, out, nodes, tested, probe); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- on-disk node codec (gist.md §4.1) -------------------------------------------------------

// gistPage is one serialized GiST node page: its page number, type (leaf 5 / interior 6), the entry
// count (the page header's item_count), and the payload bytes after the 16-byte header. Page
// allocation is post-order (children before parent, the root last) so page numbers are a
// deterministic function of the tree.
type gistPage struct {
	pageNo    uint32
	pageType  byte
	itemCount uint32
	payload   []byte
}

// serializeGistTree serializes the whole tree to its node pages in canonical post-order (children
// before parent, the root last), handing each page to emit as soon as it is encoded, so a caller that
// writes pages out (host compaction's image stream) never holds the index's pages at once. alloc
// hands out the next page number. Returns the root page, or emit's first error.
func serializeGistTree(t *gistTree, ops []gistOpclass, alloc func() uint32, emit func(gistPage) error) (uint32, error) {
	w := gistPageWriter{ops: ops, alloc: alloc, emit: func(p gistPage) (pageTag, error) { return noTag, emit(p) }}
	root, err := w.serialize(t.root)
	return root.page, err
}

// An encrypted interior entry carries the tag returned for the child, whether
// it was freshly sealed or retained (spec/fileformat/encrypted.md §2).
type gistPageWriter struct {
	ops    []gistOpclass
	tagLen int
	alloc  func() uint32
	emit   func(gistPage) (pageTag, error)
	seen   map[uint32]bool // full-image copy of a disk tree
	paging *sharedPaging   // destination pager of an incremental commit
	kept   map[uint32]bool
}

func (w *gistPageWriter) serialize(ref *gistNode) (pageRef, error) {
	if d := ref.disk; d != nil {
		// An unchanged subtree shares its authenticated root directly.
		// Full copies and rekeys instead remap every reference and tag.
		if d.source.paging == w.paging {
			if w.kept[d.ref.page] {
				return pageRef{}, newError(DataCorrupted, "GiST page retained twice")
			}
			w.kept[d.ref.page] = true
			return d.ref, nil
		}
		if w.seen == nil {
			w.seen = make(map[uint32]bool)
		}
	}
	node, err := ref.loadOnce(w.seen)
	if err != nil {
		return pageRef{}, err
	}
	var payload []byte
	var candidate pageRef
	if d := node.origin; d != nil && d.source.paging == w.paging {
		candidate = d.ref
	}
	if node.leaf {
		for i := range node.entries {
			b := encodeBoundTuple(w.ops, node.entries[i].bound)
			payload = appendU16(payload, uint16(len(b)))
			payload = append(payload, b...)
			payload = appendU16(payload, uint16(len(node.entries[i].skey)))
			payload = append(payload, node.entries[i].skey...)
		}
		return w.write(candidate, gistPage{pageType: pageGistLeaf, itemCount: uint32(len(node.entries)), payload: payload})
	}
	// Decide each child first, in canonical entry order. The resulting
	// references, including their tags, take part in the parent's comparison.
	for _, c := range node.children {
		child, err := w.serialize(c.node)
		if err != nil {
			return pageRef{}, err
		}
		b := encodeBoundTuple(w.ops, c.bound)
		payload = appendU16(payload, uint16(len(b)))
		payload = append(payload, b...)
		payload = appendU32(payload, child.page)
		payload = append(payload, child.tag[:w.tagLen]...)
	}
	return w.write(candidate, gistPage{pageType: pageGistInterior, itemCount: uint32(len(node.children)), payload: payload})
}

func (w *gistPageWriter) write(candidate pageRef, p gistPage) (pageRef, error) {
	if candidate.page != 0 {
		if w.kept[candidate.page] {
			return pageRef{}, newError(DataCorrupted, "GiST page retained twice")
		}
		block, err := w.paging.readBody(candidate)
		if err != nil {
			return pageRef{}, err
		}
		old, err := parsePage(block)
		if err != nil {
			return pageRef{}, err
		}
		// Each of the itemCount entries is self-delimiting. Any remaining
		// bytes in the old payload are unused page padding.
		if old.pageType == p.pageType && old.itemCount == p.itemCount && bytes.HasPrefix(old.payload, p.payload) {
			w.kept[candidate.page] = true
			return candidate, nil
		}
	}
	p.pageNo = w.alloc()
	tag, err := w.emit(p)
	return pageRef{page: p.pageNo, tag: tag}, err
}

// ---- the leaf-key codec + canonical-order build (the executor/serializer API) -----------------

// gistLeafKey builds a row's leaf-store key from its tuple bound (the GIN term ‖ skey pattern): each
// component's self-delimiting bytes in column order, then the storage key. For a single-column index
// the bytes equal the one component's encoding (the GX1/GX2 leaf-store form is unchanged).
func gistLeafKey(ops []gistOpclass, bound []gistBound, skey []byte) []byte {
	return append(encodeBoundTuple(ops, bound), skey...)
}

// rangeGistLeafKey builds a single-column range_ops leaf-store key (the GX1 convenience).
func rangeGistLeafKey(elem rangeElem, rv *RangeVal, skey []byte) []byte {
	ops := []gistOpclass{{scalar: false, elem: *elem.col()}}
	return gistLeafKey(ops, []gistBound{{rng: rv}}, skey)
}

// scalarGistLeafKey builds a single-column scalar `=` leaf-store key (the GX2 convenience): the
// value's order-preserving KEY bytes as the degenerate [v,v] bound, then its storage key. valueKey is
// encodeKeyValue of the row's scalar value — the executor computes it (gist.go never encodes a value).
func scalarGistLeafKey(valueKey, skey []byte) []byte {
	return gistLeafKey([]gistOpclass{{scalar: true}}, []gistBound{{smin: valueKey, smax: valueKey}}, skey)
}

// decodeGistLeafKey splits a leaf-store key back into (tuple bound, storage key) — the inverse of
// gistLeafKey (each component is self-delimiting, so the remainder is the storage key).
func decodeGistLeafKey(ops []gistOpclass, key []byte) ([]gistBound, []byte, error) {
	pos := 0
	b := make([]gistBound, len(ops))
	if err := readBoundTuple(ops, key, &pos, b); err != nil {
		return nil, nil, err
	}
	return b, append([]byte(nil), key[pos:]...), nil
}

// buildGistFromStore is the canonical initial build for a fresh or empty
// index (gist.md §3). Later statements edit the resulting tree directly.
func buildGistFromStore(ops []gistOpclass, store *tableStore) (*gistTree, error) {
	var entries []gistLeafEntry
	if store != nil {
		// Retain only the decoded canonical-sort input. Whole-store row and raw key
		// arrays would duplicate the material already held by the leaf store.
		if err := store.ScanRange(unboundedBound(), func(k []byte, _ storedRow) (bool, error) {
			bound, skey, err := decodeGistLeafKey(ops, k)
			if err == nil {
				err = checkGistRow(ops, bound, len(skey), store.cap.gistNodeCap())
			}
			if err != nil {
				return false, err
			}
			entries = append(entries, gistLeafEntry{bound: bound, skey: skey})
			return true, nil
		}); err != nil {
			return nil, err
		}
	}
	t := newGistTree()
	t.ops = ops
	if len(entries) == 0 {
		return t, nil
	}
	slices.SortStableFunc(entries, gistLeafCmp)
	for i := 1; i < len(entries); i++ {
		if gistLeafCmp(entries[i-1], entries[i]) == 0 {
			return nil, newError(DataCorrupted, "duplicate GiST leaf key")
		}
	}
	// Pack each level full, from the leaves up.
	nodeCap := store.cap.gistNodeCap()
	root, err := gistRoot(ops, nodeCap, (&gistNode{leaf: true, entries: entries}).split(ops, nodeCap, true), true)
	if err != nil {
		return nil, err
	}
	t.root, t.len = root, len(entries)
	return t, nil
}

func gistReadU16(buf []byte, pos *int) (int, error) {
	if *pos+2 > len(buf) {
		return 0, newError(DataCorrupted, "gist: truncated u16")
	}
	v := int(binary.BigEndian.Uint16(buf[*pos:]))
	*pos += 2
	return v, nil
}

func gistTakeBytes(buf []byte, pos *int, n int) ([]byte, error) {
	if *pos+n > len(buf) {
		return nil, newError(DataCorrupted, "gist: truncated bytes")
	}
	v := append([]byte(nil), buf[*pos:*pos+n]...)
	*pos += n
	return v, nil
}
