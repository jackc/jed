package jed

// In-memory storage seam (CLAUDE.md §9). A table's rows are held in a PMap — a persistent
// (copy-on-write) ordered map keyed by the primary-key encoding (spec/design/encoding.md), so
// iteration is in key order (the order-preserving encoding makes that the correct logical order
// with no comparator) and the whole store has an explicit O(1) clone that snapshots independently
// of its source. That cheap, structurally-shared clone is what carries the §3 staging-buffer /
// transaction model (spec/design/transactions.md §2): a TableStore clone is the committed version a
// reader holds while a writer mutates its own copy.

import "slices"

// Row is a stored row: one value per column, in column order.
type storedRow []Value

// TableStore holds one table's rows, keyed by encoded primary key. Since Phase 6 (P6.1) the PMap is
// the page-backed B+tree, so the store carries the page payload cap (= page_size − 16) and the
// column types to weigh each record (recordSize) for the size-driven split (spec/fileformat/format.md).
type tableStore struct {
	rows pMap
	// An established GiST store owns an immutable root instead of a B-tree.
	// New and empty indexes use rows for the initial canonical build.
	gist *gistTree
	// nextRowid is the next synthetic rowid for a table with no primary key.
	// Monotonic — never reused, so a DELETE-then-INSERT cannot collide with a freed
	// key. Unused for tables with a primary key. Reconstructed on load
	// (spec/fileformat).
	nextRowid int64
	// cap is the database's page capacities: the payload capacity C = page_size − 16 (the split
	// threshold; page_size − 56 in an encrypted file) and the pointer tag width (spec/fileformat/
	// encrypted.md §1–§2). Fixed for the database's life. colTypes are the resolved column types (scalar or composite —
	// spec/design/composite.md §4), for computing record weights and the recursive value codec.
	cap      pageCap
	colTypes []colType
	// shape is the leaf column-class shape ({fixed, variable} counts — spec/fileformat/format.md
	// v24 "Leaf node"), derived once from colTypes: the B+tree's leaf-overhead arithmetic needs it
	// on every size-driven split/merge decision without seeing the types themselves.
	shape leafShape
	// paging is the shared pager + leaf buffer pool for a file-backed database (spec/design/pager.md):
	// the read/mutation path faults OnDisk leaves through it. nil for an in-memory database and for a
	// table created in-session (fully resident until the file is reopened); attached by the
	// demand-paged file load. Shared (pointer) — a snapshot clone shares the one pool per database.
	paging *sharedPaging
	// staged is the stored bytes (recordFootprint) of the record versions written since this store was
	// last published that it still holds — the transaction's pending writes (spec/design/memory.md
	// §7). Net: replacing or removing a version written since publication returns that version's
	// bytes. It travels with the store, so discarding a working snapshot discards it too; a commit
	// clears it before publishing.
	staged int64
	// memo is the writer's compression memo (compressMemo): created on the first write that plans a
	// spillable column, never copied by clone, and dropped when the snapshot is published.
	memo *compressMemo
	// stagedKeys is the stored bytes of each version written since publication that the store still
	// holds, by key (a one-value [Int] row): what a replace or remove of that key returns (memory.md
	// §7.1). A persistent map, so a snapshot clone stays O(1). Kept only while net is set.
	stagedKeys pMap
	// net is whether writes record their key in stagedKeys — set by the executor before each write
	// from the session's budget (memory.md §7.1). A version written without it is counted but not
	// recorded, so a later rewrite of it is counted again.
	net bool
	// PROTOTYPE (leaf_sym.go): symTrained says the store's column types carry per-column symbol tables.
	symTrained bool
	// symChain is the overflow chain holding those tables in the file and symChainLen its payload
	// length; the zero pageRef until a commit writes it. Written once: later commits keep the chain.
	symChain    pageRef
	symChainLen uint32
}

// stagedKeysCap is the node capacity of a store's staged-key map. Small nodes keep the copy-on-write
// path a write copies after each statement's snapshot clone short; the map never serializes, so any
// capacity is correct.
const stagedKeysCap = 512

// NewTableStore builds an empty store for a table whose columns have the given resolved types,
// serializing at the page capacities cap (snapshot.capFor). In-memory (no paging) until attachPaging.
func newTableStore(cap pageCap, colTypes []colType) *tableStore {
	s := &tableStore{cap: cap, colTypes: colTypes, shape: leafShapeFor(colTypes)}
	for _, ty := range colTypes {
		if ty.sym != nil {
			s.symTrained = true // PROTOTYPE (leaf_sym.go): tables are trained once and never replaced
		}
	}
	return s
}

// clone returns an independent O(1) snapshot of the store. pMap.clone shares the root while
// invalidating its private mutation generation, so a later INSERT path-copies before it can reuse a
// dirty suffix (transactions.md §3). The shared paging context is shared, not copied (one pool per
// database).
func (s *tableStore) clone() *tableStore {
	var stagedKeys pMap
	if !s.stagedKeys.IsEmpty() {
		stagedKeys = s.stagedKeys.clone()
	}
	return &tableStore{rows: s.rows.clone(), gist: s.gist, nextRowid: s.nextRowid, cap: s.cap, colTypes: s.colTypes, shape: s.shape, paging: s.paging, staged: s.staged, stagedKeys: stagedKeys, net: s.net, symTrained: s.symTrained, symChain: s.symChain, symChainLen: s.symChainLen}
}

func (s *tableStore) freezeMutationGeneration() { s.rows.freezeMutationGeneration() }

// compressMemo returns the store's compression memo, creating it on first use (writer only). A store
// without a spillable column needs none.
func (s *tableStore) compressMemo() *compressMemo {
	if s.memo == nil && anySpillable(s.colTypes) {
		s.memo = &compressMemo{}
	}
	return s.memo
}

