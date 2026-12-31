package jed

// Persistent (copy-on-write) ordered map — the page-backed B+tree (decision B1,
// spec/design/bplus-reshape.md; spec/design/transactions.md §3; spec/fileformat/format.md "The
// per-table data B+tree").
//
// Keyed by the encoded key bytes (compared with bytes.Compare = memcmp = the order-preserving
// key encoding's contract, spec/design/encoding.md). Every mutation preserves prior roots by
// path-copying shared/published nodes. An explicit pMap.clone is an O(1) independent snapshot; a raw
// pMap value copy is not an ownership boundary because the private mutation-generation token must be
// invalidated when a root is aliased (transactions.md §3).
//
// This IS the on-disk B+tree, node-for-page (v24). Records live ONLY in leaves; an interior node is
// a record-free routing skeleton — separator keys + child pointers. A separator is a COPY of a
// boundary key (a leaf split copies the right half's first routing key up; an interior split pushes its
// median separator up) and may go stale after deletes — it keeps routing (left < sep ≤ right holds
// forever). Fan-out is size-driven: a node holds as many entries as fit a page payload cap
// (= page_size − 16) and splits when it would overflow, so the node boundaries (and serialized
// bytes) are a §8 byte contract (format.md). The caller supplies each leaf entry's on-disk weight
// (record size) so this map can sum leaf payloads without knowing the value codec; interior
// payloads come from the separators themselves. cap and the leaf's column-class shape are passed
// per call (properties of the database's page size and the table's column types, held by the
// TableStore). Each node also carries a set-once on-disk page id (0 = dirty) for the incremental
// commit (P6.1 part B). Delete rebalances by merge-then-maybe-split (no borrow — merge subsumes it;
// an interior merge whose result cannot 2-way split is ABANDONED, format.md "Delete").

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"sort"
	"sync/atomic"
)

// mutationGeneration is the private ownership proof for Go dirty-node transients
// (transactions.md §3). A clone, cursor pin, or publication atomically invalidates the token;
// subsequent INSERTs and REMOVEs path-copy old-generation nodes under a fresh token. The byte makes the object
// non-zero-sized: distinct pointers to zero-sized Go values are not guaranteed to compare unequal.
// Neither the token nor a node's owner is serialized, rendered, hashed, or metered.
type mutationGeneration struct {
	active atomic.Bool
	_      byte
	// PROTOTYPE (leaf_edit.go): the leaves holding a gap, closed when the generation is frozen.
	gapped []*pnode
}

func newMutationGeneration() *mutationGeneration {
	g := &mutationGeneration{}
	g.active.Store(true)
	return g
}

// pnode is one B+tree node. A decoded LEAF has no children and
// len(keys) == len(vals) == len(weights); a packed leaf keeps all three in its page-backed packed
// representation and leaves those slices nil. An INTERIOR node has len(children) == len(keys)+1 and
// EMPTY vals/weights — its keys are the routing separators, its payload is derived from the
// separator bytes themselves (v24, record-free). Nodes are never mutated after construction.
// page is the on-disk page index (0 when dirty), set once at the commit that first persists it.
type pnode struct {
	keys [][]byte
	// The decoded value rows — populated for a Decoded LEAF (a writer's transient
	// materialize-mutate-repack buffer; the post-commit residency flip demotes it once persisted,
	// so Decoded survives a commit only in a root leaf, a GiST leaf-key store, or a bare scratch
	// engine), nil for a Packed leaf (which reconstructs on demand from packed) and for every
	// INTERIOR node (record-free, v24).
	// Read only through the rowAt / colAt / decodedRows seam, never indexed directly, so the two
	// leaf forms are interchangeable (packed-leaf.md §3/§4).
	vals     []storedRow
	weights  []uint32
	children []childRef
	// packed is the block-backed resident form of a demand-paged clean leaf (packed-leaf.md §5): the
	// page block + PAX directories, from which vals are reconstructed on demand. nil for a Decoded
	// node (interior nodes, in-memory/loaded leaves, and any dirty leaf — mutation materializes
	// Packed→Decoded first, §7). A Packed leaf is always clean (page != 0), so it is never serialized.
	packed *packedLeaf
	page   uint32
	// tag is the tag of the page at page (spec/fileformat/encrypted.md §2); zero in a plaintext file
	// and while the node is dirty. Set with the page id by the commit that seals the node, so a parent
	// written later binds it.
	tag   pageTag
	owner *mutationGeneration
	// Deferral (remap.go): origin is the persisted page this dirty node replaces one for one in its
	// parent's slot (0: none — a split or merge product). sameKeys says a dirty interior's separators
	// are still that page's, so only its child pointers differ. stale marks a persisted interior whose
	// on-disk child pointers are behind the resident ones (the remap list covers the difference).
	origin     pageRef
	sameKeys   bool
	sharedKeys bool // path copy still borrows the immutable separator directory
	stale      bool
	// PROTOTYPE (leaf_narrow.go): sizes caches a dirty decoded leaf's content-dependent size facts.
	sizes *leafSizes
	// PROTOTYPE (leaf_sym.go): symTabs is the symbol tables this leaf was sized under, by column. It
	// is written with them while it does not fit without them.
	symTabs []*symTable
	// A lazy leaf initially owns just weights and a map to its packed page.
	// A negative slot denotes a private record. With only replacements,
	// its complement indexes compact key and row vectors. After a change
	// to the row set those vectors are parallel to lazy and weights.
	lazyBase *packedLeaf
	lazy     []int32
	// wsum is Σ weights while wsumOK, kept by the in-place edits.
	wsum   int
	wsumOK bool
	// sameRows says the leaf's keys are exactly lazyBase's, in order: rows were only replaced. Then
	// colDirty[c] says some replaced row's stored value in column c differs from the page's.
	// patchOK says every record of the page and every row written since is stored all-inline.
	sameRows     bool
	compactSlots bool // stable slot order, even when a GIN run changes its key
	patchOK      bool
	colDirty     []bool
	arrayElems   int // packed element count while the original offset width suffices, -1 if unknown
	// PROTOTYPE (leaf_edit.go): edit is the dirty leaf's array-edit state (nil: none).
	edit *leafEdit
}

// ref is this node's page and tag (the zero pageRef while dirty).
func (n *pnode) ref() pageRef { return pageRef{page: n.page, tag: n.tag} }

// setRef records the page a commit wrote this node to, or clears it (the zero pageRef) for a
// discarded plan.
func (n *pnode) setRef(r pageRef) {
	n.tag = r.tag
	n.page = r.page
}

// rowAt reconstructs value row i as a storedRow — the value-read seam (packed-leaf.md §4), on a
// LEAF. A Decoded leaf returns the stored row (shared, read-only by convention); a Packed leaf
// reconstructs it from the retained PAX directories on demand. Errors on a corrupt touched inline
// body (XX001); the Decoded path never errors.
func (n *pnode) rowAt(i int) (storedRow, error) {
	pk, at := n.stored(i)
	if pk != nil {
		return pk.row(at)
	}
	return n.vals[at], nil
}

// colAt reconstructs ONLY column c of row i — the touched-column path (packed-leaf.md §4/§6, the
// OP_Column model PAX's column regions make O(1)).
func (n *pnode) colAt(i, c int) (Value, error) {
	pk, at := n.stored(i)
	if pk != nil {
		return pk.value(c, at)
	}
	return n.vals[at][c], nil
}

// colAtResolved is colAt with a deferred value resolved — for a reader that uses the value now. A
// Packed leaf decodes an inline body straight from its page (packedLeaf.valueResolved); a Decoded
// leaf resolves a held deferred value.
func (n *pnode) colAtResolved(i, c int) (Value, error) {
	pk, at := n.stored(i)
	if pk != nil {
		return pk.valueResolved(c, at)
	}
	v := n.vals[at][c]
	if v.kind == valUnfetched {
		return resolveUnfetchedSelf(v.unfetched())
	}
	return v, nil
}

// foldDecimalAt consumes fixed slots and short inline decimal bodies.
// Leave decoded leaves and other bodies to the ordinary record decoder.
func (n *pnode) foldDecimalAt(i, c int, a *acc, m *costMeter) (bool, error) {
	p, i := n.stored(i)
	if p == nil {
		return false, nil
	}
	if p.dirs.isNull(c, i) {
		return true, nil
	}
	if ty := &p.colTypes[c]; ty.DecSlot != 0 {
		r := &p.dirs.regions[c]
		if r.width != int(ty.DecSlot) || r.elided {
			return false, nil
		}
		return true, a.addSlot(r.decimalWords(i), ty.DecScale, costs.DecimalWork, m)
	}
	vb, err := p.dirs.value(c, i, nil)
	if err != nil {
		return false, nil
	}
	if len(vb) < 6 || vb[0] != 0x00 {
		return false, nil
	}
	groups := int(binary.BigEndian.Uint16(vb[4:]))
	if groups > 4 || len(vb) < 6+2*groups {
		return false, nil
	}
	var v uint64
	for k := 0; k < groups; k++ {
		g := binary.BigEndian.Uint16(vb[6+2*k:])
		if g > 9999 {
			return false, nil
		}
		v = v*10_000 + uint64(g)
	}
	var buf [2]uint32
	d := shortDecimal(vb[1]&1 != 0, uint32(binary.BigEndian.Uint16(vb[2:])), v, buf[:])
	return true, a.addDecimal(d, m)
}

// colIsNull reports whether column c of row i is NULL without reconstructing the value
// (packed-leaf.md §11 Track A4): the PAX null bitmap / zero-length span on a Packed leaf. A deferred
// large value is never NULL.
func (n *pnode) colIsNull(i, c int) bool {
	pk, at := n.stored(i)
	if pk != nil {
		return pk.dirs.isNull(c, at)
	}
	return n.vals[at][c].IsNull()
}

// colSpan returns the stored bytes of column c of row i, borrowed from a Packed leaf's page (Track
// A4): present=false for NULL. ok=false on a Decoded leaf, which holds values rather than stored
// bytes. buf holds a fixed-width value the page does not store whole (packedLeaf.valueSpan).
func (n *pnode) colSpan(i, c int, buf *[16]byte) (span []byte, present, ok bool) {
	pk, at := n.stored(i)
	if pk == nil {
		return nil, false, false
	}
	span, present = pk.valueSpan(c, at, buf)
	return span, present, true
}

// recordScanUnits returns the large-value scan units (chain pages, decompress slabs) record i adds
// for the touched columns mask — on a Packed leaf read off each touched variable column's stored tag
// (spanScanUnits), on a Decoded leaf the row path's recordScanUnits over the row (Track A4; cost.md
// §3).
func (n *pnode) recordScanUnits(i int, colTypes []colType, capacity pageCap, mask []bool) (pages, decompress int) {
	pk, at := n.stored(i)
	if pk == nil {
		return recordScanUnits(colTypes, n.keyAt(i), n.vals[at], capacity, mask)
	}
	for c, ty := range colTypes {
		if !mask[c] {
			continue
		}
		if _, fixed := fixedValueWidth(ty); fixed {
			continue
		}
		// chainSpan reads no value of a packed region, whose values are all inline.
		if span, skip, err := pk.dirs.chainSpan(c, at); !skip && err == nil {
			spanScanUnits(span, capacity, &pages, &decompress)
		}
	}
	return pages, decompress
}

// spillUnitCols is the columns recordScanUnits visits for mask — the touched variable-width ones —
// decided once per scan for recordScanUnitsCols.
func spillUnitCols(colTypes []colType, mask []bool) []int {
	var cols []int
	for c, ty := range colTypes {
		if !mask[c] {
			continue
		}
		if _, fixed := fixedValueWidth(ty); !fixed {
			cols = append(cols, c)
		}
	}
	return cols
}

// recordScanUnitsCols is recordScanUnits over cols, the scan's spillUnitCols(colTypes, mask).
func (n *pnode) recordScanUnitsCols(i int, cols []int, colTypes []colType, capacity pageCap, mask []bool) (pages, decompress int) {
	pk, at := n.stored(i)
	if pk == nil {
		return recordScanUnits(colTypes, n.keyAt(i), n.vals[at], capacity, mask)
	}
	for _, c := range cols {
		// chainSpan reads no value of a packed region, whose values are all inline.
		if span, skip, err := pk.dirs.chainSpan(c, at); !skip && err == nil && len(span) > 0 && span[0] != 0x00 {
			spanScanUnits(span, capacity, &pages, &decompress)
		}
	}
	return pages, decompress
}

// decodedRows returns every value row of a LEAF — the mutation-descent materialization
// (packed-leaf.md §7). A Decoded leaf clones vals; a Packed leaf reconstructs every row so the
// rebuilt node is Decoded (buildLeaf / nodeInsert / nodeRemove / mergeAt then run unchanged).
func (n *pnode) decodedRows() ([]storedRow, error) {
	n.closeGap()
	if n.packed == nil && n.lazyBase == nil {
		return cloneVals(n.vals), nil
	}
	rows := make([]storedRow, n.keyLen())
	for i := range rows {
		r, err := n.rowAt(i)
		if err != nil {
			return nil, err
		}
		rows[i] = r
	}
	return rows, nil
}

func (n *pnode) editSeparators() {
	if n.sharedKeys {
		n.keys = cloneKeys(n.keys)
		n.sharedKeys = false
	}
	n.sameKeys = false
}

func (n *pnode) keyLen() int {
	if n.packed != nil {
		return n.packed.n
	}
	if n.lazyBase != nil {
		return len(n.lazy) - n.gapSize()
	}
	return len(n.keys) - n.gapSize()
}

// keyAt returns key i as a borrowed span; a Packed leaf's span points into its retained page block,
// or is a fresh copy when the page stores a shared key prefix (paxLeaf.key). A reader that only
// compares uses compareKeyAt; one that emits many keys uses keysRange or a keyChunk.
func (n *pnode) keyAt(i int) []byte {
	p, at := n.stored(i)
	if p != nil {
		return p.key(at)
	}
	return n.keys[at]
}

// compareKeyAt is bytes.Compare(keyAt(i), probe) without building a prefixed leaf's key.
func (n *pnode) compareKeyAt(i int, probe []byte) int {
	p, at := n.stored(i)
	if p != nil {
		if p.dirs.keyPrefix != nil {
			return p.dirs.compareKey(at, probe)
		}
		return bytes.Compare(p.key(at), probe)
	}
	return bytes.Compare(n.keys[at], probe)
}

