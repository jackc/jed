package jed

// The catalog tree (spec/fileformat/format.md *Catalog*; spec/design/catalog-tree.md): the catalog is
// a copy-on-write B+tree of entries, one more table-shaped tree, rooted at the meta's root_page.
//
// The tree is a store of the snapshot under catStoreKey, with one bytea value column, so the snapshot's
// clone, publish, reclamation and reachability walks cover it like a table's tree. Its entries:
//
//	group ‖ name_key [‖ column u16 ‖ stats_kind u8 ‖ item_ordinal u16]  →  body
//
// A body is the entry without the fields its key carries. A table has two entries: its definition
// (group 4) and its state (group 5: root, row count, index roots), so that ordinary DML does not
// rewrite the definition. One database entry (group 0) is always present, so the tree is never
// empty.
//
// A commit edits the tree (syncCatalog) after the other trees are allocated, putting only the
// entries whose bytes changed, then plans and writes its dirty nodes (planCatalog, catMigrate).
// JED_CATALOG_TREE_VERIFY=1 re-checks every incremental sync against a full encoding.

import (
	"bytes"
	"os"
	"sort"
	"unicode/utf8"
)

// catTreeVerify makes every incremental sync of the catalog tree check itself against a full encoding
// of the catalog, and panic on an entry it missed (a test and debugging aid).
var catTreeVerify = os.Getenv("JED_CATALOG_TREE_VERIFY") != ""

// catStoreKey is the catalog tree's key among a snapshot's stores. No table can take it: an
// identifier never holds a NUL byte.
const catStoreKey = "\x00catalog"

var catColTypes = []colType{scalarColType(carrierVarbytes)}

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
	// catGroupEnum is the group of the enum-type entries (format v57, spec/design/enum.md §4).
	catGroupEnum byte = 8
	// catGroupDomain is the group of the domain entries (format v58, spec/design/domain.md §7).
	catGroupDomain byte = 9
	// catGroupTypeDir is the group of the type directory entries (format v74, format.md *Type directory
	// entry*; layout-classes.md §13.8).
	catGroupTypeDir byte = 10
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
	enums            map[string]*enumType
	domains          map[string]*domainType
	sequences        map[string]*sequenceDef
	views            map[string]*viewDef
	functions        map[string]*funcDef
	operators        map[string]*operDef
	aggregates       map[string]*aggDef
	casts            map[string]*castDef
	collations       map[string]*compiledCollation
	stats            map[string]map[int]*columnStatistics
	defaultCollation string
	state            map[string]catTableState
	// dir and dirEntries are the type directory the tree holds (format.md *Type directory entry*):
	// the writer of its references and its entries in key order.
	dir        *typeDirWriter
	dirEntries []catEntry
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

// catStripName is a chain-layout entry (which leads with its name, a u16 length and the bytes)
// without the name: the entry's v56 body, since the key carries the name (format.md *Catalog*).
func catStripName(entry []byte) []byte {
	n := int(entry[0])<<8 | int(entry[1])
	return entry[2+n:]
}

// catCollationBody is a chain-layout collation entry (flags, then the name) as a v56 body.
func catCollationBody(entry []byte) []byte {
	return append([]byte{entry[0]}, catStripName(entry[1:])...)
}

// catStatsBody is a chain-layout statistics entry (kind 4, stats_kind, table, column, and an item's
// ordinal) without those fields, which its key carries.
func catStatsBody(entry []byte) []byte {
	kind := entry[1]
	rest := catStripName(entry[2:])[2:] // past the table name and the column ordinal
	if kind != 0 {
		rest = rest[2:] // an item's ordinal
	}
	return rest
}

