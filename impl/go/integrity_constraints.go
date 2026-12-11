package jed

// integrity_constraints.go — the integrity check's constraint stage (spec/design/integrity-check.md
// §3.4, §4 step 3): under IntegrityCheckOptions.Constraints, each table in name byte order re-checks
// its declared constraints against its stored rows — the column pass (NOT NULL, composite fields'
// NOT NULL, typmods, domains), then its named constraints (CHECK, unique index, FOREIGN KEY, EXCLUDE)
// in name byte order, ties by that kind order.
// Every pass re-reads the rows (or index entries) in key order, so memory stays bounded.

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sort"
)

// integrityNamedKind orders a table's named constraints that share a name (§3.4).
type integrityNamedKind int

const (
	integrityNamedCheck integrityNamedKind = iota
	integrityNamedUnique
	integrityNamedForeignKey
	integrityNamedExclusion
)

// integrityNamed is one named constraint object of a table.
type integrityNamed struct {
	name  string
	kind  integrityNamedKind
	check *checkConstraint
	index *indexDef
	fk    *foreignKey
	exc   *exclusionConstraint
}

// checkConstraints runs the constraint stage for table name: its column pass, then its named
// constraints. A table whose tree was unreadable records table_unreadable for the column pass (the
// table) and each named constraint, and checks nothing (§3.5).
func (k *integrityChecker) checkConstraints(name string) error {
	table := k.snap.tables[name]
	store := k.snap.stores[name]
	var named []integrityNamed
	for i := range table.Checks {
		named = append(named, integrityNamed{name: table.Checks[i].Name, kind: integrityNamedCheck, check: &table.Checks[i]})
	}
	for i := range table.Indexes {
		if def := &table.Indexes[i]; def.Unique && def.Kind == indexBtree {
			named = append(named, integrityNamed{name: def.Name, kind: integrityNamedUnique, index: def})
		}
	}
	for i := range table.ForeignKeys {
		named = append(named, integrityNamed{name: table.ForeignKeys[i].Name, kind: integrityNamedForeignKey, fk: &table.ForeignKeys[i]})
	}
	for i := range table.Exclusions {
		named = append(named, integrityNamed{name: table.Exclusions[i].Name, kind: integrityNamedExclusion, exc: &table.Exclusions[i]})
	}
	sort.SliceStable(named, func(a, b int) bool {
		if named[a].name != named[b].name {
			return named[a].name < named[b].name
		}
		return named[a].kind < named[b].kind
	})
	if k.tableUnreadable[name] {
		k.skip(name, IntegritySkipTableUnreadable)
		for _, n := range named {
			k.skip(n.name, IntegritySkipTableUnreadable)
		}
		return nil
	}
	var root pageRef
	if r := store.treeRoot(); r != nil {
		root = r.ref()
	}
	if err := k.checkColumns(table, store, root); err != nil {
		return err
	}
	for _, n := range named {
		var err error
		switch n.kind {
		case integrityNamedCheck:
			err = k.checkCheck(table, store, root, n.check)
		case integrityNamedUnique:
			err = k.checkUnique(table, store, n.index)
		case integrityNamedForeignKey:
			err = k.checkForeignKey(table, store, root, n.fk)
		default:
			err = k.checkExclusion(table, store, root, n.exc)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkColumns is the column pass (§3.4 step 1): per row in storage-key order, per column in ordinal
// order, at most one finding per value, the first that applies: a NULL in a NOT NULL or primary-key
// column, or a NULL in a composite field declared NOT NULL at any depth, is not_null_violation; a
// non-NULL value is typmod_violation when the column's write-time typmod coercion (storeValue, as
// INSERT applies it) raises or changes the value's stored bytes — a scalar against the column's
// typmod, each element of an array against its element typmod, and each field of a composite against
// the field's; a value the column's domain check plan rejects (23502/23514) is domain_violation, and
// one it fails on otherwise domain_check_error.
func (k *integrityChecker) checkColumns(table *catTable, store *tableStore, root pageRef) error {
	notNull := make([]bool, len(table.Columns))
	for c := range table.Columns {
		notNull[c] = table.Columns[c].NotNull || slices.Contains(table.PK, c)
	}
	eng := k.engine()
	// Each column's domain plan, built before any row is read; a plan this environment cannot build
	// is the column's skip (§3.5).
	plans := make([]*domainPlan, len(table.Columns))
	for c := range table.Columns {
		col := &table.Columns[c]
		if isVirtual(col) {
			continue
		}
		plan, reason, err := k.columnDomainPlan(col)
		if err != nil {
			return err
		}
		if reason != "" {
			k.skip(table.Name+"."+col.Name, reason)
			continue
		}
		plans[c] = plan
	}
	iz := eng.inputZone()
	return k.scanRows(root, store.colTypes, 0, func(key []byte, row storedRow) error {
		for c := range table.Columns {
			col := &table.Columns[c]
			// A virtual generated column's slot is never read (generated-columns.md §9).
			if isVirtual(col) {
				continue
			}
			v := row[c]
			var kind IntegrityKind
			var detail string
			switch {
			case v.kind == ValNull && notNull[c]:
				kind, detail = IntegrityNotNullViolation, "column "+col.Name+" is NULL"
			case !valueNotNullHolds(store.colTypes[c], v):
				kind, detail = IntegrityNotNullViolation, "column "+col.Name+" holds NULL in a NOT NULL field"
			default:
				if v.kind != ValNull {
					holds, err := valueTypmodHolds(store.colTypes[c], columnTypmod(col), v, col.Name, iz)
					if err != nil {
						return err
					}
					if !holds {
						kind, detail = IntegrityTypmodViolation, "column "+col.Name+" does not fit its typmod"
						break
					}
				}
				if plans[c] == nil {
					continue
				}
				// Each value's checks have a write's scalar allowance, as one INSERT would.
				eng.session.resetStatementMemory()
				err := eng.applyDomainPlan(plans[c], v, eng.session.statementRng(), eng.session.scratchMeter())
				if err == nil {
					continue
				}
				var ee *EngineError
				if !errors.As(err, &ee) || ee.State == QueryCanceled {
					return err
				}
				if ee.State == NotNullViolation || ee.State == CheckViolation {
					kind, detail = IntegrityDomainViolation, "column "+col.Name+": "+ee.Message
				} else {
					kind, detail = IntegrityDomainCheckError, "column "+col.Name+": "+err.Error()
				}
			}
			if err := k.add(kind, table.Name, nil, key, detail); err != nil {
				return err
			}
		}
		return nil
	})
}

// columnDomainPlan is a column's domain check plan as the write path builds it (columnDomainPlan), or
// names the skip that prevents building it in this environment (§3.5): a domain check this binary
// cannot parse, a host function it calls that is not registered, a collation it needs that is not
// loaded or is at another version.
func (k *integrityChecker) columnDomainPlan(col *catColumn) (*domainPlan, IntegritySkipReason, error) {
	plan, err := k.engine().columnDomainPlan(col)
	if err == nil {
		return plan, "", nil
	}
	var ee *EngineError
	if !errors.As(err, &ee) {
		return nil, "", err
	}
	switch ee.State {
	case UnparsableStoredDefinition:
		return nil, IntegritySkipUnparsableDefinition, nil
	case UndefinedFunction:
		return nil, IntegritySkipMissingHostFunction, nil
	case CollationVersionMismatch:
		// XX002 is a stale collation, or a host function a domain check of the column's type
		// recorded at another component or version (builtin-registration.md §7 step 7a).
		if k.reachesStaleDomainCheck(col) {
			return nil, IntegritySkipMissingHostFunction, nil
		}
		return nil, IntegritySkipMissingLoadedData, nil
	}
	return nil, "", err
}

// reachesStaleDomainCheck reports whether col's type reaches a domain one of whose checks records a
// host function this environment no longer registers at that signature, component and version.
func (k *integrityChecker) reachesStaleDomainCheck(col *catColumn) bool {
	reg := k.snap.env.hosts
	for name, d := range k.snap.domains {
		for i := range d.Checks {
			direct := col.Domain != nil && !col.Domain.Element && k.snap.domainReaches(col.Domain.Name, name)
			if staleHostDep(reg, d.Checks[i].HostDeps) != "" &&
				(direct || k.snap.declContainsDomain(col.Type, col.Domain, name, 0)) {
				return true
			}
		}
	}
	return false
}

// valueNotNullHolds reports whether a value of type ct holds no NULL in a composite field declared
// NOT NULL, descending into each field of a non-NULL composite and each element of a non-NULL array
// as the write path's store coercion does (§3.4).
func valueNotNullHolds(ct colType, v Value) bool {
	switch {
	case ct.Elem != nil:
		if v.kind != ValArray {
			return true
		}
		for _, el := range v.arrayVal().Elements {
			if !valueNotNullHolds(*ct.Elem, el) {
				return false
			}
		}
	case ct.Composite:
		if v.kind != ValComposite {
			return true
		}
		vals := *v.composite()
		for i := range ct.Fields {
			if i >= len(vals) {
				break
			}
			f := &ct.Fields[i]
			if vals[i].kind == ValNull {
				if f.NotNull {
					return false
				}
			} else if !valueNotNullHolds(f.Type, vals[i]) {
				return false
			}
		}
	}
	return true
}

// valueTypmodHolds reports whether storing v (of type ct) under typmod tm through the write path's
// typmod coercion leaves its stored bytes unchanged and does not fail, descending into array
// elements (with the array's element typmod) and composite fields (each with its field's); a NULL
// holds (a NOT NULL field is not this check's). A non-engine error is returned.
func valueTypmodHolds(ct colType, tm typmod, v Value, name string, iz *inputZone) (bool, error) {
	switch {
	case v.kind == ValNull:
		return true, nil
	case ct.Elem != nil:
		if v.kind != ValArray {
			return true, nil
		}
		for _, el := range v.arrayVal().Elements {
			holds, err := valueTypmodHolds(*ct.Elem, tm, el, name, iz)
			if err != nil || !holds {
				return holds, err
			}
		}
		return true, nil
	case ct.Composite:
		if v.kind != ValComposite {
			return true, nil
		}
		vals := *v.composite()
		for i := range ct.Fields {
			if i >= len(vals) {
				break
			}
			f := &ct.Fields[i]
			holds, err := valueTypmodHolds(f.Type, colFieldTypmod(f), vals[i], f.Name, iz)
			if err != nil || !holds {
				return holds, err
			}
		}
		return true, nil
	case ct.RangeElem != nil || ct.Enum != nil:
		return true, nil
	case ct.Host != nil && ct.Host.inlineTypmod != nil:
		// A built-in with no scalar member whose codec applies its own typmod (time(p)): as a
		// scalar's, the store's rounding must leave the value's bytes as they are.
		if tm == (typmod{}) {
			return true, nil
		}
		stored, err := ct.Host.applyInlineTypmod(v, tm)
		if err != nil {
			var ee *EngineError
			if !errors.As(err, &ee) {
				return false, err
			}
			return false, nil
		}
		return bytes.Equal(encodeValue(ct, v), encodeValue(ct, stored)), nil
	case ct.Host != nil:
		// A host typmod (host-types.md §2.5): the store's typmod_apply (explicit false) must succeed
		// and leave the value as it is. An unavailable type is the column's skip, not this check's.
		if tm.Host == nil || ct.Host.unavailable != "" || v.kind != ValHost {
			return true, nil
		}
		stored, err := ct.Host.applyTypmod(v, *tm.Host, false)
		if err != nil {
			var ee *EngineError
			if !errors.As(err, &ee) {
				return false, err
			}
			return false, nil
		}
		return bytes.Equal(encodeValue(ct, v), encodeValue(ct, stored)), nil
	}
	// A scalar (a fixed-width decimal slot always reads at the column's scale, so its only violation
	// is a magnitude of 10^p or more — format.md v51).
	if tm == (typmod{}) {
		return true, nil
	}
	stored, err := storeValue(v, ct.Scalar, tm, false, name, iz)
	if err != nil {
		var ee *EngineError
		if !errors.As(err, &ee) {
			return false, err
		}
		return false, nil
	}
	return bytes.Equal(encodeValue(ct, v), encodeValue(ct, stored)), nil
}

// resolveCheck resolves a CHECK constraint as the write path does (resolveChecks), or names the skip
// that prevents checking it (§3.5): its stored text does not parse; a host function it pinned is not
// registered at that component and version; a column it reads has an unavailable collation.
func (k *integrityChecker) resolveCheck(table *catTable, c *checkConstraint) (*rExpr, IntegritySkipReason, error) {
	if c.Unparsed {
		return nil, IntegritySkipUnparsableDefinition, nil
	}
	env := k.snap.env
	for _, dep := range c.HostDeps {
		id, ok := env.hosts.resolveDep(dep)
		if !ok || !hostDepMatches(env.hosts.function(id), []hostFuncDep{dep}) {
			return nil, IntegritySkipMissingHostFunction, nil
		}
	}
	s := singleScope(k.engine(), table)
	node, _, err := resolve(s, c.Expr, nil, &aggCtx{collecting: false}, &paramTypes{})
	if err == nil {
		// Verified before folding, so a folded immutable host call is checked too.
		err = verifyCheckHostDeps(c.Name, node, env.hosts, c.HostDeps)
		if err != nil {
			return nil, IntegritySkipMissingHostFunction, nil
		}
		foldConstants(s, node)
	}
	if err != nil {
		var ee *EngineError
		if !errors.As(err, &ee) {
			return nil, "", err
		}
		switch ee.State {
		case UnparsableStoredDefinition:
			return nil, IntegritySkipUnparsableDefinition, nil
		case UndefinedFunction:
			return nil, IntegritySkipMissingHostFunction, nil
		case CollationVersionMismatch:
			return nil, IntegritySkipMissingLoadedData, nil
		}
		return nil, "", err
	}
	if k.readsUnavailableCollation(table, node) {
		return nil, IntegritySkipMissingLoadedData, nil
	}
	return node, "", nil
}

// checkCheck re-evaluates one CHECK constraint on every row in storage-key order, as the write path
// does (evalChecks), unmetered with a fresh scalar allowance per row: FALSE is check_violation, an
// error check_error; TRUE and NULL pass.
func (k *integrityChecker) checkCheck(table *catTable, store *tableStore, root pageRef, c *checkConstraint) error {
	node, reason, err := k.resolveCheck(table, c)
	if err != nil {
		return err
	}
	if reason != "" {
		k.skip(c.Name, reason)
		return nil
	}
	eng := k.engine()
	env := eng.indexMaintEnv()
	return k.scanRows(root, store.colTypes, 0, func(key []byte, row storedRow) error {
		eng.session.resetStatementMemory()
		v, err := node.eval(row, env, eng.session.scratchMeter())
		if err != nil {
			var ee *EngineError
			if !errors.As(err, &ee) {
				return err
			}
			return k.add(IntegrityCheckError, c.Name, nil, key, err.Error())
		}
		if v.kind == ValBool && !v.boolVal() {
			return k.add(IntegrityCheckViolation, c.Name, nil, key, "the row fails the check")
		}
		return nil
	})
}

// uniqueEntrySlots is each key element's resolved type and key form, for splitting a unique index's
// entries into key prefix and storage key; reason names the skip when an expression key's type
// cannot be resolved (§3.5).
func (k *integrityChecker) uniqueEntrySlots(table *catTable, store *tableStore, def *indexDef) ([]colType, []bool, IntegritySkipReason, error) {
	types := make([]colType, len(def.Keys))
	collated := make([]bool, len(def.Keys))
	var rindex resolvedIndex
	for i, key := range def.Keys {
		if key.Expr == nil {
			types[i] = store.colTypes[key.Col]
			collated[i] = table.Columns[key.Col].Collation != ""
			continue
		}
		if rindex.Keys == nil {
			r, reason, err := k.resolveForAgreement(table, *def)
			if err != nil || reason != "" {
				return nil, nil, reason, err
			}
			rindex = r
		}
		types[i] = resolveColType(rindex.Keys[i].Ty, k.snap.types, k.engine().readSnap().enums)
		collated[i] = rindex.Keys[i].Coll != nil
	}
	return types, collated, "", nil
}

// splitUniqueEntry splits an ordered index entry into the length of its key prefix (every element's
// §2.16 ordered slot) and whether an element is NULL. ok=false for an entry whose slots do not parse.
func splitUniqueEntry(entry []byte, def *indexDef, types []colType, collated []bool) (int, bool, bool) {
	pos := 0
	hasNull := false
	for i, ct := range types {
		if pos >= len(entry) {
			return 0, false, false
		}
		order := def.keyOrder(i)
		tag := entry[pos]
		pos++
		if tag == order.nullTag() {
			hasNull = true
			continue
		}
		if tag != order.presentTag() {
			return 0, false, false
		}
		var m byte
		if order.Desc {
			m = 0xFF
		}
		n, ok := colTypeKeyBodyLen(ct, collated[i], entry[pos:], m)
		if !ok {
			return 0, false, false
		}
		pos += n
	}
	return pos, hasNull, true
}

// checkUnique reads a unique B-tree index's entries in order: an entry whose key prefix equals the
// previous entry's, with no NULL element, is unique_violation keyed by its own storage key (§3.4). An
// index whose walk reported a finding records index_unreadable instead.
func (k *integrityChecker) checkUnique(table *catTable, store *tableStore, def *indexDef) error {
	types, collated, reason, err := k.uniqueEntrySlots(table, store, def)
	if err != nil {
		return err
	}
	if reason != "" {
		k.skip(def.Name, reason)
		return nil
	}
	if !k.indexClean[def.Name] {
		k.skip(def.Name, IntegritySkipIndexUnreadable)
		return nil
	}
	ist := k.snap.indexStores[def.Name]
	if ist == nil {
		return newError(DataCorrupted, "index "+def.Name+" has no store")
	}
	var root pageRef
	if r := ist.treeRoot(); r != nil {
		root = r.ref()
	}
	var prev []byte
	return k.scanRows(root, nil, 0, func(entry []byte, _ storedRow) error {
		n, hasNull, ok := splitUniqueEntry(entry, def, types, collated)
		if !ok || hasNull {
			prev = nil
			return nil
		}
		prefix := entry[:n]
		if prev != nil && bytes.Equal(prefix, prev) {
			if err := k.add(IntegrityUniqueViolation, def.Name, nil, entry[n:], "the key repeats the previous entry's"); err != nil {
				return err
			}
		}
		prev = append(prev[:0], prefix...)
		return nil
	})
}

// fkReferencedIndex is the referenced unique index a foreign key's probe goes through, as
// buildFkProbe chooses it: nil when the referenced columns are the parent's primary key, else the
// first unique index over exactly that column set. ok=false when neither matches.
func fkReferencedIndex(fk *foreignKey, parent *catTable) (*indexDef, bool) {
	refSet := sortedUnique(fk.RefColumns)
	if len(parent.PK) > 0 && slices.Equal(sortedUnique(parent.PK), refSet) {
		return nil, true
	}
	for i := range parent.Indexes {
		ix := &parent.Indexes[i]
		if cols := ix.columnOrdinals(); ix.Unique && cols != nil && slices.Equal(sortedUnique(cols), refSet) {
			return ix, true
		}
	}
	return nil, false
}

// checkForeignKey checks every referencing row in storage-key order under the key's MATCH rule
// (§3.4): MATCH SIMPLE exempts a row with any NULL key column, MATCH FULL one with all NULL and
// rejects one with some; otherwise the key, built as the write path builds its probe (buildFkProbe),
// must be found in the referenced table's primary key or the referenced unique index, else
// foreign_key_violation keyed by the row.
func (k *integrityChecker) checkForeignKey(table *catTable, store *tableStore, root pageRef, fk *foreignKey) error {
	parent := k.snap.tables[fk.RefTable]
	if parent == nil {
		return newError(DataCorrupted, "foreign key "+fk.Name+" references a missing table")
	}
	via, ok := fkReferencedIndex(fk, parent)
	if !ok {
		return newError(DataCorrupted, "foreign key "+fk.Name+" references no unique key")
	}
	// The probe encodes under the referenced columns' collations, so it needs them as the stored keys
	// were built (§3.5 missing_loaded_data).
	parentColls := make([]*compiledCollation, len(parent.Columns))
	for i, col := range parent.Columns {
		if col.Collation != "" {
			parentColls[i] = k.snap.resolveCollation(col.Collation)
		}
	}
	for _, c := range fk.RefColumns {
		if k.collationUnavailable(parent.Columns[c].Collation) {
			k.skip(fk.Name, IntegritySkipMissingLoadedData)
			return nil
		}
	}
	if k.tableUnreadable[fk.RefTable] {
		k.skip(fk.Name, IntegritySkipTableUnreadable)
		return nil
	}
	if via != nil && !k.indexClean[via.Name] {
		k.skip(fk.Name, IntegritySkipIndexUnreadable)
		return nil
	}
	parentStore := k.snap.stores[fk.RefTable]
	var ist *tableStore
	if via != nil {
		if ist = k.snap.indexStores[via.Name]; ist == nil {
			return newError(DataCorrupted, "index "+via.Name+" has no store")
		}
	}
	return k.scanRows(root, store.colTypes, 0, func(key []byte, row storedRow) error {
		nulls := 0
		for _, c := range fk.Columns {
			if row[c].kind == ValNull {
				nulls++
			}
		}
		if nulls == len(fk.Columns) || nulls > 0 && !fk.MatchFull {
			return nil
		}
		found := false
		detail := "no referenced row"
		if nulls > 0 {
			detail = "MATCH FULL key is partly NULL"
		} else {
			probe, _, err := buildFkProbe(fk, parent, parentColls, row, fk.Columns)
			if err != nil {
				var ee *EngineError
				if !errors.As(err, &ee) {
					return err
				}
				detail = fmt.Sprintf("the key does not encode: %v", err)
			} else if found, err = k.fkProbeFound(probe, parentStore, ist); err != nil {
				return err
			}
		}
		if found {
			return nil
		}
		return k.add(IntegrityForeignKeyViolation, fk.Name, nil, key, detail)
	})
}

// fkProbeFound is fkProbeHits over the pinned snapshot: a point lookup in the referenced table, or a
// prefix lookup in the referenced unique index.
func (k *integrityChecker) fkProbeFound(probe fkProbe, parentStore, ist *tableStore) (bool, error) {
	switch probe.kind {
	case fkProbePk:
		_, ok, err := parentStore.Get(probe.bytes)
		return ok, err
	case fkProbeAbsent:
		return false, nil
	default:
		found := false
		err := ist.ScanRange(uniqueProbeBound(probe.bytes), func([]byte, storedRow) (bool, error) {
			found = true
			return false, nil
		})
		return found, err
	}
}

// checkExclusion checks an EXCLUDE constraint (§3.4): each participating row in storage-key order is
// probed through the backing index as the write path probes a new row, and reported
// exclusion_violation when the least storage key of a conflicting row other than itself is less than
// its own — each conflicting pair once, at its later row. The backing index's definition skip comes
// first, then index_unreadable when its walk reported a finding.
func (k *integrityChecker) checkExclusion(table *catTable, store *tableStore, root pageRef, exc *exclusionConstraint) error {
	var def *indexDef
	for i := range table.Indexes {
		if table.Indexes[i].Name == exc.Index {
			def = &table.Indexes[i]
			break
		}
	}
	if def == nil {
		return nil
	}
	rindex, reason, err := k.resolveForAgreement(table, *def)
	if err != nil {
		return err
	}
	if reason != "" {
		k.skip(exc.Name, reason)
		return nil
	}
	if !k.indexClean[def.Name] {
		k.skip(exc.Name, IntegritySkipIndexUnreadable)
		return nil
	}
	eng := k.engine()
	chk, err := eng.newExclusionCheck(table, *exc, def, rindex)
	if err != nil {
		// A host operator now missing or stale: the constraint cannot be checked.
		var ee *EngineError
		if errors.As(err, &ee) && ee.State != QueryCanceled {
			k.skip(exc.Name, IntegritySkipMissingHostFunction)
			return nil
		}
		return err
	}
	colls := make([]*compiledCollation, len(table.Columns))
	for i, col := range table.Columns {
		if col.Collation != "" {
			colls[i] = k.snap.resolveCollation(col.Collation)
		}
	}
	return k.scanRows(root, store.colTypes, 0, func(key []byte, row storedRow) error {
		eng.session.resetStatementMemory()
		probe, ok, err := eng.exclusionKeyFor(chk, table.Columns, store.colTypes, colls, row)
		if err != nil {
			// A row whose predicate raises takes no part.
			var ee *EngineError
			if !errors.As(err, &ee) || ee.State == QueryCanceled {
				return err
			}
			return nil
		}
		if !ok {
			return nil // a row that cannot conflict
		}
		own := map[string]struct{}{string(key): {}}
		other, found, err := eng.exclusionConflictKey(nil, chk, probe, own)
		if err != nil {
			return err
		}
		if found && bytes.Compare(other, key) < 0 {
			return k.add(IntegrityExclusionViolation, exc.Name, nil, key, "the row conflicts with a row of lesser storage key")
		}
		return nil
	})
}
