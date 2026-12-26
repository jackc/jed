package jed

import "slices"

const (
	partialCountColumn = "__jed_partial_count"
	partialSumColumn   = "__jed_partial_sum"
)

// Group before the joins only when it wins as a complete physical plan.
// The candidate has a derived input, so it cannot re-enter this search.
func (db *engine) groupBeforeJoin(sel *selectStmt, plan *selectPlan, rels []scopeRel, refs []tableRef) *selectPlan {
	if len(rels) < 2 || len(rels) > 3 || len(refs) != len(rels) || len(sel.Joins)+1 != len(rels) ||
		len(sel.GroupBy) == 0 || sel.Having != nil || sel.Distinct || len(sel.DistinctOn) != 0 || len(sel.Windows) != 0 ||
		sel.JoinGroup || sel.ParenJoin || len(sel.Tail) > 0 ||
		plan.hasWindow || len(plan.aggSpecs) == 0 || !plan.supportsReplay() {
		return plan
	}
	kind := plan.aggSpecs[0].plan
	if (kind != planCountStar && kind != planSumDecimal) || !onlyBuiltinAggregate(plan, kind) {
		return plan
	}

	// Require a unique largest input, including when either side of a
	// one-to-one edge could otherwise be the fact table.
	fact, largest := -1, int64(0)
	for i, r := range rels {
		t := &refs[i]
		if r.base == nil || r.view != "" || t.Lateral || len(t.ColumnAliases) != 0 {
			return plan
		}
		store := db.relationSnap(r.db, r.table.Name).store(r.table.Name)
		if store == nil {
			return plan
		}
		n, known := store.Count()
		if !known {
			return plan
		}
		if n > largest {
			fact, largest = i, n
		} else if n == largest {
			fact = -1
		}
	}
	if fact < 0 || largest < 256 {
		return plan
	}
	if plan.filter != nil && plan.filter.kreg != nil {
		return plan
	}
	for _, j := range plan.joins {
		if j.on == nil || j.on.kreg != nil {
			return plan
		}
	}
	keys := factJoinKeys(sel, rels, fact)
	if len(keys) == 0 {
		return plan
	}
	alternative := groupedFactQuery(sel, &refs[fact], rels, fact, keys, kind)
	if alternative == nil {
		return plan
	}
	alt, err := db.planSelect(alternative, nil, nil, &paramTypes{})
	if err != nil || !slices.Equal(plan.columnNames, alt.columnNames) || !resolvedTypesEqual(plan.columnTypes, alt.columnTypes) {
		return plan
	}
	inner := alt.rels[fact].derived
	if inner == nil || inner.sel == nil || !onlyBuiltinAggregate(inner.sel, kind) ||
		alt.isAgg && !onlyBuiltinAggregate(alt, planSumDecimal) {
		return plan
	}
	if db.estimateSelectPlan(alt, nil).root.cost() < db.estimateSelectPlan(plan, nil).root.cost() {
		return alt
	}
	return plan
}

// ORDER BY an output alias can collect the same aggregate again.
func onlyBuiltinAggregate(p *selectPlan, kind aggPlan) bool {
	for i := range p.aggSpecs {
		a := &p.aggSpecs[i]
		if a.plan != kind || a.host != nil {
			return false
		}
		if e := a.operand; e != nil && e.kind == reCase {
			if len(e.caseArms) != 1 || e.caseArms[0].cond.kind != reCompare ||
				e.caseArms[0].cond.op != opEq || e.caseArms[0].cond.kreg != nil {
				return false
			}
		}
	}
	return len(p.aggSpecs) != 0
}

