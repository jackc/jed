package jed

import (
	"fmt"
	"slices"
)

// The output columns a select list expands to (spec/design/grammar.md §8). A `*`, `t.*` or `(c).*`
// item yields several, so a position or an output name in ORDER BY, GROUP BY and DISTINCT ON
// addresses this list, never the written items.

// starColumnRef is one column a `*` or `t.*` expands to.
type starColumnRef struct {
	ref resolved
	col *catColumn
}

// itemList is the written items of the list, a sole `*` as one exprStar item.
func (items *selectItems) itemList() []selectItem {
	if items.All {
		return []selectItem{{Expr: exprNode{Kind: exprStar, Pos: items.StarSrcPos, StarPos: items.StarPos}}}
	}
	return items.Items
}

// hasStar reports whether the list has a `*`, `t.*` or `(c).*` item, so its output columns are not
// its items one for one.
func (items *selectItems) hasStar() bool {
	if items.All {
		return true
	}
	for i := range items.Items {
		if items.Items[i].Expr.isStarItem() {
			return true
		}
	}
	return false
}

// isStarItem reports whether the select item expands to a list of columns.
func (e *exprNode) isStarItem() bool {
	return e.Kind == exprStar || e.Kind == exprQualifiedStar || e.Kind == exprFieldStar
}

// layerStarColumns is a layered relation's `*` (a write through a view, views.md §15.2): each of the
// view's columns.
func layerStarColumns(s *scope, rel int) []starColumnRef {
	layer := s.rels[rel].layer
	out := make([]starColumnRef, len(layer.columns))
	for col := range layer.columns {
		out[col] = starColumnRef{ref: resolved{layered: true, rel: rel, col: col}, col: &layer.columns[col]}
	}
	return out
}

// expandStar is the columns of a `*` (exprStar), over the local scope, or a `t.*` (exprQualifiedStar)
// item.
func expandStar(s *scope, e *exprNode) ([]starColumnRef, error) {
	if e.Kind == exprQualifiedStar {
		return expandQualifiedStar(s, e.Qualifier)
	}
	// `*` with nothing to expand — a FROM-less SELECT — is PostgreSQL's exact error (grammar.md
	// §34). Qualifier-only rels don't count: they are RETURNING's old/new pseudo-relations, and that
	// scope always also carries the real relation.
	if !slices.ContainsFunc(s.rels, func(r scopeRel) bool { return !r.qualifierOnly }) {
		return nil, newError(SyntaxError, "SELECT * with no tables specified is not valid")
	}
	var out []starColumnRef
	// The FROM planner fixed the `*` order (USING/NATURAL merges per join — PostgreSQL, grammar.md
	// §15); a merge's underlying copies are hidden and so absent from it.
	if s.star != nil {
		for _, idx := range s.star {
			out = append(out, starColumnRef{ref: resolved{index: idx}, col: s.columnAt(idx)})
		}
		return out, nil
	}
	for ri, r := range s.rels {
		if r.qualifierOnly {
			continue
		}
		// A write through a view returns the view's columns (views.md §15.2).
		if r.layer != nil {
			out = append(out, layerStarColumns(s, ri)...)
			continue
		}
		for i := range len(r.table.Columns) - starHiddenCount(&r, s.ctes) {
			if idx := r.offset + i; !slices.Contains(s.hidden, idx) {
				out = append(out, starColumnRef{ref: resolved{index: idx}, col: &r.table.Columns[i]})
			}
		}
	}
	return out, nil
}

// expandQualifiedStar is the columns of `label.*`: the FROM relation of that label, in catalog order
// (grammar.md §15), of this query or the nearest enclosing one that has it, as a qualified column
// resolves (resolveQualified). An unknown label is 42P01.
func expandQualifiedStar(s *scope, label string) ([]starColumnRef, error) {
	// `v.*` (or `old.*` / `new.*`) over a write through a view (views.md §15.2).
	for ri := range s.rels {
		if s.rels[ri].label == label && s.rels[ri].layer != nil {
			if err := s.hit(label); err != nil {
				return nil, err
			}
			return layerStarColumns(s, ri), nil
		}
	}
	var out []starColumnRef
	found := false
	for i := range s.rels {
		if r := &s.rels[i]; r.label == label {
			for c := range len(r.table.Columns) - starHiddenCount(r, s.ctes) {
				out = append(out, starColumnRef{ref: resolved{index: r.offset + c}, col: &r.table.Columns[c]})
			}
			found = true
			break
		}
	}
	// An inner label of an unaliased parenthesized join expands to its own columns (§15). A label
	// naming both a relation and an inner join relation is ambiguous (42P09), as for a qualified
	// column (resolveQualified).
	for i := range s.subRels {
		sub := &s.subRels[i]
		if sub.label != label {
			continue
		}
		if found {
			return nil, newError(AmbiguousAlias, "table reference "+label+" is ambiguous")
		}
		for c, slot := range sub.slots {
			out = append(out, starColumnRef{ref: resolved{index: slot}, col: &sub.table.Columns[c]})
		}
		found = true
	}
	if found {
		return out, s.hit(label)
	}
	if s.parent == nil {
		return nil, newError(UndefinedTable, "missing FROM-clause entry for table "+label)
	}
	out, err := expandQualifiedStar(s.parent, label)
	for i := range out {
		out[i].ref = outerOf(out[i].ref)
	}
	return out, err
}

