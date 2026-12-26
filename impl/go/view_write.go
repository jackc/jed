package jed

// Writing through an automatically updatable view (spec/design/views.md §15). Mirrors impl/rust
// executor/view_write.rs and impl/ts view_write.ts (whose Engine methods live in executor.ts).
//
// A write through view `v` is the equivalent statement on the table at the bottom of v's view
// chain. prepareViewWrite validates the target (§15.3) and builds one writeLayer per level: the
// columns visible at that level and what each one is — a reference to a column of the level below,
// or a read-only select item. The DML executors then run against the base table with a scope whose
// target relation carries the top layer, so a name binds to the view's column (a layered
// resolution). An updatable column resolves to the base column itself; a read-only one to its
// select item, resolved in the view body's isolated scope at the depth of the reference
// (resolveLayerRef). The views' WHERE clauses resolve the same way and are AND-ed ahead of the
// statement's own (resolveWriteFilter); the checked views' WHERE clauses become the statement's
// check-option checks (resolveViewChecks, §15.6).

import (
	"fmt"
	"slices"
)

// writeKind is the statement kind a write through a view performs.
type writeKind int

const (
	writeInsert writeKind = iota
	writeUpdate
	writeDelete
)

func (k writeKind) verb() string {
	switch k {
	case writeInsert:
		return "insert into"
	case writeUpdate:
		return "update"
	}
	return "delete from"
}

// layerCol is what one visible column of a writeLayer is: a reference to column ref of the level
// below (the table's column when the layer is the table), or, when expr is non-nil, a read-only
// select item written against the level below under belowLabel.
type layerCol struct {
	ref  int
	expr *exprNode
}

// writeLayer is one level of a write through a view chain (views.md §15.2). The bottom layer is the
// table: its columns are the table's (renamed by the referencing body's column alias list), each a
// reference to itself. A view layer's columns are the view's output columns.
type writeLayer struct {
	// view is the view this layer is; "" for the table.
	view string
	// columns are the visible columns: names as visible at this level, with types and collations.
	columns []catColumn
	cols    []layerCol
	// below is the level the view's select items and WHERE are written against; nil for the table.
	below *writeLayer
	// belowLabel is the label of the view body's FROM item (its alias, else the relation's name).
	belowLabel string
	// filter is the view's WHERE, written against below.
	filter *exprNode
	// check is the view's own check option (views.md §15.6); checkOptionNone for the table.
	check checkOption
}

// follow returns where layer column col leads: a base table column (owner nil), or the read-only
// select item that defines it with the layer that owns it.
func (l *writeLayer) follow(col int) (base int, owner *writeLayer, expr *exprNode) {
	c := l.cols[col]
	if c.expr != nil {
		return -1, l, c.expr
	}
	if l.below == nil {
		return c.ref, nil, nil
	}
	return l.below.follow(c.ref)
}

// viewsBottomUp returns the view layers from the one nearest the table up to this one.
func (l *writeLayer) viewsBottomUp() []*writeLayer {
	var out []*writeLayer
	for layer := l; layer != nil; layer = layer.below {
		if layer.view != "" {
			out = append([]*writeLayer{layer}, out...)
		}
	}
	return out
}

// viewWrite is a validated write through a view: the target view, the base table, the top layer,
// and the base column each statement target maps to (in the statement's target order). conflictSet
// holds the same for an INSERT … ON CONFLICT DO UPDATE's SET targets (views.md §15.7).
type viewWrite struct {
	view        string
	table       string
	top         *writeLayer
	targets     []string
	conflictSet []string
	// defaultOverrides are the base columns (by ordinal) whose default an INSERT through the view
	// replaces with a view column default, nearest the target first (views.md §16.1). Empty for UPDATE
	// and DELETE.
	defaultOverrides []viewDefaultOverride
}

// viewDefaultOverride is one base column whose default an INSERT through a view replaces.
type viewDefaultOverride struct {
	ordinal int
	def     *defaultExprDef
}

// chainLevel is one level of the chain while it is validated top-down.
type chainLevel struct {
	view   *viewDef
	rename []string
	label  string
	cols   []layerCol
	filter *exprNode
}

