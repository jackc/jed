package jed

// PROTOTYPE (spec/design/catalog-tree.md): the catalog as a copy-on-write B+tree of entries instead of
// a chain rewritten whole. On with JED_CATALOG_TREE=1; a file written with it on is readable only with
// it on (the prototype shares format_version with the chain layout).
//
// The tree is a store of the snapshot under catStoreKey, with one bytea value column, so the snapshot's
// clone, publish, reclamation and reachability walks cover it like a table's tree. Its entries:
//
//	group ‖ terminated(name) [‖ column u16 ‖ stats_kind u8 ‖ item_ordinal u16]  →  body
//
// A body is the chain layout's entry, kind byte included, with two exceptions: a table definition
// (group 4) carries zero roots and a zero row count, and a table's state (group 5: root, row count,
// index roots) is an entry of its own.
//
// Gaps: interiors of the catalog tree are never deferred (planDeferral runs before the tree is
// edited); the integrity check, backup and the page-service delta check still expect a chain; the
// Ruby reference does not read the layout.

import (
	"bytes"
	"os"
	"sort"
)

var (
	catTreeMode   = os.Getenv("JED_CATALOG_TREE") != ""
	catTreeVerify = os.Getenv("JED_CATALOG_TREE_VERIFY") != ""
)

func catTreeOn() bool { return catTreeMode }

// catStoreKey is the catalog tree's key among a snapshot's stores. No table can take it: an
// identifier never holds a NUL byte.
const catStoreKey = "\x00catalog"

var catColTypes = []colType{scalarColType(scalarBytea)}

const (
	// catGroupDatabase is the group of the database entry: one entry, key the group byte alone, body
	// empty. It is always present, so the tree is never empty and its root is always a page
	// (catalog-tree.md §7 decision 4).
	catGroupDatabase  byte = 0
	catGroupType      byte = 1
	catGroupSequence  byte = 2
	catGroupCollation byte = 3
	catGroupTable     byte = 4
	catGroupState     byte = 5
	catGroupStats     byte = 6
	catGroupView      byte = 7
)

type catEntry struct {
	key  []byte
	body []byte // nil in an edit: delete the key
}

// catSync is what a snapshot's catalog tree holds, by identity: the catalog objects it was last
// brought to, and each table's state body. Catalog objects are never mutated in place, so an object
// whose pointer is unchanged has unchanged entries. root ties it to the tree it describes: the tree's
// root page (0: an empty tree), which names the tree's content while the snapshot is live. The root
// node's address would not do, since the post-commit residency flip replaces the node.
type catSync struct {
	root             uint32
	tables           map[string]*catTable
	types            map[string]*compositeType
	sequences        map[string]*sequenceDef
	views            map[string]*viewDef
	collations       map[string]*compiledCollation
	stats            map[string]map[int]*columnStatistics
	defaultCollation string
	state            map[string]catTableState
	// grew says the sync that built this added an entry or lengthened a body: the catalog tree's form
	// of "the commit grows the catalog" in the storage limit's repair exemption (memory.md §8.3).
	grew bool
}

func catKey(group byte, name string) []byte {
	return append([]byte{group}, encodeTerminated([]byte(name))...)
}

func catStatsPrefix(table string, column int) []byte {
	return appendU16(catKey(catGroupStats, table), uint16(column))
}

// catStatsKey is the key of one chain-layout statistics entry: its table, column, kind, and (for an
// item) ordinal are the entry's leading fields.
func catStatsKey(entry []byte) []byte {
	kind := entry[1]
	n := int(entry[2])<<8 | int(entry[3])
	table := string(entry[4 : 4+n])
	rest := entry[4+n:]
	key := append(catKey(catGroupStats, table), rest[0], rest[1], kind)
	if kind == 0 {
		return append(key, 0, 0)
	}
	return append(key, rest[2], rest[3])
}

func catStateBody(root pageRef, rowCount int64, indexRoots []pageRef, pcap pageCap) []byte {
	out := root.appendTo(nil, pcap)
	out = appendI64(out, rowCount)
	out = appendU16(out, uint16(len(indexRoots)))
	for _, r := range indexRoots {
		out = r.appendTo(out, pcap)
	}
	return out
}

