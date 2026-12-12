package jed

// Materialized views (spec/design/materialized-views.md): CREATE MATERIALIZED VIEW, REFRESH
// MATERIALIZED VIEW, and the 55000 gate on reading an unpopulated one. A materialized view is a view
// entry flagged Materialized (its definition and dependencies, views.md) plus a same-named table (its
// rows): reading it reads the table, and a fill empties the table and runs `INSERT INTO main.mv
// <body>`, so its rows, cost, and errors are that INSERT's. DROP and ALTER … RENAME are the view
// statements' (views.go), which carry both halves. Mirrors impl/rust matviews.rs and impl/ts
// matviews.ts.

import (
	"fmt"
	"sort"
)

// matviewNotSupported is the 0A000 of a materialized-view narrowing.
func matviewNotSupported(msg string) error {
	return newError(FeatureNotSupported, msg)
}

// notAMatview is the 42809 `"x" is not a materialized view`, hinted with the statement for the
// relation's kind (materialized-views.md §6). hint is "" where PostgreSQL gives none.
func notAMatview(name, hint string) error {
	err := newError(WrongObjectType, fmt.Sprintf("\"%s\" is not a materialized view", name))
	if hint != "" {
		return err.hinted(hint)
	}
	return err
}

// matview returns the materialized view name of the main database, or nil (materialized-views.md §5).
// A bare name that is a session temp table names that table, never a materialized view.
func (db *engine) matview(name string) *viewDef {
	if db.isTempTable(name) {
		return nil
	}
	return db.readSnap().matview(name)
}

// viewKindWord is the word a dependent view's kind takes in a message (view / materialized view).
func (db *engine) viewKindWord(name string) string {
	if db.matview(name) != nil {
		return "materialized view"
	}
	return "view"
}

// rejectMatviewWrite refuses a write to a materialized view's table half with 42809 (§6), except the
// fill's own INSERT.
func (db *engine) rejectMatviewWrite(name string) error {
	if !db.matviewFill && db.readSnap().matview(name) != nil {
		return newError(WrongObjectType, fmt.Sprintf("cannot change materialized view \"%s\"", name))
	}
	// A write to a table with a column of an unavailable host type is XX002 (host-types.md §9).
	if t, ok := db.readSnap().table(name); ok {
		return db.readSnap().unavailableHostColumn(t)
	}
	return nil
}

// preparedMatview is what a CREATE MATERIALIZED VIEW has planned before anything is created (§2 steps
// 1–4).
type preparedMatview struct {
	nb newViewBody
}

// matviewPrepare runs the checks of a CREATE MATERIALIZED VIEW before anything is created (§2 steps
// 2–4), shared with EXPLAIN CREATE MATERIALIZED VIEW (§7): the qualifier, the jed_ reservation, the
// body planned in the isolated view scope with PostgreSQL's 0A000 checks, and the name. nil when IF
// NOT EXISTS skips a taken name.
func (db *engine) matviewPrepare(cv *createView) (*preparedMatview, error) {
	if cv.DB != nil {
		switch q := *cv.DB; q {
		case "main":
		case "temp":
			return nil, matviewNotSupported("materialized views cannot be temporary")
		default:
			if db.attachReadSnap(q) == nil {
				return nil, newError(UndefinedTable, `database "`+q+`" is not attached`)
			}
			return nil, matviewNotSupported("materialized views in an attached database are not supported")
		}
	}
	if err := checkReservedName("materialized view", cv.Name); err != nil {
		return nil, err
	}
	nb, err := db.planNewViewBody(cv)
	if err != nil {
		return nil, err
	}
	if w := nb.body.With; w != nil && withIsDataModifying(w) {
		return nil, matviewNotSupported("materialized views must not use data-modifying statements in WITH")
	}
	if nb.trace.readsTemp {
		return nil, matviewNotSupported("materialized views must not use temporary tables or views")
	}
	if db.relationExists(cv.Name) {
		if cv.IfNotExists {
			return nil, nil
		}
		return nil, newError(DuplicateTable, fmt.Sprintf("relation \"%s\" already exists", cv.Name))
	}
	return &preparedMatview{nb: nb}, nil
}