// viewCheck is one check-option check of a write through a view (views.md §15.6): the checked view's
// name and its WHERE resolved over the base row.
type viewCheck struct {
	view string
	expr *rExpr
}

// checkOptionViolation is the 44000 a new row that fails a checked view's WHERE raises (views.md
// §15.6).
func checkOptionViolation(view string) error {
	return newError(WithCheckOptionViolation, fmt.Sprintf("new row violates check option for view \"%s\"", view))
}

// conflictNotVisible is the 55000 an INSERT … ON CONFLICT DO UPDATE through a view raises when the
// existing row it would update fails a WHERE in the view chain (views.md §15.7): PostgreSQL's
// "conflicting row is not visible through view".
func conflictNotVisible(view string) error {
	return newError(ObjectNotInPrerequisiteState, fmt.Sprintf("conflicting row is not visible through view \"%s\"", view))
}

// evalConflictVisibility evaluates the visibility quals of an ON CONFLICT DO UPDATE through a view
// (views.md §15.7) on the existing row, nearest the table first: FALSE or NULL fails with 55000
// naming the view. Metered expression work.
func evalConflictVisibility(quals []viewCheck, row storedRow, env *evalEnv, m *costMeter) error {
	if len(quals) == 0 {
		return nil
	}
	if err := m.Guard(); err != nil {
		return err
	}
	for _, q := range quals {
		keep, err := q.expr.evalFilter(row, env, m)
		if err != nil {
			return err
		}
		if !keep {
			return conflictNotVisible(q.view)
		}
	}
	return nil
}

// evalViewChecks evaluates the check-option checks (views.md §15.6) on one new row, nearest the table
// first: each WHERE is a filter, so FALSE or NULL fails with 44000 naming the view. Metered
// expression work.
func evalViewChecks(checks []viewCheck, row storedRow, env *evalEnv, m *costMeter) error {
	if len(checks) == 0 {
		return nil
	}
	if err := m.Guard(); err != nil {
		return err
	}
	for _, c := range checks {
		keep, err := c.expr.evalFilter(row, env, m)
		if err != nil {
			return err
		}
		if !keep {
			return checkOptionViolation(c.view)
		}
	}
	return nil
}

// foldViewChecks folds the uncorrelated subqueries of the check-option checks once per statement
// (cost.md §3), reading the pre-statement snapshot.
func (db *engine) foldViewChecks(checks []viewCheck, bound []Value, ctx cteCtx, meter *costMeter) error {
	for _, c := range checks {
		if err := db.foldUncorrelatedInRExpr(c.expr, bound, ctx, &meter.Accrued); err != nil {
			return err
		}
	}
	return nil
}

func notUpdatable(kind writeKind, view string) error {
	return newError(ObjectNotInPrerequisiteState, fmt.Sprintf("cannot %s view \"%s\"", kind.verb(), view))
}

// updatableFromScope is the scope of an updatable body's select items: its FROM item tref, under the
// names the item exposes. A view's columns carry the types of its plan in metas; without one they are
// names alone, enough to tell which items are columns.
func (db *engine) updatableFromScope(tref *tableRef, metas map[string]*valuesPlan) (*scope, error) {
	table, isTable := db.lkpTable(tref.Name)
	if !isTable {
		view := db.visibleView(tref.Name)
		if meta := metas[view.Name]; meta != nil {
			synth, err := cteSyntheticTableCols(view.Name, view.Columns, meta.columnTypes, meta.columnDerivs, nil, nil)
			if err != nil {
				return nil, err
			}
			table = synth
		} else {
			table = &catTable{Name: view.Name, Columns: make([]catColumn, len(view.Columns))}
			for i, name := range view.Columns {
				table.Columns[i].Name = name
			}
		}
	}
	if len(tref.ColumnAliases) > 0 {
		renamed, err := renamedBaseTable(table, tref, tref.ColumnAliases)
		if err != nil {
			return nil, err
		}
		table = renamed
	}
	return &scope{rels: []scopeRel{{label: tableRefLabel(tref), table: table}}, catalog: db, allowSubquery: true}, nil
}