type catTableState struct {
	root       pageRef
	rowCount   int64
	indexRoots []pageRef
}

// same reports whether two tables' state is equal, which is whether their state bodies are.
func (a catTableState) same(b catTableState) bool {
	if a.root != b.root || a.rowCount != b.rowCount || len(a.indexRoots) != len(b.indexRoots) {
		return false
	}
	for i := range a.indexRoots {
		if a.indexRoots[i] != b.indexRoots[i] {
			return false
		}
	}
	return true
}

func decodeCatState(body []byte, pcap pageCap) (catTableState, error) {
	var st catTableState
	pos := 0
	var err error
	if st.root, err = readPageRef(body, &pos, pcap); err != nil {
		return st, err
	}
	if st.rowCount, err = readI64(body, &pos); err != nil {
		return st, err
	}
	n, err := readU16(body, &pos)
	if err != nil {
		return st, err
	}
	for i := 0; i < int(n); i++ {
		r, err := readPageRef(body, &pos, pcap)
		if err != nil {
			return st, err
		}
		st.indexRoots = append(st.indexRoots, r)
	}
	if pos != len(body) {
		return st, newError(DataCorrupted, "trailing bytes in a table state entry")
	}
	return st, nil
}

// catRootPage is the page of the tree's root: 0 for an empty tree and for a root not yet written.
func catRootPage(store *tableStore) uint32 {
	if r := store.treeRoot(); r != nil {
		return r.page
	}
	return 0
}

// catStore is the snapshot's catalog tree, created empty on first use (a database that was created,
// not loaded, has an empty catalog).
func (s *snapshot) catStore(pcap pageCap) *tableStore {
	st := s.stores[catStoreKey]
	if st == nil {
		st = newTableStore(pcap, catColTypes)
		if s.storePaging != nil {
			st.attachPaging(s.storePaging)
		}
		s.stores[catStoreKey] = st
	}
	return st
}

func (s *snapshot) catTableDef(name string, pcap pageCap, sym symChainRef) catEntry {
	t := s.tables[name]
	if t.Name != name {
		panic("catalog tree: a table is not keyed by its name")
	}
	body := tableEntryBytes(t, pageRef{}, make([]pageRef, len(t.Indexes)), 0, pcap, sym)
	return catEntry{key: catKey(catGroupTable, name), body: append([]byte{0}, body...)}
}

func (s *snapshot) catCollations() ([]catEntry, error) {
	refs, err := s.referencedCollations()
	if err != nil {
		return nil, err
	}
	out := make([]catEntry, 0, len(refs))
	for _, c := range refs {
		out = append(out, catEntry{key: catKey(catGroupCollation, c.Name), body: append([]byte{3}, collationEntryBytes(c, s.defaultCollation == c.Name)...)})
	}
	return out, nil
}

func (s *snapshot) catStats(table string, column int) []catEntry {
	st := s.statistics[table][column]
	if st == nil || s.tables[table] == nil {
		return nil
	}
	entries := statisticsColumnEntries(s, sortedColumnStatistics{table: table, column: column, statistics: st})
	out := make([]catEntry, len(entries))
	for i, e := range entries {
		out[i] = catEntry{key: catStatsKey(e), body: e}
	}
	return out
}

// catAllEntries is every entry of the snapshot's catalog, in key order.
func (s *snapshot) catAllEntries(keys []string, state map[string]string, symRefs []symChainRef, pcap pageCap) ([]catEntry, error) {
	out := []catEntry{{key: []byte{catGroupDatabase}, body: []byte{}}}
	for _, ct := range s.compositeTypesSorted() {
		out = append(out, catEntry{key: catKey(catGroupType, ct.Name), body: append([]byte{1}, compositeTypeEntryBytes(ct)...)})
	}
	for _, sq := range s.sequencesSorted() {
		out = append(out, catEntry{key: catKey(catGroupSequence, sq.Name), body: append([]byte{2}, sequenceEntryBytes(sq)...)})
	}
	colls, err := s.catCollations()
	if err != nil {
		return nil, err
	}
	out = append(out, colls...)
	for ti, k := range keys {
		out = append(out, s.catTableDef(k, pcap, symRefs[ti]))
	}
	for _, k := range keys {
		out = append(out, catEntry{key: catKey(catGroupState, k), body: []byte(state[k])})
	}
	for _, item := range s.statisticsSorted() {
		out = append(out, s.catStats(item.table, item.column)...)
	}
	for _, v := range s.viewsSorted() {
		out = append(out, catEntry{key: catKey(catGroupView, v.Name), body: append([]byte{5}, viewEntryBytes(v)...)})
	}
	sort.SliceStable(out, func(i, j int) bool { return bytes.Compare(out[i].key, out[j].key) < 0 })
	return out, nil
}