// Every fact key tuple has at most one matching dimension tuple. Retain
// the original inner joins to drop missing or NULL keys.
func factJoinKeys(sel *selectStmt, rels []scopeRel, fact int) []exprNode {
	f := rels[fact]
	if w := sel.Filter; w != nil {
		b := w.Binary
		if w.Kind != exprBinary || b.Op != opEq || b.Lhs.Kind != exprQualifiedColumn ||
			b.Lhs.Qualifier != f.label || b.Rhs.Kind != exprLiteral || b.Rhs.Literal.Kind != literalInt {
			return nil
		}
		c := f.table.ColumnIndex(b.Lhs.Column)
		if c < 0 || isVirtual(&f.table.Columns[c]) || !f.table.Columns[c].Type.IsInteger() {
			return nil
		}
	}
	keys := make([]exprNode, 0, len(sel.Joins))
	seen := make([]bool, len(rels))
	for _, j := range sel.Joins {
		if j.Kind != joinInner || j.On == nil || j.On.Kind != exprBinary || j.On.Binary.Op != opEq {
			return nil
		}
		k, d := &j.On.Binary.Lhs, &j.On.Binary.Rhs
		if d.Qualifier == f.label {
			k, d = d, k
		}
		if k.Kind != exprQualifiedColumn || d.Kind != exprQualifiedColumn || k.Qualifier != f.label ||
			d.Qualifier == f.label || len(keys) > 0 && keys[0].Column == k.Column {
			return nil
		}
		ri := slices.IndexFunc(rels, func(r scopeRel) bool { return r.label == d.Qualifier })
		if ri < 0 || seen[ri] {
			return nil
		}
		seen[ri] = true
		dim := rels[ri].table
		ci := f.table.ColumnIndex(k.Column)
		if ci < 0 || isVirtual(&f.table.Columns[ci]) || len(dim.PK) != 1 || dim.Columns[dim.PK[0]].Name != d.Column {
			return nil
		}
		ft, dt := f.table.Columns[ci].Type, dim.Columns[dim.PK[0]].Type
		if !ft.IsInteger() || !dt.IsInteger() || ft.ScalarTy() != dt.ScalarTy() {
			return nil
		}
		keys = append(keys, *k)
	}
	return keys
}

func groupedFactQuery(sel *selectStmt, ref *tableRef, rels []scopeRel, fact int, keys []exprNode, kind aggPlan) *selectStmt {
	label := rels[fact].label
	outer := *sel
	outer.Items.Items = slices.Clone(sel.Items.Items)
	var sums partialSums
	count := -1
	for i, item := range sel.Items.Items {
		e := &item.Expr
		if e.Kind == exprQualifiedColumn && e.Qualifier != label {
			continue
		}
		if kind == planSumDecimal {
			if item.Alias == nil || !sums.rewrite(&outer.Items.Items[i].Expr, rels[fact]) {
				return nil
			}
			continue
		}
		f := e.FuncCall
		if count >= 0 || e.Kind != exprFuncCall || item.Alias == nil || f.Name != "count" || !f.Star ||
			f.Filter != nil || f.Distinct || len(f.AggOrder) != 0 {
			return nil
		}
		count = i
	}
	var partial exprNode
	name := partialCountColumn
	switch {
	case count >= 0:
		partial = sel.Items.Items[count].Expr
	case sums.amount != "":
		name = partialSumColumn
		amount := exprNode{Kind: exprQualifiedColumn, Qualifier: label, Column: sums.amount}
		partial = exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: "sum", Args: []*exprNode{&amount}}}
		if sums.category != "" && !slices.ContainsFunc(keys, func(k exprNode) bool { return k.Column == sums.category }) {
			keys = append(keys, exprNode{Kind: exprQualifiedColumn, Qualifier: label, Column: sums.category})
		}
	default:
		return nil
	}
	if len(keys) > 2 || rels[fact].table.ColumnIndex(name) >= 0 {
		return nil
	}
	for _, k := range sel.OrderBy {
		if k.Expr != nil || k.Collation != "" || k.Qualifier == label {
			return nil
		}
		if k.Ordinal == nil && k.Qualifier == "" && !slices.ContainsFunc(sel.Items.Items, func(it selectItem) bool {
			return it.Alias != nil && *it.Alias == k.Column
		}) {
			return nil
		}
	}
	grouped := make([]bool, len(rels))
	grouped[fact] = true
	for _, g := range sel.GroupBy {
		if g.Kind != groupSet || len(g.Cols) == 0 {
			return nil
		}
		for _, c := range g.Cols {
			if c.Kind != exprQualifiedColumn || c.Qualifier == label {
				return nil
			}
			for i, r := range rels {
				if c.Qualifier == r.label && r.table.Columns[r.table.PK[0]].Name == c.Column {
					grouped[i] = true
				}
			}
		}
	}
	inner := &selectStmt{From: ref, Filter: sel.Filter}
	for _, k := range keys {
		inner.Items.Items = append(inner.Items.Items, selectItem{Expr: k})
		inner.GroupBy = append(inner.GroupBy, groupItem{Kind: groupSet, Cols: []exprNode{k}})
	}
	inner.Items.Items = append(inner.Items.Items, selectItem{Expr: partial, Alias: &name})
	derived := tableRef{Alias: &label, Subquery: &queryExpr{Select: inner}}
	outer.Filter = nil
	if fact == 0 {
		outer.From = &derived
	} else {
		outer.Joins = slices.Clone(sel.Joins)
		outer.Joins[fact-1].Table = derived
	}
	if kind == planSumDecimal {
		return &outer
	}
	// With every dimension PK grouped, no two partials can reach the
	// same output group. Otherwise combine the counts by the original keys.
	value := exprNode{Kind: exprQualifiedColumn, Qualifier: label, Column: name}
	if !slices.Contains(grouped, false) {
		outer.GroupBy = nil
	} else {
		partial := value
		sum := exprNode{Kind: exprFuncCall, FuncCall: &funcCallExpr{Name: "sum", Args: []*exprNode{&partial}}}
		value = exprNode{Kind: exprCast, Cast: &castExpr{Inner: sum, TypeName: "bigint"}}
	}
	outer.Items.Items[count].Expr = value
	return &outer
}

