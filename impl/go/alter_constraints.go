package jed

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sort"
)

// alterConstraintState is the statement-local catalog work needed by ALTER TABLE slice 2. The
// owning table is edited directly; CASCADE copies any other child tables here so nothing reaches a
// working snapshot until the complete action list and validation scan succeed.
type alterConstraintState struct {
	added map[string]bool
	other map[string]*catTable
}

// alterColumnSource describes one final table column during an ALTER rewrite. original >= 0 copies
// that old row slot; added captures the ADD action's default before later actions can edit it.
type alterColumnSource struct {
	original    int
	added       *catColumn
	typeChanged bool
}

// Re-admit overloads only when an expression's input types change.
func exprUsesRetypedColumn(e exprNode, columns []catColumn, sources []alterColumnSource) bool {
	for _, i := range checkReferencedColumns(e, columns) {
		if sources[i].typeChanged {
			return true
		}
	}
	return false
}

func dropAlterColumn(t *catTable, d *alterDropColumn, snap *snapshot, original *catTable, oldKey string, sources *[]alterColumnSource, pending *[]*sequenceDef, st *alterConstraintState, ownedViews func([]string) error) error {
	ci := t.ColumnIndex(d.Name)
	if ci < 0 {
		if d.IfExists {
			return nil
		}
		return newError(UndefinedColumn, "column does not exist: "+d.Name)
	}
	if slices.Contains(t.PK, ci) {
		return newError(FeatureNotSupported, "dropping a primary-key column is not supported yet")
	}
	// Which checks and indexes reference the column is read from their parsed expressions, so an
	// unparsed one blocks the drop (spec/design/unparsable-definitions.md §3.2/§3.4).
	if err := tableUnparsedError(t, false); err != nil {
		return err
	}
	droppedSource := (*sources)[ci]
	usesExpr := func(e exprNode) bool { return slices.Contains(checkReferencedColumns(e, t.Columns), ci) }
	indexUses := func(ix indexDef) bool {
		for _, key := range ix.Keys {
			if (key.Expr == nil && key.Col == ci) || (key.Expr != nil && usesExpr(key.Expr.Expr)) {
				return true
			}
		}
		return ix.Predicate != nil && usesExpr(ix.Predicate.Expr)
	}
	// PostgreSQL owns an FK through its local (referencing) columns. Dropping one of those
	// columns removes the whole FK even under RESTRICT. A self-referential FK that uses the
	// column only on its referenced side is still a dependency, like an FK from another table.
	fkUsesLocalColumn := func(fk foreignKey) bool { return slices.Contains(fk.Columns, ci) }
	fkUsesSelfRefColumn := func(fk foreignKey) bool {
		return fk.RefTable == t.Name && slices.Contains(fk.RefColumns, ci)
	}
	selfRefFkDep := false
	for _, fk := range t.ForeignKeys {
		selfRefFkDep = selfRefFkDep || (fkUsesSelfRefColumn(fk) && !fkUsesLocalColumn(fk))
	}
	incomingDep := false
	if source := droppedSource; source.original >= 0 {
		for key, base := range snap.tables {
			if key == oldKey {
				continue
			}
			child := base
			if changed := st.other[key]; changed != nil {
				child = changed
			}
			for _, fk := range child.ForeignKeys {
				if fk.RefTable == original.Name && slices.Contains(fk.RefColumns, source.original) {
					incomingDep = true
				}
			}
		}
	}
	// A partial exclusion whose predicate (but no element) reads the column depends on it NORMALLY,
	// as in PostgreSQL: RESTRICT refuses, CASCADE drops the constraint (gist.md §7.1). An element
	// column is an internal one.
	exclusionPredicateDep := false
	for _, ex := range t.Exclusions {
		if slices.ContainsFunc(ex.Elements, func(el exclusionElement) bool { return el.Column == ci }) {
			continue
		}
		for _, ix := range t.Indexes {
			if ix.Name == ex.Index && ix.Predicate != nil && usesExpr(ix.Predicate.Expr) {
				exclusionPredicateDep = true
			}
		}
	}
	if !d.Cascade && (selfRefFkDep || incomingDep || exclusionPredicateDep) {
		return newError(DependentObjectsStillExist, "cannot drop column "+d.Name+" because other objects depend on it").
			hinted(hintDropCascade)
	}
	if d.Cascade && (*sources)[ci].original >= 0 {
		oldColumn := (*sources)[ci].original
		for key, base := range snap.tables {
			if key == oldKey {
				continue
			}
			child := base
			if changed := st.other[key]; changed != nil {
				child = changed
			}
			fks := make([]foreignKey, 0, len(child.ForeignKeys))
			for _, fk := range child.ForeignKeys {
				if fk.RefTable == original.Name && slices.Contains(fk.RefColumns, oldColumn) {
					continue
				}
				fks = append(fks, fk)
			}
			if len(fks) != len(child.ForeignKeys) {
				next := *child
				next.ForeignKeys = fks
				st.other[key] = &next
			}
		}
	}
	// PostgreSQL treats same-table CHECKs, indexes (including UNIQUE), and EXCLUDE
	// constraints as internally dependent on their columns. They disappear even under
	// RESTRICT; CASCADE is needed only for external dependents such as incoming FKs.
	checks := t.Checks[:0]
	for _, c := range t.Checks {
		if usesExpr(c.Expr) {
			delete(st.added, c.Name)
		} else {
			checks = append(checks, c)
		}
	}
	t.Checks = checks
	indexes := t.Indexes[:0]
	for _, ix := range t.Indexes {
		if indexUses(ix) {
			delete(st.added, ix.Name)
		} else {
			indexes = append(indexes, ix)
		}
	}
	t.Indexes = indexes
	exclusions := t.Exclusions[:0]
	for _, ex := range t.Exclusions {
		// An element column, or a column of a partial exclusion's predicate (whose backing index the
		// predicate check above just removed).
		uses := !slices.ContainsFunc(t.Indexes, func(ix indexDef) bool { return ix.Name == ex.Index })
		for _, el := range ex.Elements {
			uses = uses || el.Column == ci
		}
		if uses {
			delete(st.added, ex.Name)
		} else {
			exclusions = append(exclusions, ex)
		}
	}
	t.Exclusions = exclusions
	// Local-side FKs are internally owned by the dropped column and disappear without CASCADE.
	// CASCADE additionally removes a self-reference that depends only on the referenced side.
	fks := t.ForeignKeys[:0]
	for _, fk := range t.ForeignKeys {
		if fkUsesLocalColumn(fk) || (d.Cascade && fkUsesSelfRefColumn(fk)) {
			delete(st.added, fk.Name)
		} else {
			fks = append(fks, fk)
		}
	}
	t.ForeignKeys = fks
	t.Columns = slices.Delete(t.Columns, ci, ci+1)
	*sources = slices.Delete(*sources, ci, ci+1)
	for i := range t.PK {
		if t.PK[i] > ci {
			t.PK[i]--
		}
	}
	for i := range t.Indexes {
		for j := range t.Indexes[i].Keys {
			if t.Indexes[i].Keys[j].Expr == nil && t.Indexes[i].Keys[j].Col > ci {
				t.Indexes[i].Keys[j].Col--
			}
		}
	}
	for i := range t.ForeignKeys {
		for j := range t.ForeignKeys[i].Columns {
			if t.ForeignKeys[i].Columns[j] > ci {
				t.ForeignKeys[i].Columns[j]--
			}
		}
		if t.ForeignKeys[i].RefTable == t.Name {
			for j := range t.ForeignKeys[i].RefColumns {
				if t.ForeignKeys[i].RefColumns[j] > ci {
					t.ForeignKeys[i].RefColumns[j]--
				}
			}
		}
	}
	for i := range t.Exclusions {
		for j := range t.Exclusions[i].Elements {
			if t.Exclusions[i].Elements[j].Column > ci {
				t.Exclusions[i].Elements[j].Column--
			}
		}
	}
	// An owned sequence is part of the dropped column, so release an existing one now rather than
	// waiting for final ordinal remapping. Later actions must see the name as free, and a later
	// DEFAULT must not be able to advance the removed sequence and resurrect it during flush.
	// The views depending on such a sequence are checked first (ownedViews, views.md §6.2).
	if source := droppedSource; source.original >= 0 {
		var owned []string
		for _, key := range snap.sequencesOwnedBy(original.Name) {
			seq := snap.sequence(key)
			if seq != nil && seq.OwnedBy != nil && int(seq.OwnedBy.Column) == source.original {
				owned = append(owned, key)
			}
		}
		if err := ownedViews(owned); err != nil {
			return err
		}
		for _, key := range owned {
			snap.removeSequence(key)
		}
	}
	kept := (*pending)[:0]
	for _, seq := range *pending {
		if seq.OwnedBy == nil || seq.OwnedBy.Table != t.Name {
			kept = append(kept, seq)
			continue
		}
		if int(seq.OwnedBy.Column) == ci {
			continue
		}
		if int(seq.OwnedBy.Column) > ci {
			seq.OwnedBy.Column--
		}
		kept = append(kept, seq)
	}
	*pending = kept
	return nil
}

