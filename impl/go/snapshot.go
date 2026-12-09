package jed

import (
	"fmt"
	"sort"
)

// The committed-state snapshot — the in-memory catalog + per-table stores a reader sees and a writer
// copy-on-write clones (CLAUDE.md §3). This file holds the snapshot struct and its accessors/mutators:
// table/index/composite-type/sequence/collation/GiST-tree lookup and put/remove, the clone() that a
// writer forks, dependency analysis (foreignKeyDependents/compositeDependent/sequencesOwnedBy) and
// composite-type acyclicity validation, and collation skew/upgrade handling. Named snapshot.go — the
// on-disk catalog structs already own catalog.go.

// Snapshot is an immutable committed (or in-progress working) database state — the catalog + each
// table's store + the commit counter (spec/design/transactions.md §2). The committed state is one
// of these; a write transaction builds a new one from it (the persistent stores clone O(1) —
// pmap.go / §3). A reader holds a *Snapshot and is thereby stable for its life: a later commit
// produces a new Snapshot and never mutates this one. (P5.3a is single-handle; sharing a *Snapshot
// across goroutines is P5.3b.)
type snapshot struct {
	// txid is the snapshot's version — the commit counter (transactions.md §8; the watermark unit).
	txid uint64
	// catGen is the catalog generation — a monotonic counter bumped by every schema mutation
	// (CREATE/DROP/ALTER of a table/type/index), carried forward across clone(). Unlike txid it does
	// NOT move on data writes and is defined for in-memory databases too, so a prepared statement's
	// plan cache keys its committed-plan validity on it: a cached plan is reusable iff the read
	// snapshot's catGen still equals the plan's (spec/design/api.md §2.4). NOT bumped by sequence
	// nextval (a data write on the nextval path), only by sequence DDL — a SELECT plan binds no
	// sequence.
	catGen uint64
	// dataGen tracks sequence/statistics metadata mutations, independently of plan validity.
	dataGen uint64
	// seqGen is the sequence-definition generation: bumped when a sequence is created, dropped,
	// renamed or redefined, not when only its counter moves (nextval/setval/RESTART). Runtime-only;
	// with catGen it decides a commit event's schemaChanged (change-notifications.md §2.1).
	seqGen uint64
	// estimatorIdentity is this database domain's cache-identity token. Transaction/snapshot clones
	// share it; a fresh create/open/attachment gets a fresh token. It is deliberately opaque and
	// never serialized or exposed to planning/EXPLAIN (estimator.md §6).
	estimatorIdentity *estimatorDatabaseIdentity
	// estimatorBaseRevision is the revision token of every table that has not been mutated since
	// this database identity was created. estimatorRevisions overrides it per exact table name.
	// Tokens are replaced (never incremented/hashes) so cache validation is exact and collision-free;
	// the map and tokens clone transactionally with the snapshot and are never serialized.
	estimatorBaseRevision *estimatorRevision
	estimatorRevisions    map[string]*estimatorRevision
	statistics            map[string]map[int]*columnStatistics
	tables                map[string]*catTable
	// types holds user-defined composite (row) types, keyed by exact name
	// (spec/design/composite.md). A database-level object set, separate from tables; serialized
	// into the catalog's composite-type entries (spec/fileformat/format.md). Sorted by key when
	// serialized so map-iteration order never leaks (CLAUDE.md §8).
	types map[string]*compositeType
	// enums holds user-defined enum types, keyed by exact name (spec/design/enum.md). The type
	// namespace is shared with types: a name is in at most one of the two maps. An enumType is never
	// mutated in place (ADD VALUE replaces it), so clone copies the map shallowly.
	enums map[string]*enumType
	// domains holds the domains, keyed by exact name (spec/design/domain.md). The type namespace is
	// shared with types and enums. A domainType is never mutated in place, so clone is shallow.
	domains map[string]*domainType
	stores  map[string]*tableStore
	// indexStores holds each secondary index's B-tree (spec/design/indexes.md §3): a
	// TableStore with ZERO value columns (entry keys only — the on-disk empty-payload
	// record), keyed by the exact index name (index names live in the relation
	// namespace, globally unique). Which table owns an index is recorded in that table's
	// Indexes list.
	indexStores map[string]*tableStore
	// sequences holds sequences, keyed by exact name (spec/design/sequences.md). A
	// database-level object set separate from tables/types; serialized into the catalog's
	// sequence entries (spec/fileformat/format.md, entry_kind = 2). The mutable counter
	// (LastValue/IsCalled) lives here, so nextval advances the working snapshot and rolls back
	// with it (sequences.md §5).
	sequences map[string]*sequenceDef
	// views holds views, keyed by exact name (spec/design/views.md). They share the relation
	// namespace with tables, indexes, and sequences; serialized as entry_kind = 5 catalog entries
	// (format v38). A viewDef is never mutated in place, so clone copies the map shallowly.
	views map[string]*viewDef
	// functions holds the function definitions (funcdef.go, builtin-registration.md D12), keyed by
	// name(identity). A funcDef is never mutated in place, so clone copies the map shallowly.
	functions map[string]*funcDef
	// operators, aggregates and casts hold the operator, aggregate and cast definitions (opdef.go,
	// builtin-registration.md D12 item 7), keyed as their catalog entries are. Never mutated in place,
	// so clone copies the maps shallowly.
	operators  map[string]*operDef
	aggregates map[string]*aggDef
	casts      map[string]*castDef
	// fnReg caches the snapshot's view of the host registry with its definitions (funcRegistry).
	// Never cloned.
	fnReg fnRegHolder
	// collations caches collations RESOLVED from the file's reference entries on open, keyed by their
	// exact (CASE-SENSITIVE) name — collation names are quoted identifiers ("en-US",
	// spec/design/collation.md §1). C is never stored (table-free, built in). Under the reference-only
	// model (§4.2) the file holds only a metadata entry per collation the schema references; the table
	// comes from the binary's vendored set (entry_kind = 3, format_version 18 —
	// spec/fileformat/format.md).
	collations map[string]*compiledCollation
	// defaultCollation is the per-database default collation name, or "" for C (collation.md §1/§5).
	// An un-annotated text column inherits this at CREATE TABLE. Persisted as the is_default flag bit
	// on that collation's entry_kind = 3 reference entry, restored on load.
	defaultCollation string
	// gistTrees holds each GiST index's resident R-tree (spec/design/gist.md §4.1), keyed by the
	// exact index name. The leaf-key store (indexStores) stays the maintained source of truth;
	// this tree is the acceleration structure the planner descends. Rebuilt CANONICALLY
	// (buildGistFromLeafKeys — content-deterministic, gist.md §3) at every mutating statement and on
	// load, so a committed snapshot always carries a fresh, cross-core-identical tree a SELECT can
	// descend. Never mutated in place (replaced wholesale on rebuild), so clone shallow-copies it.
	gistTrees map[string]*gistTree
	// storePaging is this snapshot's domain paging context — the pager a store created IN-SESSION
	// (putTableResolved / putIndexStore / putIndex) binds at creation, so it joins the post-commit
	// residency flip (demoteCleanLeaves) instead of staying a fully-resident decoded tree forever.
	// Every domain sets it: the main file/in-memory snapshot binds the storage identity's paging at
	// load/create (format.go / file.go), a session-local temp snapshot its per-domain MemoryBlockStore
	// pager (spec/design/temp-tables.md §6), an attachment its own storage's pager. nil only on a bare
	// scratch engine that never persists. Stores loaded FROM a file attach the same pager individually
	// at load; binding at creation is what covers the stores load never sees. Carried through clone()
	// so a tx's working snapshot creates stores against the same domain page space. NEVER serialized.
	storePaging *sharedPaging
	// env is the Environment of the handle this domain belongs to (spec/design/environment.md): the
	// loaded collations a referenced collation resolves against and its version verdict is judged by.
	// Main, temp, and attached domains of one handle share it. Carried through clone(); NEVER
	// serialized.
	env *Environment
	// catSync is what this snapshot's catalog tree holds (catalog_tree.go). Carried through clone();
	// replaced by the commit that edits the tree.
	catSync *catSync
	// catMustWrite is set around the plan of a relaxed commit or a page client's: the plan must write
	// at least one page (validated-cow.md §4; spec/pageservice/README.md §3.5), so one that would
	// write none rewrites a catalog tree leaf. Never cloned.
	catMustWrite bool
	// catMigrate is set around a commit's plan: the page that blocks trailing truncation (migrateHint),
	// which the plan moves when it is a node of the catalog tree (catalog_tree.go; 0: none).
	catMigrate uint32
	// catGrew says a plan of this snapshot's commit added a catalog entry or lengthened one. It is
	// kept across plans: a commit planned a second time (memory.md §8.3's forced compaction) finds the
	// catalog tree already edited, and its second sync sees no growth. clone does not carry it.
	catGrew bool
}

// Non-zero-sized opaque equality tokens. Go permits distinct pointers to zero-sized variables to
// compare equal, so the byte is load-bearing for collision-free cache identity.
type (
	estimatorDatabaseIdentity struct{ _ byte }
	estimatorRevision         struct{ _ byte }
)

// newSnapshot builds an empty snapshot of a domain whose handle uses env.
func newSnapshot(env *Environment) *snapshot {
	return &snapshot{
		env:                   env,
		estimatorIdentity:     &estimatorDatabaseIdentity{},
		estimatorBaseRevision: &estimatorRevision{},
		estimatorRevisions:    make(map[string]*estimatorRevision),
		statistics:            make(map[string]map[int]*columnStatistics),
		tables:                make(map[string]*catTable),
		types:                 make(map[string]*compositeType),
		enums:                 make(map[string]*enumType),
		domains:               make(map[string]*domainType),
		stores:                make(map[string]*tableStore),
		indexStores:           make(map[string]*tableStore),
		sequences:             make(map[string]*sequenceDef),
		views:                 make(map[string]*viewDef),
		collations:            make(map[string]*compiledCollation),
		gistTrees:             make(map[string]*gistTree),
	}
}