// updatableColumns is what each output column of an updatable body is (§15.1): the column of its FROM
// item a plain reference names — bare, `label.c`, or `(label).c`, a column of `(label).*` included —
// else a read-only expression.
func updatableColumns(s *scope, sel *selectStmt) ([]layerCol, error) {
	outputs, err := newOutputColumns(s, sel.Items, &paramTypes{}).columns()
	if err != nil {
		return nil, err
	}
	cols := make([]layerCol, len(outputs))
	for i := range outputs {
		ref, expr, err := outputs[i].target(s)
		switch {
		case err != nil:
			return nil, err
		case expr != nil:
			cols[i] = layerCol{expr: expr}
		default:
			cols[i] = layerCol{ref: ref.index}
		}
	}
	return cols, nil
}

// renamedNames applies a column alias list over a relation's column names (a partial rename,
// grammar.md §15).
func renamedNames(names []string, list []string) []string {
	out := append([]string(nil), names...)
	for i := 0; i < len(list) && i < len(out); i++ {
		out[i] = list[i]
	}
	return out
}

// dmlTargetView returns the view a DML target names, or nil: tables and views share one namespace,
// and only bare and main. names reach a view. A view behind an attachment qualifier is 0A000
// (views.md §10).
func (db *engine) dmlTargetView(q *string, name string) (*viewDef, error) {
	if err := db.rejectAttachedView(q, name); err != nil {
		return nil, err
	}
	switch {
	case q == nil:
		if _, ok := db.lkpTable(name); ok {
			if !db.isTempTable(name) {
				if err := db.rejectMatviewWrite(name); err != nil {
					return nil, err
				}
			}
			return nil, nil
		}
		return db.visibleView(name), nil
	case *q == "main":
		if _, ok := db.readSnap().table(name); ok {
			if err := db.rejectMatviewWrite(name); err != nil {
				return nil, err
			}
			return nil, nil
		}
		return db.readSnap().view(name), nil
	case *q == "temp":
		if db.isTempTable(name) {
			return nil, nil
		}
		return db.tempSnap().view(name), nil
	}
	return nil, nil
}

// updatableShape returns the single FROM item of an automatically updatable body (views.md §15.1),
// or nil. For INSERT / UPDATE (checkCols) the body must also output at least one plain column
// reference. A stored body has no `*`; at CREATE VIEW a `*` or `label.*` item counts as plain column
// references, which it expands to (§1.1 step 4).
func (db *engine) updatableShape(body *queryExpr, checkCols bool) (*selectStmt, *tableRef) {
	sel := body.Select
	if sel == nil {
		return nil, nil
	}
	if sel.Distinct || len(sel.GroupBy) > 0 || sel.Having != nil || sel.Limit != nil || sel.Offset != nil ||
		len(sel.Joins) > 0 || sel.JoinGroup {
		return nil, nil
	}
	levelHas := func(e exprNode) bool { return exprHasAggregate(e, db.hostRegistry()) || exprHasWindow(e) }
	for _, it := range sel.Items.Items {
		if levelHas(it.Expr) {
			return nil, nil
		}
	}
	for _, k := range sel.OrderBy {
		if k.Expr != nil && levelHas(*k.Expr) {
			return nil, nil
		}
	}
	tref := sel.From
	if tref == nil || tref.IsFunc || tref.Subquery != nil || tref.Values != nil || tref.JsonTable != nil ||
		tref.Lateral || (tref.DB != nil && *tref.DB != "main") {
		return nil, nil
	}
	if _, ok := catalogRelKind(tref.Name); ok {
		return nil, nil
	}
	if _, ok := db.lkpTable(tref.Name); !ok && db.visibleView(tref.Name) == nil {
		return nil, nil
	}
	// A materialized view is not an updatable base (materialized-views.md §6).
	if !db.isTempTable(tref.Name) && db.matview(tref.Name) != nil {
		return nil, nil
	}
	if checkCols {
		s, err := db.updatableFromScope(tref, nil)
		if err != nil {
			return nil, nil
		}
		plain := func(it selectItem) bool {
			switch it.Expr.Kind {
			case exprStar, exprQualifiedStar:
				return true
			case exprFieldStar:
				_, isRow, err := s.fieldRow(it.Expr.Base)
				return isRow && err == nil
			}
			_, isColumn, err := s.columnRef(&it.Expr)
			return isColumn && err == nil
		}
		if !sel.Items.All && !slices.ContainsFunc(sel.Items.Items, plain) {
			return nil, nil
		}
	}
	return sel, tref
}