func newAlterConstraintState() *alterConstraintState {
	return &alterConstraintState{added: map[string]bool{}, other: map[string]*catTable{}}
}

// schemaConstraintNameTaken is PostgreSQL's ConstraintNameExists for a derived name's collision
// walk (constraints.md §6.7): whether a table of the database domain snap — the main database, the
// session's temp domain, or one attachment, each its own schema — holds a constraint named name.
// skip is the table being created or altered, whose in-progress definition the caller checks
// itself; every other table is read as the statement found it.
func schemaConstraintNameTaken(snap *snapshot, skip string, name string) bool {
	for key, t := range snap.tables {
		if key == skip {
			continue
		}
		if constraintNameTaken(t, name) {
			return true
		}
	}
	return false
}

func constraintNameTaken(t *catTable, name string) bool {
	for _, c := range t.Checks {
		if c.Name == name {
			return true
		}
	}
	for _, i := range t.Indexes {
		if i.isUniqueConstraint() && i.Name == name {
			return true
		}
	}
	for _, f := range t.ForeignKeys {
		if f.Name == name {
			return true
		}
	}
	for _, e := range t.Exclusions {
		if e.Name == name {
			return true
		}
	}
	return false
}

func (db *engine) addAlterConstraint(t *catTable, def *alterConstraintDef, snap *snapshot, relationTaken func(string) bool, st *alterConstraintState) error {
	if def.Check != nil {
		d := def.Check
		if err := rejectCheckStructure(d.Expr, db.hostRegistry()); err != nil {
			return err
		}
		node, ty, err := resolve(singleScope(db, t), d.Expr, nil, &aggCtx{collecting: false}, &paramTypes{})
		if err != nil {
			return err
		}
		if ty.kind != rtBool && ty.kind != rtNull {
			return positionError(typeError("argument of CHECK must be boolean"), exprLocation(d.Expr))
		}
		hostDeps, err := collectCheckHostDeps(node, db.hostRegistry())
		if err != nil {
			return err
		}
		name := d.Name
		if name != "" {
			if constraintNameTaken(t, name) {
				return newError(DuplicateObject, "constraint "+name+" for relation "+t.Name+" already exists")
			}
		} else {
			refs := checkReferencedColumns(d.Expr, t.Columns)
			taken := func(n string) bool {
				return constraintNameTaken(t, n) || schemaConstraintNameTaken(snap, t.Name, n)
			}
			if len(refs) == 1 {
				name = chooseObjectName(t.Name, t.Columns[refs[0]].Name, true, "check", taken)
			} else {
				name = chooseObjectName(t.Name, "", false, "check", taken)
			}
		}
		t.Checks = append(t.Checks, checkConstraint{Name: name, ExprText: d.Text, Expr: d.Expr, HostDeps: hostDeps})
		sort.SliceStable(t.Checks, func(i, j int) bool { return t.Checks[i].Name < t.Checks[j].Name })
		st.added[name] = true
		return nil
	}
	if def.Unique != nil {
		d := def.Unique
		cols := make([]int, 0, len(d.Columns))
		for _, n := range d.Columns {
			ci := t.ColumnIndex(n)
			if ci < 0 {
				return newError(UndefinedColumn, "column "+n+" named in key does not exist")
			}
			if slices.Contains(cols, ci) {
				return newError(DuplicateColumn, "column "+n+" appears twice in unique constraint")
			}
			ty := t.Columns[ci].Type
			if !db.typeIsKeyable(ty) {
				return newError(FeatureNotSupported, "a unique constraint on "+ty.CanonicalName()+" is not supported yet")
			}
			cols = append(cols, ci)
		}
		// generated-columns.md §2.2.
		if anyVirtual(t.Columns, cols) {
			return virtualUseError("unique constraints")
		}
		name := d.Name
		if name != "" {
			if err := checkReservedName("constraint", name); err != nil {
				return err
			}
			if relationTaken(name) {
				return newError(DuplicateTable, "relation already exists: "+name)
			}
			if constraintNameTaken(t, name) {
				return newError(DuplicateObject, "constraint "+name+" for relation "+t.Name+" already exists")
			}
		} else {
			name = chooseObjectName(t.Name, nameAddition(columnNames(t.Columns, cols)), true, "key", func(n string) bool {
				return relationTaken(n) || constraintNameTaken(t, n) || schemaConstraintNameTaken(snap, t.Name, n)
			})
		}
		t.Indexes = append(t.Indexes, indexDef{Name: name, Keys: columnKeys(cols), Unique: true, Constraint: true, Kind: indexBtree})
		sort.SliceStable(t.Indexes, func(i, j int) bool { return t.Indexes[i].Name < t.Indexes[j].Name })
		st.added[name] = true
		return nil
	}
	if def.Foreign != nil {
		d := def.Foreign
		local := make([]int, 0, len(d.Columns))
		for _, n := range d.Columns {
			ci := t.ColumnIndex(n)
			if ci < 0 {
				return newError(UndefinedColumn, "column "+n+" named in key does not exist")
			}
			if slices.Contains(local, ci) {
				return newError(DuplicateColumn, "column "+n+" appears twice in foreign key constraint")
			}
			local = append(local, ci)
		}
		// The parent takes the temp-first resolution walk and must be of the table's own kind (42P16,
		// temp-tables.md §8).
		var parent *catTable
		tempScope := snap == db.tempSnap()
		if d.RefTable == t.Name && fkQualifierInScope(d.RefDB, tempScope) {
			parent = t
		} else {
			p, parentTemp, err := db.lkpFkParent(d.RefDB, d.RefTable)
			if err != nil {
				return err
			}
			if err := checkFkPersistence(tempScope, parentTemp); err != nil {
				return err
			}
			parent = p
		}
		var refs []int
		if d.RefColumns == nil {
			if len(parent.PK) == 0 {
				return newError(UndefinedObject, "there is no primary key for referenced table "+parent.Name)
			}
			refs = append([]int(nil), parent.PK...)
		} else {
			for _, n := range d.RefColumns {
				ci := parent.ColumnIndex(n)
				if ci < 0 {
					return newError(UndefinedColumn, "column "+n+" named in key does not exist")
				}
				if slices.Contains(refs, ci) {
					return newError(DuplicateColumn, "column "+n+" appears twice in foreign key constraint")
				}
				refs = append(refs, ci)
			}
		}
		if len(local) != len(refs) {
			return newError(InvalidForeignKey, "number of referencing and referenced columns for foreign key disagree")
		}
		name := d.Name
		if name != "" {
			if constraintNameTaken(t, name) {
				return newError(DuplicateObject, "constraint "+name+" for relation "+t.Name+" already exists")
			}
		} else {
			name = chooseObjectName(t.Name, nameAddition(columnNames(t.Columns, local)), true, "fkey", func(n string) bool {
				return constraintNameTaken(t, n) || schemaConstraintNameTaken(snap, t.Name, n)
			})
		}
		onDelete, err := newFkAction(d.OnDelete, "DELETE")
		if err != nil {
			return err
		}
		onUpdate, err := newFkAction(d.OnUpdate, "UPDATE")
		if err != nil {
			return err
		}
		refSet := sortedUnique(refs)
		matched := len(parent.PK) > 0 && slices.Equal(sortedUnique(parent.PK), refSet)
		if !matched {
			for _, ix := range parent.Indexes {
				if cs := ix.columnOrdinals(); ix.Unique && cs != nil && slices.Equal(sortedUnique(cs), refSet) {
					matched = true
					break
				}
			}
		}
		if !matched {
			return newError(InvalidForeignKey, "there is no unique constraint matching given keys for referenced table "+parent.Name)
		}
		if err := checkFkGeneratedActions(t, local, onDelete, onUpdate); err != nil {
			return err
		}
		// generated-columns.md §2.2, after the action rule (PostgreSQL's order).
		if anyVirtual(t.Columns, local) {
			return virtualUseError("foreign key constraints")
		}
		for i := range local {
			if !fkTypesComparable(t.Columns[local[i]].Type, parent.Columns[refs[i]].Type) {
				return newError(DatatypeMismatch, fmt.Sprintf("foreign key constraint %s cannot be implemented: key columns %s and %s are of incompatible types: %s and %s", name, t.Columns[local[i]].Name, parent.Columns[refs[i]].Name, t.Columns[local[i]].Type.CanonicalName(), parent.Columns[refs[i]].Type.CanonicalName()))
			}
		}
		t.ForeignKeys = append(t.ForeignKeys, foreignKey{Name: name, Columns: local, RefTable: parent.Name, RefColumns: refs, MatchFull: d.MatchFull, OnDelete: onDelete, OnUpdate: onUpdate})
		sort.SliceStable(t.ForeignKeys, func(i, j int) bool {
			return t.ForeignKeys[i].Name < t.ForeignKeys[j].Name
		})
		st.added[name] = true
		return nil
	}
	d := def.Exclude
	method, cols, elements, err := db.resolveExclusionDefinition(t, d.Using, d.Elements)
	if err != nil {
		return err
	}
	// generated-columns.md §2.2.
	if anyVirtual(t.Columns, cols) || (d.Predicate != nil && readsVirtual(d.Predicate.Expr, t.Columns)) {
		return virtualUseError("unique constraints")
	}
	// The partial form's predicate (gist.md §7.1), validated as a partial index's, against the
	// working table.
	predicate, hostDeps, timezoneDeps, err := db.resolveExclusionPredicate(t, d.Predicate, elements)
	if err != nil {
		return err
	}
	name := d.Name
	if name != "" {
		if err := checkReservedName("constraint", name); err != nil {
			return err
		}
		if relationTaken(name) {
			return newError(DuplicateTable, "relation already exists: "+name)
		}
		if constraintNameTaken(t, name) {
			return newError(DuplicateObject, "constraint "+name+" for relation "+t.Name+" already exists")
		}
	} else {
		name = chooseObjectName(t.Name, nameAddition(columnNames(t.Columns, cols)), true, "excl", func(n string) bool {
			return relationTaken(n) || constraintNameTaken(t, n) || schemaConstraintNameTaken(snap, t.Name, n)
		})
	}
	xdef := indexDef{Name: name, Keys: exclusionKeys(cols, d.Elements), Kind: method, Predicate: predicate, HostDeps: hostDeps, TimezoneDeps: timezoneDeps}
	xdef.OpclassDeps = gistOpclassDeps(t.Columns, &xdef)
	t.Indexes = append(t.Indexes, xdef)
	sort.SliceStable(t.Indexes, func(i, j int) bool { return t.Indexes[i].Name < t.Indexes[j].Name })
	t.Exclusions = append(t.Exclusions, exclusionConstraint{Name: name, Index: name, Elements: elements})
	sort.SliceStable(t.Exclusions, func(i, j int) bool {
		return t.Exclusions[i].Name < t.Exclusions[j].Name
	})
	st.added[name] = true
	return nil
}

