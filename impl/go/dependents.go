package jed

import (
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// The 2BP01 dependent-object Detail (spec/design/error-fields.md §9.11): PostgreSQL's
// reportDependentObjects lists every object a drop would have to remove with it, one
// `{dependent} depends on {referenced}` line each. The walk is depth-first from the dropped object;
// siblings are ordered by their description's bytes (PostgreSQL orders them by OID, §9.7); an object
// reached twice is listed once, at its first place; at most 100 lines are listed.

// depMaxReported is PostgreSQL's MAX_REPORTED_DEPS.
const depMaxReported = 100

// depKind is what further dependents a listed object has: views, columns, and domains have their
// own, every other object (a foreign key, a constraint, a default, an index) lists none.
type depKind int

const (
	depLeaf depKind = iota
	depView
	depColumn
	depDomain
)

// depObject is one object of the walk: its description (PostgreSQL's getObjectDescription) and, for
// a view or a column, what its own dependents are read from.
type depObject struct {
	desc string
	kind depKind
	view string        // depView: the view's name; depDomain: the domain's name
	col  *depColumnRef // depColumn: the column
}

// depColumnRef locates a table column for the walk. table is the table's current definition (an
// ALTER TABLE may be part-way through its actions) and ci the column's ordinal in it; original is the
// pre-statement definition, and origOf maps a current ordinal to the pre-statement one (-1 for a
// column the statement added) — foreign keys, owned sequences, and views record those.
type depColumnRef struct {
	snap     *snapshot
	tableKey string
	table    *catTable
	ci       int
	original *catTable
	origOf   func(int) int
}

// depEdge is a dependent and the description of the object it was reached through.
type depEdge struct {
	dep depObject
	via string
}

// depWalker accumulates the Detail lines of one 2BP01.
type depWalker struct {
	db    *engine
	seen  map[string]bool
	lines []string
	// dropping is the domains a DROP TYPE / DROP DOMAIN statement drops, which a listed domain's
	// walk skips like the dropped one's.
	dropping []string
}

func (db *engine) newDepWalker(roots ...string) *depWalker {
	w := &depWalker{db: db, seen: map[string]bool{}}
	for _, r := range roots {
		w.seen[r] = true
	}
	return w
}

// add lists edges (siblings) in description byte order, each followed at once by its own dependents.
func (w *depWalker) add(edges []depEdge) {
	sort.SliceStable(edges, func(i, j int) bool { return edges[i].dep.desc < edges[j].dep.desc })
	for _, e := range edges {
		if w.seen[e.dep.desc] {
			continue
		}
		w.seen[e.dep.desc] = true
		w.lines = append(w.lines, e.dep.desc+" depends on "+e.via)
		switch e.dep.kind {
		case depView:
			w.add(w.viewDependents(e.dep.view, e.dep.desc))
		case depColumn:
			w.add(w.columnDependents(e.dep.col, e.dep.desc))
		case depDomain:
			w.add(w.typeDependents(e.dep.view, w.dropping))
		}
	}
}

// detail renders the lines: at most depMaxReported, the rest summarized as PostgreSQL does.
func (w *depWalker) detail() string {
	if len(w.lines) <= depMaxReported {
		return strings.Join(w.lines, "\n")
	}
	rest := len(w.lines) - depMaxReported
	noun := "objects"
	if rest == 1 {
		noun = "object"
	}
	return strings.Join(w.lines[:depMaxReported], "\n") + "\nand " + strconv.Itoa(rest) + " other " + noun +
		" (see server log for list)"
}

// withDependentsDetail sets the Detail of a 2BP01 err that carries none, computing it only then.
func withDependentsDetail(err error, detail func() string) error {
	var e *EngineError
	if errors.As(err, &e) && e.State == DependentObjectsStillExist && e.Detail == "" {
		e.Detail = detail()
	}
	return err
}

// --- descriptions ---------------------------------------------------------------------------------

func (db *engine) depViewObject(name string) depObject {
	return depObject{desc: db.viewKindWord(name) + " " + quoteIdentifier(name), kind: depView, view: name}
}

// depRelationWord is how a column's relation is described: a materialized view's table half is the
// materialized view.
func (db *engine) depRelationWord(t *catTable) string {
	if !db.isTempTable(t.Name) && db.readSnap().matview(t.Name) != nil {
		return "materialized view"
	}
	return "table"
}

func (db *engine) depColumnDesc(t *catTable, ci int) string {
	return "column " + t.Columns[ci].Name + " of " + db.depRelationWord(t) + " " + quoteIdentifier(t.Name)
}

func depConstraintDesc(name, table string) string {
	return "constraint " + name + " on table " + quoteIdentifier(table)
}

func depDefaultDesc(column, relKind, relation string) string {
	return "default value for column " + column + " of " + relKind + " " + quoteIdentifier(relation)
}

func identityOrdinal(i int) int { return i }

// depColumnObject is a table column as a listed object (its own dependents follow it).
func (db *engine) depColumnObject(ref *depColumnRef) depObject {
	return depObject{desc: db.depColumnDesc(ref.table, ref.ci), kind: depColumn, col: ref}
}

// --- who depends on what (error-fields.md §9.11) ----------------------------------------------------

// viewDependents are the views and materialized views reading the view name.
func (w *depWalker) viewDependents(name, via string) []depEdge {
	var out []depEdge
	for _, v := range w.db.sessionViews() {
		for _, d := range v.Deps {
			if d.Kind == viewDepView && d.Name == name {
				out = append(out, depEdge{w.db.depViewObject(v.Name), via})
				break
			}
		}
	}
	return out
}

// viewsReading are the views whose dependency list names the object (kind, name) — for a table, only
// those reading column when column is not "".
func (w *depWalker) viewsReading(kind viewDepKind, name, column, via string) []depEdge {
	var out []depEdge
	for _, v := range w.db.sessionViews() {
		for _, d := range v.Deps {
			if d.Kind == kind && d.Name == name && (column == "" || slices.Contains(d.Columns, column)) {
				out = append(out, depEdge{w.db.depViewObject(v.Name), via})
				break
			}
		}
	}
	return out
}

// ownedSequenceViews are the views reading a sequence owned by the table tableName (by its column at
// pre-statement ordinal column, or any column when column < 0), each listed against the sequence.
func (w *depWalker) ownedSequenceViews(snap *snapshot, tableName string, column int) []depEdge {
	var out []depEdge
	for _, key := range snap.sequencesOwnedBy(tableName) {
		seq := snap.sequence(key)
		if seq == nil || seq.OwnedBy == nil || (column >= 0 && int(seq.OwnedBy.Column) != column) {
			continue
		}
		out = append(out, w.viewsReading(viewDepSequence, seq.Name, "", "sequence "+quoteIdentifier(seq.Name))...)
	}
	return out
}

// columnDependents are a table column's dependents: generated columns reading it, views reading it,
// foreign keys referencing it (a self-reference that does not also use it locally included), an
// EXCLUDE constraint whose predicate (not element) reads it, and the views reading a sequence it owns.
func (w *depWalker) columnDependents(c *depColumnRef, via string) []depEdge {
	t := c.table
	orig := c.origOf(c.ci)
	var out []depEdge
	for j := range t.Columns {
		g := t.Columns[j].Generated
		if j == c.ci || g == nil || g.Unparsed || !slices.Contains(checkReferencedColumns(g.Expr, t.Columns), c.ci) {
			continue
		}
		ref := *c
		ref.ci = j
		out = append(out, depEdge{w.db.depColumnObject(&ref), via})
	}
	if orig >= 0 {
		out = append(out, w.viewsReading(viewDepTable, c.original.Name, c.original.Columns[orig].Name, via)...)
		for _, other := range c.snap.tablesSorted() {
			if other.Name == c.tableKey {
				continue
			}
			for _, fk := range other.ForeignKeys {
				if fk.RefTable == c.original.Name && slices.Contains(fk.RefColumns, orig) {
					out = append(out, depEdge{depObject{desc: depConstraintDesc(fk.Name, other.Name)}, via})
				}
			}
		}
	}
	for _, fk := range t.ForeignKeys {
		if fk.RefTable == t.Name && slices.Contains(fk.RefColumns, c.ci) && !slices.Contains(fk.Columns, c.ci) {
			out = append(out, depEdge{depObject{desc: depConstraintDesc(fk.Name, t.Name)}, via})
		}
	}
	for _, ex := range t.Exclusions {
		if slices.ContainsFunc(ex.Elements, func(el exclusionElement) bool { return el.Column == c.ci }) {
			continue
		}
		for _, ix := range t.Indexes {
			if ix.Name == ex.Index && ix.Predicate != nil && !ix.Predicate.Unparsed &&
				slices.Contains(checkReferencedColumns(ix.Predicate.Expr, t.Columns), c.ci) {
				out = append(out, depEdge{depObject{desc: depConstraintDesc(ex.Name, t.Name)}, via})
			}
		}
	}
	if orig >= 0 {
		out = append(out, w.ownedSequenceViews(c.snap, c.original.Name, orig)...)
	}
	return out
}

// tableDependents are a table's dependents: the views reading it, the foreign keys of other tables
// referencing it (a table in dropping excluded), and the views reading a sequence it owns.
func (w *depWalker) tableDependents(snap *snapshot, t *catTable, dropping map[string]bool) []depEdge {
	via := "table " + quoteIdentifier(t.Name)
	out := w.viewsReading(viewDepTable, t.Name, "", via)
	for _, other := range snap.tablesSorted() {
		if other.Name == t.Name || dropping[other.Name] {
			continue
		}
		for _, fk := range other.ForeignKeys {
			if fk.RefTable == t.Name {
				out = append(out, depEdge{depObject{desc: depConstraintDesc(fk.Name, other.Name)}, via})
			}
		}
	}
	return append(out, w.ownedSequenceViews(snap, t.Name, -1)...)
}

// typeDependents are a user-defined type's (composite, enum, or domain) dependents: the table columns
// of it (or an array of it), composite fields of it, domains over it, the stored expressions naming
// it — except a listed column's own default and generation expression and the CHECKs and indexes
// reading a listed column, which go with the column — and the views reading it. dropping are domains
// the statement drops too.
func (w *depWalker) typeDependents(name string, dropping []string) []depEdge {
	via := "type " + quoteIdentifier(name)
	ofType := func(ty dataType, du *domainUse) bool {
		if du != nil {
			return du.Name == name
		}
		return ty.userTypeName() == name
	}
	names := func(text string, expr *exprNode, unparsed bool) bool {
		if unparsed {
			return textNamesIdentifier(text, name)
		}
		return exprNamesType(expr, name)
	}
	var out []depEdge
	for _, snap := range []*snapshot{w.db.readSnap(), w.db.tempSnap()} {
		if snap == nil {
			continue
		}
		for _, t := range snap.tablesSorted() {
			listed := make([]bool, len(t.Columns))
			// A materialized view's own columns are never listed as columns of the type: it is
			// reached through the table column it reads, or as a view naming the type.
			matview := w.db.depRelationWord(t) != "table"
			for ci, c := range t.Columns {
				if !matview && ofType(c.Type, c.Domain) {
					listed[ci] = true
					out = append(out, depEdge{w.db.depColumnObject(&depColumnRef{
						snap: snap, tableKey: t.Name, table: t, ci: ci, original: t, origOf: identityOrdinal,
					}), via})
				}
			}
			readsListed := func(e exprNode) bool {
				return slices.ContainsFunc(checkReferencedColumns(e, t.Columns), func(ci int) bool { return listed[ci] })
			}
			for ci, c := range t.Columns {
				if listed[ci] {
					continue
				}
				if de := c.DefaultExpr; de != nil && names(de.ExprText, &de.Expr, de.Unparsed) {
					out = append(out, depEdge{depObject{desc: depDefaultDesc(c.Name, w.db.depRelationWord(t), t.Name)}, via})
				}
				if de := c.Generated; de != nil && names(de.ExprText, &de.Expr, de.Unparsed) {
					out = append(out, depEdge{w.db.depColumnObject(&depColumnRef{
						snap: snap, tableKey: t.Name, table: t, ci: ci, original: t, origOf: identityOrdinal,
					}), via})
				}
			}
			for i := range t.Checks {
				ck := &t.Checks[i]
				if !names(ck.ExprText, &ck.Expr, ck.Unparsed) || (!ck.Unparsed && readsListed(ck.Expr)) {
					continue
				}
				out = append(out, depEdge{depObject{desc: depConstraintDesc(ck.Name, t.Name)}, via})
			}
			for _, ix := range t.Indexes {
				hit, reads := false, false
				for _, k := range ix.Keys {
					if k.Expr == nil {
						reads = reads || (k.Col >= 0 && k.Col < len(listed) && listed[k.Col])
						continue
					}
					hit = hit || names(k.Expr.ExprText, &k.Expr.Expr, k.Expr.Unparsed)
					reads = reads || (!k.Expr.Unparsed && readsListed(k.Expr.Expr))
				}
				if p := ix.Predicate; p != nil {
					hit = hit || names(p.ExprText, &p.Expr, p.Unparsed)
					reads = reads || (!p.Unparsed && readsListed(p.Expr))
				}
				if hit && !reads {
					out = append(out, depEdge{depObject{desc: "index " + quoteIdentifier(ix.Name)}, via})
				}
			}
		}
	}
	for _, ct := range w.db.readSnap().compositeTypesSorted() {
		for _, f := range ct.Fields {
			if ofType(f.Type, f.Domain) {
				out = append(out, depEdge{depObject{desc: "column " + f.Name + " of composite type " + quoteIdentifier(ct.Name)}, via})
			}
		}
	}
	for _, d := range w.db.readSnap().domainsSorted() {
		if d.Name == name || slices.Contains(dropping, d.Name) {
			continue
		}
		over := (d.BaseDomain != nil && d.BaseDomain.Name == name) || (d.BaseDomain == nil && d.Type.userTypeName() == name)
		if over || (d.Default != nil && names(d.Default.ExprText, &d.Default.Expr, d.Default.Unparsed)) {
			out = append(out, depEdge{depObject{desc: "type " + quoteIdentifier(d.Name), kind: depDomain, view: d.Name}, via})
		}
		for i := range d.Checks {
			ck := &d.Checks[i]
			if names(ck.ExprText, &ck.Expr, ck.Unparsed) {
				out = append(out, depEdge{depObject{desc: "constraint " + ck.Name}, via})
			}
		}
	}
	return append(out, w.viewsReading(viewDepType, name, "", via)...)
}

// sequenceDependents are a sequence's dependents: the column defaults naming it (an owning serial
// or identity column's default too, unless withOwner is false — an action that drops the sequence
// from its own column) and the views reading it.
func (w *depWalker) sequenceDependents(seq *sequenceDef, withOwner bool) []depEdge {
	via := "sequence " + quoteIdentifier(seq.Name)
	var out []depEdge
	ownerDesc := ""
	if seq.OwnedBy != nil {
		if t, ok := w.db.lkpTable(seq.OwnedBy.Table); ok && int(seq.OwnedBy.Column) < len(t.Columns) {
			ownerDesc = depDefaultDesc(t.Columns[seq.OwnedBy.Column].Name, w.db.depRelationWord(t), t.Name)
			if withOwner {
				out = append(out, depEdge{depObject{desc: ownerDesc}, via})
			}
		}
	}
	for _, snap := range []*snapshot{w.db.readSnap(), w.db.tempSnap()} {
		if snap == nil {
			continue
		}
		for _, t := range snap.tablesSorted() {
			for _, c := range t.Columns {
				if c.DefaultExpr != nil && exprTextNamesSequence(c.DefaultExpr.ExprText, seq.Name) {
					desc := depDefaultDesc(c.Name, w.db.depRelationWord(t), t.Name)
					if withOwner || desc != ownerDesc {
						out = append(out, depEdge{depObject{desc: desc}, via})
					}
				}
			}
		}
	}
	for _, v := range w.db.sessionViews() {
		for i, d := range v.Defaults {
			if d != nil && exprTextNamesSequence(d.ExprText, seq.Name) {
				out = append(out, depEdge{depObject{desc: depDefaultDesc(v.Columns[i], "view", v.Name)}, via})
			}
		}
	}
	return append(out, w.viewsReading(viewDepSequence, seq.Name, "", via)...)
}

// --- the Details of each drop ------------------------------------------------------------------------

// dropTablesDetail is the Detail of a DROP TABLE of the tables keyed targets (in statement order),
// walked in reverse statement order as PostgreSQL reports its deletion list backwards.
func (db *engine) dropTablesDetail(targets []string) string {
	dropping := map[string]bool{}
	var roots []string
	for _, key := range targets {
		dropping[key] = true
		roots = append(roots, "table "+quoteIdentifier(key))
	}
	w := db.newDepWalker(roots...)
	for i := len(targets) - 1; i >= 0; i-- {
		key := targets[i]
		snap := db.readSnap()
		if db.isTempTable(key) {
			snap = db.tempSnap()
		}
		t, ok := snap.table(key)
		if !ok {
			continue
		}
		w.add(w.tableDependents(snap, t, dropping))
	}
	return w.detail()
}

// dropViewsDetail is the Detail of a DROP VIEW / DROP MATERIALIZED VIEW of targets, walked in
// reverse statement order.
func (db *engine) dropViewsDetail(targets []string) string {
	var roots []string
	for _, v := range targets {
		roots = append(roots, db.depViewObject(v).desc)
	}
	w := db.newDepWalker(roots...)
	for i := len(targets) - 1; i >= 0; i-- {
		w.add(w.viewDependents(targets[i], db.depViewObject(targets[i]).desc))
	}
	return w.detail()
}

// dropColumnDetail is the Detail of dropping column ci of table (ALTER TABLE … DROP COLUMN).
func (db *engine) dropColumnDetail(ref *depColumnRef) string {
	desc := db.depColumnDesc(ref.table, ref.ci)
	w := db.newDepWalker(desc)
	w.add(w.columnDependents(ref, desc))
	return w.detail()
}

// dropTypeDetail is the Detail of a DROP TYPE / DROP DOMAIN of name (dropping: every domain the
// statement drops).
func (db *engine) dropTypeDetail(name string, dropping []string) string {
	w := db.newDepWalker("type " + quoteIdentifier(name))
	w.dropping = dropping
	w.add(w.typeDependents(name, dropping))
	return w.detail()
}

// dropSequenceDetail is the Detail of a DROP SEQUENCE of seq (withOwner), or of an ALTER TABLE
// action that drops the sequence from its own column (DROP IDENTITY).
func (db *engine) dropSequenceDetail(seq *sequenceDef, withOwner bool) string {
	w := db.newDepWalker("sequence " + quoteIdentifier(seq.Name))
	w.add(w.sequenceDependents(seq, withOwner))
	return w.detail()
}

// keyFkDetail is the Detail of dropping a primary key, unique constraint, or unique index named
// index: the foreign keys (constraint name, referencing table) whose referenced columns it backs.
func (db *engine) keyFkDetail(index string, fks [][2]string) string {
	via := "index " + quoteIdentifier(index)
	w := db.newDepWalker(via)
	var edges []depEdge
	for _, fk := range fks {
		edges = append(edges, depEdge{depObject{desc: depConstraintDesc(fk[0], fk[1])}, via})
	}
	w.add(edges)
	return w.detail()
}