// writeShape is the store's leaf shape carrying its compression memo, for the tree's write paths.
func (s *tableStore) writeShape() leafShape {
	shape := s.shape
	if len(shape.itemCols) > 0 {
		shape.memo = s.compressMemo()
	}
	return shape
}

// truncated returns an empty store with this store's shape and paging — the commit-time emptying of
// an ON COMMIT DELETE ROWS temp table (spec/design/temp-tables.md §5.1). The synthetic rowid counter
// carries over (it is monotonic, never reused); nothing is staged, since nothing is written.
func (s *tableStore) truncated() *tableStore {
	return &tableStore{nextRowid: s.nextRowid, cap: s.cap, colTypes: s.colTypes, shape: s.shape, paging: s.paging, net: s.net, symTrained: s.symTrained, symChain: s.symChain, symChainLen: s.symChainLen}
}

// emptied returns an empty store with this store's shape and paging whose synthetic rowid counter
// restarts at 0 — a materialized view's table half emptied for a refresh
// (spec/design/materialized-views.md §3.1), PostgreSQL's new heap.
func (s *tableStore) emptied() *tableStore {
	e := s.truncated()
	e.nextRowid = 0
	return e
}

// replaceColTypes replaces the table's resolved column types with an equivalent re-resolution — after
// ALTER TYPE … ADD VALUE gave an enum column a new label table (spec/design/enum.md §3). The leaf
// layout is unchanged (an enum column is variable-width whatever its labels), so the tree and every
// resident leaf stay as they are; only values decoded from now on see the new labels. The per-column
// symbol tables (a store-level, not type-level, property) carry over.
func (s *tableStore) replaceColTypes(colTypes []colType, pk []int) {
	ct := markKeyColumns(colTypes, pk)
	for i := range ct {
		if i < len(s.colTypes) {
			ct[i].sym = s.colTypes[i].sym
		}
	}
	keyLen := s.shape.keyLen
	s.colTypes = ct
	s.shape = leafShapeFor(ct)
	s.shape.keyLen = keyLen
}

// attachPaging attaches this database's shared paging context (the demand-paged file load, format.go):
// the store's OnDisk leaves now fault through the pool. One pool per database, shared by every store
// and snapshot.
func (s *tableStore) attachPaging(p *sharedPaging) { s.paging = p }

// pagedSource is the buffer-pool leaf source for one store (spec/design/pager.md §4): faults a clean
// leaf page through this database's shared pool, decoding it with this table's column types.
type pagedSource struct {
	paging   *sharedPaging
	colTypes []colType
}

func (ps *pagedSource) loadLeaf(page pageRef) (*pnode, error) {
	return ps.paging.faultLeaf(page, ps.colTypes)
}

func (ps *pagedSource) prefetches() bool { return ps.paging.batches }

func (ps *pagedSource) prefetch(pages []pageRef) { ps.paging.prefetchLeaves(pages, ps.colTypes) }

// leafSrc builds this store's leaf source, or nil (a true nil interface) for an in-memory store that
// never faults.
func (s *tableStore) leafSrc() leafSource {
	if s.paging == nil {
		return nil
	}
	return &pagedSource{paging: s.paging, colTypes: s.colTypes}
}

// Each cursor owns a source. Never share the admission counter with
// another scan or with point lookups on the same table.
type scanLeafSource struct {
	pagedSource
	seen   uint64
	window scanWindow
}

// Skip hint construction on a hot scan. After the first file miss the
// traversal starts hinting at the next interior node.
func (ps *scanLeafSource) prefetches() bool { return ps.window.missed }

func (ps *scanLeafSource) prefetch(pages []pageRef) {
	ps.window.pages = pages
}

func (ps *scanLeafSource) loadLeaf(page pageRef) (*pnode, error) {
	n, err := ps.paging.faultLeafAfter(page, ps.colTypes, ps.seen, &ps.window)
	if err == nil {
		ps.seen += uint64(n.residentBytes())
	}
	return n, err
}

func (s *tableStore) scanSrc() leafSource {
	if s.paging == nil || s.paging.batches {
		return s.leafSrc()
	}
	return &scanLeafSource{pagedSource: pagedSource{paging: s.paging, colTypes: s.colTypes}}
}

// integerFoldSrc is only for synchronous aggregate folds. Integer slots
// copy into immediate values. Any other touched type keeps independent
// backing so a deferred value or group key may outlive the leaf.
func (s *tableStore) integerFoldSrc(mask []bool) leafSource {
	src := s.scanSrc()
	scan, ok := src.(*scanLeafSource)
	if !ok || len(mask) != len(s.colTypes) {
		return src
	}
	for c, read := range mask {
		if read {
			ty := &s.colTypes[c]
			if ty.Host != nil || ty.Elem != nil || ty.RangeElem != nil || ty.Composite || !ty.Scalar.IsInteger() {
				return src
			}
		}
	}
	scan.window.borrow = true
	return scan
}

// storeScan is a PULL scan cursor over a tableStore snapshot — the pull-model equivalent of ScanRange
// (spec/design/streaming.md §4/§5, the S3 streaming cursor). It holds the store (the snapshot pin —
// the persistent map shares structure and the GC keeps its pages alive for the cursor's life,
// transactions.md §5) and the underlying rangeCursor over that snapshot's map. A streaming Rows owns
// it, so the cursor outlives the handle that produced it.
type storeScan struct {
	store *tableStore
	cur   *rangeCursor
}

// storeScan builds a pull cursor over this store within b, ascending (reverse=false) or descending
// (reverse=true) — the same sequence as ScanRange / ScanRangeRev.
func (s *tableStore) storeScan(b keyBound, reverse bool) *storeScan {
	return &storeScan{store: s, cur: s.rows.rangeCursor(b, s.scanSrc(), reverse)}
}