func (db *engine) dropAlterConstraint(t *catTable, d *dropConstraintDef, snap *snapshot, sources []alterColumnSource, st *alterConstraintState) error {
	nameKey := d.Name
	for i, c := range t.Checks {
		if c.Name == d.Name {
			t.Checks = slices.Delete(t.Checks, i, i+1)
			delete(st.added, nameKey)
			return nil
		}
	}
	for i, f := range t.ForeignKeys {
		if f.Name == d.Name {
			t.ForeignKeys = slices.Delete(t.ForeignKeys, i, i+1)
			delete(st.added, nameKey)
			return nil
		}
	}
	for i, e := range t.Exclusions {
		if e.Name == d.Name {
			t.Exclusions = slices.Delete(t.Exclusions, i, i+1)
			for j, ix := range t.Indexes {
				if ix.Name == e.Index {
					t.Indexes = slices.Delete(t.Indexes, j, j+1)
					break
				}
			}
			delete(st.added, nameKey)
			return nil
		}
	}
	for i, ix := range t.Indexes {
		if ix.isUniqueConstraint() && ix.Name == d.Name {
			cols := sortedUnique(ix.columnOrdinals())
			var originalCols []int
			for _, col := range cols {
				if col < 0 || col >= len(sources) || sources[col].original < 0 {
					originalCols = nil
					break
				}
				originalCols = append(originalCols, sources[col].original)
			}
			if originalCols != nil {
				originalCols = sortedUnique(originalCols)
			}
			var deps []struct {
				key string
				fk  foreignKey
			}
			for _, fk := range t.ForeignKeys {
				if fk.RefTable == t.Name && slices.Equal(sortedUnique(fk.RefColumns), cols) {
					deps = append(deps, struct {
						key string
						fk  foreignKey
					}{t.Name, fk})
				}
			}
			for key, base := range snap.tables {
				if key == t.Name {
					continue
				}
				ot := base
				if changed := st.other[key]; changed != nil {
					ot = changed
				}
				for _, fk := range ot.ForeignKeys {
					if originalCols != nil && fk.RefTable == t.Name && slices.Equal(sortedUnique(fk.RefColumns), originalCols) {
						deps = append(deps, struct {
							key string
							fk  foreignKey
						}{key, fk})
					}
				}
			}
			if len(deps) > 0 && !d.Cascade {
				var fks [][2]string
				for _, dep := range deps {
					child := t.Name
					if dep.key != t.Name {
						child = snap.tables[dep.key].Name
					}
					fks = append(fks, [2]string{dep.fk.Name, child})
				}
				return newError(DependentObjectsStillExist, "cannot drop constraint "+d.Name+" because other objects depend on it").
					withDetail(db.keyFkDetail(d.Name, fks)).hinted(hintDropCascade)
			}
			if d.Cascade {
				for _, dep := range deps {
					if dep.key == t.Name {
						for j := len(t.ForeignKeys) - 1; j >= 0; j-- {
							if t.ForeignKeys[j].Name == dep.fk.Name {
								t.ForeignKeys = slices.Delete(t.ForeignKeys, j, j+1)
							}
						}
					} else {
						ot := st.other[dep.key]
						if ot == nil {
							base := snap.tables[dep.key]
							cp := *base
							cp.ForeignKeys = append([]foreignKey(nil), base.ForeignKeys...)
							ot = &cp
							st.other[dep.key] = ot
						}
						for j := len(ot.ForeignKeys) - 1; j >= 0; j-- {
							if ot.ForeignKeys[j].Name == dep.fk.Name {
								ot.ForeignKeys = slices.Delete(ot.ForeignKeys, j, j+1)
							}
						}
					}
				}
			}
			t.Indexes = slices.Delete(t.Indexes, i, i+1)
			delete(st.added, nameKey)
			return nil
		}
	}
	if d.IfExists {
		return nil
	}
	return newError(UndefinedObject, "constraint does not exist: "+d.Name)
}