// Group once on the key and optional category. The outer CASE keeps its
// original comparison and ELSE arm, but reads an exact decimal subtotal.
type partialSums struct {
	amount, category string
}

func (s *partialSums) rewrite(output *exprNode, fact scopeRel) bool {
	e := output
	if e.Kind == exprCast {
		t, ok := scalarTypeFromName(e.Cast.TypeName)
		if !ok || !t.IsInteger() || !t.isClass(layoutInt64) || e.Cast.TypeMod != nil {
			return false
		}
		// The parsed tree can be shared by prepared statements.
		c := e.Cast
		e.Cast = &castExpr{Inner: c.Inner, TypeName: c.TypeName, CastPos: c.CastPos, TypePos: c.TypePos}
		e = &e.Cast.Inner
	}
	f := e.FuncCall
	if e.Kind != exprFuncCall || f.Name != "sum" || len(f.Args) != 1 || f.Star || f.Distinct ||
		f.Filter != nil || f.Variadic || len(f.AggOrder) != 0 || f.WithinGroup != nil || f.Over != nil || f.OverName != "" {
		return false
	}
	column := func(x *exprNode, name *string, wide bool) bool {
		if x.Kind != exprColumn && (x.Kind != exprQualifiedColumn || x.Qualifier != fact.label) ||
			*name != "" && *name != x.Column {
			return false
		}
		c := fact.table.ColumnIndex(x.Column)
		if c < 0 || isVirtual(&fact.table.Columns[c]) {
			return false
		}
		ty := fact.table.Columns[c].Type
		*name = x.Column
		return ty.IsInteger() && (!wide || ty.ScalarTy().isClass(layoutInt64))
	}
	arg := *f.Args[0]
	amount := &arg
	if arg.Kind == exprCase {
		c := *arg.Case
		if c.Operand != nil || len(c.Whens) != 1 ||
			c.Els != nil && (c.Els.Kind != exprLiteral || c.Els.Literal.Kind != literalNull &&
				(c.Els.Literal.Kind != literalInt || c.Els.Literal.Int != 0)) {
			return false
		}
		test := &c.Whens[0].Cond
		if test.Kind != exprBinary || test.Binary.Op != opEq || test.Binary.Rhs.Kind != exprLiteral ||
			test.Binary.Rhs.Literal.Kind != literalInt || !column(&test.Binary.Lhs, &s.category, false) {
			return false
		}
		c.Whens = slices.Clone(c.Whens)
		arg.Case = &c
		amount = &c.Whens[0].Result
	}
	if !column(amount, &s.amount, true) {
		return false
	}
	*amount = exprNode{Kind: exprQualifiedColumn, Qualifier: fact.label, Column: partialSumColumn}
	e.FuncCall = &funcCallExpr{Name: "sum", Args: []*exprNode{&arg}}
	return true
}