// next yields the next in-bound (key, row), or ok=false at end (faulting a leaf only on descent — the
// early-exit short-circuit, cost.md §3).
func (s *storeScan) next() (key []byte, row storedRow, ok bool, err error) {
	return s.cur.next()
}

// resolveColumns materializes the unfetched values in the columns mask selects, through the snapshot's
// pager (large-values.md §14) — the per-row resolve step of the streaming pipeline.
func (s *storeScan) resolveColumns(row storedRow, mask []bool) (storedRow, error) {
	return s.store.resolveColumns(row, mask)
}

// pointStoreScan is a one-row, row-only cursor. A spillable touched row may already be prefetched by
// the up-front cost walk; a fixed-width point defers its one descent to first pull.
type pointStoreScan struct {
	store        *tableStore
	key          []byte
	row          storedRow
	prefetched   bool
	materialized bool
	done         bool
}

func (s *tableStore) pointScanDeferred(key []byte) *pointStoreScan {
	return &pointStoreScan{store: s, key: key}
}

func (s *tableStore) pointScanPrefetched(row storedRow) *pointStoreScan {
	return &pointStoreScan{store: s, row: row, prefetched: true}
}

func (s *pointStoreScan) next() (storedRow, bool, error) {
	if s.done {
		return nil, false, nil
	}
	s.done = true
	if s.prefetched {
		return s.row, s.row != nil, nil
	}
	// The same single descent as Get. Preserve whether the row was
	// reconstructed or borrowed while the slot is still available.
	n, i, _, err := s.store.rows.pointSlot(s.key, s.store.leafSrc())
	if err != nil || i < 0 {
		return nil, false, err
	}
	if pk, at := n.stored(i); pk != nil {
		s.materialized = true
		row, err := pk.row(at)
		return row, err == nil, err
	}
	return n.vals[n.pi(i)], true, nil
}

func (s *pointStoreScan) resolveColumns(row storedRow, mask []bool) (storedRow, error) {
	return s.store.resolveColumns(row, mask)
}

// weight is this row's on-disk record size — the weight the page-backed B+tree splits on. Accounts
// for out-of-line spill at cap (an externalized value weighs its pointer, not its full body —
// large-values.md §12), so split points match the serialized pages.
// It also returns the record's stored bytes, the pending-write measure (memory.md §7).
func (s *tableStore) weight(key []byte, row storedRow) (uint32, int64) {
	size, stored := recordFootprint(s.colTypes, key, row, s.cap, s.compressMemo())
	return uint32(size), int64(stored)
}

// stagedBytes is the net stored bytes of the versions written since this store was last published
// (memory.md §7).
func (s *tableStore) stagedBytes() int64 { return s.staged }

// setNetStaging records (or stops recording) staged keys for the writes that follow (memory.md §7.1).
// A nil store (an absent attachment) is left alone.
func (s *tableStore) setNetStaging(net bool) {
	if s != nil {
		s.net = net
	}
}

// hasStaging reports whether the store changed since publication (it holds staging state to clear).
func (s *tableStore) hasStaging() bool { return s.staged != 0 || !s.stagedKeys.IsEmpty() }

// clearStaged forgets the staged bytes — the store is being published by a commit (memory.md §7).
func (s *tableStore) clearStaged() {
	s.staged = 0
	s.stagedKeys = pMap{}
}

// forgetStagedKeys forgets which staged version each key holds, keeping the balance (memory.md
// §7.2): a savepoint frame now shares those versions, so a later rewrite or delete cannot release
// them.
func (s *tableStore) forgetStagedKeys() { s.stagedKeys = pMap{} }

// stage records key's new version as staged with stored bytes, displacing the staged version it
// replaces, if any (memory.md §7.1): the pending bytes are net.
func (s *tableStore) stage(key []byte, stored int64) error {
	if !s.net {
		// Not recorded: the version is counted, but a later write cannot return it.
		s.staged = saturatingCostAdd(s.staged, stored)
		return nil
	}
	w := uint32(len(key)) + 8 // any weight: this in-memory map never serializes
	old, _, err := s.stagedKeys.Insert(append([]byte(nil), key...), storedRow{IntValue(stored)}, w, pageCap{c: stagedKeysCap}, leafShapeFor(nil), nil)
	if err != nil {
		return err
	}
	s.staged = saturatingCostAdd(s.staged, stored) - stagedOf(old)
	return nil
}

// unstage returns the bytes of key's staged version, if it has one (memory.md §7.1).
func (s *tableStore) unstage(key []byte) error {
	if s.stagedKeys.IsEmpty() {
		return nil
	}
	old, _, err := s.stagedKeys.Remove(key, pageCap{c: stagedKeysCap}, leafShapeFor(nil), nil)
	if err != nil {
		return err
	}
	s.staged -= stagedOf(old)
	return nil
}

// stagedOf is the stored bytes a staged-key entry records (zero for none).
func stagedOf(entry storedRow) int64 {
	if len(entry) == 1 && entry[0].kind == ValInt {
		return entry[0].num
	}
	return 0
}

// Insert adds a row under its encoded key. Returns (false, nil) if the key already exists
// (primary-key uniqueness); the caller decides how to surface that. May fault the target leaf through
// the buffer pool (an I/O error then propagates).
func (s *tableStore) Insert(key []byte, row storedRow) (bool, error) {
	src := s.leafSrc()
	if _, ok, err := s.rows.Get(key, src); err != nil {
		return false, err
	} else if ok {
		return false, nil
	}
	err := s.insertAbsent(key, row, src)
	return err == nil, err
}