// primaryKeyFkDependents are the foreign keys (constraint name, referencing table) whose referenced
// columns are exactly table t's primary key: its own self-references, and the other tables' (snap,
// referencing the pre-statement table original keyed oldKey).
func primaryKeyFkDependents(t, original *catTable, oldKey string, snap *snapshot) [][2]string {
	pk := sortedUnique(t.PK)
	var out [][2]string
	for _, fk := range t.ForeignKeys {
		if fk.RefTable == t.Name && slices.Equal(sortedUnique(fk.RefColumns), pk) {
			out = append(out, [2]string{fk.Name, t.Name})
		}
	}
	for _, child := range snap.tablesSorted() {
		if child.Name == oldKey {
			continue
		}
		for _, fk := range child.ForeignKeys {
			if fk.RefTable == original.Name && slices.Equal(sortedUnique(fk.RefColumns), pk) {
				out = append(out, [2]string{fk.Name, child.Name})
			}
		}
	}
	return out
}

// validateAlterConstraints scans once, checks every newly-added surviving constraint against the
// final table definition, and returns sorted backing-index entries for publication.
func (db *engine) validateAlterConstraints(original, t *catTable, dbScope *string, snap *snapshot, st *alterConstraintState, sources []alterColumnSource, meter *costMeter, rewritten []entry) (map[string][]indexEntry, error) {
	if len(st.added) == 0 {
		return nil, nil
	}
	mask := make([]bool, len(t.Columns))
	for i := range mask {
		mask[i] = true
	}
	store := db.lkpStoreScoped(dbScope, original.Name)
	// The resolved column types for the NEW table shape `t` (the vehicle a composite index column's
	// key encoder needs, encoding.md §2.15). Resolved from t.Columns — NOT store.colTypes, which still
	// reflects the OLD shape (fewer columns) when this ALTER also adds a column and the rows are the
	// rewritten new-shape rows — against the main catalog (readSnap), where composite types live for
	// both main and temp tables (CREATE TYPE is persistent), matching the sibling rewriteColTypes.
	colTypes := make([]colType, len(t.Columns))
	for i, c := range t.Columns {
		colTypes[i] = resolveColType(c.Type, db.readSnap().types, db.readSnap().enums)
	}
	rows := rewritten
	if rows == nil {
		var pages, slabs int
		var err error
		rows, pages, slabs, err = store.ScanWithUnits(mask)
		if err != nil {
			return nil, err
		}
		meter.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
	}
	// Only the checks this statement validates (an ADD CONSTRAINT, or every check after ALTER COLUMN
	// TYPE) are resolved, so an existing stale check never blocks an unrelated ADD (spec/design/
	// extensibility.md §7.1.2). Each validated check is evaluated against EVERY row with the current
	// host-function implementations below, so its dependency list is re-collected from this end-state
	// resolution rather than verified: that is the rebuild a DROP + ADD performs, and it lets a type
	// change select a different host overload.
	var checks []namedCheck
	for i := range t.Checks {
		c := &t.Checks[i]
		if !st.added[c.Name] {
			continue
		}
		if c.Unparsed {
			return nil, unparsableCheckError(t.Name, c.Name)
		}
		s := singleScope(db, t)
		if !exprUsesRetypedColumn(c.Expr, t.Columns, sources) {
			bindings, err := db.hostRegistry().storedBindings(c.HostDeps, true)
			if err != nil {
				return nil, err
			}
			s.bindings = bindings
		}
		node, _, err := resolve(s, c.Expr, nil, &aggCtx{collecting: false}, &paramTypes{})
		if err != nil {
			return nil, err
		}
		if c.HostDeps, err = collectCheckHostDeps(node, db.hostRegistry()); err != nil {
			return nil, err
		}
		checks = append(checks, namedCheck{name: c.Name, node: node})
	}
	colls := db.columnCollations(t.Columns)
	seen := map[string]map[string]bool{}
	entries := map[string][]indexEntry{}
	// Presence in entries, including an empty slice for an empty table, is the publication-time
	// identity marker for a newly-added backing index. This distinguishes DROP+ADD reuse of an old
	// name from an unchanged old index whose store may be retained.
	for _, ix := range t.Indexes {
		nk := ix.Name
		if st.added[nk] {
			entries[nk] = nil
		}
	}
	checkEnv := &evalEnv{exec: db, rng: db.session.statementRng()}
	for _, e := range rows {
		if err := meter.Step(); err != nil {
			return nil, err
		}
		if rewritten == nil {
			meter.Charge(costs.StorageRowRead)
		}
		row, err := store.resolveInlineColumns(e.Row)
		if err != nil {
			return nil, err
		}
		for _, c := range checks {
			if err := evalChecks([]namedCheck{c}, t.Name, row, checkEnv, meter); err != nil {
				// PostgreSQL's ADD CHECK validation carries no DETAIL (error-fields.md §9.2).
				var ee *EngineError
				if errors.As(err, &ee) {
					ee.withDetail("")
				}
				return nil, err
			}
		}
		for _, ix := range t.Indexes {
			nk := ix.Name
			if !st.added[nk] {
				continue
			}
			ri, err := db.resolveIndex(t, ix)
			if err != nil {
				return nil, err
			}
			if ix.Unique {
				p, ok, err := db.indexPrefix(colTypes, colls, &ri, row)
				if err != nil {
					return nil, err
				}
				if ok {
					if seen[nk] == nil {
						seen[nk] = map[string]bool{}
					}
					if seen[nk][string(p)] {
						return nil, newUniqueViolation(t.Name, ix.Name).
							withDetail(db.indexDetail(t.Name, t.Columns, &ix, &ri, row, detailDuplicated))
					}
					seen[nk][string(p)] = true
				}
			}
			eks, err := db.indexEntries(t.Columns, colTypes, colls, &ri, e.Key, row)
			if err != nil {
				return nil, err
			}
			for _, ek := range eks {
				entries[nk] = append(entries[nk], indexEntry{ek, len(e.Key)})
			}
		}
	}
	// FK validation uses byte-identical parent probes. A self-reference checks the scanned end state;
	// other parents are unchanged by this statement and can use their existing PK/UNIQUE stores.
	for _, fk := range t.ForeignKeys {
		if !st.added[fk.Name] {
			continue
		}
		var parent *catTable
		if fk.RefTable == t.Name {
			parent = t
		} else {
			parent, _ = snap.table(fk.RefTable)
		}
		pc := db.columnCollations(parent.Columns)
		for _, e := range rows {
			row, err := store.resolveInlineColumns(e.Row)
			if err != nil {
				return nil, err
			}
			if fkMatchFullViolated(&fk, row) {
				return nil, newFKViolationMatchFull(t.Name, fk.Name)
			}
			probe, ok, err := buildFkProbe(&fk, parent, pc, row, fk.Columns)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			hit := false
			if parent == t {
				for _, pe := range rows {
					meter.Charge(costs.ConstraintCheck)
					if err := meter.Step(); err != nil {
						return nil, err
					}
					pr, er := store.resolveInlineColumns(pe.Row)
					if er != nil {
						return nil, er
					}
					pp, pok, er := buildFkProbe(&fk, parent, pc, pr, fk.RefColumns)
					if er != nil {
						return nil, er
					}
					if pok && bytes.Equal(probe.bytes, pp.bytes) {
						hit = true
						break
					}
				}
			} else {
				hit, err = db.fkProbeHits(probe, parent.Name, snap == db.tempSnap())
				if err != nil {
					return nil, err
				}
			}
			if !hit {
				return nil, newFKViolationInsert(t.Name, fk.Name).
					withDetail(db.fkChildDetail(t.Name, t.Columns, &fk, row))
			}
		}
	}
	// EXCLUDE validation over the existing rows (gist.md §7, alter.md §5): every unordered pair of
	// PARTICIPATING rows — those a partial constraint's predicate admits (§7.1) — charges one
	// constraint_check; a pair conflicts when both carry a probe key and the keys conflict (equal
	// ordered prefixes for a btree exclusion, §7.2, the conjunction for a GiST one).
	for _, ex := range t.Exclusions {
		if !st.added[ex.Name] {
			continue
		}
		pos := slices.IndexFunc(t.Indexes, func(ix indexDef) bool { return ix.Name == ex.Index })
		if pos < 0 {
			panic("an exclusion constraint has its backing index")
		}
		ri, err := db.resolveIndex(t, t.Indexes[pos])
		if err != nil {
			return nil, err
		}
		chk, err := db.newExclusionCheck(t, ex, &t.Indexes[pos], ri)
		if err != nil {
			return nil, err
		}
		type member struct {
			row storedRow
			key exclusionKey
			has bool
		}
		var members []member
		for _, e := range rows {
			a, err := store.resolveInlineColumns(e.Row)
			if err != nil {
				return nil, err
			}
			ok, err := db.exclusionParticipates(chk, a)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			k, has, err := db.exclusionKeyFor(chk, t.Columns, colTypes, colls, a)
			if err != nil {
				return nil, err
			}
			members = append(members, member{row: a, key: k, has: has})
		}
		for i := range members {
			for j := 0; j < i; j++ {
				meter.Charge(costs.ConstraintCheck)
				if err := meter.Step(); err != nil {
					return nil, err
				}
				a, b := members[i], members[j]
				conflict := false
				if a.has && b.has {
					conflict, err = db.exclusionKeysConflict(t.Columns, chk, a.key, a.row, b.key, b.row)
					if err != nil {
						return nil, err
					}
				}
				if conflict {
					return nil, newExclusionViolation(t.Name, ex.Name).
						withDetail(db.exclusionDetail(t.Name, t.Columns, ex, a.row, b.row, false))
				}
			}
		}
	}
	for k := range entries {
		sortIndexEntries(entries[k])
	}
	return entries, nil
}