// catStateBody is a table state entry's body (format.md *Table state entry*): root_data_page,
// row_count, then one index_root_page per index of the definition, with no count.
func catStateBody(root pageRef, rowCount int64, indexRoots []pageRef, pcap pageCap) []byte {
	out := root.appendTo(nil, pcap)
	out = appendI64(out, rowCount)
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
	if err := checkTableRowCount(st.root.page, st.rowCount); err != nil {
		return st, err
	}
	// The body carries no count: the index roots run to its end, and the loader checks their number
	// against the table definition's indexes.
	for pos < len(body) {
		r, err := readPageRef(body, &pos, pcap)
		if err != nil {
			return st, newError(DataCorrupted, "a table state entry has the wrong length")
		}
		st.indexRoots = append(st.indexRoots, r)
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

func (s *snapshot) catTableDef(name string, pcap pageCap, sym symChainRef, w *typeDirWriter) catEntry {
	t := s.tables[name]
	if t.Name != name {
		panic("catalog tree: a table is not keyed by its name")
	}
	body := tableEntryBytes(t, pcap, sym, w)
	return catEntry{key: catKey(catGroupTable, name), body: catStripName(body)}
}

func (s *snapshot) catCollations() ([]catEntry, error) {
	refs, err := s.referencedCollations()
	if err != nil {
		return nil, err
	}
	out := make([]catEntry, 0, len(refs))
	for _, c := range refs {
		out = append(out, catEntry{key: catKey(catGroupCollation, c.Name), body: catCollationBody(collationEntryBytes(c, s.defaultCollation == c.Name))})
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
		out[i] = catEntry{key: catStatsKey(e), body: catStatsBody(e)}
	}
	return out
}

// catAllEntries is every entry of the snapshot's catalog, in key order.
func (s *snapshot) catAllEntries(keys []string, state map[string]string, symRefs []symChainRef, pcap pageCap) ([]catEntry, error) {
	w, dirEntries, err := s.typeDirectory(pcap)
	if err != nil {
		return nil, err
	}
	return s.catAllEntriesWith(w, dirEntries, keys, state, symRefs, pcap)
}

// catAllEntriesWith is catAllEntries with the snapshot's type directory already collected.
func (s *snapshot) catAllEntriesWith(w *typeDirWriter, dirEntries []catEntry, keys []string, state map[string]string, symRefs []symChainRef, pcap pageCap) ([]catEntry, error) {
	out := []catEntry{{key: []byte{catGroupDatabase}, body: []byte{}}}
	for _, ct := range s.compositeTypesSorted() {
		out = append(out, catEntry{key: catKey(catGroupType, ct.Name), body: catStripName(compositeTypeEntryBytes(ct, w))})
	}
	for _, sq := range s.sequencesSorted() {
		out = append(out, catEntry{key: catKey(catGroupSequence, sq.Name), body: catStripName(sequenceEntryBytes(sq))})
	}
	colls, err := s.catCollations()
	if err != nil {
		return nil, err
	}
	out = append(out, colls...)
	for ti, k := range keys {
		out = append(out, s.catTableDef(k, pcap, symRefs[ti], w))
	}
	for _, k := range keys {
		out = append(out, catEntry{key: catKey(catGroupState, k), body: []byte(state[k])})
	}
	for _, item := range s.statisticsSorted() {
		out = append(out, s.catStats(item.table, item.column)...)
	}
	for _, v := range s.viewsSorted() {
		out = append(out, catEntry{key: catKey(catGroupView, v.Name), body: catStripName(viewEntryBytes(v))})
	}
	for _, e := range s.enumTypesSorted() {
		out = append(out, catEntry{key: catKey(catGroupEnum, e.Name), body: enumTypeEntryBody(e)})
	}
	for _, d := range s.domainsSorted() {
		out = append(out, catEntry{key: catKey(catGroupDomain, d.Name), body: domainEntryBody(d, w)})
	}
	for _, d := range s.functionsSorted() {
		out = append(out, catEntry{key: catKey(catGroupFunction, d.key()), body: funcEntryBody(d)})
	}
	out = append(out, s.catDefEntries()...)
	out = append(out, dirEntries...)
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
	// Each catalog record has one bytea column. Resolve it directly,
	// retaining the ordinary checks for compressed and external values.
	_, _, err := store.rows.foldScan(b, store.leafSrc(), func(n *pnode, i int) error {
		body, err := n.colAtResolved(i, 0)
		if err != nil {
			return err
		}
		if !body.isBytea() {
			return newError(DataCorrupted, "malformed catalog tree entry")
		}
		out = append(out, catEntry{key: append([]byte(nil), n.keyAt(i)...), body: []byte(body.str())})
		return nil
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
	// The type directory (format.md *Type directory entry*) is a function of the table definitions,
	// composite types and domains, so a commit that changed none of them keeps the one the tree holds.
	// A directory that changed may renumber references in entries whose objects did not change, so
	// the whole catalog is compared then (DDL that adds or drops a type's last use is rare).
	var dir *typeDirWriter
	var dirEntries []catEntry
	if sync != nil && sync.dir != nil && sync.typedObjectsAre(s) {
		dir, dirEntries = sync.dir, sync.dirEntries
	} else {
		var err error
		if dir, dirEntries, err = s.typeDirectory(pcap); err != nil {
			return nil, err
		}
	}
	out.dir, out.dirEntries = dir, dirEntries
	if sync == nil || sync.root != catRootPage(store) || (sync.root == 0 && store.treeRoot() != nil) || !catEntriesEqual(dirEntries, sync.dirEntries) {
		want, err := s.catAllEntriesWith(dir, dirEntries, keys, bodies(), symRefs, pcap)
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
		out.types, out.enums, out.sequences, out.views = sync.types, sync.enums, sync.sequences, sync.views
		out.domains, out.functions = sync.domains, sync.functions
		out.operators, out.aggregates, out.casts = sync.operators, sync.aggregates, sync.casts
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
				if err := one(catGroupType, name, true, func() []byte { return catStripName(compositeTypeEntryBytes(ct, dir)) }); err != nil {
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
		enumsChanged := len(sync.enums) != len(s.enums)
		for name, e := range s.enums {
			if sync.enums[name] != e {
				enumsChanged = true
				if err := one(catGroupEnum, name, true, func() []byte { return enumTypeEntryBody(e) }); err != nil {
					return nil, err
				}
			}
		}
		for name := range sync.enums {
			if s.enums[name] == nil {
				if err := one(catGroupEnum, name, false, nil); err != nil {
					return nil, err
				}
			}
		}
		if enumsChanged {
			out.enums = make(map[string]*enumType, len(s.enums))
			for k, v := range s.enums {
				out.enums[k] = v
			}
		}
		domainsChanged := len(sync.domains) != len(s.domains)
		for name, d := range s.domains {
			if sync.domains[name] != d {
				domainsChanged = true
				if err := one(catGroupDomain, name, true, func() []byte { return domainEntryBody(d, dir) }); err != nil {
					return nil, err
				}
			}
		}
		for name := range sync.domains {
			if s.domains[name] == nil {
				if err := one(catGroupDomain, name, false, nil); err != nil {
					return nil, err
				}
			}
		}
		if domainsChanged {
			out.domains = make(map[string]*domainType, len(s.domains))
			for k, v := range s.domains {
				out.domains[k] = v
			}
		}
		// Function definitions (format v76).
		funcsChanged := len(sync.functions) != len(s.functions)
		for key, d := range s.functions {
			if sync.functions[key] != d {
				funcsChanged = true
				if err := one(catGroupFunction, key, true, func() []byte { return funcEntryBody(d) }); err != nil {
					return nil, err
				}
			}
		}
		for key := range sync.functions {
			if s.functions[key] == nil {
				funcsChanged = true
				if err := one(catGroupFunction, key, false, nil); err != nil {
					return nil, err
				}
			}
		}
		if funcsChanged {
			out.functions = make(map[string]*funcDef, len(s.functions))
			for k, v := range s.functions {
				out.functions[k] = v
			}
		}
		// Operator, aggregate and cast definitions (format v77).
		if changed, err := syncDefs(catGroupOperator, sync.operators, s.operators, operEntryBody, one); err != nil {
			return nil, err
		} else if changed {
			out.operators = cloneDefs(s.operators)
		}
		if changed, err := syncDefs(catGroupAggregate, sync.aggregates, s.aggregates, aggEntryBody, one); err != nil {
			return nil, err
		} else if changed {
			out.aggregates = cloneDefs(s.aggregates)
		}
		if changed, err := syncDefs(catGroupCast, sync.casts, s.casts, castEntryBody, one); err != nil {
			return nil, err
		} else if changed {
			out.casts = cloneDefs(s.casts)
		}
		for name, sq := range s.sequences {
			if sync.sequences[name] != sq {
				seqsChanged = true
				if err := one(catGroupSequence, name, true, func() []byte { return catStripName(sequenceEntryBytes(sq)) }); err != nil {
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
				if err := one(catGroupView, name, true, func() []byte { return catStripName(viewEntryBytes(v)) }); err != nil {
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
				def := s.catTableDef(name, pcap, symRefs[ti], dir)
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

// typedObjectsAre reports whether the snapshot's table definitions, composite types and domains — the
// objects whose entries hold type references — are the ones the sync describes.
func (c *catSync) typedObjectsAre(s *snapshot) bool {
	if len(c.tables) != len(s.tables) || len(c.types) != len(s.types) || len(c.domains) != len(s.domains) {
		return false
	}
	for k, v := range s.tables {
		if c.tables[k] != v {
			return false
		}
	}
	for k, v := range s.types {
		if c.types[k] != v {
			return false
		}
	}
	for k, v := range s.domains {
		if c.domains[k] != v {
			return false
		}
	}
	return true
}

// fill copies the snapshot's object maps into the sync, each one only when asked.
func (c *catSync) fill(s *snapshot, types, sequences, views, tables, collations, stats bool) {
	if types {
		c.types = make(map[string]*compositeType, len(s.types))
		for k, v := range s.types {
			c.types[k] = v
		}
		c.enums = make(map[string]*enumType, len(s.enums))
		for k, v := range s.enums {
			c.enums[k] = v
		}
		c.domains = make(map[string]*domainType, len(s.domains))
		for k, v := range s.domains {
			c.domains[k] = v
		}
		c.functions = make(map[string]*funcDef, len(s.functions))
		for k, v := range s.functions {
			c.functions[k] = v
		}
		c.operators, c.aggregates, c.casts = cloneDefs(s.operators), cloneDefs(s.aggregates), cloneDefs(s.casts)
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

// catLoaded is a loaded catalog tree: the loader's entry stream (every entry but the state
// entries, in key order, each led by a kind byte and its name), its entry count, and each table's state by its state key.
type catLoaded struct {
	store   *tableStore
	payload []byte
	items   uint32
	// ends[i] is where entry i ends in payload: its decoder must stop exactly there.
	ends  []int
	state map[string]catTableState
	// directory is the type directory's entries (group 10) in key order, which the loader resolves
	// before any entry that references a type (format.md *Load*).
	directory []catEntry
	// functions is the function entries (group 11, v76) in key order, installed once every type is.
	functions []catEntry
	// definitions is the operator, aggregate and cast entries (groups 12–14, v77) in key order,
	// installed after the functions.
	definitions []catEntry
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
	// Each body is given back the fields its key carries, led by a kind byte (the entry stream the
	// loader's entry loop reads: 0 table, 1 type, 2 sequence, 3 collation, 4 statistics, 5 view,
	// 6 enum type). A table definition stays without its roots (decodeTableEntry); they come from
	// its state entry. The enum types (group 8) lead the entry stream, so every table and composite
	// field that names one resolves it (format.md *Enum-type entry*: loaded with the composite types).
	database := false
	ordered := make([]catEntry, 0, len(entries))
	for _, e := range entries {
		if len(e.key) > 0 && e.key[0] == catGroupEnum {
			ordered = append(ordered, e)
		}
	}
	// The domains (group 9) follow the enums, before any type or table that names one (v58).
	for _, e := range entries {
		if len(e.key) > 0 && e.key[0] == catGroupDomain {
			ordered = append(ordered, e)
		}
	}
	for _, e := range entries {
		if len(e.key) == 0 || (e.key[0] != catGroupEnum && e.key[0] != catGroupDomain) {
			ordered = append(ordered, e)
		}
	}
	// A statistics run shares one validated table prefix. The suffix
	// always has exactly five bytes and is checked for each entry.
	var statsPrefix, named []byte
	for _, e := range ordered {
		var group byte
		var suffix []byte
		if statsPrefix != nil && len(e.key) == len(statsPrefix)+5 && bytes.HasPrefix(e.key, statsPrefix) {
			group, suffix = catGroupStats, e.key[len(statsPrefix):]
		} else {
			var name string
			group, name, suffix, err = catSplitKey(e.key)
			if err != nil {
				return nil, err
			}
			named = appendString(named[:0], name)
			statsPrefix = nil
			if group == catGroupStats {
				statsPrefix = e.key[:len(e.key)-5]
			}
		}
		entry := out.payload
		switch group {
		case catGroupDatabase:
			if len(e.body) != 0 {
				return nil, newError(DataCorrupted, "the catalog's database entry has a body")
			}
			database = true
			continue
		case catGroupState:
			st, err := decodeCatState(e.body, pcap)
			if err != nil {
				return nil, err
			}
			out.state[string(e.key)] = st
			continue
		case catGroupTypeDir:
			out.directory = append(out.directory, e)
			continue
		case catGroupFunction:
			out.functions = append(out.functions, e)
			continue
		case catGroupOperator, catGroupAggregate, catGroupCast:
			out.definitions = append(out.definitions, e)
			continue
		case catGroupType:
			entry = append(append(entry, 1), named...)
		case catGroupSequence:
			entry = append(append(entry, 2), named...)
		case catGroupCollation:
			if len(e.body) == 0 {
				return nil, newError(DataCorrupted, "empty collation entry")
			}
			entry = append(append(entry, 3, e.body[0]), named...)
			e.body = e.body[1:]
		case catGroupTable:
			entry = append(append(entry, 0), named...)
		case catGroupStats:
			kind := suffix[2]
			if kind == 0 && (suffix[3] != 0 || suffix[4] != 0) {
				return nil, newError(DataCorrupted, "a statistics summary's item ordinal is not 0")
			}
			entry = append(append(entry, 4, kind), named...)
			entry = append(entry, suffix[0], suffix[1])
			if kind != 0 {
				entry = append(entry, suffix[3], suffix[4])
			}
		case catGroupView:
			entry = append(append(entry, 5), named...)
		case catGroupEnum:
			entry = append(append(entry, 6), named...)
		case catGroupDomain:
			entry = append(append(entry, 7), named...)
		}
		out.payload = append(entry, e.body...)
		out.items++
		out.ends = append(out.ends, len(out.payload))
	}
	if !database {
		return nil, newError(DataCorrupted, "the catalog tree has no database entry")
	}
	return out, nil
}

// catSplitKey splits a catalog key (format.md *Catalog*, *Keys*) into its group, the name its
// name_key encodes (empty for the database entry) and its suffix. A group above 14, a malformed or
// unterminated name_key, a suffix of the wrong length for the group, or a name that is not valid
// UTF-8 is corruption.
func catSplitKey(key []byte) (group byte, name string, suffix []byte, err error) {
	bad := func(msg string) (byte, string, []byte, error) {
		return 0, "", nil, newError(DataCorrupted, msg)
	}
	if len(key) == 0 {
		return bad("empty catalog key")
	}
	group = key[0]
	if group > catGroupMax {
		return bad("unknown catalog entry group")
	}
	if group == catGroupDatabase {
		if len(key) != 1 {
			return bad("the catalog's database entry has a key longer than its group")
		}
		return group, "", nil, nil
	}
	var raw []byte
	i := 1
	for {
		if i >= len(key) {
			return bad("unterminated catalog key")
		}
		b := key[i]
		if b != 0 {
			raw = append(raw, b)
			i++
			continue
		}
		if i+1 >= len(key) {
			return bad("unterminated catalog key")
		}
		if key[i+1] == 0x01 {
			i += 2
			break
		}
		if key[i+1] != 0xFF {
			return bad("malformed catalog key")
		}
		raw = append(raw, 0)
		i += 2
	}
	suffix = key[i:]
	want := 0
	if group == catGroupStats {
		want = 5
	}
	if len(suffix) != want {
		return bad("a catalog key's suffix has the wrong length for its group")
	}
	if !utf8.Valid(raw) {
		return bad("a catalog entry's name is not valid UTF-8")
	}
	return group, string(raw), suffix, nil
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
	sync.dir, sync.dirEntries = typeDirWriterOf(loaded.directory), loaded.directory
	s.catSync = sync
}