// keysRange appends keys [lo, hi) to out: borrowed spans, or for a prefixed Packed leaf, keys built
// into one transient blob the caller holds (paxLeaf.keysRange).
func (n *pnode) keysRange(lo, hi int, out [][]byte) [][]byte {
	if n.packed != nil {
		return n.packed.dirs.keysRange(lo, hi, out)
	}
	for i := lo; i < hi; i++ {
		out = append(out, n.keyAt(i))
	}
	return out
}

// keyChunkRows is the most keys a keyChunk builds at once for a prefixed leaf; it starts at
// keyChunkFirst in each window and grows fourfold, so a scan that stops after a few keys builds few.
const (
	keyChunkRows  = 64
	keyChunkFirst = 4
)

// keyChunk serves the keys a scan emits from one leaf window [lo, hi). For a prefixed Packed leaf it
// builds them a chunk at a time, in the scan's direction, into a transient the scan holds, so the
// leaf keeps no rebuilt keys and a scan that stops early builds few. Other leaves lend their spans.
type keyChunk struct {
	from, size int
	keys       [][]byte
}

func (k *keyChunk) at(n *pnode, i, lo, hi int, reverse bool) []byte {
	if n.packed == nil || n.packed.dirs.keyPrefix == nil {
		return n.keyAt(i)
	}
	if i < k.from || i >= k.from+len(k.keys) {
		k.size = min(max(k.size*4, keyChunkFirst), keyChunkRows)
		a, b := i, min(i+k.size, hi)
		if reverse {
			a, b = max(lo, i+1-k.size), i+1
		}
		k.from = a
		k.keys = n.packed.dirs.keysRange(a, b, k.keys[:0:0])
	}
	return k.keys[i-k.from]
}

// keyViews returns the leaf keys as a transient slice of borrowed spans for serialization. Packed
// leaves allocate only this short-lived directory; the resident node still owns no per-key objects.
func (n *pnode) keyViews() [][]byte {
	n.closeGap()
	if n.packed == nil && n.lazyBase == nil {
		return n.keys
	}
	return n.keysRange(0, n.keyLen(), make([][]byte, 0, n.keyLen()))
}

func (n *pnode) weightAt(i int) uint32 {
	if n.packed != nil {
		return n.packed.recordWeight(i)
	}
	return n.weights[n.pi(i)]
}

func (n *pnode) totalWeight() int {
	if n.wsumOK {
		if leafSizesCheck.Load() {
			total := 0
			for _, w := range n.weights {
				total += int(w)
			}
			if total != n.wsum {
				panic(fmt.Sprintf("BUG: a leaf's running weight is %d, its weights sum to %d", n.wsum, total))
			}
		}
		return n.wsum
	}
	total := 0
	for i := 0; i < n.keyLen(); i++ {
		total += int(n.weightAt(i))
	}
	return total
}

// decodedParts materializes a leaf once at the Packed→Decoded mutation boundary.
func (n *pnode) decodedParts() ([][]byte, []storedRow, []uint32, error) {
	n.closeGap()
	if n.packed == nil {
		if n.lazyBase != nil {
			rows, err := n.decodedRows()
			if err != nil {
				return nil, nil, nil, err
			}
			return ownKeys(n.keyViews()), rows, cloneWeights(n.weights), nil
		}
		return cloneKeys(n.keys), cloneVals(n.vals), cloneWeights(n.weights), nil
	}
	count := n.keyLen()
	keys := make([][]byte, count)
	vals := make([]storedRow, count)
	weights := make([]uint32, count)
	for i := 0; i < count; i++ {
		keys[i] = n.packed.dirs.cloneKey(i)
		row, err := n.rowAt(i)
		if err != nil {
			return nil, nil, nil, err
		}
		vals[i] = row
		weights[i] = n.weightAt(i)
	}
	return keys, vals, weights, nil
}

// leafParts returns a leaf's keys, rows, and weights for reading only: a Decoded leaf's own slices,
// which the caller must not modify, or a Packed leaf's freshly decoded parts.
func (n *pnode) leafParts() ([][]byte, []storedRow, []uint32, error) {
	n.closeGap()
	if n.packed == nil && n.lazyBase == nil {
		return n.keys, n.vals, n.weights, nil
	}
	return n.decodedParts()
}

// concatRange returns a fresh slice of elements [lo, hi) of the concatenation a ++ b.
func concatRange[T any](a, b []T, lo, hi int) []T {
	out := make([]T, 0, hi-lo)
	if lo < len(a) {
		out = append(out, a[lo:min(hi, len(a))]...)
	}
	if hi > len(a) {
		out = append(out, b[max(lo-len(a), 0):hi-len(a)]...)
	}
	return out
}

// concatAt is element i of the concatenation a ++ b.
func concatAt[T any](a, b []T, i int) T {
	if i < len(a) {
		return a[i]
	}
	return b[i-len(a)]
}

// childRef is a B+tree node's reference to one child. Under demand paging (P6.4b, spec/design/pager.md
// §4) a clean leaf need not be resident: an interior node keeps an OnDisk page id for such a child and
// the read path faults it through the buffer pool on access. node != nil ⇒ resident (a dirty node, a
// resident interior skeleton node, or a materialized leaf); node == nil ⇒ OnDisk(page) — always a
// leaf, since only leaves page, which is what lets nodeCount avoid loading them. An in-memory database
// constructs only resident refs.
type childRef struct {
	node *pnode
	page uint32
	// tag is the tag an OnDisk leaf's parent binds (spec/fileformat/encrypted.md §2; zero in a
	// plaintext file).
	tag pageTag
}

func residentRef(n *pnode) childRef   { return childRef{node: n} }
func onDiskRef(page pageRef) childRef { return childRef{page: page.page, tag: page.tag} }

// ref is an OnDisk child's bound pointer.
func (c childRef) ref() pageRef { return pageRef{page: c.page, tag: c.tag} }

// leafSource faults a clean leaf page to a resident node on demand (pager.md §4) — the buffer pool,
// behind the table's column types. Defined here so the B+tree traversal can fault without depending on
// the storage/format layers (they implement it); a fully-resident in-memory database passes a nil
// source and never faults.
type leafSource interface {
	loadLeaf(page pageRef) (*pnode, error)
}

// leafPrefetcher is a leafSource that benefits from read-ahead: one that fetches several pages in one
// request. A page client batches missing pages (page-service.md §5.3).
// A file scan can use the hint to combine adjacent reads on a later miss
// (pager.md §3). In both cases, faults report errors in visit order and
// cost counts logical reads.
type leafPrefetcher interface {
	prefetches() bool
	prefetch(pages []pageRef)
}

// readAheadMax is the most leaves one read-ahead hint names.
const readAheadMax = 64

// noReadAhead is what leafReadAhead.hint returns when the source does not prefetch: a count of descents
// the caller never exhausts, so it skips the remaining siblings of this node.
const noReadAhead = int(^uint(0) >> 1)

// leafReadAhead is a scan's read-ahead (spec/design/page-service.md §5.3): when the traversal descends
// into a leaf of an interior node it already holds, it hints that leaf together with the next leaves
// of that node it will visit, within the scan's bounds. The window starts at one leaf (no read-ahead,
// so a scan stopped by LIMIT after one leaf fetches nothing extra) and doubles with each hint up to
// readAheadMax, so a long scan fetches its leaves in batches of 64 — every leaf of a subtree in one
// request when it has at most that many.
type leafReadAhead struct {
	window int
}

// hint hints the descent into position at(0) of n and the descents after it (positions in visit
// order: at(k) is the k-th, ok false past the last). It returns how many of those descents the hint
// covers, the current one included: the caller hints again after that many.
func (ra *leafReadAhead) hint(n *pnode, at func(k int) (int, bool), src leafSource) int {
	pf, ok := src.(leafPrefetcher)
	if !ok || !pf.prefetches() {
		return noReadAhead
	}
	taken := 0
	pages := make([]pageRef, 0, ra.window)
	for ; taken < ra.window; taken++ {
		i, ok := at(taken)
		if !ok {
			break
		}
		if c := n.children[i]; c.node == nil {
			pages = append(pages, c.ref())
		}
	}
	taken = max(taken, 1)
	if len(pages) == 0 {
		return taken
	}
	ra.window = min(ra.window*2, readAheadMax)
	if len(pages) > 1 {
		pf.prefetch(pages)
	}
	return taken
}

// resolveChild resolves c to a resident node, faulting an OnDisk leaf through src. A resident ref
// returns its node directly; an OnDisk leaf with no source is an internal wiring bug (an in-memory tree
// builds no OnDisk ref, and every file-backed traversal supplies a source), so it panics.
func resolveChild(c childRef, src leafSource) (*pnode, error) {
	if c.node != nil {
		return c.node, nil
	}
	if src == nil {
		panic("demand-paged leaf reached with no buffer-pool source")
	}
	return src.loadLeaf(c.ref())
}

func (n *pnode) isLeaf() bool { return len(n.children) == 0 }

// payload is this node's serialized size (format.md): a leaf is Σ weights +
// leafOverhead(N, shape); an interior node is ptr·(N+1) + 4·N + Σ sep_len (child pointers +
// separator directory + key blob — record-free, v24; ptr is 4, or 20 with an encrypted file's tags —
// encrypted.md §2).
func (n *pnode) payload(pcap pageCap, shape leafShape) int {
	if n.isLeaf() {
		size := n.totalWeight() + leafOverhead(n.keyLen(), shape)
		size -= n.contentSaving(pcap, shape)
		return size
	}
	return interiorPayload(pcap, n.keys)
}

// leafSizesCheck makes contentSaving compare a leaf's kept size facts with a fresh measurement (tests).
var leafSizesCheck atomic.Bool

// contentSaving is the bytes a leaf's content-dependent encodings save (leaf_narrow.go): the shared
// key prefix and base-plus-offsets columns.
func (n *pnode) contentSaving(pcap pageCap, shape leafShape) int {
	c := n.keyLen()
	saving := 0
	if leafKeyPrefix && c >= 2 {
		if n.packed != nil && n.packed.dirs.keyPrefix != nil {
			// The stored prefix is the longest one: no need to rebuild the keys to find it.
			saving += c*len(n.packed.dirs.keyPrefix) - len(n.packed.dirs.keyPrefix) - 2
		} else {
			saving += leafPrefixSaving(c, n.keyAt(0), n.keyAt(c-1))
		}
	}
	if (len(shape.forCols) > 0 || len(shape.itemCols) > 0) && c > 0 {
		if n.packed != nil {
			saving += packedFORSaving(shape.forCols, n.packed.dirs, c)
			saving += packedItemSaving(shape, n.packed.dirs, c)
		} else if n.lazyBase != nil {
			saving += n.lazySaving(pcap, shape)
		} else {
			sym := n.needsSym(pcap, shape)
			sz := n.sizes
			if sz == nil || sz.n != n.rowCount() || (sym && !sz.coded) {
				n.closeGap()
				var tabs []*symTable
				if sym {
					tabs = n.symTabs
				}
				sz = newLeafSizes(shape, pcap, n.keys, n.vals, tabs, sym)
				if n.page == 0 && n.owner != nil {
					// A dirty node is its writer's alone. Rows added later are measured under these
					// tables, so the node keeps them.
					n.sizes = sz
					if sym {
						n.symTabs = sz.tabs
					}
				}
			}
			if sz.stale {
				n.closeGap() // PROTOTYPE (leaf_edit.go): refresh reads every slot
			}
			sz.refresh(shape, n.vals)
			if leafSizesCheck.Load() {
				n.closeGap()
				var tabs []*symTable
				if sym {
					tabs = n.symTabs
				}
				if want, got := newLeafSizes(shape, pcap, n.keys, n.vals, tabs, sym).saving(shape, sym), sz.saving(shape, sym); want != got {
					panic(fmt.Sprintf("BUG: a leaf's kept size facts save %d bytes, a fresh measurement %d", got, want))
				}
			}
			saving += sz.saving(shape, sym)
		}
	}
	return saving
}

// needsSym reports whether a decoded leaf is written with symbol tables: it has such columns and
// does not fit the page as plain regions.
func (n *pnode) needsSym(pcap pageCap, shape leafShape) bool {
	return (shape.hasSym || shape.hasSymCol) && n.totalWeight()+leafOverhead(n.keyLen(), shape) > pcap.c
}

// leafTabs is the symbol tables a leaf is serialized with, by column (nil: none): a packed leaf's
// are its page's; a decoded leaf's are the ones it was sized under.
func (n *pnode) leafTabs(pcap pageCap, shape leafShape) []*symTable {
	if !shape.hasSym || !n.isLeaf() {
		return nil
	}
	n.closeGap()
	if n.packed != nil {
		return packedTabs(n.packed.dirs)
	}
	if !n.needsSym(pcap, shape) {
		return nil
	}
	if n.sizes != nil && n.sizes.n == len(n.vals) && n.sizes.tabs != nil {
		return n.sizes.tabs
	}
	if n.symTabs != nil || leafSymCol {
		// With per-column tables a leaf has its own only from an overflow (buildLeaf).
		return n.symTabs
	}
	return newLeafSizes(shape, pcap, n.keys, n.vals, nil, true).tabs
}

// leafTabsPrior is the symbol tables a leaf about to be rebuilt already has: its page's, or the ones
// it was sized under.
func (n *pnode) leafTabsPrior() []*symTable {
	if !leafSym {
		return nil
	}
	if n.packed != nil {
		return packedTabs(n.packed.dirs)
	}
	return n.symTabs
}

// payloadAtMost reports whether a leaf's payload is at most limit. The content-dependent saving is
// computed only when the size without it does not already decide.
func (n *pnode) payloadAtMost(limit int, pcap pageCap, shape leafShape) bool {
	plain := n.totalWeight() + leafOverhead(n.keyLen(), shape)
	if plain <= limit {
		return true
	}
	if n.lazyBase != nil && n.sizes == nil && n.keyLen() >= 2 && len(shape.forCols)+len(shape.itemCols) > 0 {
		if fits, known := n.lazyThreshold(plain, limit, shape); known {
			if leafSizesCheck.Load() {
				if fits != (plain-n.contentSaving(pcap, shape) <= limit) {
					panic("BUG: lazy leaf threshold disagrees with exact payload")
				}
				n.sizes = nil // Measurement must not hide the next edit's threshold test.
			}
			return fits
		}
	}
	if sz := n.sizes; sz != nil && sz.stale && n.packed == nil && sz.n == n.rowCount() && !n.needsSym(pcap, shape) {
		// A stale range overstates the saving: when even that leaves the leaf above the limit, the
		// columns need no rescan.
		c := n.keyLen()
		upper := sz.saving(shape, false)
		if leafKeyPrefix && c >= 2 {
			upper += leafPrefixSaving(c, n.keyAt(0), n.keyAt(c-1))
		}
		if plain-upper > limit {
			return false
		}
	}
	return plain-n.contentSaving(pcap, shape) <= limit
}