// fieldStarColumns is the select items a `(base).*` stands for: one field access per field of the
// composite type, in declaration order (composite.md §S4).
func fieldStarColumns(base *exprNode, fields []compositeRField) []selectItem {
	out := make([]selectItem, len(fields))
	for i, f := range fields {
		out[i] = fieldAccessItem(base, f.name)
	}
	return out
}

// fieldAccessItem is the select item `(base).field`.
func fieldAccessItem(base *exprNode, field string) selectItem {
	return selectItem{Expr: exprNode{Kind: exprFieldAccess, Base: base, Field: field, Pos: base.Pos}}
}

// outputColumn is one output column of a select list: a column of a `*`, a `t.*` or a `(t).*` over a
// relation t, or an item (a field access for a column of a `(c).*` over a composite value).
type outputColumn struct {
	star bool
	ref  resolved    // star
	name string      // star
	item *selectItem // immutable written or generated item, nil for a star column
	// itemIndex is the written item the column came from.
	itemIndex int
}

// outputColumns is a query's output columns, expanded on first use: only a position, a bare name, or
// SELECT DISTINCT's ordering rule needs them.
type outputColumns struct {
	s        *scope
	items    selectItems
	params   *paramTypes
	expanded bool
	cols     []outputColumn
	err      error
}

func newOutputColumns(s *scope, items selectItems, params *paramTypes) *outputColumns {
	return &outputColumns{s: s, items: items, params: params}
}

// columns returns the expanded output columns.
func (o *outputColumns) columns() ([]outputColumn, error) {
	if !o.expanded {
		o.cols, o.err = o.expand()
		o.expanded = true
	}
	return o.cols, o.err
}

func (o *outputColumns) expand() ([]outputColumn, error) {
	items := o.items.itemList()
	cols := make([]outputColumn, 0, len(items))
	for i := range items {
		it := &items[i]
		switch it.Expr.Kind {
		case exprStar, exprQualifiedStar:
			star, err := expandStar(o.s, &it.Expr)
			if err != nil {
				return nil, err
			}
			for _, c := range star {
				cols = append(cols, outputColumn{star: true, ref: c.ref, name: c.col.Name, itemIndex: i})
			}
		case exprFieldStar:
			// A whole-row reference's fields are the columns themselves (grammar.md §15).
			row, isRow, err := o.s.fieldRow(it.Expr.Base)
			if err != nil {
				return nil, err
			}
			if isRow {
				for _, f := range row.fields {
					cols = append(cols, outputColumn{star: true, ref: f.col, name: o.s.columnOf(f.col).Name, itemIndex: i})
				}
				continue
			}
			fields, err := o.fieldStarFields(it.Expr.Base)
			if err != nil {
				return nil, err
			}
			generated := fieldStarColumns(it.Expr.Base, fields)
			for j := range generated {
				cols = append(cols, outputColumn{item: &generated[j], itemIndex: i})
			}
		default:
			cols = append(cols, outputColumn{item: it, itemIndex: i})
		}
	}
	return cols, nil
}

// fieldStarFields is the fields of the composite value base evaluates to. The base is resolved only
// for its type: under a context that admits any column, aggregate and window call, and with every
// change to the statement's resolution state undone.
func (o *outputColumns) fieldStarFields(base *exprNode) ([]compositeRField, error) {
	probe := &aggCtx{collecting: true, windowing: true, windowBase: windowResultBase}
	for i := range o.s.width() {
		probe.groupKeys = append(probe.groupKeys, i)
		probe.groupKeyExprs = append(probe.groupKeyExprs, nil)
	}
	mark := markProbe(probe, o.params)
	_, ty, err := resolve(o.s, *base, nil, probe, o.params)
	rewindProbe(probe, o.params, mark)
	if err != nil {
		return nil, err
	}
	if ty.kind != rtComposite {
		return nil, fieldStarTypeError(ty)
	}
	return ty.comp.fields, nil
}

