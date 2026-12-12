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
// Determinism (gist.md §3): every operation is a pure function of its inputs, so the identical
// mutation sequence every core replays builds the byte-identical tree. Within a node, entries are
// ordered canonically (gistTupleCmp, ties by storage key / subtree-min key), so a node's bytes are a
// pure function of its entry set; pages are assigned in a canonical post-order walk. This is the
// lockstep port of impl/rust/src/gist.rs (CLAUDE.md §2) — byte-identical by construction.

import (
	"bytes"
	"encoding/binary"
	"sort"
)

// gistFanout is the maximum entries per GiST node (gist.md §4.1); the (N+1)-th triggers a median
// picksplit. A pinned cross-core constant.
const gistFanout = 4

// An empty tree has no root page. Bound counts before allocating or walking entries.
func checkGistItemCount(n uint32) error {
	if n == 0 || n > gistFanout {
		return newError(DataCorrupted, "invalid GiST node fanout")
	}
	return nil
}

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

// gistOpclassFor returns the opclass for a GiST index column of type ty (gist.md §5/§6): range_ops
// for a range column, the scalar `=` opclass otherwise (the gate guarantees a supported column type,
// so a non-range column here is a fixed-width keyable scalar).
func gistOpclassFor(ty dataType) gistOpclass {
	if ty.hostPath() && !ty.Host.gistScalar() {
		// An unavailable host type keeps its bound codec (u16 len ‖ bytes) through a placeholder
		// opclass with no routines (host-types.md §9).
		g := ty.Host.entry.gist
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

// gistOps resolves the bound codecs for a stored index. A stale opclass
// still uses host framing, but its replacement must never see stored bytes.
func (idx *indexDef) gistOps(columns []catColumn) []gistOpclass {
	current := opclassDepsCurrent(columns, idx)
	ops := make([]gistOpclass, len(idx.Keys))
	for i, key := range idx.Keys {
		ops[i] = gistOpclassFor(columns[key.Col].Type)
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
	hostSym string
	hostQ   Value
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

// readBoundTuple reads a whole tuple bound (one component per opclass) starting at *pos.
func readBoundTuple(ops []gistOpclass, buf []byte, pos *int) ([]gistBound, error) {
	bound := make([]gistBound, len(ops))
	for i := range ops {
		b, err := ops[i].readComp(buf, pos)
		if err != nil {
			return nil, err
		}
		bound[i] = b
	}
	return bound, nil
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

// gistCompUnion is the covering union of two component bounds — the convex-hull merge for ranges; the
// componentwise [min(min), max(max)] (byte-wise, the order-preserving key order) for scalars.
func gistCompUnion(a, b gistBound) gistBound {
	if a.host != nil {
		return gistBound{host: a.host, hb: a.host.union(a.hb, b.hb)}
	}
	if a.rng != nil {
		return gistBound{rng: mustUnion(a.rng, b.rng)}
	}
	min := a.smin
	if bytes.Compare(b.smin, min) < 0 {
		min = b.smin
	}
	max := a.smax
	if bytes.Compare(b.smax, max) > 0 {
		max = b.smax
	}
	return gistBound{smin: min, smax: max}
}

// gistTupleUnion is the componentwise covering union of two tuple bounds.
func gistTupleUnion(a, b []gistBound) []gistBound {
	out := make([]gistBound, len(a))
	for i := range a {
		out[i] = gistCompUnion(a[i], b[i])
	}
	return out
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
	disk     *gistDiskNode // an immutable on-disk node; entries are decoded on descent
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

// mustUnion is rangeUnion(a, b, strict=false) — the convex hull, which never errors.
func mustUnion(a, b *RangeVal) *RangeVal {
	u, err := rangeUnion(a, b, false)
	if err != nil {
		panic("range_merge is total")
	}
	return u
}

// insert one row's (tuple bound, storage key) into the tree under ops.
func (t *gistTree) insert(ops []gistOpclass, bound []gistBound, skey []byte) {
	if sib := gistInsertNode(t.root, ops, bound, skey); sib != nil {
		// The root split: grow a new interior root over the old root (left) + the sibling.
		left := t.root
		children := []gistChildEntry{{bound: gistNodeUnion(left), node: left}, *sib}
		gistSortChildren(children)
		t.root = &gistNode{leaf: false, children: children}
	}
	t.len++
}

// search is the consistent-descent search: every storage key whose row satisfies the per-column
// query under the matching per-column strategy (a conjunction — descend iff EVERY component is
// consistent; recheck the exact operators at the leaf). query and strats are one entry per indexed
// column. Returns (storage keys, nodesVisited, interiorVisited) — nodesVisited (interior + leaf) is
// the page_read charge, interiorVisited the gist_descent charge (gist.md §9).
func (t *gistTree) search(query []gistQuery, strats []gistStrategy, meter *costMeter) (out [][]byte, nodes, interior int, err error) {
	probe := newGistProbe(meter)
	defer probe.charge.releaseAll()
	err = gistSearchNode(t.root, query, strats, &out, &nodes, &interior, &probe)
	return
}

// gistChooseChild picks the child to descend on insert: the one whose union, merged with the new
// entry, has the lexicographically-smallest serialized bound bytes; ties keep the lower slot
// (penalty).
func gistChooseChild(children []gistChildEntry, ops []gistOpclass, bound []gistBound) int {
	best := 0
	var bestKey []byte
	for i := range children {
		key := encodeBoundTuple(ops, gistTupleUnion(children[i].bound, bound))
		if bestKey == nil || bytes.Compare(key, bestKey) < 0 {
			best = i
			bestKey = key
		}
	}
	return best
}

// gistInsertNode inserts into node, returning a new right-sibling child when the node split.
func gistInsertNode(node *gistNode, ops []gistOpclass, bound []gistBound, skey []byte) *gistChildEntry {
	if node.leaf {
		node.entries = append(node.entries, gistLeafEntry{bound: bound, skey: skey})
		gistSortLeaf(node.entries)
	} else {
		i := gistChooseChild(node.children, ops, bound)
		sib := gistInsertNode(node.children[i].node, ops, bound, skey)
		// The chosen child's union may have shrunk (after a split below) or grown; recompute it.
		node.children[i].bound = gistNodeUnion(node.children[i].node)
		if sib != nil {
			node.children = append(node.children, *sib)
		}
		gistSortChildren(node.children)
	}
	return gistSplitIfOverflow(node)
}

// gistSplitIfOverflow splits an over-fan-out node at the median (entries already in canonical order)
// and returns the new right sibling; otherwise nil.
func gistSplitIfOverflow(node *gistNode) *gistChildEntry {
	if node.leaf {
		if len(node.entries) <= gistFanout {
			return nil
		}
		mid := (len(node.entries) + 1) / 2 // ceil(n/2)
		right := &gistNode{leaf: true, entries: append([]gistLeafEntry(nil), node.entries[mid:]...)}
		node.entries = node.entries[:mid]
		return &gistChildEntry{bound: gistNodeUnion(right), node: right}
	}
	if len(node.children) <= gistFanout {
		return nil
	}
	mid := (len(node.children) + 1) / 2
	right := &gistNode{leaf: false, children: append([]gistChildEntry(nil), node.children[mid:]...)}
	node.children = node.children[:mid]
	return &gistChildEntry{bound: gistNodeUnion(right), node: right}
}

// gistNodeUnion is the covering union of a node's entries (the convex-hull merge — never errors).
// The node must be non-empty (the empty tree's root leaf is never unioned).
func gistNodeUnion(node *gistNode) []gistBound {
	if node.leaf {
		u := node.entries[0].bound
		for i := 1; i < len(node.entries); i++ {
			u = gistTupleUnion(u, node.entries[i].bound)
		}
		return u
	}
	u := node.children[0].bound
	for i := 1; i < len(node.children); i++ {
		u = gistTupleUnion(u, node.children[i].bound)
	}
	return u
}

// gistSubtreeMinSkey is the smallest storage key anywhere in the subtree — a deterministic,
// sibling-unique tiebreak for canonical interior ordering.
func gistSubtreeMinSkey(node *gistNode) []byte {
	if node.leaf {
		min := node.entries[0].skey
		for i := 1; i < len(node.entries); i++ {
			if bytes.Compare(node.entries[i].skey, min) < 0 {
				min = node.entries[i].skey
			}
		}
		return min
	}
	min := gistSubtreeMinSkey(node.children[0].node)
	for i := 1; i < len(node.children); i++ {
		if s := gistSubtreeMinSkey(node.children[i].node); bytes.Compare(s, min) < 0 {
			min = s
		}
	}
	return min
}

func gistLeafCmp(a, b gistLeafEntry) int {
	if c := gistTupleCmp(a.bound, b.bound); c != 0 {
		return c
	}
	return bytes.Compare(a.skey, b.skey)
}

func gistSortLeaf(entries []gistLeafEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		return gistLeafCmp(entries[i], entries[j]) < 0
	})
}

func gistSortChildren(children []gistChildEntry) {
	// Recompute the subtree-min tiebreak inside the comparator (fan-out is tiny) so it tracks the
	// live element under SliceStable's swaps — a precomputed by-index slice would misalign.
	sort.SliceStable(children, func(i, j int) bool {
		if c := gistTupleCmp(children[i].bound, children[j].bound); c != 0 {
			return c < 0
		}
		return bytes.Compare(gistSubtreeMinSkey(children[i].node), gistSubtreeMinSkey(children[j].node)) < 0
	})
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
		return len(union.hb) == 0 || union.host.consistent(union.hb, query.hostSym, query.hostQ)
	}
	return false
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
		return bound.host.consistent(bound.hb, query.hostSym, query.hostQ)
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

func gistSearchNode(ref *gistNode, query []gistQuery, strats []gistStrategy, out *[][]byte, nodes, interior *int, probe *gistProbe) error {
	node, err := probe.load(ref)
	if err != nil {
		return err
	}
	*nodes++
	if node.leaf {
		for i := range node.entries {
			if gistLeafMatches(node.entries[i].bound, query, strats) {
				*out = append(*out, node.entries[i].skey)
			}
		}
		return nil
	}
	*interior++
	for i := range node.children {
		if gistDescend(node.children[i].bound, query, strats) {
			if err := gistSearchNode(node.children[i].node, query, strats, out, nodes, interior, probe); err != nil {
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
	reuse  *gistReuse      // incremental write of a privately rebuilt tree
	kept   map[uint32]bool
}

func (w *gistPageWriter) serialize(ref *gistNode) (pageRef, error) {
	if ref.disk != nil && w.seen == nil {
		w.seen = make(map[uint32]bool)
	}
	node, err := ref.loadOnce(w.seen)
	if err != nil {
		return pageRef{}, err
	}
	var payload []byte
	var candidate pageRef
	if node.leaf {
		for i := range node.entries {
			b := encodeBoundTuple(w.ops, node.entries[i].bound)
			payload = appendU16(payload, uint16(len(b)))
			payload = append(payload, b...)
			payload = appendU16(payload, uint16(len(node.entries[i].skey)))
			payload = append(payload, node.entries[i].skey...)
		}
		if w.reuse != nil {
			candidate = w.reuse.leaves[string(node.entries[0].skey)]
		}
		return w.write(candidate, gistPage{pageType: pageGistLeaf, itemCount: uint32(len(node.entries)), payload: payload})
	}
	// Decide each child first, in canonical entry order. The resulting
	// references, including their tags, take part in the parent's comparison.
	for i, c := range node.children {
		child, err := w.serialize(c.node)
		if err != nil {
			return pageRef{}, err
		}
		if i == 0 && w.reuse != nil {
			candidate = w.reuse.interiors[child.page]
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
		block, err := w.reuse.source.paging.readBody(candidate)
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
	b, err := readBoundTuple(ops, key, &pos)
	if err != nil {
		return nil, nil, err
	}
	return b, append([]byte(nil), key[pos:]...), nil
}

// buildGistFromStore builds the canonical R-tree from the index store's leaf keys. The keys are
// decoded and inserted in CANONICAL order (gistTupleCmp, ties by storage key), so the tree is a pure
// function of the leaf SET — content-deterministic, independent of the original mutation order
// (gist.md §3); the cross-core / golden round-trip property the build relies on.
func buildGistFromStore(ops []gistOpclass, store *tableStore) (*gistTree, error) {
	var entries []gistLeafEntry
	if store != nil {
		// Retain only the decoded canonical-sort input. Whole-store row and raw key
		// arrays would duplicate the material already held by the leaf store.
		if err := store.ScanRange(unboundedBound(), func(k []byte, _ storedRow) (bool, error) {
			bound, skey, err := decodeGistLeafKey(ops, k)
			if err != nil {
				return false, err
			}
			entries = append(entries, gistLeafEntry{bound: bound, skey: skey})
			return true, nil
		}); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return gistLeafCmp(entries[i], entries[j]) < 0
	})
	t := newGistTree()
	t.ops = ops
	for _, e := range entries {
		t.insert(ops, e.bound, e.skey)
	}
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