// executeCreateMatView runs CREATE MATERIALIZED VIEW (materialized-views.md §2).
func (db *engine) executeCreateMatView(cv *createView) (outcome, error) {
	prep, err := db.matviewPrepare(cv)
	if err != nil {
		return outcome{}, err
	}
	if prep == nil {
		return outcome{Kind: outcomeStatement}, nil
	}
	nb := prep.nb
	// 5. The columns, CREATE TABLE … AS's (create-table-as.md §2/§3), then at least one.
	ct := &createTable{
		Name:    cv.Name,
		AsQuery: &createTableAs{ColumnNames: cv.Columns, Query: *nb.body, WithData: cv.WithData},
	}
	columns, err := db.ctasColumns(ct, &nb.plan, false)
	if err != nil {
		return outcome{}, err
	}
	// The materialized table is constraint-free (materialized-views.md §5).
	for i := range columns {
		columns[i].Domain = nil
	}
	if len(columns) == 0 {
		return outcome{}, matviewNotSupported("a materialized view must have at least one column")
	}
	// 6. Freeze every `*`.
	bodyNames := append([]string(nil), nb.plan.columnNames()...)
	bodyTypes := append([]resolvedType(nil), nb.plan.columnTypes()...)
	definition, body, depth, trace, err := db.freezeNewViewBody(cv, nb.tokens, nb.body, nb.depth, nb.trace, bodyNames, bodyTypes)
	if err != nil {
		return outcome{}, err
	}
	deps := db.traceDependencies(trace, bodyTypes)
	// 7. The table half, then the view half.
	names := make([]string, len(columns))
	for i, c := range columns {
		names[i] = c.Name
	}
	ct.AsQuery = nil
	if _, err := db.createTableWithColumns(ct, columns); err != nil {
		return outcome{}, err
	}
	def := &viewDef{
		Name: cv.Name, Columns: names, Definition: definition, Deps: deps, Body: body, Depth: depth,
		Defaults: make([]*defaultExprDef, len(names)), Materialized: true, Populated: cv.WithData,
	}
	db.putViewScoped(def, false)
	if !cv.WithData {
		return outcome{Kind: outcomeStatement}, nil
	}
	// 8. The fill.
	return db.fillMatview(cv.Name)
}

// fillMatview fills the materialized view name (materialized-views.md §3.1): the 55000 of an
// unpopulated view its body reads, then empty the table half, mark the view populated, and run
// `INSERT INTO main.name <body>`. The outcome is that INSERT's.
func (db *engine) fillMatview(name string) (outcome, error) {
	view := db.readSnap().matview(name)
	if view.Unparsed {
		return outcome{}, unparsableViewError(name)
	}
	if err := db.checkQueryMatviewsPopulated(view.Body); err != nil {
		return outcome{}, err
	}
	w := db.working()
	w.emptyMatviewTable(name)
	populated := *view
	populated.Populated = true
	w.putView(&populated)
	main := "main"
	source := *view.Body
	ins := &insert{Table: name, DB: &main, Query: &source}
	saved := db.matviewFill
	db.matviewFill = true
	out, err := db.executeInsertCached(ins, nil, cteCtx{}, nil, false)
	db.matviewFill = saved
	return out, err
}

// executeRefreshMatView runs REFRESH MATERIALIZED VIEW (materialized-views.md §3.2).
func (db *engine) executeRefreshMatView(rm *refreshMatView) (outcome, error) {
	name, err := db.resolveMatviewTarget(rm.DB, rm.Name)
	if err != nil {
		return outcome{}, err
	}
	view := db.readSnap().matview(name)
	if view.Unparsed {
		return outcome{}, unparsableViewError(name)
	}
	if rm.Concurrently {
		if !view.Populated {
			return outcome{}, matviewNotSupported("CONCURRENTLY cannot be used when the materialized view is not populated")
		}
		if !rm.WithData {
			return outcome{}, newError(SyntaxError, "CONCURRENTLY and WITH NO DATA options cannot be used together")
		}
		table, _ := db.readSnap().table(name)
		qualifying := false
		for _, ix := range table.Indexes {
			if !ix.Unique || ix.Kind != indexBtree || ix.Predicate != nil {
				continue
			}
			columns := true
			for _, k := range ix.Keys {
				if k.Expr != nil {
					columns = false
				}
			}
			if columns {
				qualifying = true
			}
		}
		if !qualifying {
			return outcome{}, newError(ObjectNotInPrerequisiteState, fmt.Sprintf(
				"cannot refresh materialized view \"%s\" concurrently", name)).hinted(hintMatviewConcurrentIndex)
		}
	}
	if !rm.WithData {
		w := db.working()
		w.emptyMatviewTable(name)
		unpopulated := *view
		unpopulated.Populated = false
		w.putView(&unpopulated)
		return outcome{Kind: outcomeStatement}, nil
	}
	out, err := db.fillMatview(name)
	if err != nil {
		return outcome{}, err
	}
	return outcome{Kind: outcomeStatement, Cost: out.Cost}, nil
}