// prepareViewWrite validates a write through name and builds its layer chain (views.md §15.3 steps
// 2–6), or returns nil when the target is not a view. targets are the statement's target view
// columns: the INSERT column list (nil = every view column) or the UPDATE SET columns, in order;
// DELETE has none. targetPos holds each target's character position, index-aligned (nil when
// unknown), for a 42703 (spec/design/error-fields.md §10.2). conflictSet and conflictPos are the
// same for an INSERT's ON CONFLICT DO UPDATE SET columns (§15.7), empty otherwise.
func (db *engine) prepareViewWrite(q *string, name string, kind writeKind, targets []string, targetPos []srcPos, conflictSet []string, conflictPos []srcPos) (*viewWrite, error) {
	view, err := db.dmlTargetView(q, name)
	if err != nil || view == nil {
		return nil, err
	}
	if view.Unparsed {
		return nil, unparsableViewError(view.Name)
	}
	checkCols := kind != writeDelete
	// 2. The target view is updatable for the statement's kind (55000).
	if sel, _ := db.updatableShape(view.Body, checkCols); sel == nil {
		return nil, notUpdatable(kind, view.Name)
	}
	// 3. The view is planned as a read of it would be (§4): its body's errors and the nesting and
	// expansion limits. The plan yields every chain view's output types and collations.
	metas, err := db.planWriteTarget(view)
	if err != nil {
		return nil, err
	}
	// 4. The statement's targets against the view's output columns.
	var cur []int
	if checkCols {
		if targets == nil {
			for i := range view.Columns {
				cur = append(cur, i)
			}
		} else {
			for ti, t := range targets {
				idx := -1
				for i, c := range view.Columns {
					if c == t {
						idx = i
						break
					}
				}
				if idx < 0 {
					return nil, newError(UndefinedColumn, fmt.Sprintf("column %s of relation %s does not exist", t, view.Name)).
						withPosition(srcPosOf(targetPos, ti))
				}
				for _, c := range cur {
					if c == idx {
						if kind == writeInsert {
							return nil, newError(DuplicateColumn, fmt.Sprintf("column %s specified more than once", t))
						}
						return nil, newError(DuplicateColumn, fmt.Sprintf("column %s assigned more than once", t))
					}
				}
				cur = append(cur, idx)
			}
		}
	}
	// An ON CONFLICT DO UPDATE's SET columns, after the INSERT's own targets (§15.7).
	var setCur []int
	for ti, t := range conflictSet {
		idx := slices.Index(view.Columns, t)
		if idx < 0 {
			return nil, newError(UndefinedColumn, fmt.Sprintf("column %s of relation %s does not exist", t, view.Name)).
				withPosition(srcPosOf(conflictPos, ti))
		}
		if slices.Contains(setCur, idx) {
			return nil, newError(DuplicateColumn, fmt.Sprintf("column %s assigned more than once", t))
		}
		setCur = append(setCur, idx)
	}
	// 5. Each view from the target down: updatable, then its target columns.
	var levels []chainLevel
	levelView := view
	var rename []string
	var table *catTable
	var tableRename []string
	for {
		if levelView.Unparsed {
			return nil, unparsableViewError(levelView.Name)
		}
		sel, tref := db.updatableShape(levelView.Body, checkCols)
		if sel == nil {
			return nil, notUpdatable(kind, levelView.Name)
		}
		base, isTable := db.lkpTable(tref.Name)
		from, err := db.updatableFromScope(tref, metas)
		if err != nil {
			return nil, err
		}
		cols, err := updatableColumns(from, sel)
		if err != nil {
			return nil, err
		}
		if checkCols {
			first := -1
			ordered := slices.Concat(cur, setCur)
			// An INSERT also targets every column of this view that has a default, which it fills
			// when the statement does not (views.md §16.1).
			if kind == writeInsert {
				for c := range cols {
					if levelView.viewDefault(c) != nil {
						ordered = append(ordered, c)
					}
				}
			}
			for _, c := range ordered {
				if cols[c].expr != nil && (first < 0 || c < first) {
					first = c
				}
			}
			if first >= 0 {
				verb := "update"
				if kind == writeInsert {
					verb = "insert into"
				}
				return nil, newError(FeatureNotSupported, fmt.Sprintf(
					"cannot %s column \"%s\" of view \"%s\"", verb, levelView.Columns[first], levelView.Name))
			}
			down := func(list []int) []int {
				next := make([]int, len(list))
				for i, c := range list {
					next[i] = cols[c].ref
				}
				return next
			}
			cur, setCur = down(cur), down(setCur)
		}
		levels = append(levels, chainLevel{view: levelView, rename: rename, label: tableRefLabel(tref), cols: cols, filter: sel.Filter})
		if isTable {
			table, tableRename = base, tref.ColumnAliases
			break
		}
		levelView = db.visibleView(tref.Name)
		rename = tref.ColumnAliases
	}
	// 6. Two targets that reach the same table column (42701): among the statement's targets, then
	// among the ON CONFLICT SET targets.
	for _, list := range [][]int{cur, setCur} {
		for i, c := range list {
			if slices.Contains(list[:i], c) {
				return nil, newError(DuplicateColumn, fmt.Sprintf("column %s assigned more than once", table.Columns[c].Name))
			}
		}
	}
	// The view column defaults an INSERT applies (views.md §16.1): each base column takes the default
	// of the first view, from the target down, that has one for a column leading to it.
	var overrides []viewDefaultOverride
	if kind == writeInsert {
		for k, level := range levels {
			for c, def := range level.view.Defaults {
				if def == nil {
					continue
				}
				idx := c
				for _, below := range levels[k:] {
					idx = below.cols[idx].ref
				}
				if !slices.ContainsFunc(overrides, func(o viewDefaultOverride) bool { return o.ordinal == idx }) {
					overrides = append(overrides, viewDefaultOverride{ordinal: idx, def: def})
				}
			}
		}
	}
	// Build the layers bottom-up: the table, then each view.
	tableCols := append([]catColumn(nil), table.Columns...)
	for i := 0; i < len(tableRename) && i < len(tableCols); i++ {
		tableCols[i].Name = tableRename[i]
	}
	layer := &writeLayer{columns: tableCols, cols: make([]layerCol, len(tableCols))}
	for i := range layer.cols {
		layer.cols[i] = layerCol{ref: i}
	}
	for i := len(levels) - 1; i >= 0; i-- {
		level := levels[i]
		meta := metas[level.view.Name]
		names := renamedNames(level.view.Columns, level.rename)
		synth, err := cteSyntheticTableCols(level.view.Name, names, meta.columnTypes, meta.columnDerivs, nil, nil)
		if err != nil {
			return nil, err
		}
		layer = &writeLayer{
			view: level.view.Name, columns: synth.Columns, cols: level.cols, below: layer,
			belowLabel: level.label, filter: level.filter, check: level.view.CheckOption,
		}
	}
	vw := &viewWrite{view: layer.view, table: table.Name, top: layer, defaultOverrides: overrides}
	for _, c := range cur {
		vw.targets = append(vw.targets, table.Columns[c].Name)
	}
	for _, c := range setCur {
		vw.conflictSet = append(vw.conflictSet, table.Columns[c].Name)
	}
	return vw, nil
}