// insertAbsent stages a new row when the caller already proved its
// key unique, including the disjoint runs replacing a GIN posting run.
func (s *tableStore) insertAbsent(key []byte, row storedRow, src leafSource) error {
	weight, stored := s.weight(key, row)
	if err := s.stage(key, stored); err != nil {
		return err
	}
	replaced, err := s.rows.Put(key, row, weight, s.cap, s.writeShape(), src)
	if err != nil {
		return err
	}
	if replaced {
		return newError(DataCorrupted, "a new record would replace an existing key")
	}
	return s.maybeTrainColumns()
}

// AllocRowid returns the next monotonic rowid (for a table with no primary key) and
// advances the counter. Never returns a previously-issued value.
func (s *tableStore) AllocRowid() int64 {
	r := s.nextRowid
	s.nextRowid++
	return r
}

// BumpRowidTo ensures the rowid counter is at least n (used on load to set it past
// every rowid already present, so future inserts don't collide).
func (s *tableStore) BumpRowidTo(n int64) {
	if n > s.nextRowid {
		s.nextRowid = n
	}
}

// Replace overwrites the row stored at an existing key (UPDATE). The key is
// unchanged, so key order and the rowid counter are untouched. May fault the target leaf.
func (s *tableStore) Replace(key []byte, row storedRow) error {
	weight, stored := s.weight(key, row)
	if err := s.stage(key, stored); err != nil {
		return err
	}
	if _, err := s.rows.Put(key, row, weight, s.cap, s.writeShape(), s.leafSrc()); err != nil {
		return err
	}
	return nil
}

// Remove deletes the row at key (DELETE). Returns whether a row was present. May fault leaves the
// delete descends into / rebalances against.
func (s *tableStore) Remove(key []byte) (bool, error) {
	ok, err := s.rows.Delete(key, s.cap, s.writeShape(), s.leafSrc())
	if err != nil || !ok {
		return ok, err
	}
	if err := s.unstage(key); err != nil {
		return false, err
	}
	return true, nil
}

// removeKeys consumes the existing DELETE selection in order. All logical
// row charges were made by the scan. Check limits between bounded edits.
func (s *tableStore) removeKeys(count int, key func(int) []byte, meter *costMeter) error {
	if count == 0 {
		return nil
	}
	if count == 1 {
		_, err := s.Remove(key(0))
		return err
	}
	run := deleteRun{key: key, end: count}
	shape, src := s.writeShape(), s.leafSrc()
	for run.start < count {
		if run.start != 0 {
			if err := meter.Checkpoint(); err != nil {
				return err
			}
		}
		run.count = 1
		_, ok, err := s.rows.remove(key(run.start), false, &run, s.cap, shape, src)
		if err != nil {
			return err
		}
		if ok && !s.stagedKeys.IsEmpty() {
			for j := run.start; j < run.start+run.count; j++ {
				if err := s.unstage(key(j)); err != nil {
					return err
				}
			}
		}
		run.start += run.count
	}
	return nil
}

// Get looks up a row by its exact encoded key. May fault the holding leaf through the buffer pool.
func (s *tableStore) Get(key []byte) (storedRow, bool, error) {
	return s.rows.Get(key, s.leafSrc())
}

// IterInKeyOrder returns the rows in primary-key (encoded byte) order. Eager: leaves fault through the
// pool during the walk and are dropped (GC) as their rows are collected, so the resident leaf set
// stays bounded by the pool, not the table (spec/design/pager.md §4).
func (s *tableStore) IterInKeyOrder() ([]storedRow, error) {
	_, vals, err := s.rows.inorder(s.leafSrc())
	return vals, err
}

// NodeCount is the number of B-tree nodes (pages) in this store — the page_read count a full
// scan charges (spec/design/cost.md §3 "page_read"). 0 for an empty table.
func (s *tableStore) NodeCount() int { return s.rows.nodeCount() }
func (s *tableStore) Height() int    { return s.rows.height() }

func (s *tableStore) columnType(column int) colType { return s.colTypes[column] }

func (s *tableStore) statisticsScanUnits(key []byte, row storedRow, column int) (pages, slabs int) {
	mask := make([]bool, len(s.colTypes))
	mask[column] = true
	return recordScanUnits(s.colTypes, key, row, s.cap, mask)
}

// RangeRows returns the rows whose primary key lies within the bound, in key order — a bounded
// B-tree scan that faults only the leaves the bound spans (spec/design/cost.md §3 "bounded scan").
func (s *tableStore) RangeRows(b keyBound) ([]storedRow, error) {
	_, vals, err := s.rows.rangeEntries(b, s.leafSrc())
	return vals, err
}

// RangeEntries returns the (key, row) pairs whose primary key lies within the bound, in key order
// (the mutation paths need the keys to Remove/Replace).
func (s *tableStore) RangeEntries(b keyBound) ([]entry, error) {
	keys, vals, err := s.rows.rangeEntries(b, s.leafSrc())
	if err != nil {
		return nil, err
	}
	out := make([]entry, len(keys))
	for i := range keys {
		out[i] = entry{Key: keys[i], Row: vals[i]}
	}
	return out, nil
}

// OverlapNodeCount is the number of B-tree nodes a bounded scan over b visits — the page_read it
// charges (spec/design/cost.md §3). Equals NodeCount for the unbounded bound.
func (s *tableStore) OverlapNodeCount(b keyBound) int { return s.rows.overlapNodeCount(b) }