// clone returns an independent copy: the catalog map is shallow (Table structs are never mutated
// in place — only added/removed) and each store is an O(1) persistent-map clone (pmap.go).
func (s *snapshot) clone() *snapshot {
	tables := make(map[string]*catTable, len(s.tables))
	for k, v := range s.tables {
		tables[k] = v
	}
	// Composite types, like Table, are never mutated in place — only added/removed — so the map
	// copy is shallow (spec/design/composite.md §3).
	types := make(map[string]*compositeType, len(s.types))
	for k, v := range s.types {
		types[k] = v
	}
	enums := make(map[string]*enumType, len(s.enums))
	for k, v := range s.enums {
		enums[k] = v
	}
	domains := make(map[string]*domainType, len(s.domains))
	for k, v := range s.domains {
		domains[k] = v
	}
	stores := make(map[string]*tableStore, len(s.stores))
	for k, v := range s.stores {
		stores[k] = v.clone()
	}
	indexStores := make(map[string]*tableStore, len(s.indexStores))
	for k, v := range s.indexStores {
		indexStores[k] = v.clone()
	}
	// Sequences, like Table/CompositeType, are never mutated in place — only added/removed/replaced
	// (nextval inserts a fresh struct) — so the map copy is shallow (spec/design/sequences.md §2).
	sequences := make(map[string]*sequenceDef, len(s.sequences))
	for k, v := range s.sequences {
		sequences[k] = v
	}
	views := make(map[string]*viewDef, len(s.views))
	for k, v := range s.views {
		views[k] = v
	}
	var functions map[string]*funcDef
	if len(s.functions) > 0 {
		functions = make(map[string]*funcDef, len(s.functions))
		for k, v := range s.functions {
			functions[k] = v
		}
	}
	// Collations, like Table, are never mutated in place — only added — so the map copy is shallow
	// (spec/design/collation.md §4).
	collations := make(map[string]*compiledCollation, len(s.collations))
	for k, v := range s.collations {
		collations[k] = v
	}
	// GiST trees are never mutated in place — only replaced wholesale on rebuild — so the map copy is
	// shallow (spec/design/gist.md §4.1).
	gistTrees := make(map[string]*gistTree, len(s.gistTrees))
	for k, v := range s.gistTrees {
		gistTrees[k] = v
	}
	estimatorRevisions := make(map[string]*estimatorRevision, len(s.estimatorRevisions))
	for k, v := range s.estimatorRevisions {
		estimatorRevisions[k] = v
	}
	statistics := make(map[string]map[int]*columnStatistics, len(s.statistics))
	for table, columns := range s.statistics {
		// A fact is never mutated in place (markStatisticsStale replaces it), so the clone shares
		// it: copying every MCV and histogram value here cost each write O(statistics).
		copyColumns := make(map[int]*columnStatistics, len(columns))
		for column, statistics := range columns {
			copyColumns[column] = statistics
		}
		statistics[table] = copyColumns
	}
	return &snapshot{txid: s.txid, catGen: s.catGen, dataGen: s.dataGen, seqGen: s.seqGen, estimatorIdentity: s.estimatorIdentity, estimatorBaseRevision: s.estimatorBaseRevision, estimatorRevisions: estimatorRevisions, statistics: statistics, tables: tables, types: types, enums: enums, domains: domains, stores: stores, indexStores: indexStores, sequences: sequences, views: views, functions: functions, operators: cloneDefs(s.operators), aggregates: cloneDefs(s.aggregates), casts: cloneDefs(s.casts), collations: collations, defaultCollation: s.defaultCollation, gistTrees: gistTrees, storePaging: s.storePaging, env: s.env, catSync: s.catSync}
}

// changedSince refines candidate dirty domains without reading rows or serializing. A cloned
// working tree shares every unmodified root; metadata generations cover non-tree mutations.
func (s *snapshot) changedSince(base *snapshot) bool {
	if s.catGen != base.catGen || s.dataGen != base.dataGen || s.defaultCollation != base.defaultCollation {
		return true
	}
	return storesChanged(s.stores, base.stores) || storesChanged(s.indexStores, base.indexStores)
}

func storesChanged(stores, base map[string]*tableStore) bool {
	if len(stores) != len(base) {
		return true
	}
	for name, store := range stores {
		old := base[name]
		if old == nil || store.nextRowid != old.nextRowid || store.treeRoot() != old.treeRoot() {
			return true
		}
	}
	return false
}

// freezeMutationGenerations publishes every table/index root as immutable private runtime state.
// It is O(number of stores), walks no B+tree, and changes no logical/file/cost-visible fact.
func (s *snapshot) freezeMutationGenerations() {
	for _, store := range s.stores {
		store.freezeMutationGeneration()
		// The published stores are past their last plan; their writer's compression memo goes too.
		store.memo = nil
	}
	for _, store := range s.indexStores {
		store.freezeMutationGeneration()
	}
}

func (s *snapshot) columnStatistics(table string, column int) *columnStatistics {
	return s.statistics[table][column]
}

func (s *snapshot) putColumnStatistics(table string, column int, statistics *columnStatistics) {
	s.dataGen++
	key := table
	if s.statistics[key] == nil {
		s.statistics[key] = make(map[int]*columnStatistics)
	}
	s.statistics[key][column] = statistics
}

type sortedColumnStatistics struct {
	table      string
	column     int
	statistics *columnStatistics
}