// fieldStarTypeError is `(base).*` over a value that is not composite.
func fieldStarTypeError(ty resolvedType) error {
	return newError(WrongObjectType, fmt.Sprintf(
		"column notation .* applied to type %s, which is not a composite type", rtName(ty),
	))
}

// at returns the output column at the 1-based position a key of clause (ORDER BY, GROUP BY,
// DISTINCT ON) names; one outside the list is 42P10.
func (o *outputColumns) at(position int64, clause string) (*outputColumn, error) {
	cols, err := o.columns()
	if err != nil {
		return nil, err
	}
	if position < 1 || position > int64(len(cols)) {
		return nil, newError(InvalidColumnReference, fmt.Sprintf("%s position %d is not in select list", clause, position))
	}
	return &cols[position-1], nil
}

// named resolves a bare key name against the output columns — PostgreSQL's SQL92 rule that an ORDER
// BY simple name binds an OUTPUT column (an AS alias or an item's derived name — grammar.md §8/§10)
// BEFORE an input column, the opposite of GROUP BY's precedence. It returns nil when no output name
// matches (the caller falls back to the FROM scope). Matching is byte-exact on the folded name
// (grammar.md §3). Two columns of the same name with DIFFERENT expressions are ambiguous (42702);
// the same expression twice is not, matching PG.
func (o *outputColumns) named(name string) (*outputColumn, error) {
	cols, err := o.columns()
	if err != nil {
		return nil, err
	}
	var found *outputColumn
	for i := range cols {
		c := &cols[i]
		if c.outputName(o.s) != name {
			continue
		}
		if found == nil {
			found = c
		} else if !o.same(found, c) {
			return nil, newError(AmbiguousColumn, fmt.Sprintf("ORDER BY \"%s\" is ambiguous", name))
		}
	}
	return found, nil
}

func (c *outputColumn) outputName(s *scope) string {
	switch {
	case c.star:
		return c.name
	case c.item.Alias != nil:
		return *c.item.Alias
	default:
		return outputName(s, c.item.Expr)
	}
}

// target is what the output column holds: a column, by its resolved identity (expr nil), or a
// computed expression.
func (c *outputColumn) target(s *scope) (ref resolved, expr *exprNode, err error) {
	if c.star {
		return c.ref, nil, nil
	}
	ref, isColumn, err := s.columnRef(&c.item.Expr)
	if !isColumn {
		return resolved{}, &c.item.Expr, nil
	}
	return ref, nil, err
}

// column is the column the output column holds, with the collation of a COLLATE written over it; ok is
// false for any other expression.
func (c *outputColumn) column(s *scope) (ref resolved, collation string, ok bool) {
	ref, expr, err := c.target(s)
	if expr != nil && expr.Kind == exprCollate {
		ref, ok, err = s.columnRef(&expr.Collate.Inner)
		return ref, expr.Collate.Collation, ok && err == nil
	}
	return ref, "", expr == nil && err == nil
}

// holds reports whether an output column is the column r, of any query level and however either is
// written, so that a sort key naming it with the given COLLATE has its value in the output row
// (grammar.md §11). A select item written with a COLLATE needs a key with the same one.
func (o *outputColumns) holds(r resolved, collation string) bool {
	cols, err := o.columns()
	return err == nil && slices.ContainsFunc(cols, func(c outputColumn) bool {
		ref, itemCollation, ok := c.column(o.s)
		return ok && ref == r && (itemCollation == "" || itemCollation == collation)
	})
}

// expr is the output column as an expression, nil for a column of a star.
func (c *outputColumn) expr() *exprNode {
	if c.star {
		return nil
	}
	return &c.item.Expr
}

// same reports whether two output columns hold the same expression, a column compared by its
// resolved identity, whichever way it is written.
func (o *outputColumns) same(a, b *outputColumn) bool {
	if ax, bx := a.expr(), b.expr(); ax != nil && bx != nil && exprEqual(*ax, *bx) {
		return true
	}
	ar, ae, aerr := a.target(o.s)
	br, be, berr := b.target(o.s)
	switch {
	case aerr != nil || berr != nil:
		// A whole-row reference is no column (grammar.md §15).
		return false
	default:
		return ae == nil && be == nil && ar == br
	}
}

// outputItems maps each output column to the written item it came from, -1 for a column of a star;
// nil when the two lists are the same or the list is a sole `*`.
func (o *outputColumns) outputItems() ([]int, error) {
	if o.items.All || !o.items.hasStar() {
		return nil, nil
	}
	cols, err := o.columns()
	if err != nil {
		return nil, err
	}
	out := make([]int, len(cols))
	for i := range cols {
		out[i] = cols[i].itemIndex
		if o.items.Items[cols[i].itemIndex].Expr.isStarItem() {
			out[i] = -1
		}
	}
	return out, nil
}