// ScanUnits is the up-front cost block a FULL scan of this store charges, as
// (page_read, value_decompress) units: every B-tree node plus — for the query's TOUCHED columns
// (mask, cost.md §3 "The touched set") — one page_read per overflow chain page and ceil(raw/C)
// value_decompress slabs per compressed stored value (spec/design/large-values.md §8/§12/§14).
// Equals (NodeCount, 0) when no touched record spills or compresses — and the row walk is
// skipped entirely when no touched column type can spill, so fixed-width tables and untouching
// queries pay nothing extra.
func (s *tableStore) ScanUnits(mask []bool) (pages, slabs int, err error) {
	pages = s.NodeCount()
	if anySpillableMasked(s.colTypes, mask) {
		p, d, err := s.largeValueUnits(unboundedBound(), mask)
		if err != nil {
			return 0, 0, err
		}
		pages += p
		slabs += d
	}
	return pages, slabs, nil
}

// largeValueUnits is the chain pages and decompress slabs of the records b admits, over the columns
// mask selects — read off each record's stored tags by the lanes' walk (packed-leaf.md §11 Track A5),
// never off a reconstructed row. The same units recordScanUnits counts for the row.
func (s *tableStore) largeValueUnits(b keyBound, mask []bool) (pages, slabs int, err error) {
	cols := spillUnitCols(s.colTypes, mask)
	_, _, err = s.rows.foldScan(b, s.scanSrc(), func(n *pnode, i int) error {
		p, d := n.recordScanUnitsCols(i, cols, s.colTypes, s.cap, mask)
		pages += p
		slabs += d
		return nil
	})
	return pages, slabs, err
}

// chargeWholeBound charges what the row path owes for scanning all of b before it filters any row:
// the bound's scan block (page_read, value_decompress over the columns mask selects) and one
// storage_row_read per row in the bound, counted by a walk that reads no value (cost.md §6.2).
func (s *tableStore) chargeWholeBound(b keyBound, mask []bool, m *costMeter) error {
	pages, slabs, err := s.OverlapScanUnits(b, mask)
	if err != nil {
		return err
	}
	rows, _, err := s.rows.foldScan(b, s.scanSrc(), func(*pnode, int) error { return nil })
	if err != nil {
		return err
	}
	m.Charge(costs.ValueDecompress*int64(slabs) + costs.PageRead*int64(pages) + costs.IndexFetch*int64(s.pointFetches(b)) + costs.StorageRowRead*int64(rows))
	return nil
}

// readMasked reads record i of n into row (allocated at the table's width when nil) and returns it:
// each column mask selects is resolved straight from its leaf, and every other slot stays NULL — the
// form sort and spool state hold (memory.md §6.1), which the row scans used to reach by
// reconstructing every column, resolving the touched ones, and pruning the rest. A caller that keeps
// the row passes nil next time; one that does not reuses it.
func (s *tableStore) readMasked(n *pnode, i int, mask []bool, row storedRow) (storedRow, error) {
	if row == nil {
		row = make(storedRow, len(s.colTypes))
	}
	for c := range row {
		if c < len(mask) && !mask[c] {
			continue
		}
		v, err := n.colAtResolved(i, c)
		if err != nil {
			return nil, err
		}
		row[c] = v
	}
	return row, nil
}

// OverlapScanUnits is the up-front cost block a BOUNDED scan over b charges, as
// (page_read, value_decompress) units: the nodes the bound's key range intersects plus the chain
// pages and decompress slabs of the records the bound admits (cost.md §3;
// spec/design/large-values.md §8/§12/§13). An empty bound or a point-lookup miss admits no record
// and adds nothing beyond the path nodes.
func (s *tableStore) OverlapScanUnits(b keyBound, mask []bool) (pages, slabs int, err error) {
	pages = s.OverlapNodeCount(b)
	if anySpillableMasked(s.colTypes, mask) {
		p, d, err := s.largeValueUnits(b, mask)
		if err != nil {
			return 0, 0, err
		}
		pages += p
		slabs += d
	}
	return pages, slabs, nil
}

// RangeScanWithUnits is the fused single-descent bounded scan: the admitted (key, row) entries
// PLUS the (page_read, value_decompress) cost block the bound charges — exactly RangeEntries +
// OverlapScanUnits, computed in ONE B-tree traversal instead of three (the windowed walk visits
// precisely the nodes overlapNodeCount counts, and the per-admitted-record spill/compress units
// are computed inline from the entries it collects). Byte-identical cost and rows by construction.
// One variant for whole-row and touched-column feeds alike — the old masked/unmasked
// reconstruction split is collapsed (bplus-reshape.md B4): reconstruction is uniformly lazy
// (fixed-width columns decode eagerly, variable columns defer as self-resolving unfetchedValue), so
// there is nothing left to mask. mask is the cost touched set (which columns' spill/compress to
// charge — a §8 byte contract).
func (s *tableStore) RangeScanWithUnits(b keyBound, mask []bool) ([]entry, int, int, error) {
	keys, vals, pages, err := s.rows.rangeEntriesCounted(b, s.leafSrc())
	if err != nil {
		return nil, 0, 0, err
	}
	out := make([]entry, len(keys))
	for i := range keys {
		out[i] = entry{Key: keys[i], Row: vals[i]}
	}
	slabs := 0
	if anySpillableMasked(s.colTypes, mask) {
		for _, e := range out {
			p, d := recordScanUnits(s.colTypes, e.Key, e.Row, s.cap, mask)
			pages += p
			slabs += d
		}
	}
	return out, pages, slabs, nil
}

// ScanWithUnits is the fused single-descent full scan: every (key, row) entry PLUS the full-scan
// cost block — EntriesInKeyOrder + ScanUnits in one traversal (the unbounded bound visits every
// node, so the count equals NodeCount). See RangeScanWithUnits.
func (s *tableStore) ScanWithUnits(mask []bool) ([]entry, int, int, error) {
	return s.RangeScanWithUnits(unboundedBound(), mask)
}