// planWriteTarget plans the target view as a read of it at the statement's top level would (views.md
// §4/§4.1), returning the output names, types, collation derivations, and typmods of every view in its
// expansion.
func (db *engine) planWriteTarget(view *viewDef) (map[string]*valuesPlan, error) {
	metas := map[string]*valuesPlan{}
	err := db.inViewBody(viewSite{depth: 0, bodyDepth: view.Depth}, func() error {
		plan, err := db.planQuery(*view.Body, nil, nil, &paramTypes{})
		if err != nil {
			return err
		}
		for k, v := range db.viewColumns {
			metas[k] = v
		}
		metas[view.Name] = &valuesPlan{
			columnTypes: plan.columnTypes(), columnNames: plan.columnNames(), columnDerivs: plan.columnDerivs(),
			columnDecls: plan.columnDecls(),
		}
		return nil
	})
	return metas, err
}

// resolveWriteFilter resolves the complete WHERE of a write (views.md §15.2): every view's WHERE, the
// one nearest the table first, then the statement's own, AND-ed left-deep — the WHERE of the
// equivalent base statement, a filter whose top-level AND chain stops at the first conjunct that is
// not TRUE (cost.md §3). Each view's WHERE resolves in its body's isolated scope over the base row.
func (db *engine) resolveWriteFilter(s *scope, table *catTable, vw *viewWrite, user *exprNode, ptypes *paramTypes) (*rExpr, error) {
	var out *rExpr
	join := func(node *rExpr) {
		if out == nil {
			out = node
		} else {
			out = &rExpr{kind: reAnd, lhs: out, rhs: node}
		}
	}
	if vw != nil {
		for _, layer := range vw.top.viewsBottomUp() {
			if layer.filter == nil {
				continue
			}
			ls := layerBodyScope(db, table, 0, layer.belowLabel, layer.below)
			node, err := resolveOrderedFilter(ls, layer.filter, &paramTypes{})
			if err != nil {
				return nil, err
			}
			join(node)
		}
	}
	if user != nil {
		node, err := resolveOrderedFilter(s, user, ptypes)
		if err != nil {
			return nil, err
		}
		join(node)
	}
	return out, nil
}