func (s *snapshot) statisticsSorted() []sortedColumnStatistics {
	tables := make([]string, 0, len(s.statistics))
	for table := range s.statistics {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	var out []sortedColumnStatistics
	for _, table := range tables {
		columns := make([]int, 0, len(s.statistics[table]))
		for column := range s.statistics[table] {
			columns = append(columns, column)
		}
		sort.Ints(columns)
		for _, column := range columns {
			out = append(out, sortedColumnStatistics{table: table, column: column, statistics: s.statistics[table][column]})
		}
	}
	return out
}

func (s *snapshot) markStatisticsStale(table string) {
	s.dataGen++
	for column, statistics := range s.statistics[table] {
		if !statistics.Stale {
			stale := *statistics
			stale.Stale = true
			s.statistics[table][column] = &stale
		}
	}
}

func (s *snapshot) clearStatistics(table string) {
	s.dataGen++
	delete(s.statistics, table)
}

func (s *snapshot) clearColumnStatistics(table string, column int) {
	s.dataGen++
	key := table
	delete(s.statistics[key], column)
	if len(s.statistics[key]) == 0 {
		delete(s.statistics, key)
	}
}

// estimatorRevisionFor returns the exact cache-validity token for one persistent relation. Missing
// entries share the database's base token; the exact table name is a separate signature field.
func (s *snapshot) estimatorRevisionFor(name string) *estimatorRevision {
	return s.estimatorRevisionForKey(name)
}

func (s *snapshot) estimatorRevisionForKey(key string) *estimatorRevision {
	if r := s.estimatorRevisions[key]; r != nil {
		return r
	}
	return s.estimatorBaseRevision
}

// bumpEstimatorRevision replaces one relation's transactional revision token. The caller de-dupes
// within a top-level statement, so a successful statement advances each touched relation once.
func (s *snapshot) bumpEstimatorRevision(name string) {
	s.estimatorRevisions[name] = &estimatorRevision{}
}

// stagedBytes is the stored bytes every store of this snapshot has staged since its last publication
// — a working snapshot's pending writes (spec/design/memory.md §7).
func (s *snapshot) stagedBytes() int64 {
	var sum int64
	for _, store := range s.stores {
		sum = saturatingCostAdd(sum, store.stagedBytes())
	}
	for _, store := range s.indexStores {
		sum = saturatingCostAdd(sum, store.stagedBytes())
	}
	return sum
}

// forgetStagedKeys forgets every store's per-key staged record, keeping the balance (memory.md
// §7.2): run when a savepoint frame starts sharing this snapshot's staged versions. A working
// snapshot owns its store clones, so this never touches a frame or committed state.
func (s *snapshot) forgetStagedKeys() {
	for _, store := range s.stores {
		store.forgetStagedKeys()
	}
	for _, store := range s.indexStores {
		store.forgetStagedKeys()
	}
}

// clearStaged clears every store's staged bytes: this working snapshot is being published by a
// commit (memory.md §7). A working snapshot owns its store clones, so this never touches committed
// state.
func (s *snapshot) clearStaged() {
	for _, store := range s.stores {
		if store.hasStaging() {
			store.clearStaged()
		}
	}
	for _, store := range s.indexStores {
		if store.hasStaging() {
			store.clearStaged()
		}
	}
}

// demoteCleanLeaves demotes every store's clean, persisted resident leaves to OnDisk references —
// the post-commit residency flip over the whole snapshot (bplus-reshape.md B4), run after a
// successful persist so the published committed tree is the skeletal `interiors + OnDisk leaves`
// shape on every host. Table stores and btree/GIN index stores flip; a GiST leaf-key store's nodes
// are never persisted (its on-disk form is the R-tree), so it no-ops naturally. Map iteration
// order cannot leak: each store's flip is independent and order-insensitive (CLAUDE.md §8).
func (s *snapshot) demoteCleanLeaves() {
	for _, store := range s.stores {
		store.demoteCleanLeaves()
	}
	for _, store := range s.indexStores {
		store.demoteCleanLeaves()
	}
}

// resolveCollation resolves a collation name for USE — query resolution and key encoding
// (spec/design/collation.md §2/§9). The collations the database has resolved (a cache populated on
// open from the file's reference entries, carrying their version pin) first, then the LOADED set of
// the handle's Environment (§4). nil ⇒ neither has it (the resolver raises 42704). C is handled
// by the caller (built-in). This is the reference-only read path: a collation is never baked into the
// file — the file references it by name and the table comes from a loaded bundle.
func (s *snapshot) resolveCollation(name string) *compiledCollation {
	if c := s.collations[name]; c != nil {
		return c
	}
	return s.env.collation(name)
}

// collationSkew is the slice-2d version-skew verdict for a referenced collation (collation.md §12):
// (fileUnicode, fileCldr, loadedUnicode, loadedCldr, true) when this database's keys were built under
// a different (unicode, cldr) than the loaded bundle provides — the object using it is read-only
// (XX002 on write) — else skewed=false (Full: same version, or this collation has no catalog-local
// file pin so it is freshly the loaded version, an in-memory-only database). A pure comparison of the
// file pin already in the catalog (§5) vs the Environment's loaded set; the Snapshot wiring of
// Environment.versionSkew.
func (s *snapshot) collationSkew(name string) (fileU, fileC, loadedU, loadedC string, skewed bool) {
	cat := s.collations[name]
	if cat == nil {
		return "", "", "", "", false
	}
	lu, lc, sk := s.env.versionSkew(name, cat.UnicodeVersion, cat.CldrVersion)
	if !sk {
		return "", "", "", "", false
	}
	return cat.UnicodeVersion, cat.CldrVersion, lu, lc, true
}

// referencedCollations returns the collations the database SCHEMA references — every column's frozen
// collation plus the per-database default — resolved (catalog-local set, then the binary's vendored
// set) and sorted by exact name. Under the reference-only model (spec/design/collation.md §2/§5)
// these, not an imported set, are what earn a metadata entry on disk: a collation is recorded because
// the schema uses it, regardless of whether it was ever passed to a (now-removed) import call. C
// columns (empty Collation) reference nothing. A referenced name this build does not vendor is a bug
// surfaced here (the precursor to the slice-2d open-time verdict).
func (s *snapshot) referencedCollations() ([]*compiledCollation, error) {
	names := map[string]struct{}{}
	for _, t := range s.tables {
		for _, col := range t.Columns {
			if col.Collation != "" {
				names[col.Collation] = struct{}{}
			}
		}
	}
	if s.defaultCollation != "" {
		names[s.defaultCollation] = struct{}{}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	out := make([]*compiledCollation, len(sorted))
	for i, name := range sorted {
		c := s.resolveCollation(name)
		if c == nil {
			return nil, newError(UndefinedObject,
				fmt.Sprintf("collation %q referenced by the schema is not provided by a loaded bundle", name))
		}
		out[i] = c
	}
	return out, nil
}

// upgradeCollations is the REINDEX / COLLATION UPGRADE migration (spec/design/collation.md §12):
// rebuild every collated key stored under a version-SKEWED collation against the LOADED table and
// advance that collation's pin to the loaded version — clearing the skew so the affected tables are
// read-write again and their collated indexes regain pushdown (a Full index, encoding.md §2.12).
// Returns the number of collations re-pinned (0 ⇒ nothing skewed, a no-op).
//
// Whole-database, per-collation pin: the pin is ONE entry per collation NAME (§5), so a collation's
// pin may advance only once every key under it is rebuilt — else a not-yet-rebuilt table would
// falsely read as Full (corruption). The caller swaps the result in atomically. resolveCollation
// already yields the loaded table data (the file entry carries the file pin but loaded
// singles/contractions), so re-encoding produces loaded-version sort keys; the re-pin realigns the label.
func (s *snapshot) upgradeCollations(pageSize uint32) (int, error) {
	refs, err := s.referencedCollations()
	if err != nil {
		return 0, err
	}
	skewed := map[string]bool{}
	for _, c := range refs {
		if _, _, _, _, sk := s.collationSkew(c.Name); sk {
			skewed[c.Name] = true
		}
	}
	if len(skewed) == 0 {
		return 0, nil
	}
	isSkewed := func(coll string) bool { return coll != "" && skewed[coll] }

	// Sorted table order (no map-iteration leak, CLAUDE.md §8; the per-table rebuilds are independent
	// and the re-pin is order-free, so the result is order-invariant regardless).
	tableKeys := make([]string, 0, len(s.tables))
	for k := range s.tables {
		tableKeys = append(tableKeys, k)
	}
	sort.Strings(tableKeys)
	for _, key := range tableKeys {
		table := s.tables[key]
		// A collated PK re-encode moves every storage key ⇒ a full table rewrite, and an index entry
		// carries the storage key as its suffix (indexes.md §3) ⇒ every index of the table is rebuilt.
		// Else only the indexes whose own key columns use a skewed collation are rebuilt.
		pkSkewed := false
		for _, i := range table.PK {
			if isSkewed(table.Columns[i].Collation) {
				pkSkewed = true
				break
			}
		}
		var indexes []indexDef
		for _, idx := range table.Indexes {
			affected := pkSkewed
			// An expression index is C-collated (its keys never change on a collation upgrade); it is
			// affected only by a pk_skewed re-key (which moves its suffix), handled fail-closed below.
			if cols := idx.columnOrdinals(); cols != nil {
				for _, c := range cols {
					if isSkewed(table.Columns[c].Collation) {
						affected = true
					}
				}
			}
			if affected {
				indexes = append(indexes, idx)
			}
		}
		for column, definition := range table.Columns {
			if isSkewed(definition.Collation) {
				s.clearColumnStatistics(key, column)
			}
		}
		if !pkSkewed && len(indexes) == 0 {
			continue
		}
		colls := make([]*compiledCollation, len(table.Columns))
		for i, c := range table.Columns {
			if c.Collation != "" {
				colls[i] = s.resolveCollation(c.Collation)
			}
		}
		// The resolved column types (parallel to table.Columns) — the vehicle a composite PK/index
		// key encoder needs (encoding.md §2.15) when re-keying under a loaded collation.
		colTypes := s.store(table.Name).colTypes
		// Read every (storage key, row) pair, fully materialized (a spilled non-key value must
		// survive a rewrite; a collated key column never spills — §2.12 narrowing b).
		entries, err := s.store(table.Name).EntriesInKeyOrder()
		if err != nil {
			return 0, err
		}
		for i := range entries {
			r, err := s.store(table.Name).resolveAll(entries[i].Row)
			if err != nil {
				return 0, err
			}
			entries[i].Row = r
		}
		// The NEW storage key per row: re-encoded under the loaded collation if the PK moved, else
		// the existing key (unchanged — includes a synthetic-rowid table, which has no PK).
		if pkSkewed {
			for i := range entries {
				k, err := encodePkKey(colTypes, table.PK, colls, entries[i].Row)
				if err != nil {
					return 0, err
				}
				entries[i].Key = k
			}
			s.putTable(table, pageSize) // fresh empty store (+ re-register the same table)
			for _, e := range entries {
				if _, err := s.store(table.Name).Insert(e.Key, e.Row); err != nil {
					return 0, err
				}
			}
		}
		// Rebuild each affected index store from the (re-keyed) rows.
		c := s.capFor(pageSize)
		for _, def := range indexes {
			// The realign runs on a snapshot with no engine to evaluate an expression key; an
			// expression index is C-collated so its keys never change on a collation upgrade, but a
			// pkSkewed re-key moves its suffix — that (rare) rebuild is unsupported here (0A000; drop
			// the expression index, upgrade, recreate — indexes.md §7). Column-only builder below.
			if def.columnOrdinals() == nil {
				return 0, newError(FeatureNotSupported,
					"collation upgrade of a table with an expression index is not supported yet")
			}
			// A PARTIAL index likewise needs the engine to evaluate its predicate per row, so the
			// realign bails the same way (indexes.md §9).
			if def.Predicate != nil {
				return 0, newError(FeatureNotSupported,
					"collation upgrade of a table with a partial index is not supported yet")
			}
			var ekeys []indexEntry
			for _, e := range entries {
				eks, err := indexEntryKeysColumns(table.Columns, colTypes, colls, def, e.Key, e.Row)
				if err != nil {
					return 0, err
				}
				for _, ek := range eks {
					ekeys = append(ekeys, indexEntry{ek, len(e.Key)})
				}
			}
			sortIndexEntries(ekeys)
			fresh := newTableStore(c, nil)
			if err := indexBuildInsert(fresh, def.Kind, ekeys); err != nil {
				return 0, err
			}
			s.putIndexStore(def.Name, fresh)
		}
	}
	// Advance each skewed collation's pin to the loaded version.
	for name := range skewed {
		if loaded := s.env.collation(name); loaded != nil {
			s.collations[name] = loaded
		}
	}
	// A prepared DML plan may retain resolved collation identities even when the skewed collation
	// appears only on a non-key column (and therefore triggered no putTable rebuild above). Treat the
	// host migration as one catalog mutation so every such plan misses after the upgrade.
	s.bumpCatGen()
	return len(skewed), nil
}

// table looks up a table definition by name (exact name).
func (s *snapshot) table(name string) (*catTable, bool) {
	t, ok := s.tables[name]
	return t, ok
}

func (s *snapshot) tableByKey(key string) (*catTable, bool) {
	t, ok := s.tables[key]
	return t, ok
}

// store returns a table's store (the table is known to exist).
func (s *snapshot) store(name string) *tableStore { return s.stores[name] }

// compositeType looks up a composite type definition by name (exact name); nil if absent.
func (s *snapshot) compositeType(name string) *compositeType {
	return s.types[name]
}

// enumType looks up an enum type definition by name (exact name); nil if absent
// (spec/design/enum.md).
func (s *snapshot) enumType(name string) *enumType {
	return s.enums[name]
}

// userType is the user-defined type (composite or enum) named name (exact), as a catalog dataType —
// the shared type namespace (composite.md §1, enum.md §1). ok is false for none.
func (s *snapshot) userType(name string) (dataType, bool) {
	// A registered host type is found before the database's own types (host-types.md §2).
	if s.env != nil {
		if e := s.env.hosts.hostType(name); e != nil {
			return hostT(e), true
		}
	}
	if ct := s.types[name]; ct != nil {
		return compositeT(ct.Name), true
	}
	if et := s.enums[name]; et != nil {
		return enumT(et.Name), true
	}
	return dataType{}, false
}

// domain looks up a domain by exact name; nil if absent (spec/design/domain.md).
func (s *snapshot) domain(name string) *domainType {
	return s.domains[name]
}

// typeNameTaken reports whether any user-defined type (composite, enum, or domain) is named name —
// the shared type namespace.
func (s *snapshot) typeNameTaken(name string) bool {
	_, ok := s.userType(name)
	return ok || s.domains[name] != nil
}

// putDomain registers (or replaces, for ALTER DOMAIN) a domain. A schema change.
func (s *snapshot) putDomain(d *domainType) {
	s.bumpCatGen()
	s.domains[d.Name] = d
}

// removeDomain removes a domain (DROP DOMAIN). The caller has checked there are no dependents.
func (s *snapshot) removeDomain(key string) {
	s.bumpCatGen()
	delete(s.domains, key)
}

// domainsSorted returns all domains in ascending name byte order (CLAUDE.md §8).
func (s *snapshot) domainsSorted() []*domainType {
	keys := make([]string, 0, len(s.domains))
	for k := range s.domains {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*domainType, len(keys))
	for i, k := range keys {
		out[i] = s.domains[k]
	}
	return out
}

// putEnum registers (or replaces, for ADD VALUE) an enum type. A schema change: bumps the catalog
// generation, so cached plans re-resolve against the new label table.
func (s *snapshot) putEnum(et *enumType) {
	s.bumpCatGen()
	s.enums[et.Name] = et
}

// removeEnum removes an enum type (DROP TYPE). The caller has checked there are no dependents.
func (s *snapshot) removeEnum(key string) {
	s.bumpCatGen()
	delete(s.enums, key)
}

// enumTypesSorted returns all enum types in ascending name byte order (no map-iteration leak,
// CLAUDE.md §8).
func (s *snapshot) enumTypesSorted() []*enumType {
	keys := make([]string, 0, len(s.enums))
	for k := range s.enums {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*enumType, len(keys))
	for i, k := range keys {
		out[i] = s.enums[k]
	}
	return out
}

// refreshEnumColumns re-resolves the stored column types of every table whose columns mention the
// enum name (directly, as an array element, or inside a composite field) against the type catalog
// (types, enums) — after ALTER TYPE … ADD VALUE replaced the label table, so the value codec knows
// the new label (spec/design/enum.md §3). types / enums are the main domain's type catalog (a temp
// domain resolves against it). No row or key changes.
func (s *snapshot) refreshEnumColumns(name string, types map[string]*compositeType, enums map[string]*enumType) {
	var keys []string
	for k, st := range s.stores {
		if _, ok := s.tables[k]; !ok {
			continue
		}
		for _, c := range st.colTypes {
			if c.mentionsEnum(name) {
				keys = append(keys, k)
				break
			}
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	s.bumpCatGen()
	for _, k := range keys {
		t := s.tables[k]
		colTypes := make([]colType, len(t.Columns))
		for i := range t.Columns {
			colTypes[i] = storeColType(&t.Columns[i], types, enums)
		}
		st := s.stores[k].clone()
		st.replaceColTypes(colTypes, t.PK)
		s.stores[k] = st
	}
}

// bumpCatGen advances the catalog generation — called by every schema mutator (see catGen). A
// SELECT plan cached against a prior generation is thereby invalidated on the next execute.
func (s *snapshot) bumpCatGen() { s.catGen++ }

// putType registers a composite type (CREATE TYPE). The exact name is the key. The caller
// has already resolved field types and checked for a duplicate.
func (s *snapshot) putType(ct *compositeType) {
	s.bumpCatGen()
	s.types[ct.Name] = ct
}

// removeType removes a composite type (DROP TYPE). The caller has checked there are no dependents.
func (s *snapshot) removeType(key string) {
	s.bumpCatGen()
	delete(s.types, key)
}

// compositeTypesSorted returns all composite types in ascending name byte order — the
// on-disk emission order (spec/fileformat/format.md) and a deterministic order with no
// map-iteration leak (CLAUDE.md §8).
func (s *snapshot) compositeTypesSorted() []*compositeType {
	keys := make([]string, 0, len(s.types))
	for k := range s.types {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*compositeType, len(keys))
	for i, k := range keys {
		out[i] = s.types[k]
	}
	return out
}

// tablesSorted returns all tables in ascending name byte order — a deterministic order
// with no map-iteration leak (CLAUDE.md §8); the jed_tables / jed_columns generation order
// (spec/design/introspection.md §5).
func (s *snapshot) tablesSorted() []*catTable {
	keys := make([]string, 0, len(s.tables))
	for k := range s.tables {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*catTable, len(keys))
	for i, k := range keys {
		out[i] = s.tables[k]
	}
	return out
}

// sequence looks up a sequence definition by name (exact name); nil if absent.
func (s *snapshot) sequence(name string) *sequenceDef {
	return s.sequences[name]
}

// putSequence registers a sequence (CREATE SEQUENCE). The exact name is the key. The caller
// has already validated the option set and checked the relation namespace for a collision.
//
// A new sequence or a changed definition bumps seqGen; a counter-only update (LastValue/IsCalled)
// does not (change-notifications.md §2.1).
func (s *snapshot) putSequence(seq *sequenceDef) {
	s.dataGen++
	if old := s.sequences[seq.Name]; old == nil || !sameSequenceDefinition(old, seq) {
		s.seqGen++
	}
	s.sequences[seq.Name] = seq
}

// removeSequence removes a sequence (DROP SEQUENCE). The caller has checked it exists.
func (s *snapshot) removeSequence(key string) {
	s.dataGen++
	s.seqGen++
	delete(s.sequences, key)
}

// sequencesSorted returns all sequences in ascending name byte order — the on-disk emission
// order (spec/fileformat/format.md) and a deterministic order with no map-iteration leak
// (CLAUDE.md §8).
func (s *snapshot) sequencesSorted() []*sequenceDef {
	keys := make([]string, 0, len(s.sequences))
	for k := range s.sequences {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*sequenceDef, len(keys))
	for i, k := range keys {
		out[i] = s.sequences[k]
	}
	return out
}

// view looks up a view by exact name (spec/design/views.md); nil if absent.
func (s *snapshot) view(name string) *viewDef {
	return s.views[name]
}

// putView registers (or replaces, for a rewrite) a view. A schema change: bumps the catalog
// generation, which also marks the main domain changed for commit.
func (s *snapshot) putView(v *viewDef) {
	s.catGen++
	s.views[v.Name] = v
}

// removeView removes a view (DROP VIEW). The caller has checked it exists and has no dependent.
func (s *snapshot) removeView(key string) {
	s.catGen++
	delete(s.views, key)
}

// viewsSorted returns every view in ascending name byte order (no map-iteration leak, CLAUDE.md §8):
// the catalog emission order and the jed_views generation order.
func (s *snapshot) viewsSorted() []*viewDef {
	keys := make([]string, 0, len(s.views))
	for k := range s.views {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*viewDef, len(keys))
	for i, k := range keys {
		out[i] = s.views[k]
	}
	return out
}

// viewsDependingOn returns the views that depend on the table or view name of the given kind, in
// name byte order (spec/design/views.md §6).
func (s *snapshot) viewsDependingOn(kind viewDepKind, name string) []*viewDef {
	var out []*viewDef
	for _, v := range s.viewsSorted() {
		for _, d := range v.Deps {
			if d.Kind == kind && d.Name == name {
				out = append(out, v)
				break
			}
		}
	}
	return out
}

// viewDropClosure returns the views a CASCADE drop removes (spec/design/views.md §6): the seeds and
// every view that depends on one of them, transitively, in name byte order.
func (s *snapshot) viewDropClosure(seeds []string) []string {
	closure := map[string]bool{}
	for _, name := range seeds {
		closure[name] = true
	}
	for {
		var added []string
		for _, v := range s.viewsSorted() {
			if closure[v.Name] {
				continue
			}
			for _, d := range v.Deps {
				if d.Kind == viewDepView && closure[d.Name] {
					added = append(added, v.Name)
					break
				}
			}
		}
		if len(added) == 0 {
			break
		}
		for _, name := range added {
			closure[name] = true
		}
	}
	out := make([]string, 0, len(closure))
	for name := range closure {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// sequencesOwnedBy returns the exact keys of every sequence OWNED BY the table name
// (exact name) — the serial-created sequences DROP TABLE must auto-drop
// (spec/design/sequences.md §12). Sorted so the auto-drop is deterministic (no map-iteration
// leak, CLAUDE.md §8).
func (s *snapshot) sequencesOwnedBy(name string) []string {
	var keys []string
	for k, seq := range s.sequences {
		if seq.OwnedBy != nil && seq.OwnedBy.Table == name {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// sequenceDefaultDependent finds a column whose expression DEFAULT names sequence seq in a constant
// nextval / currval / setval argument — the dependency PostgreSQL records by reading the constant as
// a regclass, which makes DROP SEQUENCE 2BP01 (sequences.md §1). It returns the first such column's
// description for the error message, scanning tables then views (a view column default, views.md
// §16.1), each in name byte order, and columns in ordinal order (CLAUDE.md §8).
func (s *snapshot) sequenceDefaultDependent(seq string) (string, bool) {
	tableKeys := make([]string, 0, len(s.tables))
	for k := range s.tables {
		tableKeys = append(tableKeys, k)
	}
	sort.Strings(tableKeys)
	for _, tk := range tableKeys {
		t := s.tables[tk]
		for _, c := range t.Columns {
			if c.DefaultExpr != nil && exprTextNamesSequence(c.DefaultExpr.ExprText, seq) {
				return "default value for column " + c.Name + " of table " + t.Name, true
			}
		}
	}
	viewKeys := make([]string, 0, len(s.views))
	for k := range s.views {
		viewKeys = append(viewKeys, k)
	}
	sort.Strings(viewKeys)
	for _, vk := range viewKeys {
		v := s.views[vk]
		for i, d := range v.Defaults {
			if d != nil && exprTextNamesSequence(d.ExprText, seq) {
				return "default value for column " + v.Columns[i] + " of view " + v.Name, true
			}
		}
	}
	return "", false
}

// exprTextNamesSequence reports whether persisted expression text calls nextval / currval / setval
// with a lone string-literal first argument that names seq — a constant argument, which is what
// PostgreSQL reads as a regclass (an expression such as 'a' || 'b' is a text value resolved at run
// time, and records nothing). Token-level, so it reads unparsable stored text too.
func exprTextNamesSequence(text, seq string) bool {
	tokens, err := lex(text)
	if err != nil {
		return false
	}
	return len(sequenceArgTokens(tokens, seq)) > 0
}

// sequenceArgTokens returns the positions of the string tokens that are a constant nextval / currval
// / setval first argument naming seq (exprTextNamesSequence's rule).
func sequenceArgTokens(tokens []token, seq string) []int {
	var out []int
	for i := 0; i+3 < len(tokens); i++ {
		t := tokens[i]
		call := t.Kind == tokWord && (t.Word == "nextval" || t.Word == "currval" || t.Word == "setval") &&
			tokens[i+1].Kind == tokLParen && tokens[i+2].Kind == tokStr &&
			(tokens[i+3].Kind == tokRParen || tokens[i+3].Kind == tokComma)
		if !call {
			continue
		}
		if n, err := parseNameText(tokens[i+2].Word); err == nil && n == seq {
			out = append(out, i+2)
		}
	}
	return out
}

// renameSequenceInDefault rewrites an expression DEFAULT for ALTER SEQUENCE old RENAME TO new
// (sequences.md §15.3): each constant nextval / currval / setval argument naming old becomes new (as
// an identifier, quoted when it must be), so the default follows the sequence as PostgreSQL's regclass
// constant does. It returns nil when the default does not name old. Text that no longer parses stays
// Unparsed (unparsable-definitions.md).
func renameSequenceInDefault(de *defaultExprDef, old, new string) *defaultExprDef {
	if de == nil {
		return nil
	}
	tokens, err := lex(de.ExprText)
	if err != nil {
		return nil
	}
	positions := sequenceArgTokens(tokens, old)
	if len(positions) == 0 {
		return nil
	}
	for _, i := range positions {
		tokens[i] = token{Kind: tokStr, Word: quoteIdentifier(new)}
	}
	end := len(tokens)
	for i, t := range tokens {
		if t.Kind == tokEof {
			end = i
			break
		}
	}
	text := renderTokens(tokens[:end])
	expr, err := parseExpression(text)
	if err != nil {
		return &defaultExprDef{ExprText: text, Unparsed: true}
	}
	return &defaultExprDef{ExprText: text, Expr: expr}
}

// compositeDependent reports whether any table column or composite-type field still references the
// composite type name (exact name) — the DROP TYPE ... RESTRICT dependency check (2BP01). It
// returns the first dependent's description for the error detail, or ("", false) if there are no
// dependents. Tables and types are scanned in name byte order so the chosen dependent is
// deterministic (CLAUDE.md §8).
func (s *snapshot) compositeDependent(name string) (string, bool) {
	key := name
	tableKeys := make([]string, 0, len(s.tables))
	for k := range s.tables {
		tableKeys = append(tableKeys, k)
	}
	sort.Strings(tableKeys)
	// CompositeRefOf looks through one array level, so an addr[] column / field counts as a
	// dependent of addr exactly as a bare addr one does (spec/design/array.md §12).
	for _, tk := range tableKeys {
		t := s.tables[tk]
		for _, c := range t.Columns {
			if c.Type.userTypeName() == key {
				return "column " + c.Name + " of table " + t.Name, true
			}
		}
	}
	typeKeys := make([]string, 0, len(s.types))
	for k := range s.types {
		typeKeys = append(typeKeys, k)
	}
	sort.Strings(typeKeys)
	for _, ck := range typeKeys {
		ct := s.types[ck]
		for _, f := range ct.Fields {
			if f.Type.userTypeName() == key {
				return "field " + f.Name + " of type " + ct.Name, true
			}
		}
	}
	// A domain over the type (or an array of it) — its innermost base (domain.md §6).
	for _, d := range s.domainsSorted() {
		if d.BaseDomain == nil && d.Type.userTypeName() == key {
			return "type " + d.Name, true
		}
	}
	return "", false
}

// fkDependent is one FOREIGN KEY dependent surfaced by a multi-table DROP TABLE's dependency scan
// (spec/design/grammar.md §13): an FK on a table that survives the drop, referencing a table being
// dropped. RESTRICT formats refTableName/fkName/droppedName into its 2BP01 detail; CASCADE uses
// refTableKey/fkName to remove the now-dangling constraint.
type fkDependent struct {
	refTableKey  string // exact key of the (surviving) referencing table — for the CASCADE removal
	fkName       string // the FK constraint's name
	refTableName string // canonical referencing-table name — for the RESTRICT detail
	droppedName  string // canonical name of the dropped table the FK references — for the RESTRICT detail
}

// foreignKeyDependentsExcluding returns every FK on a table NOT in dropping (a set of exact
// table keys) that references a table that IS in dropping — the dependency scan for a multi-table
// DROP TABLE (spec/design/grammar.md §13, constraints.md §6.10). A dependent whose referencing
// table is itself being dropped does not count (the drop-set exclusion), so a FK between two tables
// both named in the same statement never blocks. Referencing tables are scanned in ascending
// exact key order (each table's ForeignKeys is already name-ordered) for determinism (§8).
// RESTRICT raises 2BP01 on the first entry; CASCADE removes every entry's FK.
func (s *snapshot) foreignKeyDependentsExcluding(dropping map[string]bool) []fkDependent {
	tableKeys := make([]string, 0, len(s.tables))
	for k := range s.tables {
		tableKeys = append(tableKeys, k)
	}
	sort.Strings(tableKeys)
	var out []fkDependent
	for _, tk := range tableKeys {
		if dropping[tk] {
			continue // the referencing table is itself being dropped — no dependency
		}
		t := s.tables[tk]
		for _, fk := range t.ForeignKeys {
			refKey := fk.RefTable
			if dropping[refKey] {
				droppedName := fk.RefTable
				if d, ok := s.tables[refKey]; ok {
					droppedName = d.Name
				}
				out = append(out, fkDependent{
					refTableKey:  tk,
					fkName:       fk.Name,
					refTableName: t.Name,
					droppedName:  droppedName,
				})
			}
		}
	}
	return out
}

// removeForeignKey removes the named FK constraint from tableKey in place — a copy-on-write of the
// table + its ForeignKeys slice so the committed snapshot is untouched — preserving the table's
// store and rows. DROP TABLE … CASCADE's removal of a dependent FK on a table that survives the
// drop (spec/design/grammar.md §13). An FK owns no B-tree (constraints.md §6), so only the catalog
// list changes.
func (s *snapshot) removeForeignKey(tableKey, fkName string) {
	old, ok := s.tables[tableKey]
	if !ok {
		return
	}
	s.bumpCatGen()
	kept := make([]foreignKey, 0, len(old.ForeignKeys))
	for _, fk := range old.ForeignKeys {
		if fk.Name != fkName {
			kept = append(kept, fk)
		}
	}
	t := *old
	t.ForeignKeys = kept
	s.tables[tableKey] = &t
}

// validateCompositeTypes validates the loaded composite-type catalog (the on-disk two-pass load —
// spec/design/composite.md §3): every composite a field references must exist, the reference graph
// must be acyclic, and no type may nest deeper than maxCompositeDepth. A dangling, cyclic, or
// over-deep reference is a malformed file (XX001). Called once after the whole catalog is read, and
// BEFORE any store is built — so the subsequent ResolveColType walks (and every later
// value-codec/comparator walk) recurse over a depth-bounded catalog and stay stack-safe (CLAUDE.md
// §13; cost.md §7b).
func (s *snapshot) validateCompositeTypes() error {
	// Existence: every nested-composite field names a registered type. Visit in name order so the
	// first reported dangling reference is deterministic.
	keys := make([]string, 0, len(s.types))
	for k := range s.types {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ct := s.types[k]
		for _, f := range ct.Fields {
			// CompositeRefOf looks through one array level, so an array-of-composite field
			// (`addr[]`) is validated like a bare `addr` one (spec/design/array.md §12).
			if r := f.Type.EnumRefOf(); r != nil && s.enums[r.Name] == nil {
				return newError(DataCorrupted,
					"composite type "+ct.Name+" references unknown enum type "+r.Name)
			}
			if r := f.Type.CompositeRefOf(); r != nil && s.compositeType(r.Name) == nil {
				return newError(DataCorrupted,
					"composite type "+ct.Name+" references unknown type "+r.Name)
			}
		}
	}
	// One DFS over the type → referenced-types graph that enforces BOTH acyclicity and the
	// nesting-depth bound (color: 0 unvisited, 1 on-stack, 2 done; cache memoizes each done type's
	// absolute nesting depth). Two guards make it stack-safe AND sound regardless of visitation
	// order: levelsAbove >= maxCompositeDepth bounds the native recursion on a fresh descent, and the
	// post-compute depth > maxCompositeDepth check catches an over-deep type reached via a memoized
	// (color-2) shortcut — which the descent guard alone would miss when the catalog is colored
	// bottom-up. Existence ran first, so every referenced type is present.
	color := make(map[string]uint8)
	cache := make(map[string]int)
	var visit func(key string, levelsAbove int) (int, error)
	visit = func(key string, levelsAbove int) (int, error) {
		if levelsAbove >= maxCompositeDepth {
			return 0, newError(DataCorrupted,
				fmt.Sprintf("composite type nesting exceeds the maximum depth of %d", maxCompositeDepth))
		}
		switch color[key] {
		case 1:
			return 0, newError(DataCorrupted, "composite type definition cycle through "+key)
		case 2:
			return cache[key], nil
		}
		color[key] = 1
		child := 0
		if ct, ok := s.types[key]; ok {
			for _, f := range ct.Fields {
				r := f.Type.CompositeRefOf()
				if r == nil {
					continue
				}
				d, err := visit(r.Name, levelsAbove+1)
				if err != nil {
					return 0, err
				}
				if d > child {
					child = d
				}
			}
		}
		depth := 1 + child
		if depth > maxCompositeDepth {
			return 0, newError(DataCorrupted,
				fmt.Sprintf("composite type nesting exceeds the maximum depth of %d", maxCompositeDepth))
		}
		color[key] = 2
		cache[key] = depth
		return depth, nil
	}
	for _, k := range keys {
		if color[k] == 0 {
			if _, err := visit(k, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// compositeTypeDepth returns the composite-type nesting depth of ty against this snapshot's type
// catalog, memoized in cache (exact name → depth): a scalar is 0, T[] is depth(T) (array levels
// are not composite levels — CompositeRefOf looks through one array level the same way), and a
// composite is 1 + max(field depths) (an empty composite is 1). The CREATE TYPE gate uses this
// against the *existing* catalog, every type of which already satisfies depth ≤ maxCompositeDepth
// (the load + create invariant), so the recursion is bounded by the limit; memoization keeps a
// diamond-shaped reference graph linear (spec/design/cost.md §7b).
func (s *snapshot) compositeTypeDepth(ty dataType, cache map[string]int) int {
	r := ty.CompositeRefOf()
	if r == nil {
		return 0 // a scalar (or a scalar array) adds no composite level
	}
	key := r.Name
	if d, ok := cache[key]; ok {
		return d
	}
	depth := 1
	if def, ok := s.types[key]; ok {
		child := 0
		for _, f := range def.Fields {
			if d := s.compositeTypeDepth(f.Type, cache); d > child {
				child = d
			}
		}
		depth = 1 + child
	}
	cache[key] = depth
	return depth
}

// putTable registers a new table and its empty store. The store carries the page payload cap (=
// page_size − 16) and the column types so the page-backed B-tree can weigh records for its
// size-driven split (spec/fileformat/format.md).
func (s *snapshot) putTable(t *catTable, pageSize uint32) {
	// Resolve each column's ColType against the (already-registered) composite-type catalog — the
	// codec/coercion tree the store keeps so neither re-walks the type catalog per row
	// (spec/design/composite.md §4). Composite types are registered before any table (the types-first
	// catalog order / CREATE TYPE-before-CREATE TABLE rule), so the lookup inside ResolveColType
	// always resolves.
	colTypes := make([]colType, len(t.Columns))
	for i := range t.Columns {
		colTypes[i] = storeColType(&t.Columns[i], s.types, s.enums)
	}
	s.putTableResolved(t, colTypes, pageSize)
}

// putTableResolved registers a table whose column ColTypes are ALREADY resolved — used when staging a
// TEMP table (spec/design/temp-tables.md §8): a temp table's composite columns must resolve against
// the MAIN snapshot's type catalog (composites are never temp — CREATE TYPE is persistent), not this
// (temp) snapshot's empty types map. The resolved ColType tree is fully self-contained
// (spec/design/composite.md §4), so the store needs nothing from the catalog thereafter. The plain
// putTable resolves against s.types and delegates here.
func (s *snapshot) putTableResolved(t *catTable, colTypes []colType, pageSize uint32) {
	s.bumpCatGen()
	key := t.Name
	st := newTableStore(s.capFor(pageSize), markKeyColumns(colTypes, t.PK))
	st.shape.keyLen = tableKeyLen(colTypes, t.PK)
	// Bind the domain's pager (snapshot.storePaging) so the new store demand-pages like a loaded one:
	// its committed leaves demote at each commit (demoteCleanLeaves) and fault back through the pool,
	// instead of staying fully-resident decoded for the handle's lifetime. nil only on a bare scratch
	// engine that never persists.
	if s.storePaging != nil {
		st.attachPaging(s.storePaging)
	}
	s.stores[key] = st
	s.tables[key] = t
	delete(s.estimatorRevisions, key)
	delete(s.statistics, key)
}

// removeTable removes a table's definition, its store, and its indexes' stores (DROP
// TABLE — the indexes have no independent life, spec/design/indexes.md §2).
func (s *snapshot) removeTable(key string) {
	s.bumpCatGen()
	if t, ok := s.tables[key]; ok {
		for _, idx := range t.Indexes {
			delete(s.indexStores, idx.Name)
		}
	}
	delete(s.tables, key)
	delete(s.stores, key)
	delete(s.estimatorRevisions, key)
	delete(s.statistics, key)
}

// applyOnCommitActions runs the temporary tables' ON COMMIT actions on a committing transaction's
// working temp snapshot (spec/design/temp-tables.md §5.1): each DELETE ROWS table is emptied, then each
// DROP table is dropped as DROP TABLE … CASCADE drops it — with its indexes, the sequences it owns, and
// every surviving table's FK that references it (PostgreSQL's truncate-then-drop order). Before
// anything changes, a table outside the DELETE ROWS set that references one inside it fails the commit
// (0A000, PostgreSQL's heap_truncate_check_FKs). The actions touch disjoint tables, so the map's
// visiting order cannot change the result. Reports whether anything changed.
func (s *snapshot) applyOnCommitActions() (bool, error) {
	truncates := make(map[string]bool)
	drops := make(map[string]bool)
	for name, t := range s.tables {
		switch t.OnCommit {
		case onCommitDeleteRows:
			truncates[name] = true
		case onCommitDrop:
			drops[name] = true
		}
	}
	if err := s.checkTruncateForeignKeys(truncates); err != nil {
		return false, err
	}
	changed := false
	for name := range truncates {
		if s.truncateTable(s.tables[name]) {
			changed = true
		}
	}
	if len(drops) > 0 {
		for _, d := range s.foreignKeyDependentsExcluding(drops) {
			s.removeForeignKey(d.refTableKey, d.fkName)
		}
		// The temporary views that read a dropped table, or a sequence it owns, go with it, as under
		// DROP TABLE … CASCADE (views.md §10). Only temporary views can.
		owned := map[string]bool{}
		for name := range drops {
			for _, sk := range s.sequencesOwnedBy(name) {
				owned[sk] = true
			}
		}
		var seeds []string
		for _, v := range s.viewsSorted() {
			for _, d := range v.Deps {
				if (d.Kind == viewDepTable && drops[d.Name]) || (d.Kind == viewDepSequence && owned[d.Name]) {
					seeds = append(seeds, v.Name)
					break
				}
			}
		}
		for _, view := range s.viewDropClosure(seeds) {
			s.removeView(view)
			changed = true
		}
	}
	for name := range drops {
		for _, sk := range s.sequencesOwnedBy(name) {
			s.removeSequence(sk)
		}
		s.removeTable(name)
		changed = true
	}
	return changed, nil
}

// checkTruncateForeignKeys is PostgreSQL's heap_truncate_check_FKs for the ON COMMIT DELETE ROWS set
// (temp-tables.md §5.1): emptying a table that a table outside the set references would strand that
// table's rows, so the commit fails with 0A000. The reported pair is the first truncated parent, then
// its first outside referencing table, each in ascending name order (jed has no OIDs to order by).
func (s *snapshot) checkTruncateForeignKeys(truncates map[string]bool) error {
	parents := make([]string, 0, len(truncates))
	for name := range truncates {
		parents = append(parents, name)
	}
	sort.Strings(parents)
	for _, parent := range parents {
		var children []string
		for key, t := range s.tables {
			if truncates[key] {
				continue
			}
			for _, fk := range t.ForeignKeys {
				if fk.RefTable == parent {
					children = append(children, key)
					break
				}
			}
		}
		if len(children) == 0 {
			continue
		}
		sort.Strings(children)
		return newError(FeatureNotSupported, "unsupported ON COMMIT and foreign key combination").
			withDetail(`Table "` + s.tables[children[0]].Name + `" references "` + s.tables[parent].Name +
				`", but they do not have the same ON COMMIT setting.`)
	}
	return nil
}

// truncateTable empties a table's rows and every index's entries, keeping its definition (ON COMMIT
// DELETE ROWS, temp-tables.md §5.1); its statistics stay, marked stale as after any write. A table
// that is already empty is left untouched, so reports false.
func (s *snapshot) truncateTable(t *catTable) bool {
	empty := s.stores[t.Name].treeRoot() == nil
	for _, ix := range t.Indexes {
		if s.indexStores[ix.Name].treeRoot() != nil {
			empty = false
		}
	}
	if empty {
		return false
	}
	s.stores[t.Name] = s.stores[t.Name].truncated()
	for _, ix := range t.Indexes {
		s.indexStores[ix.Name] = s.indexStores[ix.Name].truncated()
	}
	s.markStatisticsStale(t.Name)
	return true
}

// emptyMatviewTable empties a materialized view's table half for a refresh
// (spec/design/materialized-views.md §3.1): every row and index entry goes, the synthetic rowid
// counter restarts at 0, and the statistics are marked stale as after any write.
func (s *snapshot) emptyMatviewTable(name string) {
	s.catGen++
	t := s.tables[name]
	s.stores[name] = s.stores[name].emptied()
	for _, ix := range t.Indexes {
		s.indexStores[ix.Name] = s.indexStores[ix.Name].truncated()
	}
	s.markStatisticsStale(name)
}

// matview returns the materialized view name of this database (materialized-views.md §5): the view
// entry flagged materialized, whose rows live in the same-named table. nil when there is none.
func (s *snapshot) matview(name string) *viewDef {
	if v := s.views[name]; v != nil && v.Materialized {
		return v
	}
	return nil
}

// hasUnpopulatedMatview reports whether this database holds an unpopulated materialized view (the
// fast path of the 55000 admission gate, materialized-views.md §4).
func (s *snapshot) hasUnpopulatedMatview() bool {
	for _, v := range s.views {
		if v.Materialized && !v.Populated {
			return true
		}
	}
	return false
}

// indexStore returns a secondary index's store (the index is known to exist). nameKey is
// the exact index name.
func (s *snapshot) indexStore(nameKey string) *tableStore { return s.indexStores[nameKey] }

// hasIndexStore reports whether this snapshot holds a store for the named index (exact key).
// Used to route index access to the session temp snapshot vs the main snapshot (temp-tables.md §2).
func (s *snapshot) hasIndexStore(nameKey string) bool {
	_, ok := s.indexStores[nameKey]
	return ok
}

// storageBytes is the total on-disk record bytes of every table store + index store in this snapshot
// — the temp budget's deterministic footprint measure (spec/design/temp-tables.md §7), summed over
// the session temp snapshot. Iteration order does not matter (it is a sum).
func (s *snapshot) storageBytes() uint64 {
	var total uint64
	for name, st := range s.stores {
		if name != catStoreKey {
			total += st.storedBytes()
		}
	}
	for _, st := range s.indexStores {
		total += st.storedBytes()
	}
	return total
}

// putIndex registers a new (empty) secondary index on tableKey: insert its definition
// into the table's Indexes in ascending name byte order (the catalog/planner order —
// spec/design/indexes.md §6) and create its zero-column store. The Table struct is
// re-allocated (catalog Tables are never mutated in place — snapshots share them).
func (s *snapshot) putIndex(tableKey string, def indexDef, pageSize uint32) {
	s.bumpCatGen()
	nameKey := def.Name
	fresh := newTableStore(s.capFor(pageSize), nil)
	if s.storePaging != nil {
		fresh.attachPaging(s.storePaging) // bind the domain pager, like putTableResolved/putIndexStore
	}
	s.indexStores[nameKey] = fresh
	old := s.tables[tableKey]
	t := *old
	pos := len(old.Indexes)
	for i, ix := range old.Indexes {
		if ix.Name > nameKey {
			pos = i
			break
		}
	}
	t.Indexes = make([]indexDef, 0, len(old.Indexes)+1)
	t.Indexes = append(t.Indexes, old.Indexes[:pos]...)
	t.Indexes = append(t.Indexes, def)
	t.Indexes = append(t.Indexes, old.Indexes[pos:]...)
	s.tables[tableKey] = &t
}

// setColumnDefaultExpr replaces a table column's expression default in place — used by ALTER
// SEQUENCE … RENAME of an owned sequence to rewrite the owning column's nextval default
// (spec/design/sequences.md §15.3), leaving the table's rows/store untouched. The Table and its
// Columns slice are re-allocated (catalog tables are never mutated in place — snapshots share them).
// A no-op if the table or column ordinal is absent.
func (s *snapshot) setColumnDefaultExpr(tableKey string, column int, de *defaultExprDef) {
	old, ok := s.tables[tableKey]
	if !ok || column < 0 || column >= len(old.Columns) {
		return
	}
	s.bumpCatGen()
	t := *old
	t.Columns = make([]catColumn, len(old.Columns))
	copy(t.Columns, old.Columns)
	t.Columns[column].DefaultExpr = de
	s.tables[tableKey] = &t
}

// alterTableCatalog publishes one already-validated ALTER TABLE catalog entry without
// touching row bytes. renameTable moves the table/store key and repairs same-database FK + owned
// sequence metadata; indexRename moves a UNIQUE/EXCLUDE backing store with its catalog name.
func (s *snapshot) alterTableCatalog(oldKey string, t *catTable, renameTable, indexOld, indexNew string) {
	s.bumpCatGen()
	newKey := oldKey
	if renameTable != "" {
		newKey = renameTable
		delete(s.tables, oldKey)
		if st, ok := s.stores[oldKey]; ok {
			delete(s.stores, oldKey)
			s.stores[newKey] = st
		}
		if statistics, ok := s.statistics[oldKey]; ok {
			delete(s.statistics, oldKey)
			s.statistics[newKey] = statistics
		}
	}
	s.tables[newKey] = t
	if indexOld != "" {
		ok, nk := indexOld, indexNew
		if st, found := s.indexStores[ok]; found {
			delete(s.indexStores, ok)
			s.indexStores[nk] = st
		}
		if gt, found := s.gistTrees[ok]; found {
			delete(s.gistTrees, ok)
			s.gistTrees[nk] = gt
		}
	}
	if renameTable == "" {
		return
	}
	for key, old := range s.tables {
		changed := false
		fks := make([]foreignKey, len(old.ForeignKeys))
		copy(fks, old.ForeignKeys)
		for i := range fks {
			if fks[i].RefTable == oldKey {
				fks[i].RefTable = t.Name
				changed = true
			}
		}
		if changed {
			cp := *old
			cp.ForeignKeys = fks
			s.tables[key] = &cp
		}
	}
	for key, seq := range s.sequences {
		if seq.OwnedBy != nil && seq.OwnedBy.Table == oldKey {
			cp := *seq
			owner := *seq.OwnedBy
			owner.Table = t.Name
			cp.OwnedBy = &owner
			s.sequences[key] = &cp
		}
	}
}

func (s *snapshot) alterTableRewrite(t *catTable, colTypes []colType, entries []entry, nextRowid int64, pageSize uint32) error {
	key := t.Name
	statistics := s.statistics[key]
	s.putTableResolved(t, colTypes, pageSize)
	if statistics != nil {
		s.statistics[key] = statistics
	}
	store := s.store(t.Name)
	store.BumpRowidTo(nextRowid)
	for _, e := range entries {
		ok, err := store.Insert(e.Key, e.Row)
		if err != nil {
			return err
		}
		if !ok {
			panic("ADD COLUMN retains distinct existing storage keys")
		}
	}
	return nil
}

// syncAlterConstraintIndexes applies the backing-store delta for ALTER TABLE slice 2 after the
// final catalog and row validation have succeeded. Entries are already sorted by raw key bytes.
// indexOld/indexNew name a RENAME CONSTRAINT's backing-index rename ("" when none).
func (s *snapshot) syncAlterConstraintIndexes(old, next *catTable, entries map[string][]indexEntry, pageSize uint32, indexOld, indexNew string) error {
	live := make(map[string]bool, len(next.Indexes))
	for _, ix := range next.Indexes {
		live[ix.Name] = true
	}
	for _, ix := range old.Indexes {
		key := ix.Name
		if !live[key] && (indexOld == "" || key != indexOld) {
			delete(s.indexStores, key)
			delete(s.gistTrees, key)
		}
	}
	// A RENAME CONSTRAINT of a UNIQUE / EXCLUDE moved its backing index's store to the new name
	// (alterTableCatalog), so the renamed index is a prior one: keep its entries.
	oldNames := make(map[string]bool, len(old.Indexes))
	for _, ix := range old.Indexes {
		if indexOld != "" && ix.Name == indexOld {
			oldNames[indexNew] = true
		} else {
			oldNames[ix.Name] = true
		}
	}
	for _, ix := range next.Indexes {
		key := ix.Name
		_, rebuild := entries[key]
		if oldNames[key] && !rebuild {
			continue
		}
		if rebuild {
			delete(s.indexStores, key)
			delete(s.gistTrees, key)
		}
		fresh := newTableStore(s.capFor(pageSize), nil)
		if s.storePaging != nil {
			fresh.attachPaging(s.storePaging)
		}
		if err := indexBuildInsert(fresh, ix.Kind, entries[key]); err != nil {
			return err
		}
		s.indexStores[key] = fresh
	}
	return nil
}

func (s *snapshot) rebuildAlterIndexes(old, next *catTable, entries map[string][]indexEntry, pageSize uint32) error {
	for _, ix := range old.Indexes {
		key := ix.Name
		delete(s.indexStores, key)
		delete(s.gistTrees, key)
	}
	for _, ix := range next.Indexes {
		key := ix.Name
		fresh := newTableStore(s.capFor(pageSize), nil)
		if s.storePaging != nil {
			fresh.attachPaging(s.storePaging)
		}
		if err := indexBuildInsert(fresh, ix.Kind, entries[key]); err != nil {
			return err
		}
		s.indexStores[key] = fresh
	}
	return nil
}

// remapAlterColumnDependents repairs incoming FK ordinals and owned-sequence links after a DROP
// COLUMN rewrite compacts the parent's dense ordinals. A -1 mapping means CASCADE removed the
// referenced column and therefore removes that FK / owned sequence.
func (s *snapshot) remapAlterColumnDependents(parent string, originalToNew []int, pending map[string]bool) {
	s.bumpCatGen() // catalog writes below bypass the generation-bumping funnels
	for key, child := range s.tables {
		if child.Name == parent {
			continue
		}
		changed := false
		fks := make([]foreignKey, 0, len(child.ForeignKeys))
		for _, fk := range child.ForeignKeys {
			if fk.RefTable != parent {
				fks = append(fks, fk)
				continue
			}
			mapped := append([]int(nil), fk.RefColumns...)
			keep := true
			for i, old := range mapped {
				if old < 0 || old >= len(originalToNew) || originalToNew[old] < 0 {
					keep = false
					break
				}
				changed = changed || mapped[i] != originalToNew[old]
				mapped[i] = originalToNew[old]
			}
			if keep {
				next := fk
				next.RefColumns = mapped
				fks = append(fks, next)
			} else {
				changed = true
			}
		}
		if changed {
			next := *child
			next.ForeignKeys = fks
			s.tables[key] = &next
		}
	}
	for key, seq := range s.sequences {
		if pending[key] || seq.OwnedBy == nil || seq.OwnedBy.Table != parent {
			continue
		}
		old := int(seq.OwnedBy.Column)
		if old < 0 || old >= len(originalToNew) || originalToNew[old] < 0 {
			delete(s.sequences, key)
			continue
		}
		next := *seq
		owner := *seq.OwnedBy
		owner.Column = uint16(originalToNew[old])
		next.OwnedBy = &owner
		s.sequences[key] = &next
	}
}

// putIndexStore registers a loaded index store under its (exact) name — the file
// loader's hook (format.go): the owning table's Indexes list came from its catalog entry,
// so only the store is registered here.
func (s *snapshot) putIndexStore(nameKey string, store *tableStore) {
	// An index store created in-session binds the domain's pager like a table store (putTableResolved)
	// so it joins the post-commit residency flip; a store loaded from a file already attached it.
	if s.storePaging != nil && store.paging == nil {
		store.attachPaging(s.storePaging)
	}
	s.indexStores[nameKey] = store
}

// gistTreeFor returns the resident GiST R-tree of the named index (exact key), or nil if the
// index is not GiST / not present (spec/design/gist.md §4.1). The planner descends it for a &&/@>
// bound.
func (s *snapshot) gistTreeFor(nameKey string) *gistTree { return s.gistTrees[nameKey] }

// emptied is this snapshot's catalog over empty stores of capacity cap in paging: the start of a
// rebuild under another page layout (DEK rotation and conversion, spec/design/encryption.md §5). Each
// store keeps its column types and synthetic-rowid counter.
func (s *snapshot) emptied(cap pageCap, paging *sharedPaging) *snapshot {
	empty := func(store *tableStore) *tableStore {
		fresh := newTableStore(cap, store.colTypes)
		fresh.shape.keyLen = store.shape.keyLen
		fresh.BumpRowidTo(store.nextRowid)
		fresh.attachPaging(paging)
		return fresh
	}
	out := s.clone()
	out.stores = make(map[string]*tableStore, len(s.stores))
	for k, v := range s.stores {
		out.stores[k] = empty(v)
	}
	out.indexStores = make(map[string]*tableStore, len(s.indexStores))
	for k, v := range s.indexStores {
		out.indexStores[k] = empty(v)
	}
	out.gistTrees = make(map[string]*gistTree)
	out.storePaging = paging
	return out
}

// rebuildRows copies every record of every table and index store into target (from emptied), each
// store in ascending key order with its values fully materialized, so each rebuilt tree is the one
// ascending insertion builds under target's layout (encrypted.md §12). Stores go in name byte order,
// tables before indexes. stage runs whenever the copied versions pass stageBytes, and once at the end,
// so the caller can write the dirty pages out and keep memory bounded. A record the target layout
// cannot store fails here, before anything is written.
func (s *snapshot) rebuildRows(target *snapshot, stageBytes int64, stage func(*snapshot) error) error {
	for _, index := range []bool{false, true} {
		from, to := s.stores, target.stores
		if index {
			from, to = s.indexStores, target.indexStores
		}
		names := make([]string, 0, len(from))
		for name := range from {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			source, dest := from[name], to[name]
			err := source.ScanRange(unboundedBound(), func(key []byte, row storedRow) (bool, error) {
				row, err := source.resolveAll(row)
				if err != nil {
					return false, err
				}
				if _, err := dest.Insert(key, row); err != nil {
					return false, err
				}
				if target.stagedBytes() >= stageBytes {
					if err := stage(target); err != nil {
						return false, err
					}
				}
				return true, nil
			})
			if err != nil {
				return err
			}
		}
	}
	if err := target.rebuildGistTrees(); err != nil {
		return err
	}
	return stage(target)
}

// rebuildGistTrees rebuilds EVERY GiST index's resident R-tree from its leaf-key store
// (spec/design/gist.md §3/§4.1). Called after any statement that may have changed a GiST index's
// leaf set (the mutating-statement hook) and on load, so the working snapshot always carries a fresh
// tree a subsequent read descends. Each tree is built CANONICALLY (buildGistFromLeafKeys), making it
// a pure function of the leaf SET — content-deterministic, cross-core identical, and identical to the
// on-disk persisted R-tree. Trees whose index has been dropped are removed. A whole-tree rewrite (the
// §4.1(b) narrowing extended to in-memory writes); the O(rows)-per-mutation cost is unmetered
// structure maintenance on the (trusted) write path — the untrusted surface is SELECT-only.
func (s *snapshot) rebuildGistTrees() error {
	type spec struct {
		nameKey string
		ops     []gistOpclass
	}
	var specs []spec
	for _, t := range s.tables {
		for i := range t.Indexes {
			idx := &t.Indexes[i]
			if idx.Kind != indexGist {
				continue
			}
			// One opclass per indexed column (gist.md §7): single for a GX1/GX2 index, one per
			// WITH column for an EXCLUDE backing index.
			ops := gistOpclassesFor(idx.columnOrdinals(), t.Columns)
			if !gistOpsUsable(ops) {
				continue // a host opclass whose routines are unknown: no resident tree (host-types.md §9)
			}
			specs = append(specs, spec{nameKey: idx.Name, ops: ops})
		}
	}
	live := make(map[string]bool, len(specs))
	for _, sp := range specs {
		live[sp.nameKey] = true
	}
	for k := range s.gistTrees {
		if !live[k] {
			delete(s.gistTrees, k)
		}
	}
	for _, sp := range specs {
		var keys [][]byte
		if store := s.indexStores[sp.nameKey]; store != nil {
			entries, err := store.EntriesInKeyOrder()
			if err != nil {
				return err
			}
			keys = make([][]byte, len(entries))
			for i, e := range entries {
				keys[i] = e.Key
			}
		}
		tree, err := buildGistFromLeafKeys(sp.ops, keys)
		if err != nil {
			return err
		}
		s.gistTrees[sp.nameKey] = tree
	}
	return nil
}

// removeIndex removes one secondary index (DROP INDEX): its definition from the owning
// table and its store.
func (s *snapshot) removeIndex(tableKey, nameKey string) {
	s.bumpCatGen()
	if old, ok := s.tables[tableKey]; ok {
		t := *old
		t.Indexes = nil
		for _, ix := range old.Indexes {
			if ix.Name != nameKey {
				t.Indexes = append(t.Indexes, ix)
			}
		}
		s.tables[tableKey] = &t
	}
	delete(s.indexStores, nameKey)
}

// findIndex finds the table owning the named index (exact name): (tableKey, def, true).
func (s *snapshot) findIndex(name string) (string, indexDef, bool) {
	key := name
	for tk, t := range s.tables {
		for _, ix := range t.Indexes {
			if ix.Name == key {
				return tk, ix, true
			}
		}
	}
	return "", indexDef{}, false
}

// capFor is the page capacities this snapshot's stores split at: its domain paging context's (an
// encrypted file's layout — spec/fileformat/encrypted.md §1), else the plaintext layout at pageSize (an
// in-memory or temp domain, or a store not yet bound to one).
func (s *snapshot) capFor(pageSize uint32) pageCap {
	if s.storePaging != nil {
		return s.storePaging.cap()
	}
	return plainCap(pageSize)
}

// replaceTableDef replaces a table's definition, keeping its store — a change no stored byte depends
// on (ALTER DOMAIN … RENAME TO updating a column's domain name, domain.md §5).
func (s *snapshot) replaceTableDef(t *catTable) {
	s.bumpCatGen()
	s.tables[t.Name] = t
}