// GetWithUnits is the fused single-descent point lookup: the row at key (if any) PLUS the
// (page_read, value_decompress) block its point bound charges — the index fetch path's Get +
// OverlapScanUnits in one descent.
func (s *tableStore) GetWithUnits(key []byte, mask []bool) (storedRow, bool, int, int, error) {
	row, found, pages, _, err := s.rows.GetCounted(key, s.leafSrc())
	if err != nil {
		return nil, false, 0, 0, err
	}
	slabs := 0
	if found && anySpillableMasked(s.colTypes, mask) {
		chainPages, decompress := recordScanUnits(s.colTypes, key, row, s.cap, mask)
		pages += chainPages
		slabs = decompress
	}
	return row, found, pages, slabs, nil
}

// descentFetches is the index_fetch a PK point descent into this tree charges (cost.md §3
// "index_fetch"): 1 when the tree has an interior level, 0 when its root is its only leaf (or it is
// empty) — that descent reads the one page a full scan reads, with a binary search in place of the
// scan's per-row work.
func (s *tableStore) descentFetches() int {
	if s.rows.height() >= 2 {
		return 1
	}
	return 0
}

// pointFetches is the index_fetch count a scan of bound b over this tree charges: descentFetches for
// a whole-key point, else 0 (a range walks its rows on one descent).
func (s *tableStore) pointFetches(b keyBound) int {
	if b.isPoint() {
		return s.descentFetches()
	}
	return 0
}

// pointNodeCount is the point probe's logical page_read count before touching a leaf: one node per
// level for every hit or miss in a non-empty tree.
func (s *tableStore) pointNodeCount() int { return s.rows.height() }

func (s *tableStore) anySpillableTouched(mask []bool) bool {
	return anySpillableMasked(s.colTypes, mask)
}

// WriteCompressUnits is the value_compress slabs storing this record costs — one ceil(raw/C)
// block per disposition-plan compression attempt (cost.md §3; large-values.md §13). Charged by
// the executor once per stored row version at the INSERT/UPDATE write site. Zero whenever the
// record fits inline-plain (no attempt runs), so existing costs do not move.
func (s *tableStore) WriteCompressUnits(key []byte, row storedRow) int {
	if !anySpillable(s.colTypes) {
		return 0
	}
	return recordCompressUnits(s.colTypes, key, row, s.cap, s.compressMemo())
}

// resolveColumns returns row with the unfetched values in the columns mask selects
// materialized through this store's pager (spec/design/large-values.md §14). The scan layer
// calls this per admitted row with the query's touched-set mask — the same static set the cost
// block charges (cost.md §3), so the physical chain reads / decompressions are exactly what the
// page_read/value_decompress units metered. When nothing needs resolution the row is returned
// as-is; otherwise a fresh copy is built — stored rows are shared with the tree and must never
// be mutated in place. Repeated scans therefore re-read (and are re-charged) consistently.
func (s *tableStore) resolveColumns(row storedRow, mask []bool) (storedRow, error) {
	needs := false
	for i, v := range row {
		if mask[i] && v.kind == valUnfetched {
			needs = true
			break
		}
	}
	if !needs {
		return row, nil
	}
	if s.paging == nil {
		panic("an unfetched value implies a paged store")
	}
	out := make(storedRow, len(row))
	copy(out, row)
	return s.resolveColumnsInPlace(out, mask)
}

// resolveColumnsBuffering is resolveColumns for an eager-lane relation buffer (large-values.md §16):
// a column buffer marks keeps a large text, bytea, or json value (stored out of line or compressed)
// by reference, marked buffered, instead of resolving it. buffer is nil, or marks columns of mask.
func (s *tableStore) resolveColumnsBuffering(row storedRow, mask, buffer []bool) (storedRow, error) {
	if buffer == nil {
		return s.resolveColumns(row, mask)
	}
	var kept []int
	resolve := mask
	for i, v := range row {
		if buffer[i] && v.kind == valUnfetched && v.unfetched().Form != 0x00 && stringPayload(s.colTypes[i]) {
			if kept == nil {
				resolve = slices.Clone(mask)
			}
			resolve[i] = false
			kept = append(kept, i)
		}
	}
	out, err := s.resolveColumns(row, resolve)
	if err != nil || kept == nil {
		return out, err
	}
	if &out[0] == &row[0] {
		out = slices.Clone(row)
	}
	for _, i := range kept {
		u := *out[i].unfetched()
		u.buffered = true
		out[i] = Value{kind: valUnfetched, ref: &u}
	}
	return out, nil
}