// resolveViewChecks returns the check-option checks of a write through a view (views.md §15.6): the
// WHERE of every checked view — one with its own check option, or below a CASCADED one — nearest the
// table first, each resolved in its body's isolated scope over the base row. Empty when the target is
// a table or no view in the chain is checked.
func (db *engine) resolveViewChecks(table *catTable, vw *viewWrite) ([]viewCheck, error) {
	return db.resolveViewQuals(table, vw, false)
}

// resolveConflictVisibility returns the WHERE of every view in the chain, checked or not, nearest
// the table first: the visibility quals an ON CONFLICT DO UPDATE through a view applies to the
// existing row (views.md §15.7).
func (db *engine) resolveConflictVisibility(table *catTable, vw *viewWrite) ([]viewCheck, error) {
	return db.resolveViewQuals(table, vw, true)
}

func (db *engine) resolveViewQuals(table *catTable, vw *viewWrite, all bool) ([]viewCheck, error) {
	if vw == nil {
		return nil, nil
	}
	var out []viewCheck
	cascaded := false
	for layer := vw.top; layer != nil; layer = layer.below {
		if layer.view == "" {
			continue
		}
		if (all || layer.check != checkOptionNone || cascaded) && layer.filter != nil {
			ls := layerBodyScope(db, table, 0, layer.belowLabel, layer.below)
			node, err := resolveBooleanFilter(ls, layer.filter, &paramTypes{})
			if err != nil {
				return nil, err
			}
			out = append([]viewCheck{{view: layer.view, expr: node}}, out...)
		}
		if layer.check == checkOptionCascaded {
			cascaded = true
		}
	}
	return out, nil
}

// writeTargetScope is the target scope of a write (UPDATE / DELETE): the one target relation
// (targetRel) — for a write through a view, the base table exposing the view's columns (views.md
// §15.2) — labeled by the statement's target alias when it has one (grammar.md §64).
func writeTargetScope(catalog *engine, t *catTable, vw *viewWrite, alias *string) *scope {
	return &scope{rels: []scopeRel{targetRel(t, vw, alias)}, catalog: catalog, allowSubquery: true}
}

// layerBodyScope is the isolated scope a view body's select items and WHERE resolve in during a
// write through the view (views.md §4.1, §15.2): the body's single FROM item, labeled label,
// exposing layer's columns over the base row at flat offset. No parent and no CTEs.
func layerBodyScope(catalog *engine, t *catTable, offset int, label string, layer *writeLayer) *scope {
	return &scope{
		rels:          []scopeRel{{label: label, table: t, offset: offset, layer: layer, viewBody: true}},
		catalog:       catalog,
		allowSubquery: true,
	}
}