// resolveMatviewTarget resolves a REFRESH target (§3.2 step 2): the materialized view's name, 42P01
// for no relation, 0A000 for a table, and 42809 for any other kind.
func (db *engine) resolveMatviewTarget(q *string, name string) (string, error) {
	missing := func() error {
		return newError(UndefinedTable, fmt.Sprintf("relation \"%s\" does not exist", name))
	}
	wrong := func() error {
		return newError(WrongObjectType, fmt.Sprintf("\"%s\" is not a table or materialized view", name))
	}
	tableNotMatview := func() error {
		return matviewNotSupported(fmt.Sprintf("\"%s\" is not a materialized view", name))
	}
	var snap *snapshot
	switch {
	case q == nil:
		if db.isTempTable(name) {
			return "", tableNotMatview()
		}
		if _, _, tempIndex := db.tempSnap().findIndex(name); db.isTempView(name) || tempIndex || db.isTempSequence(name) {
			return "", wrong()
		}
		snap = db.readSnap()
	case *q == "main":
		snap = db.readSnap()
	case *q == "temp":
		snap = db.tempSnap()
	default:
		attached := db.attachReadSnap(*q)
		if attached == nil {
			return "", newError(UndefinedTable, `database "`+*q+`" is not attached`)
		}
		if _, ok := attached.table(name); !ok && attached.view(name) == nil {
			return "", missing()
		}
		return "", matviewNotSupported("materialized views in an attached database are not supported")
	}
	if isCatalogRelName(name) {
		return "", wrong()
	}
	if snap.matview(name) != nil {
		return name, nil
	}
	if _, ok := snap.table(name); ok {
		return "", tableNotMatview()
	}
	if _, _, isIndex := snap.findIndex(name); snap.view(name) != nil || isIndex || snap.sequence(name) != nil {
		return "", wrong()
	}
	return "", missing()
}

// dropHintFor is the hint a DROP MATERIALIZED VIEW of another relation kind carries: the statement
// for that kind (materialized-views.md §6).
func (db *engine) dropHintFor(name string) string {
	if db.isView(name) {
		return hintDropViewInstead
	}
	if _, _, ok := db.findIndex(name); ok || db.isTempIndex(name) {
		return hintDropIndexInstead
	}
	if db.sequence(name) != nil {
		return hintDropSequenceInstead
	}
	return hintDropTableInstead
}

// renameMatviewTable renames a materialized view's table half with its view half
// (materialized-views.md §9): the table or its column, as ALTER TABLE … RENAME renames a table's
// (indexes keep their names; statistics follow). The view half is renamed by the caller.
func (db *engine) renameMatviewTable(view *viewDef, change viewAlterChange) error {
	main := "main"
	at := &alterTable{Name: view.Name, DB: &main}
	switch change.kind {
	case viewAlterRenameRelation:
		at.RenameTable = change.newName
	case viewAlterRenameColumn:
		at.RenameColumn = &renamePair{Old: view.Columns[change.ordinal], New: change.newName}
	default:
		panic("a materialized view only renames")
	}
	saved := db.matviewFill
	db.matviewFill = true
	_, err := db.executeAlterTable(at)
	db.matviewFill = saved
	return err
}

// --- The 55000 gate (materialized-views.md §4) ------------------------------------------------------

// checkMatviewsPopulated refuses a statement that reads an unpopulated materialized view (§4): 55000,
// naming the first such view in name byte order. Plain EXPLAIN and CREATE [MATERIALIZED] VIEW are not
// checked here (a materialized view's fill checks its own body). A no-op when the database holds no
// unpopulated materialized view.
func (db *engine) checkMatviewsPopulated(stmt statement) error {
	if !db.readSnap().hasUnpopulatedMatview() {
		return nil
	}
	inner := stmt
	if stmt.Explain != nil {
		if !stmt.Explain.Analyze {
			return nil
		}
		inner = *stmt.Explain.Inner
	}
	if inner.CreateView != nil {
		return nil
	}
	var req privReq
	collectStmtPrivs(inner, &req)
	return db.checkRelationsPopulated(req.relations)
}

// checkQueryMatviewsPopulated is the 55000 check over a stored query (a materialized view's body at a
// fill).
func (db *engine) checkQueryMatviewsPopulated(body *queryExpr) error {
	if !db.readSnap().hasUnpopulatedMatview() {
		return nil
	}
	var req privReq
	collectQueryPrivs(body, &req, map[string]bool{})
	return db.checkRelationsPopulated(req.relations)
}

// checkRelationsPopulated names the first unpopulated materialized view, in name byte order, among
// the relation references and those of the bodies of the views they read, transitively (§4).
func (db *engine) checkRelationsPopulated(relations []relationRef) error {
	hits := map[string]bool{}
	note := func(ref relationRef) {
		if ref.db != nil && *ref.db != "main" {
			return
		}
		if v := db.matview(ref.name); v != nil && !v.Populated {
			hits[v.Name] = true
		}
	}
	for _, ref := range relations {
		note(ref)
	}
	db.walkReadViews(append([]relationRef(nil), relations...), func(_ *viewDef, body *privReq) bool {
		for _, ref := range body.relations {
			note(ref)
		}
		return false
	})
	if len(hits) == 0 {
		return nil
	}
	names := make([]string, 0, len(hits))
	for name := range hits {
		names = append(names, name)
	}
	sort.Strings(names)
	return newError(ObjectNotInPrerequisiteState, fmt.Sprintf(
		"materialized view \"%s\" has not been populated", names[0])).hinted(hintMatviewNotPopulated)
}