// prefixEnd is the least key greater than every key with the prefix, or nil when there is none.
func prefixEnd(prefix []byte) []byte {
	end := append([]byte(nil), prefix...)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 0xFF {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}

// catScan reads the tree's entries under prefix (nil: all of them), in key order.
func catScan(store *tableStore, prefix []byte) ([]catEntry, error) {
	var b keyBound
	if prefix != nil {
		b = keyBound{lo: prefix, loInc: true, hi: prefixEnd(prefix)}
	}
	var out []catEntry
	err := store.ScanRange(b, func(key []byte, row storedRow) (bool, error) {
		full, err := store.resolveAll(row)
		if err != nil {
			return false, err
		}
		if len(full) != 1 || full[0].kind != ValBytea {
			return false, newError(DataCorrupted, "malformed catalog tree entry")
		}
		out = append(out, catEntry{key: append([]byte(nil), key...), body: []byte(full[0].str())})
		return true, nil
	})
	return out, err
}

// catDiff is the edits that take have to want (both in key order): a delete for each key want lacks,
// a put for each entry that is new or whose body differs. An entry whose bytes are unchanged is never
// rewritten (catalog-tree.md §3.3).
func catDiff(have, want []catEntry) []catEntry {
	ops, _ := catDiffGrows(have, want)
	return ops
}

// catDiffGrows is catDiff, and whether the edits add an entry or lengthen a body.
func catDiffGrows(have, want []catEntry) ([]catEntry, bool) {
	var ops []catEntry
	grows := false
	i, j := 0, 0
	for i < len(have) || j < len(want) {
		c := 0
		switch {
		case i == len(have):
			c = 1
		case j == len(want):
			c = -1
		default:
			c = bytes.Compare(have[i].key, want[j].key)
		}
		switch {
		case c < 0:
			ops = append(ops, catEntry{key: have[i].key})
			i++
		case c > 0:
			ops = append(ops, want[j])
			grows = true
			j++
		default:
			if !bytes.Equal(have[i].body, want[j].body) {
				ops = append(ops, want[j])
				grows = grows || len(want[j].body) > len(have[i].body)
			}
			i++
			j++
		}
	}
	return ops, grows
}

// syncCatalog brings store to the catalog of s with the given tree roots and returns what it then
// holds. With a sync that describes store, only the objects that changed are encoded and compared
// against the tree; otherwise every entry is.
func (s *snapshot) syncCatalog(store *tableStore, sync *catSync, keys []string, rootDataPage []pageRef, indexRoots [][]pageRef, symRefs []symChainRef, pcap pageCap) (*catSync, error) {
	facts := make([]catTableState, len(keys))
	for ti, k := range keys {
		rowCount, known := s.stores[k].Count()
		if !known {
			panic("table stores always carry an exact row count")
		}
		if err := checkTableRowCount(rootDataPage[ti].page, rowCount); err != nil {
			return nil, err
		}
		facts[ti] = catTableState{root: rootDataPage[ti], rowCount: rowCount, indexRoots: indexRoots[ti]}
	}
	// bodies is every table's state body, for the paths that compare the whole catalog.
	bodies := func() map[string]string {
		m := make(map[string]string, len(keys))
		for ti, k := range keys {
			m[k] = string(catStateBody(facts[ti].root, facts[ti].rowCount, facts[ti].indexRoots, pcap))
		}
		return m
	}
	out := &catSync{defaultCollation: s.defaultCollation}
	var ops []catEntry
	if sync == nil || sync.root != catRootPage(store) || (sync.root == 0 && store.treeRoot() != nil) {
		want, err := s.catAllEntries(keys, bodies(), symRefs, pcap)
		if err != nil {
			return nil, err
		}
		have, err := catScan(store, nil)
		if err != nil {
			return nil, err
		}
		ops, out.grew = catDiffGrows(have, want)
		out.state = make(map[string]catTableState, len(keys))
		for ti, k := range keys {
			out.state[k] = facts[ti]
		}
	} else {
		// A map of sync is shared with out while its objects are the snapshot's; it is copied from the
		// snapshot once one differs. No map of a catSync is written after the sync is built.
		out.types, out.sequences, out.views = sync.types, sync.sequences, sync.views
		out.tables, out.collations, out.stats, out.state = sync.tables, sync.collations, sync.stats, sync.state
		typesChanged, seqsChanged, viewsChanged, statsChanged := len(sync.types) != len(s.types), len(sync.sequences) != len(s.sequences), len(sync.views) != len(s.views), false
		// candidate compares the tree's entries under prefix with want.
		candidate := func(prefix []byte, want []catEntry) error {
			have, err := catScan(store, prefix)
			if err != nil {
				return err
			}
			edits, grows := catDiffGrows(have, want)
			ops = append(ops, edits...)
			out.grew = out.grew || grows
			return nil
		}
		one := func(group byte, name string, present bool, body func() []byte) error {
			key := catKey(group, name)
			var want []catEntry
			if present {
				want = []catEntry{{key: key, body: body()}}
			}
			return candidate(key, want)
		}
		for name, ct := range s.types {
			if sync.types[name] != ct {
				typesChanged = true
				if err := one(catGroupType, name, true, func() []byte { return append([]byte{1}, compositeTypeEntryBytes(ct)...) }); err != nil {
					return nil, err
				}
			}
		}
		for name := range sync.types {
			if s.types[name] == nil {
				if err := one(catGroupType, name, false, nil); err != nil {
					return nil, err
				}
			}
		}
		for name, sq := range s.sequences {
			if sync.sequences[name] != sq {
				seqsChanged = true
				if err := one(catGroupSequence, name, true, func() []byte { return append([]byte{2}, sequenceEntryBytes(sq)...) }); err != nil {
					return nil, err
				}
			}
		}
		for name := range sync.sequences {
			if s.sequences[name] == nil {
				if err := one(catGroupSequence, name, false, nil); err != nil {
					return nil, err
				}
			}
		}
		for name, v := range s.views {
			if sync.views[name] != v {
				viewsChanged = true
				if err := one(catGroupView, name, true, func() []byte { return append([]byte{5}, viewEntryBytes(v)...) }); err != nil {
					return nil, err
				}
			}
		}
		for name := range sync.views {
			if s.views[name] == nil {
				if err := one(catGroupView, name, false, nil); err != nil {
					return nil, err
				}
			}
		}
		// Table definitions. A changed or dropped table also makes its statistics candidates: their
		// entries carry the table's name and its column types.
		typesCountChanged := len(sync.types) != len(s.types)
		changed := map[string]bool{}
		for ti, name := range keys {
			if sync.tables[name] != s.tables[name] || leafSymCol {
				changed[name] = true
				def := s.catTableDef(name, pcap, symRefs[ti])
				if err := candidate(def.key, []catEntry{def}); err != nil {
					return nil, err
				}
			}
		}
		for name := range sync.tables {
			if s.tables[name] == nil {
				changed[name] = true
				if err := one(catGroupTable, name, false, nil); err != nil {
					return nil, err
				}
			}
		}
		tablesChanged := len(changed) > 0
		// Collation references derive from the columns and the default.
		collsChanged := len(sync.collations) != len(s.collations)
		for name, c := range s.collations {
			collsChanged = collsChanged || sync.collations[name] != c
		}
		if typesCountChanged || tablesChanged || collsChanged || sync.defaultCollation != s.defaultCollation {
			colls, err := s.catCollations()
			if err != nil {
				return nil, err
			}
			if err := candidate([]byte{catGroupCollation}, colls); err != nil {
				return nil, err
			}
		}
		// State: a table's facts are compared with the ones the tree holds, and a body is encoded only
		// for a table whose facts moved. A dropped table is in changed.
		ownState := false
		setState := func(name string, st *catTableState) {
			if !ownState {
				out.state = make(map[string]catTableState, len(sync.state)+1)
				for k, v := range sync.state {
					out.state[k] = v
				}
				ownState = true
			}
			if st == nil {
				delete(out.state, name)
			} else {
				out.state[name] = *st
			}
		}
		for ti, name := range keys {
			old, ok := sync.state[name]
			if ok && old.same(facts[ti]) {
				continue
			}
			out.grew = out.grew || !ok || len(facts[ti].indexRoots) > len(old.indexRoots)
			setState(name, &facts[ti])
			ops = append(ops, catEntry{key: catKey(catGroupState, name), body: catStateBody(facts[ti].root, facts[ti].rowCount, facts[ti].indexRoots, pcap)})
		}
		for name := range changed {
			if s.tables[name] == nil {
				setState(name, nil)
				ops = append(ops, catEntry{key: catKey(catGroupState, name)})
			}
		}
		// Statistics, per column.
		for t, cols := range s.statistics {
			old := sync.stats[t]
			for c, st := range cols {
				if old[c] != st {
					statsChanged = true
				} else if !changed[t] {
					continue
				}
				if err := candidate(catStatsPrefix(t, c), s.catStats(t, c)); err != nil {
					return nil, err
				}
			}
			for c := range old {
				if _, ok := cols[c]; !ok {
					statsChanged = true
					if err := candidate(catStatsPrefix(t, c), nil); err != nil {
						return nil, err
					}
				}
			}
		}
		for t, old := range sync.stats {
			if _, ok := s.statistics[t]; ok {
				continue
			}
			statsChanged = true
			for c := range old {
				if err := candidate(catStatsPrefix(t, c), nil); err != nil {
					return nil, err
				}
			}
		}
		if !typesChanged {
			typesChanged = typesCountChanged
		}
		out.fill(s, typesChanged, seqsChanged, viewsChanged, tablesChanged || len(sync.tables) != len(s.tables), collsChanged, statsChanged)
	}
	if sync == nil || out.tables == nil {
		out.fill(s, true, true, true, true, true, true)
	}
	// Edits apply in ascending key order, so the tree is a function of the two catalogs.
	sort.SliceStable(ops, func(i, j int) bool { return bytes.Compare(ops[i].key, ops[j].key) < 0 })
	for _, op := range ops {
		if op.body == nil {
			if _, err := store.rows.Delete(op.key, store.cap, store.writeShape(), store.leafSrc()); err != nil {
				return nil, err
			}
			continue
		}
		row := storedRow{ByteaValue(op.body)}
		weight, _ := store.weight(op.key, row)
		if _, err := store.rows.Put(op.key, row, weight, store.cap, store.writeShape(), store.leafSrc()); err != nil {
			return nil, err
		}
	}
	if catTreeVerify {
		want, err := s.catAllEntries(keys, bodies(), symRefs, pcap)
		if err != nil {
			return nil, err
		}
		have, err := catScan(store, nil)
		if err != nil {
			return nil, err
		}
		if d := catDiff(have, want); len(d) != 0 {
			panic("catalog tree: an incremental sync missed a changed entry")
		}
		if len(out.state) != len(keys) {
			panic("catalog tree: the synced state does not cover the tables")
		}
		for ti, k := range keys {
			if st, ok := out.state[k]; !ok || !st.same(facts[ti]) {
				panic("catalog tree: the synced state is not the tables' state")
			}
		}
	}
	out.root = catRootPage(store)
	return out, nil
}

// fill copies the snapshot's object maps into the sync, each one only when asked.
func (c *catSync) fill(s *snapshot, types, sequences, views, tables, collations, stats bool) {
	if types {
		c.types = make(map[string]*compositeType, len(s.types))
		for k, v := range s.types {
			c.types[k] = v
		}
	}
	if sequences {
		c.sequences = make(map[string]*sequenceDef, len(s.sequences))
		for k, v := range s.sequences {
			c.sequences[k] = v
		}
	}
	if views {
		c.views = make(map[string]*viewDef, len(s.views))
		for k, v := range s.views {
			c.views[k] = v
		}
	}
	if tables {
		c.tables = make(map[string]*catTable, len(s.tables))
		for k, v := range s.tables {
			c.tables[k] = v
		}
	}
	if collations {
		c.collations = make(map[string]*compiledCollation, len(s.collations))
		for k, v := range s.collations {
			c.collations[k] = v
		}
	}
	if stats {
		c.stats = make(map[string]map[int]*columnStatistics, len(s.statistics))
		for t, cols := range s.statistics {
			m := make(map[int]*columnStatistics, len(cols))
			for col, st := range cols {
				m[col] = st
			}
			c.stats[t] = m
		}
	}
}

// catTouch puts the database entry with the body it already holds, dirtying its leaf and the path
// to it (catalog-tree.md §7 decision 3). No entry is deleted, so the tree keeps its shape.
func catTouch(store *tableStore) error {
	key := []byte{catGroupDatabase}
	row := storedRow{ByteaValue([]byte{})}
	weight, _ := store.weight(key, row)
	_, err := store.rows.Put(key, row, weight, store.cap, store.writeShape(), store.leafSrc())
	return err
}

// planCatalog is deferral for the catalog tree (deferred-interior.md §9.4, catalog-tree.md §3.4). The
// commit edits the catalog tree after the other trees are allocated, since a state entry holds their
// roots, so it is planned then, by the same rules: a dirty catalog interior keeps its page under the
// retention rule, and an entry of the committed list whose catalog parent the commit retires is
// dropped. If the catalog's entries would take the list past its capacity, the catalog tree retains
// nothing in this commit: its dirty interiors are written fresh, and the other trees keep their plan.
func (d *deferCtx) planCatalog(root *pnode) {
	kept := map[uint32]bool{}
	retain := map[uint32]bool{}
	var adds []remapKey
	if root != nil {
		planNode(root, d.migrate, kept, retain, &adds)
	}
	reached := map[uint32]bool{}
	if len(d.e0Parents) > 0 {
		visitRetired(d.catPrev, kept, d.e0Parents, reached)
	}
	e := d.remap.clone()
	for p := range reached {
		if !retain[p] {
			e.dropParent(p)
		}
	}
	size := e.len()
	for _, k := range adds {
		if !e.has(k) {
			size++
		}
	}
	if size > d.capacity {
		for p := range reached {
			d.remap.dropParent(p)
		}
		return
	}
	for p := range reached {
		if !retain[p] {
			d.remap.dropParent(p)
		}
	}
	for p := range retain {
		d.retain[p] = true
	}
}

// catMigrateTarget is the page catMigrate should move: m when the next page the allocator would hand
// out is below it, else 0. The migration page is defined against the committed free list, but a commit
// may be barred from reusing it (a reader pins an older version, or a relaxed batch allows only its
// floor's free pages); the node would then land at the top of the file and be moved again by every
// commit. It consumes nothing.
func catMigrateTarget(m uint32, alloc *pageAlloc) uint32 {
	if m == 0 {
		return 0
	}
	next := alloc.next
	if alloc.reuse {
		for _, p := range alloc.free[alloc.cursor:] {
			if alloc.allowed == nil || alloc.allowed[p] {
				next = p
				break
			}
		}
	}
	if next < m {
		return m
	}
	return 0
}

// catMigrate makes the commit write the catalog tree node at page m fresh (m is the migration page,
// the top page of the file when it blocks trailing truncation; 0: none). The catalog tree is the
// last thing every commit allocates, so its pages land at the top of the file, and a commit that
// changes no catalog entry would otherwise leave them there. An interior is copied as a dirty node
// that replaces no page; a leaf has its first entry put with the row it holds, which copies the leaf
// and nothing in it. Each ancestor is a dirty copy that may still keep its page.
func catMigrate(store *tableStore, m uint32) error {
	root := store.treeRoot()
	if m == 0 || root == nil {
		return nil
	}
	var leafLo []byte // the lower bound of the leaf at m, when m is a leaf
	leafFound := false
	var move func(n *pnode, lo []byte) *pnode
	move = func(n *pnode, lo []byte) *pnode {
		if n.isLeaf() {
			if n.page == m {
				leafLo, leafFound = lo, true
			}
			return nil
		}
		if n.page == m {
			return &pnode{keys: n.keys, children: n.children}
		}
		for i, c := range n.children {
			childLo := lo
			if i > 0 {
				childLo = n.keys[i-1]
			}
			if c.node == nil {
				if c.page == m {
					leafLo, leafFound = childLo, true
					return nil
				}
				continue
			}
			r := move(c.node, childLo)
			if leafFound {
				return nil
			}
			if r == nil {
				continue
			}
			children := append(make([]childRef, 0, len(n.children)), n.children...)
			children[i] = residentRef(r)
			origin, same := originOf(n)
			return &pnode{keys: n.keys, children: children, owner: n.owner, origin: origin, sameKeys: same}
		}
		return nil
	}
	if r := move(root, nil); r != nil {
		store.rows.root = r
		return nil
	}
	if !leafFound {
		return nil
	}
	var b keyBound
	if leafLo != nil {
		b = keyBound{lo: leafLo, loInc: true}
	}
	var key []byte
	var row storedRow
	if err := store.ScanRange(b, func(k []byte, r storedRow) (bool, error) {
		key, row = append([]byte(nil), k...), r
		return false, nil
	}); err != nil || key == nil {
		return err
	}
	weight, _ := store.weight(key, row)
	_, err := store.rows.Put(key, row, weight, store.cap, store.writeShape(), store.leafSrc())
	return err
}

// catLoaded is a loaded catalog tree: the chain layout's entry stream (every entry but the state
// entries, in key order), its entry count, and each table's state by its state key.
type catLoaded struct {
	store   *tableStore
	payload []byte
	items   uint32
	state   map[string]catTableState
}

// loadCatalogTree reads the catalog tree rooted at root.
func loadCatalogTree(paging *sharedPaging, root pageRef, remap *remapState) (*catLoaded, error) {
	pcap := paging.cap()
	store := newTableStore(pcap, catColTypes)
	store.attachPaging(paging)
	out := &catLoaded{store: store, state: map[string]catTableState{}}
	skeleton, err := readSkeleton(paging, root, catColTypes, remap)
	if err != nil {
		return nil, err
	}
	store.setSkeleton(skeleton, 0, false)
	entries, err := catScan(store, nil)
	if err != nil {
		return nil, err
	}
	// The load is the only reader of most catalog leaves until an entry on one changes, so it does not
	// leave them in the pool.
	var drop func(n *pnode)
	drop = func(n *pnode) {
		if n.page != 0 && n.isLeaf() {
			paging.pool.invalidate(n.page)
		}
		for _, c := range n.children {
			if c.node == nil {
				paging.pool.invalidate(c.page)
			} else {
				drop(c.node)
			}
		}
	}
	drop(skeleton)
	database := false
	for _, e := range entries {
		if len(e.key) == 0 {
			return nil, newError(DataCorrupted, "empty catalog tree key")
		}
		if e.key[0] == catGroupDatabase {
			if len(e.key) != 1 || len(e.body) != 0 {
				return nil, newError(DataCorrupted, "malformed catalog database entry")
			}
			database = true
			continue
		}
		if e.key[0] == catGroupState {
			st, err := decodeCatState(e.body, pcap)
			if err != nil {
				return nil, err
			}
			out.state[string(e.key)] = st
			continue
		}
		out.payload = append(out.payload, e.body...)
		out.items++
	}
	if !database {
		return nil, newError(DataCorrupted, "the catalog tree has no database entry")
	}
	return out, nil
}

// adoptCatalogTree installs a loaded catalog tree in the snapshot the load built from it, which the
// tree then describes exactly.
func (s *snapshot) adoptCatalogTree(loaded *catLoaded) {
	s.stores[catStoreKey] = loaded.store
	sync := &catSync{root: catRootPage(loaded.store), defaultCollation: s.defaultCollation, state: make(map[string]catTableState, len(s.tables))}
	for k := range s.tables {
		sync.state[k] = loaded.state[string(catKey(catGroupState, k))]
	}
	sync.fill(s, true, true, true, true, true, true)
	s.catSync = sync
}

// catTreeTable is the catalog tree's shape for the integrity check's structural walk: one value
// column and no primary-key columns, so each body is decoded (reaching its overflow chain) and no key
// is re-derived from it.
var catTreeTable = &catTable{Columns: []catColumn{{Name: "body"}}}

// checkCatalogTree is checkCatalog for a catalog tree: it walks the tree (its pages reached first),
// takes each GiST index's root from its table's state entry, and compares the stored entries with the
// encoding of the snapshot's catalog.
func (k *integrityChecker) checkCatalogTree() error {
	root := pageRef{page: k.gen.meta.rootPage, tag: k.gen.meta.rootTag}
	k.gistRoots = map[string]pageRef{}
	var stored []catEntry
	if root.page != 0 {
		walk := &integrityTree{k: k, object: "", colTypes: catColTypes, table: catTreeTable, leafDepth: -1, readable: true, catalog: true}
		rows := k.report.Rows
		if err := walk.visit(root, 0, nil, nil); err != nil {
			return err
		}
		k.report.Rows = rows // catalog entries are not table rows
		if !walk.readable || walk.badRow {
			k.damaged = true
			return nil
		}
		malformed := false
		if err := k.scanRows(root, catColTypes, 0, func(key []byte, row storedRow) error {
			if len(row) != 1 || row[0].kind != ValBytea {
				malformed = true
				return nil
			}
			stored = append(stored, catEntry{key: append([]byte(nil), key...), body: []byte(row[0].str())})
			return nil
		}); err != nil {
			return err
		}
		if malformed {
			k.damaged = true
			return k.add(IntegrityCatalogPageCorrupt, "", integrityPage(root.page), nil, "a catalog tree entry is not a byte string")
		}
	}
	storedState := map[string]catTableState{}
	for _, e := range stored {
		if len(e.key) > 0 && e.key[0] == catGroupState {
			st, err := decodeCatState(e.body, k.pcap)
			if err != nil {
				k.damaged = true
				return k.add(IntegrityCatalogPageCorrupt, "", integrityPage(root.page), nil, err.Error())
			}
			storedState[string(e.key)] = st
		}
	}
	keys := make([]string, 0, len(k.snap.tables))
	for name := range k.snap.tables {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	state := make(map[string]string, len(keys))
	for _, name := range keys {
		var tableRoot pageRef
		if r := k.snap.stores[name].treeRoot(); r != nil {
			tableRoot = r.ref()
		}
		have := storedState[string(catKey(catGroupState, name))]
		var indexRoots []pageRef
		for j, idx := range k.snap.tables[name].Indexes {
			var r pageRef
			if idx.Kind == indexGist {
				if j < len(have.indexRoots) {
					r = have.indexRoots[j]
				}
				k.gistRoots[idx.Name] = r
			} else if ist := k.snap.indexStores[idx.Name]; ist != nil {
				if n := ist.treeRoot(); n != nil {
					r = n.ref()
				}
			}
			indexRoots = append(indexRoots, r)
		}
		rowCount, _ := k.snap.stores[name].Count()
		state[name] = string(catStateBody(tableRoot, rowCount, indexRoots, k.pcap))
	}
	k.gistKnown = true
	want, err := k.snap.catAllEntries(keys, state, k.snap.symRefs(keys), k.pcap)
	if err != nil {
		if isCorruption(err) {
			return k.add(IntegrityCatalogMismatch, "", integrityPage(root.page), nil, err.Error())
		}
		return err
	}
	if len(catDiff(stored, want)) != 0 {
		return k.add(IntegrityCatalogMismatch, "", integrityPage(root.page), nil, "the stored catalog tree is not the encoding of the catalog")
	}
	return nil
}