// resolveLayerRef resolves a reference to column col of the layered relation rel found level scopes
// out (views.md §15.2): an updatable column is the base column itself; a read-only one is its select
// item, resolved in the owning view body's isolated scope placed level scopes out, so its column
// references read the same base row. On a RETURNING version of the target that some or no returned row
// has, the item is NULL as a virtual generated column is (generated-columns.md §5.3).
func resolveLayerRef(s *scope, ag *aggCtx, r resolved, name string) (*rExpr, resolvedType, error) {
	anc := s
	for i := 0; i < r.level; i++ {
		anc = anc.parent
	}
	rel := &anc.rels[r.rel]
	base, owner, expr := rel.layer.follow(r.col)
	if owner == nil {
		idx := rel.offset + base
		if r.level == 0 {
			return collectColumn(s, ag, idx, name)
		}
		// A virtual base column reads as its expansion (generated-columns.md §5.1).
		if isVirtualAt(anc, idx) {
			return resolveVirtualColumn(s, ag, r.level, idx, name)
		}
		return &rExpr{kind: reOuterColumn, level: r.level, index: idx},
			resolvedTypeOfCol(anc.columnAt(idx).Type, s.catalog.readSnap()), nil
	}
	if rel.absent {
		return &rExpr{kind: reConstNull}, resolvedTypeOfCol(rel.layer.columns[r.col].Type, s.catalog.readSnap()), nil
	}
	guard := -1
	if rel.nullable && !nullPropagating(expr, owner.below.columns) {
		if guard = presenceColumn(rel.table); guard < 0 {
			return nil, resolvedType{}, virtualNullExtensionError(name)
		}
	}
	body := layerBodyScope(s.catalog, rel.table, rel.offset, owner.belowLabel, owner.below)
	body.rels[0].nullable = rel.nullable
	at := body
	for i := 0; i < r.level; i++ {
		at = &scope{parent: at, catalog: s.catalog, allowSubquery: true}
	}
	node, ty, err := resolve(at, *expr, nil, &aggCtx{collecting: false}, &paramTypes{})
	if err != nil || guard < 0 {
		return node, ty, err
	}
	presence := &rExpr{kind: reColumn, index: rel.offset + guard}
	if r.level > 0 {
		presence = &rExpr{kind: reOuterColumn, level: r.level, index: rel.offset + guard}
	}
	return nullUnlessPresent(presence, node, ty), ty, nil
}

// rewriteInsertTarget retargets an INSERT through an updatable view at its base table (views.md
// §15.2): the column list becomes the base columns the view's targets map to. An ON CONFLICT DO
// UPDATE's SET columns map the same way, and `SET c = DEFAULT` assigns the view column's default,
// which is NULL, as in UPDATE (§15.7). The conflict target resolves in the view's columns when the
// clause is resolved (resolveArbiters). It returns a copy of the statement (the written one is left intact)
// and the write, or the statement unchanged and nil when the target is not a view.
func (db *engine) rewriteInsertTarget(ins *insert) (*insert, *viewWrite, error) {
	var setTargets []string
	var setPos []srcPos
	if ins.OnConflict != nil && ins.OnConflict.DoUpdate {
		for _, a := range ins.OnConflict.Assignments {
			setTargets = append(setTargets, a.Column)
			setPos = append(setPos, a.Pos)
		}
	}
	vw, err := db.prepareViewWrite(ins.DB, ins.Table, writeInsert, ins.Columns, ins.ColumnPos, setTargets, setPos)
	if err != nil || vw == nil {
		return ins, nil, err
	}
	c := *ins
	c.Table, c.DB = vw.table, nil
	c.Columns = append(make([]string, 0, len(vw.targets)), vw.targets...)
	if ins.OnConflict != nil && ins.OnConflict.DoUpdate {
		oc := *ins.OnConflict
		oc.Assignments = make([]assignment, len(ins.OnConflict.Assignments))
		for i, a := range ins.OnConflict.Assignments {
			if a.IsDefault {
				a.IsDefault = false
				v, err := db.viewSetDefault(vw.view, a.Column)
				if err != nil {
					return ins, nil, err
				}
				a.Value = v
			}
			a.Column = vw.conflictSet[i]
			oc.Assignments[i] = a
		}
		c.OnConflict = &oc
	}
	return &c, vw, nil
}