// interiorPayload is an interior node's payload for these separators (format.md "Interior node";
// encrypted.md §2).
func interiorPayload(pcap pageCap, keys [][]byte) int {
	total := pcap.ptr()*(len(keys)+1) + 4*len(keys)
	for _, k := range keys {
		total += len(k)
	}
	return total
}

// search binary-searches a LEAF's keys, returning (index, found): found ⇒ key is at keys[index];
// else index is the insertion slot.
func (n *pnode) search(key []byte) (int, bool) {
	if n.packed != nil && n.packed.dirs.keyPrefix != nil {
		return n.packed.dirs.searchPrefixed(key)
	}
	lo, hi := 0, n.keyLen()
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		switch n.compareKeyAt(mid, key) {
		case 0:
			return mid, true
		case -1:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return lo, false
}

// childSlot is the child an INTERIOR descent takes for key: partition_point(sep ≤ key) — a key
// equal to a separator lies in the RIGHT subtree (format.md "Interior node").
func (n *pnode) childSlot(key []byte) int {
	return sort.Search(len(n.keys), func(i int) bool { return bytes.Compare(n.keys[i], key) > 0 })
}

// PMap is a persistent ordered map from encoded key to Row. clone is the only supported O(1)
// snapshot operation: it invalidates the generation that previously owned the shared root. A raw
// value copy would share an active owner token and must not be used as an alias boundary.
//
// length is the exact nonnegative row count when known. Table maps are built from empty or restored
// with their v28 catalog count and maintain it across Insert/Remove. Index maps loaded from a disk
// skeleton leave lengthUnknown set because index cardinality is not persisted. lengthUnknown is
// deliberately the NON-zero-value flag: a fresh (zero-value) pMap and newPMap are known-0, matching
// newTableStore's zero-value rows.
type pMap struct {
	root          *pnode
	length        int64
	lengthUnknown bool
	generation    *mutationGeneration
}

// NewPMap returns an empty map (known count 0).
func newPMap() pMap { return pMap{} }

// clone returns an independent O(1) root alias. Invalidation is atomic because a writer may fork a
// committed root while concurrent readers retain it. The returned working map starts with a fresh
// token; every shared node still bears the invalid old token and is therefore copied on first touch.
func (m *pMap) clone() pMap {
	m.freezeMutationGeneration()
	return pMap{
		root:          m.root,
		length:        m.length,
		lengthUnknown: m.lengthUnknown,
		generation:    newMutationGeneration(),
	}
}

// freezeMutationGeneration makes every node stamped by the current generation ineligible for
// further in-place mutation. It does not walk the tree and is safe to call repeatedly/concurrently.
func (m *pMap) freezeMutationGeneration() {
	if m.generation != nil {
		if leafEditMode == leafEditGap {
			// Only the writer can hold the active token, so only it wins the swap and touches its nodes.
			if m.generation.active.CompareAndSwap(true, false) {
				m.generation.closeGaps()
			}
			return
		}
		m.generation.active.Store(false)
	}
}

// mutationGeneration returns the active token for this map's next INSERT or REMOVE. Only a working map calls
// this mutating helper; committed readers merely invalidate tokens atomically at alias boundaries.
func (m *pMap) mutationGeneration() *mutationGeneration {
	if m.generation == nil || !m.generation.active.Load() {
		m.generation = newMutationGeneration()
	}
	return m.generation
}

// Count returns the exact nonnegative row count and whether it is known. Only disk-loaded index
// skeletons use the unknown state; table skeletons receive the v28 catalog count.
func (m *pMap) Count() (int64, bool) { return m.length, !m.lengthUnknown }

// IsEmpty reports whether the map has no rows — derived from the root (exact, O(1)), independent of
// whether the count is known.
func (m *pMap) IsEmpty() bool { return m.root == nil }

// root exposes the root node to the serializer (format.go). nil for an empty map.
func (m *pMap) rootNode() *pnode { return m.root }

// fromSkeleton reconstructs a map from a disk-loaded skeleton root (format.go loadEnginePaged).
// Tables pass their exact v28 catalog count; indexes pass known=false.
func fromSkeleton(root *pnode, length int64, known bool) pMap {
	return pMap{root: root, length: length, lengthUnknown: !known}
}

// Get looks up the row at key — a root→leaf descent (interior nodes only route, v24). src faults an
// OnDisk leaf on the descent (nil for a fully-resident in-memory tree); an I/O error propagates.
func (m *pMap) Get(key []byte, src leafSource) (storedRow, bool, error) {
	row, found, _, _, err := m.GetCounted(key, src)
	return row, found, err
}

// GetCounted performs one direct root-to-leaf point descent and returns its visited-node count. It
// reconstructs the matching row once, constructs no range bound, and emits no storage key.
func (m *pMap) GetCounted(key []byte, src leafSource) (storedRow, bool, int, int, error) {
	return m.getCountedMasked(key, src, nil)
}

// pointSlot leaves reconstruction to the reader. A miss has slot -1.
func (m *pMap) pointSlot(key []byte, src leafSource) (*pnode, int, int, error) {
	n := m.root
	if n == nil {
		return nil, -1, 0, nil
	}
	nodes := 1
	for !n.isLeaf() {
		child, err := resolveChild(n.children[n.childSlot(key)], src)
		if err != nil {
			return nil, -1, 0, err
		}
		n = child
		nodes++
	}
	i, found := n.search(key)
	if !found {
		return nil, -1, nodes, nil
	}
	return n, i, nodes, nil
}

// A read-only point fetch can skip untouched packed slots. A decoded
// row is already resident, so it can be borrowed as usual.
func (m *pMap) getCountedMasked(key []byte, src leafSource, mask []bool) (storedRow, bool, int, int, error) {
	n, i, nodes, err := m.pointSlot(key, src)
	if err != nil || i < 0 {
		return nil, false, nodes, 0, err
	}
	row, err := n.maskedRowAt(i, mask)
	if err != nil {
		return nil, false, 0, 0, err
	}
	return row, true, nodes, 1, nil
}

func (n *pnode) maskedRowAt(i int, mask []bool) (storedRow, error) {
	if mask != nil {
		if p, at := n.stored(i); p != nil && len(mask) == len(p.colTypes) {
			row := make(storedRow, len(mask))
			for c, want := range mask {
				if want {
					v, err := p.value(c, at)
					if err != nil {
						return nil, err
					}
					row[c] = v
				}
			}
			return row, nil
		}
	}
	return n.rowAt(i)
}

// Insert inserts or overwrites key with val (on-disk record size weight); cap is the page payload
// capacity and shape the leaf's column-class shape. Returns the previous row and true if key was
// present (an overwrite); otherwise nil and false (a new insert, which grows the length). An
// overwrite can change the weight, so it too may overflow and split.
func (m *pMap) Insert(key []byte, val storedRow, weight uint32, cap pageCap, shape leafShape, src leafSource) (storedRow, bool, error) {
	var old storedRow
	replaced, err := m.insert(key, val, weight, &old, cap, shape, src)
	return old, replaced, err
}

// Put is Insert for a caller that does not use the previous row: a row a lazy leaf has not decoded
// stays undecoded.
func (m *pMap) Put(key []byte, val storedRow, weight uint32, cap pageCap, shape leafShape, src leafSource) (bool, error) {
	return m.insert(key, val, weight, nil, cap, shape, src)
}

func (m *pMap) insert(key []byte, val storedRow, weight uint32, old *storedRow, cap pageCap, shape leafShape, src leafSource) (bool, error) {
	generation := m.mutationGeneration()
	if m.root == nil {
		m.root = &pnode{keys: [][]byte{key}, vals: []storedRow{val}, weights: []uint32{weight}, owner: generation}
		if !m.lengthUnknown {
			m.length++
		}
		return false, nil
	}
	replaced := false
	out, err := nodeInsert(m.root, key, val, weight, old, &replaced, generation, src, cap, shape)
	if err != nil {
		return false, err
	}
	// A split root grows the tree by one level. A multi-way split hands up several separators, and
	// the new root is built like any interior (it may split in turn).
	for out.whole == nil {
		keys := [][]byte{out.sep}
		children := []childRef{residentRef(out.left), residentRef(out.right)}
		for _, p := range out.more {
			keys = append(keys, p.sep)
			children = append(children, residentRef(p.node))
		}
		next, ok := buildInterior(keys, children, cap, -1, generation, true)
		if !ok {
			// No fitting root (near-cap separators): leave it whole (0A000 at serialize).
			next = insOut{whole: &pnode{keys: keys, children: children, owner: generation}}
		}
		out = next
	}
	m.root = out.whole
	if !replaced && !m.lengthUnknown {
		m.length++
	}
	return replaced, nil
}

// Remove deletes key. Returns the removed row and true, or (nil,false) if absent (then the map is
// unchanged). cap is the page payload capacity (the rebalance threshold).
func (m *pMap) Remove(key []byte, cap pageCap, shape leafShape, src leafSource) (storedRow, bool, error) {
	return m.remove(key, true, nil, cap, shape, src)
}

// Delete is Remove for a caller that does not use the removed row (see Put).
func (m *pMap) Delete(key []byte, cap pageCap, shape leafShape, src leafSource) (bool, error) {
	_, ok, err := m.remove(key, false, nil, cap, shape, src)
	return ok, err
}

// A deleteRun either borrows consecutive selected keys, or carries
// sorted edits of a key-only index. count always counts actual deletions.
// A replacement consumes an edit without reducing the tree's length.
type deleteRun struct {
	key               func(int) []byte
	start, end, count int
	edits             []indexEdit
	used              int
}

func (m *pMap) remove(key []byte, want bool, run *deleteRun, cap pageCap, shape leafShape, src leafSource) (storedRow, bool, error) {
	if m.root == nil {
		return nil, false, nil
	}
	newRoot, removed, ok, err := nodeRemove(m.root, key, want, run, m.mutationGeneration(), src, cap, shape)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	// The root may have drained to zero keys: an empty leaf becomes the empty map; a 0-key interior
	// root (one child) hands the root down a level (height shrinks). The root is exempt from the
	// underfull rule, so no rebalance here.
	for newRoot != nil && newRoot.keyLen() == 0 {
		if newRoot.isLeaf() {
			newRoot = nil
		} else {
			// The lone surviving child becomes the new root — fault it if it is an OnDisk leaf (a
			// tree of height 2 can collapse to its single bottom child).
			child, err := resolveChild(newRoot.children[0], src)
			if err != nil {
				return nil, false, err
			}
			newRoot = child
		}
	}
	m.root = newRoot
	if !m.lengthUnknown {
		if run != nil {
			m.length -= int64(run.count)
		} else {
			m.length--
		}
	}
	return removed, true, nil
}

// demoteCleanLeaves demotes every clean, PERSISTED resident leaf to its OnDisk(page) child
// reference — the post-commit residency flip (bplus-reshape.md B4): after a commit assigns page
// ids to the dirty nodes it wrote, the committed tree sheds its leaf payloads and becomes the
// skeletal `interior nodes + OnDisk leaves` shape every load already produces, so reads everywhere
// go through the one Packed pool path and Decoded survives only inside an uncommitted writer. A
// ROOT leaf stays resident (the pMap root is always a node — the open/load convention); an
// unpersisted (page 0) leaf is left alone (defensive — a bare scratch engine that never persists).
// Rebuilds only the interior spine above changed children; an unchanged subtree keeps its node
// pointer (and its set-once page id), so the flip is O(interior nodes) and the flipped tree stays
// clean for the next incremental commit.
func (m *pMap) demoteCleanLeaves() {
	var demote func(n *pnode) *pnode
	demote = func(n *pnode) *pnode {
		if n.isLeaf() {
			return nil // handled by the parent (a root leaf stays resident)
		}
		// Copy the child slice only once a child actually changes: this walk visits every resident
		// interior node on every commit, and almost all of them are untouched.
		var children []childRef
		for i, c := range n.children {
			if c.node == nil {
				continue
			}
			nc := c
			if c.node.isLeaf() {
				if c.node.page == 0 {
					continue
				}
				nc = onDiskRef(c.node.ref())
			} else if rebuilt := demote(c.node); rebuilt != nil {
				nc = residentRef(rebuilt)
			} else {
				continue
			}
			if children == nil {
				children = append(make([]childRef, 0, len(n.children)), n.children...)
			}
			children[i] = nc
		}
		changed := children != nil
		if !changed {
			return nil
		}
		// The rebuilt interior keeps its keys AND its page id — its serialized bytes are unchanged
		// (children reference the same pages), so it must stay clean or the next incremental commit
		// would rewrite the whole spine every time.
		return &pnode{keys: n.keys, children: children, page: n.page, tag: n.tag, stale: n.stale}
	}
	if m.root != nil {
		if rebuilt := demote(m.root); rebuilt != nil {
			m.root = rebuilt
		}
	}
}

// inorder returns all (key, row) pairs in ascending key order — a leaf walk in key order (records
// are leaf-only, v24). Eager (the cost contract charges per row in the executor loop, not here —
// spec/design/cost.md), so laziness is unobservable. Faults each OnDisk leaf through src; the faulted
// node is dropped (GC) once its rows are appended, so the resident leaf set stays bounded by the
// pool, not the tree (pager.md §4).
func (m *pMap) inorder(src leafSource) ([][]byte, []storedRow, error) {
	capacity := 0
	if !m.lengthUnknown && m.length <= int64(^uint(0)>>1) {
		capacity = int(m.length)
	}
	keys := make([][]byte, 0, capacity)
	vals := make([]storedRow, 0, capacity)
	var walk func(n *pnode) error
	walk = func(n *pnode) error {
		if n == nil {
			return nil
		}
		if n.isLeaf() {
			for i := 0; i < n.keyLen(); i++ {
				row, err := n.rowAt(i)
				if err != nil {
					return err
				}
				vals = append(vals, row)
			}
			keys = n.keysRange(0, n.keyLen(), keys)
			return nil
		}
		for i := range n.children {
			child, err := resolveChild(n.children[i], src)
			if err != nil {
				return err
			}
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(m.root); err != nil {
		return nil, nil, err
	}
	return keys, vals, nil
}

// nodeCount is the number of B+tree nodes (pages) in this tree — the page_read count a full scan
// charges (spec/design/cost.md §3 "page_read"). A scan walks every node, so this is the structural
// node count (interior + leaf); 0 for an empty map. Deterministic and byte-identical across cores
// (the node boundaries are a §8 byte contract — format.md).
//
// All leaves sit at one depth (format.md "Fan-out"; the invariant open's skeleton load already uses),
// so an interior's children are all leaves or all interiors. A leaf parent therefore contributes its
// child count without visiting the children, and the walk is O(interior nodes) rather than
// O(leaves): the planner calls it per statement. An OnDisk child is always a clean leaf and is
// counted without loading it.
func (m *pMap) nodeCount() int {
	var count func(n *pnode) int
	count = func(n *pnode) int {
		if n.isLeaf() {
			return 1
		}
		if first := n.children[0].node; first == nil || first.isLeaf() {
			return 1 + len(n.children)
		}
		total := 1
		for _, c := range n.children {
			total += count(c.node)
		}
		return total
	}
	if m.root == nil {
		return 0
	}
	return count(m.root)
}

// height is the root-to-leaf node count (0 empty, 1 root leaf). Every leaf is at the same depth, so
// the first-child path is the height; an OnDisk child is always a leaf, so this never faults a page.
func (m *pMap) height() int {
	h := 0
	for n := m.root; n != nil; {
		h++
		if n.isLeaf() {
			break
		}
		if n.children[0].node == nil {
			h++
			break
		}
		n = n.children[0].node
	}
	return h
}

// keyBound is a contiguous range of encoded keys — the form a primary-key predicate pushes down to
// a bounded B+tree scan (spec/design/cost.md §3 "bounded scan / point lookup", encoding.md). lo/hi
// are encoded key bytes; a nil endpoint is open on that side (−∞ / +∞), and the flags say whether
// the endpoint key itself is included. Because the key encoding is order-preserving (bytes.Compare =
// value order), a byte range is a value range. A bounded scan visits exactly the nodes whose key
// span intersects this bound, so its page_read cost is proportional to what it touches, not the
// whole tree (the unbounded bound −∞..+∞ degenerates to the full scan — overlapNodeCount then
// equals nodeCount, so existing full-scan costs do not move).
type keyBound struct {
	lo    []byte
	loInc bool
	hi    []byte
	hiInc bool
}

// The encoded storage key is immutable and shared by both endpoints.
func pointBound(key []byte) keyBound {
	return keyBound{lo: key, loInc: true, hi: key, hiInc: true}
}

// isPoint reports whether the bound is a whole-key point: both endpoints present, inclusive and
// equal. A point descent charges one index_fetch (cost.md §3 "index_fetch"); a range — merged
// adjacent points or a composite prefix [p, succ(p)) included — charges none.
func (b keyBound) isPoint() bool {
	return b.loInc && b.hiInc && b.lo != nil && b.hi != nil && bytes.Equal(b.lo, b.hi)
}

// unboundedBound is the full-table bound (−∞..+∞): every node overlaps it, so it reproduces the
// full scan exactly.
func unboundedBound() keyBound { return keyBound{} }

// childWindow is the contiguous window [first, last] of n's child indices whose key span can
// overlap the bound. Child i spans [keys[i-1], keys[i]) (v24 — a key equal to a separator lies
// right), so child i is pruned iff keys[i] ≤ lo (entirely at/below lo) or keys[i-1] is at/above
// hi — > hi for an INCLUSIVE hi (a child whose low separator equals hi can still hold hi itself),
// ≥ hi for an exclusive one. The separators are sorted, so the surviving children are contiguous
// and both edges binary-search. rangeEntries (which descends) and overlapNodeCount (which counts)
// window identically, so they visit the SAME node set — the §8 cross-core determinism the
// page_read cost depends on — decided from the resident interior separators WITHOUT faulting an
// OnDisk leaf.
func (b keyBound) childWindow(n *pnode) (int, int) {
	first := 0
	if b.lo != nil {
		first = n.childSlot(b.lo)
		if first == len(n.keys) || b.isPoint() {
			return first, first
		}
		// Most equality prefixes fit in the child we just located.
		// A separator equal to an inclusive upper bound belongs on the right.
		if b.hi != nil {
			if c := bytes.Compare(n.keys[first], b.hi); c > 0 || c == 0 && !b.hiInc {
				return first, first
			}
		}
	}
	last := len(n.keys)
	if b.hi != nil {
		if b.hiInc {
			last = n.childSlot(b.hi)
		} else {
			last = sort.Search(len(n.keys), func(i int) bool { return bytes.Compare(n.keys[i], b.hi) >= 0 })
		}
	}
	if last < first {
		last = first
	}
	return first, last
}

// entryWindow is the contiguous half-open window [first, last) of a LEAF's record indices whose
// keys lie within the bound — the binary-searched equivalent of testing containment per key,
// honoring the endpoint inclusivity flags. Applies only at leaves (v24 — interior nodes hold no
// records).
func (b keyBound) entryWindow(n *pnode) (int, int) {
	// A whole storage key is unique. The insertion slot is also the
	// start of the empty window on a miss.
	if b.isPoint() {
		i, found := n.search(b.lo)
		if found {
			return i, i + 1
		}
		return i, i
	}
	first := 0
	if b.lo != nil {
		var equal bool
		first, equal = n.search(b.lo)
		if equal && !b.loInc {
			first++
		}
	}
	return first, b.endSlot(n, first)
}

func (b keyBound) endSlot(n *pnode, first int) int {
	last := n.keyLen()
	if b.hi != nil {
		// Short runs need no second binary search.
		for i := first; i < min(first+4, last); i++ {
			c := n.compareKeyAt(i, b.hi)
			if c > 0 || c == 0 && !b.hiInc {
				return i
			}
		}
		if last-first > 4 {
			var equal bool
			last, equal = n.search(b.hi)
			if equal && b.hiInc {
				last++
			}
		}
	}
	return last
}

// rangeEntries returns the (key, row) pairs whose key lies within the bound, in ascending key
// order — a bounded in-order traversal that binary-searches each interior node's child window (the
// children whose separator span can overlap the bound — childWindow) and each leaf's in-bound entry
// window (entryWindow), then walks only those, so only overlapping leaves fault through src. The
// unbounded bound walks the whole tree (identical to inorder).
func (m *pMap) rangeEntries(b keyBound, src leafSource) ([][]byte, []storedRow, error) {
	keys, vals, _, err := m.rangeEntriesCounted(b, src)
	return keys, vals, err
}

// rangeEntriesCounted is rangeEntries plus the number of B+tree nodes the bounded traversal
// visits — the page_read count overlapNodeCount would return, observed during the ONE windowed
// walk instead of a second counting descent (the visited sets are identical by construction:
// both window with childWindow). The old two-form masked/unmasked reconstruction seam is
// collapsed (bplus-reshape.md B4): a Packed leaf's reconstruction is uniformly lazy, so a
// reconstruction mask no longer exists — the query's touched set survives as the cost basis + the
// scan layer's resolve prefetch, and a missed value resolves on touch (the demand-fault backstop).
func (m *pMap) rangeEntriesCounted(b keyBound, src leafSource) ([][]byte, []storedRow, int, error) {
	var keys [][]byte
	var vals []storedRow
	nodes := 0
	var walk func(n *pnode) error
	walk = func(n *pnode) error {
		nodes++
		if n.isLeaf() {
			ef, el := b.entryWindow(n)
			for i := ef; i < el; i++ {
				row, err := n.rowAt(i)
				if err != nil {
					return err
				}
				vals = append(vals, row)
			}
			keys = n.keysRange(ef, el, keys)
			return nil
		}
		cf, cl := b.childWindow(n)
		for i := cf; i <= cl; i++ {
			child, err := resolveChild(n.children[i], src)
			if err != nil {
				return err
			}
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	if m.root != nil {
		if err := walk(m.root); err != nil {
			return nil, nil, 0, err
		}
	}
	return keys, vals, nodes, nil
}

// foldScan walks the bounded scan calling visit(n, i) for each admitted leaf record i (in scan / key
// order) of the leaf n it belongs to, faulting leaves via src — the columnar lanes' walk
// (packed-leaf.md §11 Tracks A2–A4): visit reads each record's touched columns (via n.colAt, or their
// stored bytes) instead of reconstructing a row. It visits the IDENTICAL nodes rangeEntriesCounted
// does and returns (rowCount, nodeCount), so the caller charges the identical page_read /
// storage_row_read. Errors preserve the partial counts for cancellation accounting.
func (m *pMap) foldScan(b keyBound, src leafSource, visit func(n *pnode, i int) error) (rowCount, nodes int, err error) {
	return m.foldScanWithLeaf(b, src, nil, visit)
}

// A leaf fold consumes a prefix of [first, last) and reports how many records it
// visited. Returning zero declines the leaf. The usual record callback covers
// any remainder, with the same tree walk and page accounting on either path.
type leafFold func(n *pnode, first, last int) (int, error)

func (m *pMap) foldScanWithLeaf(b keyBound, src leafSource, leaf leafFold, visit func(n *pnode, i int) error) (rowCount, nodes int, err error) {
	// The same read-ahead hints as scanRange, so a page client fetches a lane's leaves in batches
	// (page-service.md §5.3).
	ahead := &leafReadAhead{window: 1}
	var walk func(n *pnode) error
	walk = func(n *pnode) error {
		nodes++
		if n.isLeaf() {
			ef, el := b.entryWindow(n)
			if leaf != nil && ef < el {
				count, e := leaf(n, ef, el)
				rowCount += count
				if e != nil {
					return e
				}
				ef += count
			}
			for i := ef; i < el; i++ {
				rowCount++
				if e := visit(n, i); e != nil {
					return e
				}
			}
			return nil
		}
		cf, cl := b.childWindow(n)
		hinted := 0
		for i := cf; i <= cl; i++ {
			if hinted == 0 {
				from := i
				hinted = ahead.hint(n, func(k int) (int, bool) { return from + k, from+k <= cl }, src)
			}
			hinted--
			child, e := resolveChild(n.children[i], src)
			if e != nil {
				return e
			}
			if e := walk(child); e != nil {
				return e
			}
		}
		return nil
	}
	if m.root != nil {
		if e := walk(m.root); e != nil {
			return rowCount, nodes, e
		}
	}
	return rowCount, nodes, nil
}

// overlapNodeCount is the number of B+tree nodes a bounded scan over b visits — the page_read it
// charges (spec/design/cost.md §3). It mirrors rangeEntries' traversal exactly (same childWindow
// prune, root always visited), counting an OnDisk leaf as one node WITHOUT faulting it (the
// resident-skeleton dividend, pager.md §5). The unbounded bound returns nodeCount() (every node
// overlaps), so a full scan's cost is unchanged.
func (m *pMap) overlapNodeCount(b keyBound) int {
	var count func(n *pnode) int
	count = func(n *pnode) int {
		if n.isLeaf() {
			return 1
		}
		total := 1
		cf, cl := b.childWindow(n)
		for i := cf; i <= cl; i++ {
			if ch := n.children[i]; ch.node != nil {
				total += count(ch.node)
			} else {
				total++
			}
		}
		return total
	}
	if m.root == nil {
		return 0
	}
	return count(m.root)
}

// scanRange visits the (key, row) pairs within the bound, in ascending key order, calling visit per
// in-bound row. visit returns (continue, error): a false `continue` STOPS the traversal — and because
// the traversal faults a leaf only when it descends into it, leaves past the stop point are never
// faulted (the LIMIT short-circuit is genuine, not a post-hoc truncation — spec/design/cost.md §3
// "LIMIT short-circuit"). Like rangeEntries it prunes non-overlapping subtrees; unlike it, it streams
// (one row at a time, no Vec) so a bounded result holds ~one leaf resident.
func (m *pMap) scanRange(b keyBound, src leafSource, visit func(key []byte, row storedRow) (bool, error)) error {
	ahead := &leafReadAhead{window: 1}
	var walk func(n *pnode) (bool, error)
	walk = func(n *pnode) (bool, error) {
		if n.isLeaf() {
			ef, el := b.entryWindow(n)
			var kc keyChunk
			for i := ef; i < el; i++ {
				row, err := n.rowAt(i)
				if err != nil {
					return false, err
				}
				cont, err := visit(kc.at(n, i, ef, el, false), row)
				if err != nil || !cont {
					return cont, err
				}
			}
			return true, nil
		}
		cf, cl := b.childWindow(n)
		hinted := 0
		for i := cf; i <= cl; i++ {
			if hinted == 0 {
				from := i
				hinted = ahead.hint(n, func(k int) (int, bool) { return from + k, from+k <= cl }, src)
			}
			hinted--
			child, err := resolveChild(n.children[i], src)
			if err != nil {
				return false, err
			}
			if cont, err := walk(child); err != nil || !cont {
				return cont, err
			}
		}
		return true, nil
	}
	if m.root == nil {
		return nil
	}
	_, err := walk(m.root)
	return err
}

// scanRangeRev is scanRange in reverse: it visits the in-bound (key, row) pairs in DESCENDING key
// order — the exact reverse of scanRange's row sequence — for a DESC reverse scan (spec/design/
// cost.md §3 "ORDER BY satisfied by primary-key order"). It windows with the same childWindow/
// entryWindow prune (so the visited-node set and page_read cost match), and stops the moment visit
// returns a false `continue` without faulting leaves past the stop point (a reverse top-N faults
// from the high end). An interior node walks its windowed children from cl down to cf.
func (m *pMap) scanRangeRev(b keyBound, src leafSource, visit func(key []byte, row storedRow) (bool, error)) error {
	ahead := &leafReadAhead{window: 1}
	var walk func(n *pnode) (bool, error)
	walk = func(n *pnode) (bool, error) {
		if n.isLeaf() {
			ef, el := b.entryWindow(n)
			var kc keyChunk
			for i := el - 1; i >= ef; i-- {
				row, err := n.rowAt(i)
				if err != nil {
					return false, err
				}
				cont, err := visit(kc.at(n, i, ef, el, true), row)
				if err != nil || !cont {
					return cont, err
				}
			}
			return true, nil
		}
		cf, cl := b.childWindow(n)
		hinted := 0
		for i := cl; i >= cf; i-- {
			if hinted == 0 {
				from := i
				hinted = ahead.hint(n, func(k int) (int, bool) { return from - k, from-k >= cf }, src)
			}
			hinted--
			child, err := resolveChild(n.children[i], src)
			if err != nil {
				return false, err
			}
			if cont, err := walk(child); err != nil || !cont {
				return cont, err
			}
		}
		return true, nil
	}
	if m.root == nil {
		return nil
	}
	_, err := walk(m.root)
	return err
}

// scanFrame is one node on a rangeCursor's explicit traversal stack: the node and the half-open span
// [lo, hi) of positions still to process. A LEAF's positions are its in-bound record indices (its
// entry window). An INTERIOR node's positions are its overlapping child indices (its child window) —
// interior nodes emit nothing (records are leaf-only, v24), so the frame only descends. Reversal
// consumes [lo, hi) from the back, with no separate forward/reverse logic.
type scanFrame struct {
	node   *pnode
	isLeaf bool
	lo, hi int
	// win is the leaf's entry window [win0, win1) and keys the keys the cursor emits from it.
	win0, win1 int
	keys       keyChunk
	// hinted counts the descents into this interior's children still covered by its last read-ahead
	// hint.
	hinted int
}

func newScanFrame(n *pnode, b keyBound) scanFrame {
	if n.isLeaf() {
		ef, el := b.entryWindow(n)
		return scanFrame{node: n, isLeaf: true, lo: ef, hi: el, win0: ef, win1: el}
	}
	cf, cl := b.childWindow(n)
	return scanFrame{node: n, isLeaf: false, lo: cf, hi: cl + 1}
}

func (fr *scanFrame) take(reverse bool) int {
	if reverse {
		fr.hi--
		return fr.hi
	}
	fr.lo++
	return fr.lo - 1
}

// endpointKey visits only the edge of a bounded interval. Borrow a
// single key without reconstructing a chunk of neighboring entries.
func (n *pnode) endpointKey(b keyBound, src leafSource, reverse bool) ([]byte, error) {
	fr := newScanFrame(n, b)
	for fr.lo < fr.hi {
		pos := fr.take(reverse)
		if fr.isLeaf {
			return n.keyAt(pos), nil
		}
		child, err := resolveChild(n.children[pos], src)
		if err != nil {
			return nil, err
		}
		if key, err := child.endpointKey(b, src, reverse); err != nil || key != nil {
			return key, err
		}
	}
	return nil, nil
}

// rangeCursor is a PULL (stateful) cursor over a pMap's (key, row) pairs within a keyBound, in
// ascending (reverse=false) or descending (reverse=true) key order — the pull-model equivalent of
// scanRange / scanRangeRev (the S2 pull B+tree scan cursor, spec/design/streaming.md §3/§5). Where
// scanRange PUSHES each row to a visit callback and owns the control flow, this cursor lets the
// CALLER own it: each next() yields the next in-bound pair, advancing an explicit frame stack over
// the persistent map. That is the VDBE-forward shape (streaming.md §3): a stateful next/rewind cursor
// a future bytecode VM can drive, where a push callback cannot.
//
// It yields the EXACT same sequence as scanRange (reverse=false) / scanRangeRev (reverse=true) — same
// rows, same order, faulting a clean leaf through src only when the traversal descends into it, so a
// caller that stops pulling early faults no leaves past where it stopped (the genuine LIMIT short-
// circuit, cost.md §3). The yielded row is the stored slice (a reference, like scanRange's callback
// and rangeEntries' appended rows); the Go GC keeps a faulted leaf's backing array alive as long as a
// pulled row references it, even after the buffer pool evicts the leaf (pager.md §4).
type rangeCursor struct {
	stack   []scanFrame
	bound   keyBound
	src     leafSource
	reverse bool
	ahead   leafReadAhead
}

// rangeCursor returns a pull cursor over the (key, row) pairs within b. The first node on the stack is
// the root (always resident); descendants fault through src on descent. See rangeCursor (the type).
func (m *pMap) rangeCursor(b keyBound, src leafSource, reverse bool) *rangeCursor {
	// The cursor retains the current root after this call. Invalidate its generation before capturing
	// the first frame so a later write through the same working map path-copies the pinned path.
	m.freezeMutationGeneration()
	c := &rangeCursor{bound: b, src: src, reverse: reverse, ahead: leafReadAhead{window: 1}}
	if m.root != nil {
		c.stack = append(c.stack, newScanFrame(m.root, b))
	}
	return c
}

// next yields the next in-bound (key, row), or ok=false when the traversal is exhausted. Each call
// advances the frame stack until it emits a leaf row, descends into (and faults) a child, or pops an
// exhausted frame.
func (c *rangeCursor) next() (key []byte, row storedRow, ok bool, err error) {
	return c.nextInto(nil)
}

// nextInto optionally fills a caller-owned row, valid until that caller reuses it.
// A nil destination keeps next's existing ownership contract. Traversal and decode
// order are identical; in particular no column decode moves past the scan guard.
func (c *rangeCursor) nextInto(dst *storedRow) (key []byte, row storedRow, ok bool, err error) {
	fr, err := c.nextLeaf()
	if err != nil || fr == nil {
		return nil, nil, false, err
	}
	p := fr.take(c.reverse)
	if dst == nil {
		row, err = fr.node.rowAt(p)
	} else if pk, at := fr.node.stored(p); pk != nil {
		row, err = pk.rowInto(at, *dst)
	} else {
		// Decoded leaves belong to the immutable snapshot. Never resolve or
		// overwrite their shared row in place.
		row = append((*dst)[:0], fr.node.vals[at]...)
	}
	if err != nil {
		return nil, nil, false, err
	}
	if dst != nil {
		*dst = row
	}
	return fr.keys.at(fr.node, p, fr.win0, fr.win1, c.reverse), row, true, nil
}

// nextLeaf positions the cursor at the next nonempty leaf window without
// consuming a record. The returned frame is valid until the next descent.
func (c *rangeCursor) nextLeaf() (*scanFrame, error) {
	for len(c.stack) > 0 {
		// &c.stack[top] is mutated before any append reslices the stack, so no stale pointer is
		// used across a reallocation (the loop re-fetches the top each iteration).
		fr := &c.stack[len(c.stack)-1]
		if fr.lo >= fr.hi {
			c.stack = c.stack[:len(c.stack)-1]
			continue
		}
		if fr.isLeaf {
			return fr, nil
		}
		p := fr.take(c.reverse)
		if fr.hinted == 0 {
			if c.reverse {
				lo := fr.lo
				fr.hinted = c.ahead.hint(fr.node, func(k int) (int, bool) { return p - k, p-k >= lo }, c.src)
			} else {
				hi := fr.hi
				fr.hinted = c.ahead.hint(fr.node, func(k int) (int, bool) { return p + k, p+k < hi }, c.src)
			}
		}
		fr.hinted--
		child, e := resolveChild(fr.node.children[p], c.src)
		if e != nil {
			return nil, e
		}
		c.stack = append(c.stack, newScanFrame(child, c.bound))
	}
	return nil, nil
}

// insOut is the result of inserting into a subtree: a whole rebuilt node, or a node that overflowed
// and split into left, a SEPARATOR key for the parent, and right. A leaf split COPIES the right
// leaf's first routing key up (no record leaves the leaf level); an interior split PUSHES its median
// separator up (format.md "Fan-out").
type insOut struct {
	whole *pnode // non-nil ⇒ no split
	left  *pnode
	sep   []byte
	right *pnode
	// more is the further nodes of a multi-way split (format.md "Multi-way split"), each with the
	// separator before it. Empty for a two-way split.
	more []splitPiece
}

// splitPiece is one further node of a multi-way split and the separator that precedes it.
type splitPiece struct {
	sep  []byte
	node *pnode
}

// joinSplit prepends left and sep to a split of the remaining entries.
func joinSplit(left *pnode, sep []byte, rest insOut) insOut {
	if rest.whole != nil {
		return insOut{left: left, sep: sep, right: rest.whole}
	}
	more := make([]splitPiece, 0, 1+len(rest.more))
	more = append(more, splitPiece{sep: rest.sep, node: rest.right})
	more = append(more, rest.more...)
	return insOut{left: left, sep: sep, right: rest.left, more: more}
}

// absorbSplit replaces child i of an interior's vectors with the nodes of sub's split and inserts
// its separators. It returns the new vectors and the index of the last separator inserted.
func absorbSplit(keys [][]byte, children []childRef, i int, sub insOut) ([][]byte, []childRef, int) {
	keys = insertKeyAtMutable(keys, i, sub.sep)
	children[i] = residentRef(sub.left)
	children = insertChildAtMutable(children, i+1, residentRef(sub.right))
	for j, p := range sub.more {
		keys = insertKeyAtMutable(keys, i+1+j, p.sep)
		children = insertChildAtMutable(children, i+2+j, residentRef(p.node))
	}
	return keys, children, i + len(sub.more)
}

// splitPoint is the kind-shared split decision (format.md "Split point"): given the per-boundary
// leftpayload/rightpayload functions over m in [mLo, mHi], pick
// m = rightEdge ? m_max : clamp(min(m_balanced, m_max), m_min, m_max), or ok=false when no m in the
// range keeps both sides fitting (the interior merge-abandon case — unreachable on the insert path,
// format.md "Why the record cap"). leftpayload is nondecreasing in m and rightpayload nonincreasing,
// so both bounds scan cleanly; the ranges are tiny (page fan-out), so a linear scan is clearest.
func splitPoint(mLo, mHi, payload, cap int, rightEdge bool, leftpayload, rightpayload func(int) int) (int, bool) {
	mMax, haveMax := 0, false
	for m := mLo; m <= mHi; m++ {
		if leftpayload(m) <= cap {
			mMax, haveMax = m, true
		} else {
			break
		}
	}
	if !haveMax {
		return 0, false
	}
	mMin, haveMin := 0, false
	for m := mHi; m >= mLo; m-- {
		if rightpayload(m) <= cap {
			mMin, haveMin = m, true
		} else {
			break
		}
	}
	if !haveMin || mMin > mMax {
		return 0, false
	}
	if rightEdge {
		return mMax, true
	}
	mBalanced := mMax
	for m := mLo; m <= mHi; m++ {
		if 2*leftpayload(m) >= payload {
			mBalanced = m
			break
		}
	}
	m := mBalanced
	if m > mMax {
		m = mMax
	}
	if m < mMin {
		m = mMin
	}
	return m, true
}

// splitPointRunning is splitPoint for a leaf with no symbol table, over running facts instead of
// per-boundary tables: one pass up from the first row while the left half fits, one pass down from
// the last while the right half does. Both half sizes are monotone in m, so the passes stop at the
// first boundary that does not fit; the balanced boundary, when it lies past the last fitting one, is
// clamped to it either way. Unless full is set, the passes are cut short: the left one stops at the
// balanced boundary and the right half is measured there alone, which gives the same boundary
// whenever that half fits (it is then at or past the lowest fitting boundary).
func splitPointRunning(keys [][]byte, vals []storedRow, items [][]dictItem, scans []dictScan, prefix []int, payload int, cap pageCap, shape leafShape, rightEdge, full bool) (int, bool) {
	n := len(keys)
	total := prefix[n]
	fors := make([]forRange, len(shape.forCols))
	for j, fc := range shape.forCols {
		fors[j] = newRunsRange(fc.w) // PROTOTYPE (leaf_runs.go)
	}
	facts := make([]colFacts, len(shape.itemCols))
	nulls := make([]bool, len(shape.itemCols))
	headers := make([]int, len(shape.itemCols))
	for j := range headers {
		headers[j] = inlineHeaderLen
	}
	reset := func() {
		clear(fors)
		for j, fc := range shape.forCols {
			fors[j] = newRunsRange(fc.w)
			if fors[j].pos != nil {
				fors[j].pos.bk = nil // the down pass measures blocks forward (saved)
			}
		}
		clear(facts)
		clear(nulls)
	}
	// add takes row i into the running half; up says the half grows from the first row.
	add := func(i int, up bool) {
		for j, fc := range shape.forCols {
			if v := vals[i][fc.col]; !v.IsNull() {
				fors[j].add(forSlot(fc, v))
			} else {
				fors[j].addNull()
			}
		}
		for j, c := range shape.itemCols {
			f := &facts[j]
			if items == nil {
				// A distinct group with no array column: a value is NULL or its own entry.
				if !vals[i][c].IsNull() {
					f.d++
				} else if !nulls[j] {
					nulls[j] = true
					f.d++
				}
				continue
			}
			it := items[i][j]
			if shape.itemDict[j] {
				switch it.kind {
				case dictNull:
					if !nulls[j] {
						nulls[j] = true
						f.d++
					}
				case dictOwn:
					f.d++
				default:
					// A value repeats one already in the half exactly when it is not the first of
					// its payload (growing up) or not the last (growing down). A distinct group has
					// no flags: nothing repeats.
					fresh := true
					if sc := scans[j]; sc.first != nil {
						fresh = sc.first[i]
						if !up {
							fresh = sc.last[i]
						}
					}
					if fresh {
						f.d++
					} else {
						f.dup += headers[j] + len(it.payload)
					}
				}
			}
			if w := shape.itemArr[j]; w != 0 {
				f.arr.add(it, w)
			}
		}
	}
	// saved is the content saving of the running half: count rows, starting at row lo.
	saved := func(count, lo int) int {
		s := 0
		for j, fc := range shape.forCols {
			x := forSaving(count, fc.w, fors[j])
			if leafBlocks > 0 && lo > 0 {
				// PROTOTYPE (leaf_blocks.go): a right half's blocks start at its own first row, so they
				// are measured forward from it rather than kept as the half grows downward.
				a := newBlocksAcc(fc.w)
				for i := lo; i < n; i++ {
					if v := vals[i][fc.col]; !v.IsNull() {
						a.push(forSlot(fc, v), true)
					} else {
						a.push(0, false)
					}
				}
				if b := a.saving(); b > x {
					x = b
				}
			}
			s += x
		}
		for j := range shape.itemCols {
			if shape.itemArr[j] != 0 || shape.itemTab[j] != nil {
				s += itemSaving(shape, j, count, facts[j], nil, true)
			} else if shape.itemDict[j] {
				s += dictSaving(count, facts[j].d, facts[j].dup)
			}
		}
		return s
	}
	mMax, mBalanced := 0, 0
	// PROTOTYPE (leaf_slack.go): a right-edge split leaves the left leaf at most C - slack full.
	slackLim, mSlack := cap.c, 0
	if rightEdge && leafSlack > 0 {
		slackLim = cap.c - cap.c/leafSlack
	}
	for m := 1; m <= n-1; m++ {
		add(m-1, true)
		// A half is no larger than its records and overhead (a one-key prefix costs up to two
		// bytes), so a boundary whose bound decides neither test is not measured.
		if bound := prefix[m] + leafOverhead(m, shape) + 2; bound <= slackLim && (mBalanced != 0 || 2*bound < payload) {
			mMax, mSlack = m, m
			continue
		}
		left := prefix[m] + leafOverhead(m, shape) - leafPrefixSaving(m, keys[0], keys[m-1]) - saved(m, 0)
		if left > cap.c {
			break
		}
		if left <= slackLim {
			mSlack = m
		}
		mMax = m
		if mBalanced == 0 && 2*left >= payload {
			mBalanced = m
			if !rightEdge && !full {
				break // the balanced boundary is the answer when the right half fits there
			}
		}
	}
	if mMax == 0 {
		return 0, false
	}
	reset()
	if !full {
		// The right half is measured once, at the boundary the left pass chose. It fits there in
		// all but rare leaves; the full passes serve those.
		m := mMax
		if !rightEdge && mBalanced != 0 {
			m = mBalanced
		}
		if rightEdge && mSlack > 0 {
			m = mSlack
		}
		for i := n - 1; i >= m; i-- {
			add(i, false)
		}
		right := total - prefix[m] + leafOverhead(n-m, shape) - leafPrefixSaving(n-m, keys[m], keys[n-1]) - saved(n-m, m)
		if right <= cap.c {
			return m, true
		}
		return splitPointRunning(keys, vals, items, scans, prefix, payload, cap, shape, rightEdge, true)
	}
	mMin := 0
	for m := n - 1; m >= 1; m-- {
		add(m, false)
		right := total - prefix[m] + leafOverhead(n-m, shape) - leafPrefixSaving(n-m, keys[m], keys[n-1]) - saved(n-m, m)
		if right > cap.c {
			break
		}
		mMin = m
	}
	if mMin == 0 || mMin > mMax {
		return 0, false
	}
	m := mMax
	if !rightEdge && mBalanced != 0 {
		m = mBalanced
	}
	if rightEdge && mSlack > 0 {
		m = mSlack
	}
	if m < mMin {
		m = mMin
	}
	return m, true
}

// sharedGroup is the distinct group two leaves both belong to with exact facts, or nil.
func sharedGroup(left, right *pnode) *distinctGroup {
	ls, rs := left.sizes, right.sizes
	if ls == nil || rs == nil || ls.group == nil || ls.group != rs.group {
		return nil
	}
	if ls.n != left.keyLen() || rs.n != right.keyLen() || ls.frozen != 0 || rs.frozen != 0 {
		return nil
	}
	return ls.group
}

// anyDups reports whether any scanned dictionary column repeats a payload.
func anyDups(scans []dictScan) bool {
	for _, sc := range scans {
		if sc.dups {
			return true
		}
	}
	return false
}

// Only the term and maximum determine run order in a GIN entry tree.
// Copy up that prefix when splitting leaves. Interior splits promote the
// stored separator unchanged.
func (shape leafShape) separator(key []byte) ([]byte, error) {
	if !shape.gin {
		return key, nil
	}
	end, _, err := ginStoredHeader(key)
	if err != nil {
		return nil, err
	}
	return key[:end:end], nil
}

// buildLeaf builds a leaf from its parts; if its payload overflows cap, it splits 2-way COPY-UP
// (format.md "Leaf split"): the left leaf keeps records [0, m), the right leaf [m, N), and the
// separator is copied up from keys[m] (the right leaf's first key). edited is the index of the
// just-inserted/replaced record (-1 for the delete path's merge-overflow, which splits balanced). A
// leaf with a single over-cap record is left whole (defensive — the oversize surfaces as 0A000 when
// serialized).
func buildLeaf(keys [][]byte, vals []storedRow, weights []uint32, cap pageCap, shape leafShape, edited int, owner *mutationGeneration, prior []*symTable, group *distinctGroup) (insOut, error) {
	n := len(keys)
	payload := 0
	for _, w := range weights {
		payload += int(w)
	}
	wsum := payload
	payload += leafOverhead(n, shape)
	var tabs []*symTable
	var items [][]dictItem
	var sz *leafSizes
	var scans []dictScan
	if payload > cap.c && n >= 2 {
		payload -= leafPrefixSaving(n, keys[0], keys[n-1])
		// The tables the leaf had (prior) are kept while it fits under them. When it overflows under
		// them, a column whose payload has grown enough since its table was trained is trained again
		// (trainTabs); the others keep their tables into the split.
		if group != nil && !shape.hasSym && !shape.hasSymCol {
			// The rows come from leaves of one distinct group (mergeAt): no dictionary payload
			// repeats, so nothing is hashed, and with no array column no row is classified.
			if leafSizesCheck.Load() && anyDups(scanDicts(shape, allRowItems(shape, cap, keys, vals))) {
				panic("BUG: a repeated payload in a distinct group")
			}
			if shape.hasItemArr() {
				items = allRowItems(shape, cap, keys, vals)
			}
			scans = make([]dictScan, len(shape.itemCols))
			sz = leafSizesScanned(shape, vals, items, scans, 0, n)
		} else if items = allRowItems(shape, cap, keys, vals); !shape.hasSym && !shape.hasSymCol {
			group = nil
			scans = scanDicts(shape, items)
			sz = leafSizesScanned(shape, vals, items, scans, 0, n)
			if !anyDups(scans) {
				group = new(distinctGroup)
			}
		} else {
			group = nil
			sz = leafSizesOf(shape, vals, items, prior, prior == nil)
		}
		if (prior != nil || leafSymHybrid) && shape.hasSym && payload-sz.saving(shape, true) > cap.c {
			if fresh, changed := trainTabs(shape, items, prior); changed {
				sz = leafSizesOf(shape, vals, items, fresh, false)
			}
		}
		tabs = sz.tabs
		payload -= sz.saving(shape, true)
		sz.group = group
	}
	if payload <= cap.c || n < 2 {
		whole := &pnode{keys: keys, vals: vals, weights: weights, owner: owner, symTabs: tabs}
		if owner != nil {
			whole.sizes = sz // a dirty node is its writer's alone
		}
		if leafLazy.Load() {
			whole.wsum, whole.wsumOK = wsum, true
		}
		return insOut{whole: whole}, nil
	}
	prefix := make([]int, n+1)
	for i, w := range weights {
		prefix[i+1] = prefix[i] + int(w)
	}
	total := prefix[n]
	fastM, fastOK := -1, false
	var fastOut *insOut
	if scans != nil {
		// No symbol table: the split point is found with running facts, visiting only the rows the
		// rule looks at. When no two halves fit, the tables below serve the multi-way split.
		m, ok := splitPointRunning(keys, vals, items, scans, prefix, payload, cap, shape, edited == n-1, false)
		fastM, fastOK = m, ok
		if ok {
			sep, err := shape.separator(keys[m])
			if err != nil {
				return insOut{}, err
			}
			out := insOut{
				left:  &pnode{keys: cloneKeys(keys[:m]), vals: cloneVals(vals[:m]), weights: cloneWeights(weights[:m]), owner: owner},
				sep:   sep,
				right: &pnode{keys: cloneKeys(keys[m:]), vals: cloneVals(vals[m:]), weights: cloneWeights(weights[m:]), owner: owner},
			}
			if owner != nil && !anyDups(scans) {
				// No payload repeats in the leaf, so none does in a half: each half's facts are
				// counted without a lookup, and its writer keeps them.
				// The halves are one distinct group: a later merge of the two hashes nothing.
				out.left.sizes = leafSizesScanned(shape, vals, items, scans, 0, m)
				out.right.sizes = leafSizesScanned(shape, vals, items, scans, m, n)
				out.left.sizes.group, out.right.sizes.group = group, group
			}
			if !leafSizesCheck.Load() {
				return out, nil
			}
			fastOut = &out // returned once the tabled rule below agrees
		}
		if items == nil {
			items = allRowItems(shape, cap, keys, vals) // the tabled rule below classifies rows
		}
	}
	// PROTOTYPE (leaf_narrow.go): each half stores its own shared key prefix. Both stay monotone in m:
	// a key added to a half adds at least its suffix, and the half's prefix can only shorten.
	// Base-plus-offsets columns: the span of each column's present values over every prefix and
	// suffix of the rows, so each candidate half is measured in O(columns). Still monotone: a row
	// added to a half adds at least its offsets, and a column's offset width can only widen.
	pre := make([][]forRange, len(shape.forCols))
	suf := make([][]forRange, len(shape.forCols))
	for j, fc := range shape.forCols {
		pre[j], suf[j] = make([]forRange, n+1), make([]forRange, n+1)
		for i := 0; i < n; i++ {
			pre[j][i+1] = pre[j][i]
			if v := vals[i][fc.col]; !v.IsNull() {
				pre[j][i+1].add(forSlot(fc, v))
			}
		}
		for i := n - 1; i >= 0; i-- {
			suf[j][i] = suf[j][i+1]
			if v := vals[i][fc.col]; !v.IsNull() {
				suf[j][i].add(forSlot(fc, v))
			}
		}
	}
	// Item columns: each column's facts over every prefix and suffix, under the tables trained above.
	dpre := make([][]colFacts, len(shape.itemCols))
	dsuf := make([][]colFacts, len(shape.itemCols))
	if len(shape.itemCols) > 0 {
		for j, c := range shape.itemCols {
			dpre[j], dsuf[j] = make([]colFacts, n+1), make([]colFacts, n+1)
			var fwd, back colAcc
			fwd.dict.addOnly, back.dict.addOnly = true, true
			for i := 0; i < n; i++ {
				fwd.add(shape, j, items[i][j], leafOrColTab(shape, tabs, j, c))
				dpre[j][i+1] = fwd.f
			}
			for i := n - 1; i >= 0; i-- {
				back.add(shape, j, items[i][j], leafOrColTab(shape, tabs, j, c))
				dsuf[j][i] = back.f
			}
		}
	}
	// PROTOTYPE (leaf_runs.go): each column's runs saving over every prefix and suffix.
	var preRuns, sufRuns [][]int
	if leafPositional() || leafPFOR != 0 {
		preRuns, sufRuns = make([][]int, len(shape.forCols)), make([][]int, len(shape.forCols))
		for j, fc := range shape.forCols {
			push := func(a *runsAcc, i int) {
				if v := vals[i][fc.col]; !v.IsNull() {
					a.push(forSlot(fc, v), true)
				} else {
					a.push(0, false)
				}
			}
			preRuns[j], sufRuns[j] = make([]int, n+1), make([]int, n+1)
			if leafPFOR != 0 {
				// PROTOTYPE (leaf_pfor.go): the patched region's saving over every prefix and suffix,
				// from one running accumulator each way (the spans above carry no PFOR facts).
				a, b := newPforAcc(), newPforAcc()
				for i := 0; i < n; i++ {
					if v := vals[i][fc.col]; !v.IsNull() {
						a.add(forSlot(fc, v))
					}
					preRuns[j][i+1] = a.saving(i+1, fc.w)
				}
				for i := n - 1; i >= 0; i-- {
					if v := vals[i][fc.col]; !v.IsNull() {
						b.add(forSlot(fc, v))
					}
					sufRuns[j][i] = b.saving(n-i, fc.w)
				}
			}
			if leafRuns != leafRunsOff {
				a := newRunsAcc(fc.w)
				for i := 0; i < n; i++ {
					push(a, i)
					preRuns[j][i+1] = max(preRuns[j][i+1], a.saving())
				}
				b := newRunsAcc(fc.w)
				for i := n - 1; i >= 0; i-- {
					push(b, i)
					sufRuns[j][i] = max(sufRuns[j][i], b.saving())
				}
			}
			if leafBlocks > 0 {
				// PROTOTYPE (leaf_blocks.go): blocks start at a half's first row.
				pushB := func(a *blocksAcc, i int) {
					if v := vals[i][fc.col]; !v.IsNull() {
						a.push(forSlot(fc, v), true)
					} else {
						a.push(0, false)
					}
				}
				a := newBlocksAcc(fc.w)
				for i := 0; i < n; i++ {
					pushB(a, i)
					preRuns[j][i+1] = max(preRuns[j][i+1], a.saving())
				}
				for m := 1; m < n; m++ {
					b := newBlocksAcc(fc.w)
					for i := m; i < n; i++ {
						pushB(b, i)
					}
					sufRuns[j][m] = max(sufRuns[j][m], b.saving())
				}
			}
		}
	}
	forSaved := func(count int, at int, spans [][]forRange, facts [][]colFacts, runs [][]int) int {
		total := 0
		for j, fc := range shape.forCols {
			r := spans[j][at]
			s := forSaving(count, fc.w, r)
			if runs != nil && runs[j][at] > s {
				s = runs[j][at]
			}
			total += s
		}
		for j, c := range shape.itemCols {
			total += itemSaving(shape, j, count, facts[j][at], tabFor(tabs, c), true)
		}
		return total
	}
	leftpayload := func(m int) int {
		return prefix[m] + leafOverhead(m, shape) - leafPrefixSaving(m, keys[0], keys[m-1]) - forSaved(m, m, pre, dpre, preRuns)
	}
	rightpayload := func(m int) int {
		return total - prefix[m] + leafOverhead(n-m, shape) - leafPrefixSaving(n-m, keys[m], keys[n-1]) - forSaved(n-m, m, suf, dsuf, sufRuns)
	}
	// A half keeps the tables only when it does not fit without them (it was measured under them).
	halfTabs := func(lo, hi int) []*symTable {
		if tabs == nil || prefix[hi]-prefix[lo]+leafOverhead(hi-lo, shape) <= cap.c {
			return nil
		}
		return tabs
	}
	m, ok := splitPoint(1, n-1, payload, cap.c, edited == n-1, leftpayload, rightpayload)
	if ok && edited == n-1 && leafSlack > 0 {
		// PROTOTYPE (leaf_slack.go): the largest left leaf within C - C/d, when one is.
		for k := m; k >= 1; k-- {
			if leftpayload(k) <= cap.c-cap.c/leafSlack {
				if rightpayload(k) <= cap.c {
					m = k
				}
				break
			}
		}
	}
	if fastM >= 0 && (fastOK != ok || (ok && fastM != m)) {
		panic(fmt.Sprintf("BUG: the running split point is %d (%v), the tabled one %d (%v)", fastM, fastOK, m, ok))
	}
	if fastOut != nil {
		return *fastOut, nil
	}
	if !ok {
		// No two fitting halves (format.md "Multi-way split"): one changed record can widen a whole
		// leaf's encodings. The left leaf takes the largest fitting run and the rest splits again.
		mMax := 0
		for m := 1; m <= n-1 && leftpayload(m) <= cap.c; m++ {
			mMax = m
		}
		if mMax == 0 {
			// A single record that does not fit: leave the node whole (0A000 at serialize).
			return insOut{whole: &pnode{keys: keys, vals: vals, weights: weights, owner: owner}}, nil
		}
		left := &pnode{keys: cloneKeys(keys[:mMax]), vals: cloneVals(vals[:mMax]), weights: cloneWeights(weights[:mMax]), owner: owner, symTabs: halfTabs(0, mMax)}
		sep, err := shape.separator(keys[mMax])
		if err != nil {
			return insOut{}, err
		}
		rest, err := buildLeaf(cloneKeys(keys[mMax:]), cloneVals(vals[mMax:]), cloneWeights(weights[mMax:]), cap, shape, edited-mMax, owner, prior, nil)
		if err != nil {
			return insOut{}, err
		}
		return joinSplit(left, sep, rest), nil
	}
	sep, err := shape.separator(keys[m])
	if err != nil {
		return insOut{}, err
	}
	return insOut{
		left:  &pnode{keys: cloneKeys(keys[:m]), vals: cloneVals(vals[:m]), weights: cloneWeights(weights[:m]), owner: owner, symTabs: halfTabs(0, m)},
		sep:   sep,
		right: &pnode{keys: cloneKeys(keys[m:]), vals: cloneVals(vals[m:]), weights: cloneWeights(weights[m:]), owner: owner, symTabs: halfTabs(m, n)},
	}, nil
}

// buildInterior builds an interior node from its parts; if its payload overflows cap, it splits
// 2-way PUSH-UP (format.md "Interior split"): the left node keeps separators [0, m) + children
// [0, m], separator m moves up, the right node keeps [m+1, N) + children [m+1, N]. With N = 2 (only
// reachable with near-cap separators) the split is pinned to m = 1, producing a legal N = 0 right
// interior (the degenerate fan-out contract). Returns ok=false when the node overflows and no valid
// split point exists — the caller (only the interior MERGE path can hit it) abandons the merge.
func buildInterior(keys [][]byte, children []childRef, cap pageCap, edited int, owner *mutationGeneration, multi bool) (insOut, bool) {
	n := len(keys)
	payload := interiorPayload(cap, keys)
	if payload <= cap.c || n < 2 {
		return insOut{whole: &pnode{keys: keys, children: children, owner: owner}}, true
	}
	var m int
	if n == 2 {
		// The degenerate pin (format.md "Interior split"): the left keeps sep[0] (fits, by the
		// minimum-fanout invariant), sep[1] moves up, the right is the legal N = 0 interior.
		m = 1
	} else {
		prefix := make([]int, n+1)
		for i, k := range keys {
			prefix[i+1] = prefix[i] + len(k)
		}
		total := prefix[n]
		ptr := cap.ptr()
		leftpayload := func(m int) int { return (ptr+4)*m + ptr + prefix[m] }
		rightpayload := func(m int) int { return (ptr+4)*(n-1-m) + ptr + (total - prefix[m+1]) }
		var ok bool
		m, ok = splitPoint(1, n-2, payload, cap.c, edited == n-1, leftpayload, rightpayload)
		if !ok {
			if !multi {
				return insOut{}, false
			}
			// Multi-way (format.md "Multi-way split"): the left node takes the largest fitting run,
			// its next separator moves up, and the rest splits again.
			mMax := 0
			for m := 1; m <= n-2 && leftpayload(m) <= cap.c; m++ {
				mMax = m
			}
			if mMax == 0 {
				// One separator that does not fit: leave the node whole (0A000 at serialize).
				return insOut{whole: &pnode{keys: keys, children: children, owner: owner}}, true
			}
			left := &pnode{keys: cloneKeys(keys[:mMax]), children: cloneChildren(children[:mMax+1]), owner: owner}
			rest, ok := buildInterior(cloneKeys(keys[mMax+1:]), cloneChildren(children[mMax+1:]), cap, edited-mMax-1, owner, true)
			if !ok {
				return insOut{}, false
			}
			return joinSplit(left, keys[mMax], rest), true
		}
	}
	return insOut{
		left:  &pnode{keys: cloneKeys(keys[:m]), children: cloneChildren(children[:m+1]), owner: owner},
		sep:   keys[m],
		right: &pnode{keys: cloneKeys(keys[m+1:]), children: cloneChildren(children[m+1:]), owner: owner},
	}, true
}

// nodeInsert is the recursive insert. It descends to the holding leaf (interior nodes only route,
// via childSlot); on overwrite it sets *old/*replaced and rebuilds with the value+weight replaced
// (which may now overflow). Splits propagate back up: a leaf split copies its boundary key up, an
// interior receiving a separator may push-split in turn.
func nodeInsert(n *pnode, key []byte, val storedRow, weight uint32, old *storedRow, replaced *bool, generation *mutationGeneration, src leafSource, cap pageCap, shape leafShape) (insOut, error) {
	if n.isLeaf() {
		i, found := n.search(key)
		if leafLazy.Load() && !ownedBy(n, generation) && (n.packed != nil || n.lazyBase != nil) {
			// PROTOTYPE (leaf_lazy.go): a packed leaf, or a lazy one an earlier generation built, is
			// copied without decoding its rows, and the copy is edited in place below.
			n = lazyCopy(n, generation)
		}
		// Only this active generation may own a dirty node. A clone/cursor/publication invalidates the
		// token before exposing an alias; a clean or old-generation node takes the path-copy fallback.
		if n.page == 0 && n.owner == generation && generation.active.Load() {
			n.trackWeight()
			if found {
				*replaced = true
				if n.lazyBase != nil {
					if old != nil {
						row, err := n.rowAt(i)
						if err != nil {
							return insOut{}, err
						}
						*old = row
					}
					n.replaceRow(i, key, val, weight, shape, cap)
				} else {
					p := n.pi(i)
					if old != nil {
						*old = n.vals[p]
					}
					if sz := n.sizes; sz != nil {
						// The facts follow the row: the old one out, the new one in.
						// Facts with a dictionary kept as distinct cannot take a row: they are dropped, and
						// the leaf is measured again only if its plain size no longer decides.
						if !sz.distinct && sz.n == n.rowCount() && sz.removeRow(shape, cap, key, n.vals[p]) {
							sz.addRow(shape, cap, key, val)
						} else {
							n.sizes = nil
						}
					}
					n.vals[p] = val
					n.wsum += int(weight) - int(n.weights[p])
					n.weights[p] = weight
				}
			} else {
				if sz := n.sizes; sz != nil && sz.distinct {
					n.sizes = nil // see the replacement above
				}
				if n.lazyBase != nil {
					n.rowSetChanged()
					if n.keys == nil {
						n.keys = make([][]byte, len(n.lazy))
						n.vals = make([]storedRow, len(n.lazy))
					}
				}
				n.editInsert(i, key, val, weight, generation)
				n.wsum += int(weight)
				if n.lazyBase != nil {
					if n.patchOK && !rowAllInline(shape, cap, key, val) {
						n.patchOK = false
					}
				}
				if n.sizes != nil {
					n.sizes.addRow(shape, cap, key, val)
				}
			}
			if n.payloadAtMost(cap.c, cap, shape) || n.keyLen() < 2 {
				return insOut{whole: n}, nil
			}
			n.closeGap()
			if n.lazyBase != nil {
				// A split needs every row.
				if err := n.materialize(); err != nil {
					return insOut{}, err
				}
			}
			// The unchanged builder selects the exact split point/separator. The edited node is
			// abandoned when the returned halves replace it, so handing it the vectors is safe.
			return buildLeaf(n.keys, n.vals, n.weights, cap, shape, i, generation, n.symTabs, nil)
		}
		keys, vals, weights, err := n.decodedParts()
		if err != nil {
			return insOut{}, err
		}
		if found {
			if old != nil {
				*old = vals[i]
			}
			*replaced = true
			vals[i] = val
			weights[i] = weight
		} else {
			keys = insertKeyAt(keys, i, key)
			vals = insertValAt(vals, i, val)
			weights = insertWeightAt(weights, i, weight)
		}
		out, err := buildLeaf(keys, vals, weights, cap, shape, i, generation, n.leafTabsPrior(), nil)
		if out.whole != nil {
			out.whole.origin, _ = originOf(n)
		}
		return out, err
	}
	// Fault the target child (a resident interior, or an OnDisk leaf brought in for mutation — it
	// becomes a dirty resident node on the rebuilt path).
	i := n.childSlot(key)
	childNode, err := resolveChild(n.children[i], src)
	if err != nil {
		return insOut{}, err
	}
	sub, err := nodeInsert(childNode, key, val, weight, old, replaced, generation, src, cap, shape)
	if err != nil {
		return insOut{}, err
	}
	if n.page == 0 && n.owner == generation && generation.active.Load() {
		if sub.whole != nil {
			n.children[i] = residentRef(sub.whole)
			return insOut{whole: n}, nil
		}
		if childNode.isLeaf() && len(sub.more) == 0 && !leafEvenOff {
			// Even the leaf out with a sibling before accepting its two-way split (leaf_even.go).
			j, ev, ok, err := evenLeaves(n, i, sub, key, generation, src, cap, shape)
			if err != nil {
				return insOut{}, err
			}
			if ok {
				n.editSeparators()
				n.keys[j] = ev.sep
				n.children[j] = residentRef(ev.left)
				n.children[j+1] = residentRef(ev.right)
				return insOut{whole: n}, nil
			}
		}
		var edited int
		n.editSeparators()
		n.keys, n.children, edited = absorbSplit(n.keys, n.children, i, sub)
		if n.payload(cap, shape) <= cap.c || len(n.keys) < 2 {
			return insOut{whole: n}, nil
		}
		out, ok := buildInterior(n.keys, n.children, cap, edited, generation, true)
		if !ok {
			panic("insert-path interior split always has a valid split point")
		}
		return out, nil
	}
	if sub.whole != nil {
		// This node's separators are unchanged, so it cannot overflow — rebuild whole.
		children := cloneChildren(n.children)
		children[i] = residentRef(sub.whole)
		origin, same := originOf(n)
		return insOut{whole: &pnode{keys: n.keys, sharedKeys: true, children: children, owner: generation, origin: origin, sameKeys: same}}, nil
	}
	if childNode.isLeaf() && len(sub.more) == 0 && !leafEvenOff {
		j, ev, ok, err := evenLeaves(n, i, sub, key, generation, src, cap, shape)
		if err != nil {
			return insOut{}, err
		}
		if ok {
			keys := cloneKeys(n.keys)
			keys[j] = ev.sep
			children := cloneChildren(n.children)
			children[j] = residentRef(ev.left)
			children[j+1] = residentRef(ev.right)
			origin, _ := originOf(n)
			return insOut{whole: &pnode{keys: keys, children: children, owner: generation, origin: origin}}, nil
		}
	}
	keys, children, edited := absorbSplit(cloneKeys(n.keys), cloneChildren(n.children), i, sub)
	out, ok := buildInterior(keys, children, cap, edited, generation, true)
	if !ok {
		panic("insert-path interior split always has a valid split point")
	}
	if out.whole != nil {
		out.whole.origin, _ = originOf(n)
	}
	return out, nil
}

// underfull: a non-root node is underfull when its payload is below half a page (cap/2), the
// threshold at which delete rebalances it (format.md "Delete"). The root is exempt.
func underfull(n *pnode, cap pageCap, shape leafShape) bool {
	if n.isLeaf() {
		return n.payloadAtMost(cap.c/2-1, cap, shape)
	}
	return n.payload(cap, shape) < cap.c/2
}

// removeSpan edits an owned leaf without materializing surviving packed rows.
// A subsequent underflow test can rebuild exact size facts if necessary.
func (n *pnode) removeSpan(i, end int) {
	n.closeGap()
	n.trackWeight()
	for _, w := range n.weights[i:end] {
		n.wsum -= int(w)
	}
	n.sizes = nil
	if n.lazyBase != nil {
		n.rowSetChanged()
		n.lazy = slices.Delete(n.lazy, i, end)
	}
	if n.keys != nil {
		n.keys = slices.Delete(n.keys, i, end)
		n.vals = slices.Delete(n.vals, i, end)
	}
	n.weights = slices.Delete(n.weights, i, end)
}

// nodeRemove is the recursive delete (copy-on-write). It descends to the holding LEAF (a separator
// equal to the key just routes right — it is never itself deleted or replaced; separators may go
// stale, format.md "Delete"). Returns the rebuilt subtree (possibly underfull — the caller
// rebalances it) and the removed row. The touched child is rebalanced via rebalanceChild.
func nodeRemove(n *pnode, key []byte, want bool, run *deleteRun, generation *mutationGeneration, src leafSource, cap pageCap, shape leafShape) (*pnode, storedRow, bool, error) {
	if n.isLeaf() {
		var i int
		var found bool
		if run != nil && len(run.edits) > 0 {
			i, found = n.locateIndexEdit(&run.edits[0])
		} else {
			i, found = n.search(key)
		}
		if !found {
			return n, nil, false, nil
		}
		if run != nil && len(run.edits) > 0 {
			if !n.planIndexEdits(i, run, cap, shape) {
				// The replacement exceeds the available space or crosses a fence.
				return n, nil, false, nil
			}
			if run.count == n.keyLen() {
				return &pnode{owner: generation}, nil, true, nil
			}
		} else if run != nil && n.keyLen() >= 16 {
			limit := min(512, run.end-run.start, n.keyLen()-i)
			for run.count < limit && n.compareKeyAt(i+run.count, run.key(run.start+run.count)) == 0 {
				run.count++
			}
			// The parent can unlink this leaf without building a private page.
			if run.count == n.keyLen() {
				return &pnode{owner: generation}, nil, true, nil
			}
		}
		// A dirty leaf this generation owns is edited in place, as nodeInsert does; any other leaf is
		// copied into a new one the generation owns.
		if leafLazy.Load() && !ownedBy(n, generation) && (n.packed != nil || n.lazyBase != nil) {
			n = lazyCopy(n, generation) // see nodeInsert
		}
		if run != nil && (run.count > 1 || run.used > 0) {
			if !ownedBy(n, generation) {
				keys, rows, weights, err := n.decodedParts()
				if err != nil {
					return nil, nil, false, err
				}
				origin, _ := originOf(n)
				copy := &pnode{keys: keys, vals: rows, weights: weights, owner: generation, origin: origin}
				if leafSymHybrid {
					copy.symTabs = n.leafTabsPrior()
				}
				n = copy
			}
			if run.used > 0 {
				n.applyIndexEdits(run.edits[:run.used], run.count)
			} else {
				n.removeSpan(i, i+run.count)
			}
			return n, nil, true, nil
		}
		if ownedBy(n, generation) {
			var removed storedRow
			n.trackWeight()
			if n.lazyBase != nil {
				sz := n.sizes
				exact := sz != nil && sz.frozen == 0 && sz.n == n.rowCount()
				if want || exact {
					row, err := n.rowAt(i)
					if err != nil {
						return nil, nil, false, err
					}
					removed = row
				}
				// Kept facts follow the row out; frozen ones (leaf_lazy.go) hold only for the page's rows.
				if sz != nil && !(exact && sz.removeRow(shape, cap, key, removed)) {
					n.sizes = nil
				}
				n.rowSetChanged()
				n.wsum -= int(n.weights[n.pi(i)])
				if n.keys == nil {
					n.lazy = slices.Delete(n.lazy, i, i+1)
					n.weights = slices.Delete(n.weights, i, i+1)
				} else {
					n.editRemove(i, generation)
				}
				return n, removed, true, nil
			}
			if sz := n.sizes; sz != nil && !(sz.n == n.rowCount() && sz.removeRow(shape, cap, key, n.vals[n.pi(i)])) {
				n.sizes = nil
			}
			n.wsum -= int(n.weights[n.pi(i)])
			removed = n.editRemove(i, generation)
			return n, removed, true, nil
		}
		keys, rows, weights, err := n.decodedParts()
		if err != nil {
			return nil, nil, false, err
		}
		vals, removed := removeValAtMutable(rows, i)
		origin, _ := originOf(n)
		out := &pnode{keys: removeKeyAtMutable(keys, i), vals: vals, weights: removeWeightAtMutable(weights, i), owner: generation, origin: origin}
		if leafSymHybrid {
			// Nothing trains a table for a leaf that only shrinks, so it keeps the ones it had: it
			// fit under them, and a row removed takes at least its own saving with it.
			out.symTabs = n.leafTabsPrior()
		}
		return out, removed, true, nil
	}
	i := n.childSlot(key)
	childNode, err := resolveChild(n.children[i], src)
	if err != nil {
		return nil, nil, false, err
	}
	newChild, removed, ok, err := nodeRemove(childNode, key, want, run, generation, src, cap, shape)
	if err != nil {
		return nil, nil, false, err
	}
	if !ok {
		return n, nil, false, nil
	}
	rebuilt := n
	if ownedBy(n, generation) {
		n.children[i] = residentRef(newChild)
	} else {
		children := cloneChildren(n.children)
		children[i] = residentRef(newChild)
		origin, same := originOf(n)
		rebuilt = &pnode{keys: n.keys, sharedKeys: true, children: children, owner: generation, origin: origin, sameKeys: same}
	}
	out, err := rebalanceChild(rebuilt, i, run != nil && run.count > 1, generation, src, cap, shape)
	if err != nil {
		return nil, nil, false, err
	}
	return out, removed, true, nil
}

// rebalanceChild: if children[i] is underfull, merge it with an adjacent sibling (prefer the right
// one), then split the merged node back if it overflows — the unified rebalance (no borrow). The
// returned parent may itself have lost a key and become underfull; its own parent handles that as
// the recursion unwinds.
func rebalanceChild(n *pnode, i int, bulk bool, generation *mutationGeneration, src leafSource, cap pageCap, shape leafShape) (*pnode, error) {
	// children[i] was just rebuilt resident by nodeRemove, so inspecting it faults nothing.
	childNode, err := resolveChild(n.children[i], src)
	if err != nil {
		return nil, err
	}
	if !underfull(childNode, cap, shape) {
		return n, nil
	}
	if len(n.children) < 2 {
		// A 0-key interior (one child, the degenerate max-separator shape) has no sibling to merge
		// with — its own parent merges IT away; the root case collapses in pMap.Remove.
		return n, nil
	}
	if (bulk || !childNode.isLeaf()) && emptyUnarySubtree(childNode) {
		parent := n
		if !ownedBy(n, generation) {
			parent = &pnode{keys: cloneKeys(n.keys), children: cloneChildren(n.children), owner: generation}
			parent.origin, _ = originOf(n)
		}
		parent.editSeparators()
		parent.keys = removeKeyAtMutable(parent.keys, min(i, len(parent.keys)-1))
		parent.children = removeChildAtMutable(parent.children, i)
		return parent, nil
	}
	j := i
	if i+1 >= len(n.children) {
		j = i - 1
	}
	return mergeAt(n, j, generation, src, cap, shape)
}

// A last-row delete below zero-key interiors cannot rebalance at the leaf's
// parent. Carry that empty unary subtree to the nearest branching ancestor;
// merging it as an ordinary interior would retain an empty descendant leaf.
func emptyUnarySubtree(n *pnode) bool {
	for len(n.children) == 1 && len(n.keys) == 0 {
		if n.children[0].node == nil {
			return false
		}
		n = n.children[0].node
	}
	return n.isLeaf() && n.keyLen() == 0
}

// mergeAt merges children[j] and children[j+1] into one node M (format.md "Delete"): a LEAF merge
// concatenates the two record lists and the parent separator j is REMOVED (it was a routing copy —
// nothing comes down); an INTERIOR merge PULLS the separator DOWN between the two key lists (the
// merged children need a routing key between them). If M fits, it replaces the pair (the parent
// loses one key); if it overflows, it is split 2-way by the balanced rule and the halves + the new
// separator replace the pair (the parent's key count is unchanged). The merge is ABANDONED — the
// parent is returned unchanged, the underfull child tolerated — in two deterministic cases
// (format.md "Delete", the abandon rules): an INTERIOR M that overflows but admits no valid split
// (near-cap separators), and a split whose new separator is longer than the parent separator it
// would replace by enough to overflow the PARENT (the key count is unchanged, the byte size is not;
// nothing on the delete path splits an interior, so an over-cap parent would be unserializable).
func mergeAt(n *pnode, j int, generation *mutationGeneration, src leafSource, cap pageCap, shape leafShape) (*pnode, error) {
	// Fault both children — the underfull child (just rebuilt resident) and its sibling, which may
	// still be an OnDisk leaf the delete never touched.
	left, err := resolveChild(n.children[j], src)
	if err != nil {
		return nil, err
	}
	right, err := resolveChild(n.children[j+1], src)
	if err != nil {
		return nil, err
	}

	var merged insOut
	if left.isLeaf() {
		// Read both leaves (either may be Packed) and copy each record once, straight into the merged
		// node or its two halves (buildLeaf's split rule; merge-overflow splits balanced). The two
		// inputs are left untouched, so an abandoned merge below keeps them exactly as they were.
		leftKeys, leftRows, leftWeights, err := left.leafParts()
		if err != nil {
			return nil, err
		}
		rightKeys, rightRows, rightWeights, err := right.leafParts()
		if err != nil {
			return nil, err
		}
		// PROTOTYPE (leaf_narrow.go): a leaf's size depends on its keys and rows, so the split decision
		// needs the merged lists; buildLeaf decides it (merge-overflow splits balanced).
		mn := len(leftWeights) + len(rightWeights)
		merged, err = buildLeaf(concatRange(leftKeys, rightKeys, 0, mn), concatRange(leftRows, rightRows, 0, mn),
			concatRange(leftWeights, rightWeights, 0, mn), cap, shape, -1, generation, nil, sharedGroup(left, right))
		if err != nil {
			return nil, err
		}
		if len(merged.more) > 0 {
			// Unreachable: splitting between the two leaves gives two fitting halves. Abandon.
			return n, nil
		}
	} else {
		mkeys := make([][]byte, 0, len(left.keys)+1+len(right.keys))
		mkeys = append(mkeys, left.keys...)
		mkeys = append(mkeys, n.keys[j]) // the separator pulls down
		mkeys = append(mkeys, right.keys...)
		mchildren := make([]childRef, 0, len(left.children)+len(right.children))
		mchildren = append(mchildren, left.children...)
		mchildren = append(mchildren, right.children...)
		var ok bool
		merged, ok = buildInterior(mkeys, mchildren, cap, -1, generation, false)
		if !ok {
			// No valid 2-way split point (near-cap separators): abandon the merge — the two
			// children and the parent separator stay exactly as they were (underfull tolerated).
			return n, nil
		}
	}

	if merged.whole == nil && interiorPayload(cap, n.keys)-len(n.keys[j])+len(merged.sep) > cap.c {
		// The replacement separator would overflow the parent: abandon the merge — the two children
		// and the parent separator stay exactly as they were (underfull tolerated).
		return n, nil
	}

	parent := n
	if !ownedBy(n, generation) {
		parent = &pnode{keys: cloneKeys(n.keys), children: cloneChildren(n.children), owner: generation}
		parent.origin, _ = originOf(n)
	}
	parent.editSeparators()
	if merged.whole != nil {
		parent.keys = removeKeyAtMutable(parent.keys, j)
		parent.children[j] = residentRef(merged.whole)
		parent.children = removeChildAtMutable(parent.children, j+1)
		return parent, nil
	}
	parent.keys[j] = merged.sep
	parent.children[j] = residentRef(merged.left)
	parent.children[j+1] = residentRef(merged.right)
	return parent, nil
}

// ownedBy reports whether n is a dirty node generation may edit in place: only the active generation
// that built it, which a clone, cursor pin, or publication invalidates before exposing an alias.
func ownedBy(n *pnode, generation *mutationGeneration) bool {
	return n.page == 0 && n.owner == generation && generation.active.Load()
}

// --- immutable slice helpers (each returns a fresh slice, leaving the input untouched) -------

func cloneKeys(s [][]byte) [][]byte {
	if len(s) == 0 {
		return nil
	}
	out := make([][]byte, len(s))
	copy(out, s)
	return out
}

func cloneVals(s []storedRow) []storedRow {
	if len(s) == 0 {
		return nil
	}
	out := make([]storedRow, len(s))
	copy(out, s)
	return out
}

func cloneWeights(s []uint32) []uint32 {
	if len(s) == 0 {
		return nil
	}
	out := make([]uint32, len(s))
	copy(out, s)
	return out
}

func cloneChildren(s []childRef) []childRef {
	if len(s) == 0 {
		return nil
	}
	out := make([]childRef, len(s))
	copy(out, s)
	return out
}

func insertKeyAt(s [][]byte, i int, x []byte) [][]byte {
	out := make([][]byte, len(s)+1)
	copy(out, s[:i])
	out[i] = x
	copy(out[i+1:], s[i:])
	return out
}

func insertValAt(s []storedRow, i int, x storedRow) []storedRow {
	out := make([]storedRow, len(s)+1)
	copy(out, s[:i])
	out[i] = x
	copy(out[i+1:], s[i:])
	return out
}

func insertWeightAt(s []uint32, i int, x uint32) []uint32 {
	out := make([]uint32, len(s)+1)
	copy(out, s[:i])
	out[i] = x
	copy(out[i+1:], s[i:])
	return out
}

func insertChildAt(s []childRef, i int, x childRef) []childRef {
	out := make([]childRef, len(s)+1)
	copy(out, s[:i])
	out[i] = x
	copy(out[i+1:], s[i:])
	return out
}

// Mutable insertion helpers are confined to generation-owned dirty nodes. append reuses capacity
// when available and grows normally otherwise; copy shifts the suffix without changing key order.
func insertKeyAtMutable(s [][]byte, i int, x []byte) [][]byte {
	s = append(s, nil)
	copy(s[i+1:], s[i:])
	s[i] = x
	return s
}

func insertValAtMutable(s []storedRow, i int, x storedRow) []storedRow {
	s = append(s, nil)
	copy(s[i+1:], s[i:])
	s[i] = x
	return s
}

func insertWeightAtMutable(s []uint32, i int, x uint32) []uint32 {
	s = append(s, 0)
	copy(s[i+1:], s[i:])
	s[i] = x
	return s
}

func insertChildAtMutable(s []childRef, i int, x childRef) []childRef {
	s = append(s, childRef{})
	copy(s[i+1:], s[i:])
	s[i] = x
	return s
}

// The mutable remove helpers shift a slice the caller owns down over index i, clearing the vacated
// last slot so it holds no reference.

func removeKeyAtMutable(s [][]byte, i int) [][]byte {
	copy(s[i:], s[i+1:])
	s[len(s)-1] = nil
	return s[:len(s)-1]
}

func removeValAtMutable(s []storedRow, i int) ([]storedRow, storedRow) {
	removed := s[i]
	copy(s[i:], s[i+1:])
	s[len(s)-1] = nil
	return s[:len(s)-1], removed
}

func removeWeightAtMutable(s []uint32, i int) []uint32 {
	copy(s[i:], s[i+1:])
	return s[:len(s)-1]
}

func removeChildAtMutable(s []childRef, i int) []childRef {
	copy(s[i:], s[i+1:])
	s[len(s)-1] = childRef{}
	return s[:len(s)-1]
}