// expandItems is items with one item per output column: outputItems[i] is the written item of output
// column i, or -1 for a column of a star, which becomes an opaque placeholder.
func expandItems(items []selectItem, outputItems []int) selectItems {
	var out selectItems
	for _, i := range outputItems {
		it := selectItem{Expr: exprNode{Kind: exprStar}}
		if i >= 0 {
			it = items[i]
		}
		out.Items = append(out.Items, it)
	}
	return out
}

// insertTargets types the bare parameters of an INSERT … SELECT's source that stand between two
// stars: their output columns, so their target columns, are known only once the FROM is (grammar.md
// §8). The parameters before the first star and after the last one are typed before the source is
// planned (withOutputWidth).
type insertTargets struct {
	// sel is the source's SELECT, under any nested WITH.
	sel *selectStmt
	// width is the target's column count, the output columns the source must have.
	width int
	// columns is the target columns the source supplies, in table order.
	columns []insertTarget
}

// insertTarget is one target column of an INSERT … SELECT: the output column it takes and its type.
type insertTarget struct {
	pos int
	ty  colType
}

// newInsertTargets is the insertTargets of source query q, nil when it is no SELECT or has no star.
func newInsertTargets(q *queryExpr, width int, columns []insertTarget) *insertTargets {
	for q.With != nil {
		q = q.With.Body
	}
	if q.Select == nil || !q.Select.Items.hasStar() {
		return nil
	}
	return &insertTargets{sel: q.Select, width: width, columns: columns}
}

// note types the parameters from s, the scope of the source's FROM. A list that does not expand, or not
// to the target's column count, is an error its planning or the INSERT reports.
func (t *insertTargets) note(s *scope, params *paramTypes) error {
	outputItems, err := newOutputColumns(s, t.sel.Items, params).outputItems()
	if err != nil || len(outputItems) != t.width {
		return nil
	}
	sel := *t.sel
	sel.Items = expandItems(t.sel.Items.Items, outputItems)
	return params.noteOutputs(queryExpr{Select: &sel}, t.columns)
}

// noteOutputs types each bare parameter among q's output columns that PostgreSQL leaves unknown
// (outputColumnParam) by the target column taking it.
func (p *paramTypes) noteOutputs(q queryExpr, columns []insertTarget) error {
	for i := range columns {
		if e := outputColumnParam(q, columns[i].pos); e != nil {
			if err := p.noteCol(int(e.Param)-1, &columns[i].ty); err != nil {
				return err
			}
		}
	}
	return nil
}

// withOutputItems returns q with its select list rewritten to one item per output column, a star's
// columns as opaque placeholders, so the outputColumn* helpers may index it by output column. plan is
// q's plan. A query with no star is returned as it is.
func withOutputItems(q queryExpr, plan *queryPlan) queryExpr {
	switch {
	case q.With != nil && plan.with != nil:
		w := *q.With
		body := withOutputItems(*w.Body, &plan.with.body)
		w.Body = &body
		return queryExpr{With: &w}
	case q.Select != nil && plan.sel != nil && plan.sel.outputItems != nil:
		sel := *q.Select
		sel.Items = expandItems(q.Select.Items.Items, plan.sel.outputItems)
		return queryExpr{Select: &sel}
	}
	return q
}

// withOutputWidth is withOutputItems for a query not yet planned that must produce width columns: the
// items before the first star and after the last one have a known position, and everything between is
// a placeholder.
func withOutputWidth(q queryExpr, width int) queryExpr {
	if q.With != nil {
		w := *q.With
		body := withOutputWidth(*w.Body, width)
		w.Body = &body
		return queryExpr{With: &w}
	}
	if q.Select == nil || q.Select.Items.All || !q.Select.Items.hasStar() {
		return q
	}
	items := q.Select.Items.Items
	first := slices.IndexFunc(items, func(it selectItem) bool { return it.Expr.isStarItem() })
	last := first
	for i := range items {
		if items[i].Expr.isStarItem() {
			last = i
		}
	}
	tail := items[last+1:]
	sel := *q.Select
	sel.Items = selectItems{Items: slices.Clone(items[:first])}
	for range max(0, width-first-len(tail)) {
		sel.Items.Items = append(sel.Items.Items, selectItem{Expr: exprNode{Kind: exprStar}})
	}
	sel.Items.Items = append(sel.Items.Items, tail...)
	return queryExpr{Select: &sel}
}