// resolveColumnsInPlace requires a private row slice. Values are replaced, never
// mutated, and resolution visits the same touched columns in the same order as
// resolveColumns. Streaming scan scratch is private; tree and read-ahead rows are not.
func (s *tableStore) resolveColumnsInPlace(out storedRow, mask []bool) (storedRow, error) {
	for i := range out {
		if mask[i] && out[i].kind == valUnfetched {
			v, err := resolveUnfetched(s.colTypes[i], out[i].unfetched(), s.paging.readBody, s.cap)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
	}
	return out, nil
}

// resolveValue materializes one deferred value of column col through this store's pager.
func (s *tableStore) resolveValue(col int, u *unfetchedValue) (Value, error) {
	if s.paging == nil {
		panic("an unfetched value implies a paged store")
	}
	return resolveUnfetched(s.colTypes[col], u, s.paging.readBody, s.cap)
}

// settleCarried settles the deferred values an UPDATE's new row carries over (large-values.md §15):
// one stays deferred only where the row's disposition plan, under its storage key, stores it in its
// stored form — so the commit writes it from its stored bytes and keeps its chain. Any other is
// resolved (unmetered, part of the rewrite), so a stored row's deferred values always equal its own
// plan's output — the invariant the scan cost walk and the commit encoder rely on. row is the
// caller's own copy and is updated in place.
func (s *tableStore) settleCarried(key []byte, row storedRow) (storedRow, error) {
	deferred := false
	for _, v := range row {
		if v.kind == valUnfetched {
			deferred = true
			break
		}
	}
	if !deferred {
		return row, nil
	}
	kept := deferredInStoredForm(s.colTypes, key, row, s.cap)
	for i, v := range row {
		if v.kind == valUnfetched && !kept[i] {
			r, err := s.resolveValue(i, v.unfetched())
			if err != nil {
				return nil, err
			}
			row[i] = r
		}
	}
	return row, nil
}

// settleRewritten settles the deferred values of a row a table rewrite copied (ALTER TABLE;
// large-values.md §15.2), as settleCarried does an UPDATE's: a large value of a column outside the
// new primary key stays deferred where the row's plan under the new column types stores it in its
// stored form; any other is resolved through its own handles, unmetered. row is the caller's own copy
// and is updated in place.
func settleRewritten(colTypes []colType, pk []int, key []byte, row storedRow, capacity pageCap) (storedRow, error) {
	deferred := false
	for i, v := range row {
		if v.kind != valUnfetched {
			continue
		}
		if v.unfetched().Form == 0x00 || slices.Contains(pk, i) {
			r, err := resolveUnfetchedSelf(v.unfetched())
			if err != nil {
				return nil, err
			}
			row[i] = r
			continue
		}
		deferred = true
	}
	if !deferred {
		return row, nil
	}
	kept := deferredInStoredForm(colTypes, key, row, capacity)
	for i, v := range row {
		if v.kind == valUnfetched && !kept[i] {
			r, err := resolveUnfetchedSelf(v.unfetched())
			if err != nil {
				return nil, err
			}
			row[i] = r
		}
	}
	return row, nil
}

// resolveInlineColumns returns row with only its inline-deferred values — the Form 0x00 unfetchedValue
// form L2 introduces (lazy-record.md §5b) — materialized, leaving the large-value forms
// (tagExternal/tagInlineComp/tagExternalComp) deferred for the §14 touched-set path. The internal
// index/FK-maintenance write paths read a faulted row's key columns directly (not via a touched-set
// mask); a key column is always inline (a value too large to be a key cannot be one), so this
// restores exactly the pre-L2 picture those paths assume — inline values resident, large values
// deferred. It is cost-free: an inline value's bytes are already owned, so it reads no overflow
// page and decompresses nothing. Used in place of resolveAll, which would instead read an untouched
// spilled column's chain (unmetered I/O the §14 contract forbids on these paths).
func (s *tableStore) resolveInlineColumns(row storedRow) (storedRow, error) {
	return resolveInlineColumnsOf(s.colTypes, row)
}

// retainedOldRow is the old row a rewrite keeps until its maintenance runs (index entries, foreign-key
// actions, RETURNING old.*): resolved, except that each column whose stored value is a large form
// (out of line or compressed) returns to that stored, deferred form unless keep marks it. That is the
// picture the maintenance paths expect (resolveInlineColumns: a key column is always inline), so the
// statement holds each large value decoded only while it builds the row's new version. keep may be
// nil (keep nothing resolved).
func retainedOldRow(resolved, stored storedRow, keep []bool) storedRow {
	out := resolved
	copied := false
	for i, sv := range stored {
		if sv.kind != valUnfetched || sv.unfetched().Form == 0x00 || resolved[i].kind == valUnfetched ||
			(keep != nil && keep[i]) {
			continue
		}
		if !copied {
			out = append(storedRow(nil), resolved...)
			copied = true
		}
		out[i] = sv
	}
	return out
}

// resolveInlineColumnsOf is resolveInlineColumns over explicit column types.
func resolveInlineColumnsOf(colTypes []colType, row storedRow) (storedRow, error) {
	needs := false
	for _, v := range row {
		if v.kind == valUnfetched && v.unfetched().Form == 0x00 {
			needs = true
			break
		}
	}
	if !needs {
		return row, nil
	}
	out := make(storedRow, len(row))
	copy(out, row)
	for i := range out {
		if out[i].kind == valUnfetched && out[i].unfetched().Form == 0x00 {
			// An inline form reads no overflow pages — fetch is never invoked.
			v, err := resolveUnfetched(colTypes[i], out[i].unfetched(), nil, pageCap{})
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
	}
	return out, nil
}

// resolveAll materializes EVERY unfetched value in row (all columns). The mutation path uses
// this on a row it is about to re-store (UPDATE), so the stored row is fully resident and its
// weight/disposition re-plan exactly like an eager writer's (large-values.md §14).
func (s *tableStore) resolveAll(row storedRow) (storedRow, error) {
	mask := make([]bool, len(s.colTypes))
	for i := range mask {
		mask[i] = true
	}
	return s.resolveColumns(row, mask)
}

// ScanRange streams the rows whose primary key lies within the bound to visit, in key order, stopping
// (without faulting further leaves) the moment visit returns a false `continue` — the genuine LIMIT
// short-circuit (spec/design/cost.md §3 "LIMIT short-circuit").
func (s *tableStore) ScanRange(b keyBound, visit func(key []byte, row storedRow) (bool, error)) error {
	if s.gist != nil {
		// Only an explicitly ordered scan of a GiST leaf set needs to
		// materialize keys. Mutation, rekey and compaction keep the tree.
		sorted := newTableStore(s.cap, nil)
		if err := s.gist.root.walk(map[uint32]bool{}, nil, nil, func(e gistLeafEntry) error {
			ok, err := sorted.Insert(gistLeafKey(s.gist.ops, e.bound, e.skey), nil)
			if err == nil && !ok {
				return newError(DataCorrupted, "duplicate GiST leaf key")
			}
			return err
		}); err != nil {
			return err
		}
		return sorted.rows.scanRange(b, nil, visit)
	}
	return s.rows.scanRange(b, s.leafSrc(), visit)
}

// ScanRangeRev is ScanRange in reverse: it yields the in-bound rows in DESCENDING key order — a
// DESC reverse scan (spec/design/cost.md §3), stopping the same way on a false `continue` so a
// reverse top-N short-circuits from the high end.
func (s *tableStore) ScanRangeRev(b keyBound, visit func(key []byte, row storedRow) (bool, error)) error {
	return s.rows.scanRangeRev(b, s.leafSrc(), visit)
}

// Entry is one stored (encoded key, row) pair.
type entry struct {
	Key []byte
	Row storedRow
}

// EntriesInKeyOrder returns all (key, row) pairs in encoded-key order. Used by the
// on-disk serializer (spec/fileformat/format.md), which stores each row's key
// verbatim (the key is not always reconstructable from the row — e.g. a no-PK
// table's synthetic rowid).
func (s *tableStore) EntriesInKeyOrder() ([]entry, error) {
	keys, vals, err := s.rows.inorder(s.leafSrc())
	if err != nil {
		return nil, err
	}
	out := make([]entry, len(keys))
	for i := range keys {
		out[i] = entry{Key: keys[i], Row: vals[i]}
	}
	return out, nil
}

// treeRoot is the root B-tree node of this store, for the page-backed serializer
// (spec/fileformat/format.md). nil for an empty table.
func (s *tableStore) treeRoot() *pnode { return s.rows.rootNode() }

// demoteCleanLeaves demotes this store's clean, persisted resident leaves to OnDisk references —
// the post-commit residency flip (bplus-reshape.md B4; pMap.demoteCleanLeaves). A no-op for
// scratch stores and GiST, whose disk roots are published separately. A store created in-session bound the
// domain pager at creation (snapshot.storePaging), so it flips like a loaded one; the flipped
// leaves fault back through the pool.
//
// A root leaf has no parent to hold an OnDisk reference, so it stays in the tree, re-faulted from the
// page the commit just wrote: its rows become the stored forms on disk, so the next commit that
// rewrites the leaf writes them from their stored bytes and keeps their chains (large-values.md §15.2),
// as it does for any other leaf. A resident root would instead re-plan its values and write them to
// fresh chains. When the commit resolved unfetched overflow references to re-encode the root's rows, it
// wrote those values into fresh chains and the old chains joined the free list (§14), so the resident
// rows' references would point at pages the next commit may reuse: if that re-fault fails the pager is
// poisoned, and no later commit can reuse the old chains, which stay intact until reopen. Any other
// failed re-fault keeps the root as it is, and a later read reports the page.
func (s *tableStore) demoteCleanLeaves() {
	if s.paging == nil {
		return
	}
	s.rows.demoteCleanLeaves()
	root := s.rows.root
	if root == nil || !root.isLeaf() || root.page == 0 || root.packed != nil {
		return
	}
	// must: the root's rows hold references the commit may have invalidated.
	must := rootReferencesChains(root)
	fresh, err := s.paging.faultLeaf(root.ref(), s.colTypes)
	if err == nil {
		s.rows.root = fresh
		return
	}
	if must {
		_ = s.paging.withPager(func(p *pager) error { p.poison(); return nil })
		return
	}
	if root.lazyBase == nil {
		return
	}
	// A lazy root whose page just written does not read back keeps its rows decoded from its old
	// page, which it holds.
	if decoded, err := decodedLeafCopy(root); err == nil {
		s.rows.root = decoded
	} else {
		_ = s.paging.withPager(func(p *pager) error { p.poison(); return nil })
	}
}

// rootReferencesChains reports whether a persisted root leaf's rows hold an unfetched reference to an
// overflow chain: the rows in vals, and a lazy root's untouched rows on its base page. A lazy root
// whose base rows do not decode counts as holding one, so it is re-faulted from the page just written.
func rootReferencesChains(root *pnode) bool {
	root.closeGap()
	if root.lazyBase == nil || !root.lazyBase.hasChains() {
		return rowsReferenceChains(root.vals)
	}
	rows, err := root.decodedRows()
	return err != nil || rowsReferenceChains(rows)
}

// rowsReferenceChains reports whether any value is an unfetched reference to an overflow chain.
func rowsReferenceChains(rows []storedRow) bool {
	for _, row := range rows {
		for _, v := range row {
			if v.kind == valUnfetched {
				if f := v.unfetched().Form; f == tagExternal || f == tagExternalComp {
					return true
				}
			}
		}
	}
	return false
}

// faultLeaf faults the clean leaf at page through this store's pool — the whole-image serializer's
// OnDisk-child materialization (format.go serializeNode; under B3 every database is demand-paged,
// in-memory included). A store with no paging context cannot hold an OnDisk child, so the panic is
// an internal wiring invariant.
func (s *tableStore) faultLeaf(page pageRef) (*pnode, error) {
	if s.paging == nil {
		panic("an OnDisk leaf implies a paged store")
	}
	return s.paging.faultLeaf(page, s.colTypes)
}

// setSkeleton installs a disk-loaded B+tree skeleton as this store's contents (format.go
// loadEnginePaged). Tables pass the exact v28 catalog count; index stores pass known=false.
func (s *tableStore) setSkeleton(root *pnode, rowCount int64, known bool) {
	s.rows = fromSkeleton(root, rowCount, known)
}

// Count returns the exact nonnegative row count and whether this store knows it. Table stores are
// always known; a loaded index skeleton is the only unknown case.
func (s *tableStore) Count() (int64, bool) {
	if s.gist != nil {
		return int64(s.gist.len), s.gist.len >= 0
	}
	return s.rows.Count()
}