// tableWithViewDefaults is the base table an INSERT through a view writes, with the view column
// defaults it applies in place of the table's own (views.md §16.1). On an identity column the view
// default is a supplied value: OVERRIDING USER VALUE discards it, and a GENERATED ALWAYS column takes
// it only under OVERRIDING SYSTEM VALUE (else 428C9), as in PostgreSQL.
func (db *engine) tableWithViewDefaults(table *catTable, vw *viewWrite, overriding *overridingKind) (*catTable, error) {
	out := *table
	out.Columns = append([]catColumn(nil), table.Columns...)
	for _, o := range vw.defaultOverrides {
		col := &out.Columns[o.ordinal]
		// A view default on a stored generated column is a supplied value: 428C9 whatever the
		// OVERRIDING clause (generated-columns.md §3.1), as in PostgreSQL.
		if col.Generated != nil {
			return nil, generatedInsertError(col.Name)
		}
		if col.Identity != nil {
			if overriding != nil && *overriding == overridingUser {
				continue
			}
			if *col.Identity == identityAlways && (overriding == nil || *overriding != overridingSystem) {
				return nil, newError(GeneratedAlways, fmt.Sprintf("cannot insert a non-DEFAULT value into column %s", col.Name))
			}
		}
		col.Default = nil
		col.DefaultExpr = o.def
	}
	return &out, nil
}

// viewSetDefault is the value `SET c = DEFAULT` assigns through a view (views.md §16.1): the target
// view's own default for column c, else NULL — never a default further down the chain or the base
// column's (PostgreSQL's rewrite). An unparsable default is XX003.
func (db *engine) viewSetDefault(view, column string) (exprNode, error) {
	var def *defaultExprDef
	if v := db.visibleView(view); v != nil {
		if i := slices.Index(v.Columns, column); i >= 0 {
			def = v.viewDefault(i)
		}
	}
	switch {
	case def == nil:
		return exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}}, nil
	case def.Unparsed:
		return exprNode{}, unparsableDefaultError(view, column)
	}
	return def.Expr, nil
}

// rewriteUpdateTarget retargets an UPDATE through an updatable view at its base table (views.md
// §15.2): each assignment names its base column, and `SET c = DEFAULT` assigns the view column's
// default (§16.1), else NULL.
func (db *engine) rewriteUpdateTarget(upd *update) (*update, *viewWrite, error) {
	targets := make([]string, len(upd.Assignments))
	targetPos := make([]srcPos, len(upd.Assignments))
	for i, a := range upd.Assignments {
		targets[i] = a.Column
		targetPos[i] = a.Pos
	}
	vw, err := db.prepareViewWrite(upd.DB, upd.Table, writeUpdate, targets, targetPos, nil, nil)
	if err != nil || vw == nil {
		return upd, nil, err
	}
	c := *upd
	c.Table, c.DB = vw.table, nil
	c.Assignments = make([]assignment, len(upd.Assignments))
	for i, a := range upd.Assignments {
		if a.IsDefault {
			a.IsDefault = false
			v, err := db.viewSetDefault(vw.view, a.Column)
			if err != nil {
				return upd, nil, err
			}
			a.Value = v
		}
		a.Column = vw.targets[i]
		c.Assignments[i] = a
	}
	return &c, vw, nil
}

// rewriteDeleteTarget retargets a DELETE through an updatable view at its base table (views.md
// §15.2).
func (db *engine) rewriteDeleteTarget(del *deleteStmt) (*deleteStmt, *viewWrite, error) {
	vw, err := db.prepareViewWrite(del.DB, del.Table, writeDelete, nil, nil, nil, nil)
	if err != nil || vw == nil {
		return del, nil, err
	}
	c := *del
	c.Table, c.DB = vw.table, nil
	return &c, vw, nil
}
