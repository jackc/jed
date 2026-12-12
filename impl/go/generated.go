package jed

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Generated columns (spec/design/generated-columns.md): admitting a generation expression at CREATE
// TABLE / ADD COLUMN / SET EXPRESSION (§2), resolving the table's generation expressions for a write
// statement, computing them over a built row (§3.1), and expanding a virtual column's references (§5).

// generatedExprOf is the catalog form of a parsed generation clause (its expression and persisted
// text), or nil for no clause.
func generatedExprOf(def *generatedDef) *defaultExprDef {
	if def == nil {
		return nil
	}
	return &defaultExprDef{ExprText: def.Text, Expr: def.Expr}
}

// rejectGeneratedStructure applies the structural rejections for a generation expression
// (generated-columns.md §2 step 1) in one depth-first pre-walk before resolution, as for a CHECK: a
// subquery or set-returning function is 0A000, an aggregate 42803, a window call 42P20, a bind
// parameter 42P02.
func rejectGeneratedStructure(e exprNode, hosts *hostRegistry) error {
	switch e.Kind {
	case exprScalarSubquery, exprArraySubquery, exprExists, exprInSubquery, exprQuantifiedSubquery:
		return newError(FeatureNotSupported, "cannot use subquery in column generation expression")
	case exprParam:
		return newError(UndefinedParameter, "there is no parameter $"+strconv.FormatUint(e.Param, 10))
	case exprFuncCall:
		fc := e.FuncCall
		if fc.Over != nil || fc.OverName != "" {
			return newError(WindowingError, "window functions are not allowed in column generation expressions")
		}
		if isAggregateCall(fc, hosts) {
			return newError(GroupingError, "aggregate functions are not allowed in column generation expressions")
		}
		if hosts.reservedTier().isSetReturningName(fc.Name) {
			return newError(FeatureNotSupported, "set-returning functions are not allowed in column generation expressions")
		}
	}
	for _, c := range generatedExprChildren(&e) {
		if err := rejectGeneratedStructure(*c, hosts); err != nil {
			return err
		}
	}
	return nil
}

// exprNamesType reports whether expression e names the user-defined type name as a type: a cast
// target (`::name`, `CAST(… AS name[])`, every array suffix stripped) or a typed literal
// (`name '…'`) — the positions a view body's trace records (views.md §6.2) and the DROP TYPE /
// DROP DOMAIN dependency of a stored expression (composite.md §7). A stored expression holds no
// subquery, so the row-level walk reaches every position.
func exprNamesType(e *exprNode, name string) bool {
	typeName := ""
	switch e.Kind {
	case exprCast:
		typeName = e.Cast.TypeName
	case exprTypedLiteral:
		typeName = e.TypeLitName
	}
	if typeName != "" {
		for strings.HasSuffix(typeName, "[]") {
			typeName = strings.TrimSuffix(typeName, "[]")
		}
		if typeName == name {
			return true
		}
	}
	for _, c := range generatedExprChildren(e) {
		if exprNamesType(c, name) {
			return true
		}
	}
	return false
}

// generatedExprChildren is the direct sub-expressions of e a row-level walk descends into (a
// subquery's body is not one: it is rejected before its children matter).
func generatedExprChildren(e *exprNode) []*exprNode {
	var out []*exprNode
	add := func(xs ...*exprNode) { out = append(out, xs...) }
	addList := func(xs []exprNode) {
		for i := range xs {
			out = append(out, &xs[i])
		}
	}
	switch e.Kind {
	case exprRow, exprArray:
		addList(e.RowItems)
	case exprCoalesce:
		addList(e.Coalesce)
	case exprGreatestLeast:
		addList(e.GreatestLeast)
	case exprNullIf:
		addList(e.NullIf)
	case exprFieldAccess, exprFieldStar:
		add(e.Base)
	case exprSubscript:
		add(e.Base)
		for _, s := range e.Subscripts {
			add(subscriptSpecExprs(s)...)
		}
	case exprCast:
		add(&e.Cast.Inner)
	case exprCollate:
		add(&e.Collate.Inner)
	case exprExtract:
		add(&e.Extract.Source)
	case exprUnary:
		add(&e.Unary.Operand)
	case exprIsNull:
		add(&e.IsNullOf.Operand)
	case exprIsJson:
		add(&e.IsJsonOf.Operand)
	case exprJsonCtor:
		add(&e.JsonCtorOf.Operand)
	case exprJsonExists:
		add(&e.JsonExists.Ctx, &e.JsonExists.Path)
		for i := range e.JsonExists.Passing {
			add(&e.JsonExists.Passing[i].Expr)
		}
	case exprJsonValue:
		add(&e.JSONValue.Ctx, &e.JSONValue.Path)
		for i := range e.JSONValue.Passing {
			add(&e.JSONValue.Passing[i].Expr)
		}
	case exprJsonQuery:
		add(&e.JsonQuery.Ctx, &e.JsonQuery.Path)
		for i := range e.JsonQuery.Passing {
			add(&e.JsonQuery.Passing[i].Expr)
		}
	case exprBinary:
		add(&e.Binary.Lhs, &e.Binary.Rhs)
	case exprIsDistinct:
		add(&e.IsDistinct.Lhs, &e.IsDistinct.Rhs)
	case exprLike:
		add(&e.Like.Lhs, &e.Like.Rhs)
	case exprRegex:
		add(&e.Regex.Lhs, &e.Regex.Rhs)
	case exprIn:
		add(&e.In.Lhs)
		addList(e.In.List)
	case exprBetween:
		add(&e.Between.Lhs, &e.Between.Lo, &e.Between.Hi)
	case exprCase:
		if e.Case.Operand != nil {
			add(e.Case.Operand)
		}
		for i := range e.Case.Whens {
			add(&e.Case.Whens[i].Cond, &e.Case.Whens[i].Result)
		}
		if e.Case.Els != nil {
			add(e.Case.Els)
		}
	case exprFuncCall:
		add(e.FuncCall.Args...)
		if e.FuncCall.Filter != nil {
			add(e.FuncCall.Filter)
		}
	case exprInSubquery:
		add(&e.InSubquery.Lhs)
	case exprQuantifiedSubquery:
		add(&e.QuantifiedSubquery.Lhs)
	case exprQuantified:
		add(&e.Quantified.Lhs, &e.Quantified.Array)
	}
	return out
}

// rexprCallsFuncDef reports whether a resolved expression calls a database's function definition
// anywhere (funcdef.go).
func rexprCallsFuncDef(node *rExpr) bool {
	if node == nil {
		return false
	}
	if node.fileDefCall() {
		return true
	}
	for _, c := range rexprChildren(node) {
		if rexprCallsFuncDef(c) {
			return true
		}
	}
	return false
}

// rexprCallsHost reports whether a resolved expression calls a preloaded host function anywhere.
func rexprCallsHost(node *rExpr) bool {
	found := false
	_ = walkIndexExprHostFuncs(node, func(*rExpr, int) error {
		found = true
		return nil
	})
	return found
}

// admitGeneratedExpr admits column ci's generation expression against table
// (generated-columns.md §2), in PostgreSQL's order: the structural pre-walk; name and type
// resolution (42703, operator errors); a reference to a generated column (42P17); immutability
// (42P17); a virtual column's user-defined function or type (0A000); a stored column's host
// functions, recorded on ge (42P17 without a component identity); the timezone narrowing (0A000)
// and the assignment type (42804). table holds every column of the statement's end shape, so a
// later column is in scope.
func (db *engine) admitGeneratedExpr(table *catTable, ci int) error {
	col := &table.Columns[ci]
	ge := col.Generated
	if err := rejectGeneratedStructure(ge.Expr, db.hostRegistry()); err != nil {
		return err
	}
	s := singleScope(db, rawGeneratedTable(table))
	pt := &paramTypes{indexContext: true}
	var node *rExpr
	var rt resolvedType
	scalar := col.Type.isScalar()
	if scalar {
		sty := col.Type.ScalarTy()
		n, r, err := resolve(s, ge.Expr, &sty, &aggCtx{collecting: false}, pt)
		if err != nil {
			return err
		}
		// A host value would store through a registered assignment or implicit cast (host-types.md
		// §5.2) — a host function call, which the narrowing below refuses (0A000).
		n, r, _ = hostAssignToScalar(s, n, r, sty, nil)
		node, rt = n, r
	} else {
		n, err := resolveContainerDefault(s, col.Type, col.Name, ge.Expr, &aggCtx{collecting: false}, pt)
		if err != nil {
			return err
		}
		node = n
	}
	for _, r := range checkReferencedColumns(ge.Expr, table.Columns) {
		if table.Columns[r].Generated != nil {
			return newError(InvalidObjectDefinition, fmt.Sprintf(
				"cannot use generated column %s in column generation expression", table.Columns[r].Name,
			)).withDetail("A generated column cannot reference another generated column.")
		}
	}
	if pt.nonimmutable {
		return newError(InvalidObjectDefinition, "generation expression is not immutable")
	}
	// A virtual column may use no user-defined function or type (§2.3 step 5).
	if isVirtual(col) {
		if rexprCallsHost(node) || rexprCallsFuncDef(node) {
			return newError(FeatureNotSupported, "generation expression uses user-defined function").
				withDetail("Virtual generated columns that make use of user-defined functions are not yet supported.")
		}
		if db.exprUsesUserType(&ge.Expr, table.Columns) {
			return newError(FeatureNotSupported, "generation expression uses user-defined type").
				withDetail(virtualUDTDetail)
		}
	}
	// A stored column's host functions are recorded under the index rule (builtin-registration.md §7
	// step 7a): immutable and with a component identity (each 42P17), one dependency per signature.
	var deps []hostFuncDep
	if err := collectHostDeps(node, db.hostRegistry(), true, "a column generation expression", &deps); err != nil {
		return err
	}
	sortHostDeps(deps)
	ge.HostDeps = deps
	if !pt.timezoneDeps.empty() {
		return newError(FeatureNotSupported, "a time zone dependency in a column generation expression is not supported yet")
	}
	if scalar {
		sty := col.Type.ScalarTy()
		if !assignableTo(rt, sty) {
			return assignmentError(fmt.Sprintf(
				"column %s is of type %s but default expression is of type %s",
				col.Name, sty.CanonicalName(), rtName(rt),
			))
		}
	}
	return nil
}

// resolveGeneratedExprs resolves the generation expressions a write statement computes, one slot
// per column (nil for an ordinary column, or a generated one need leaves out). Each resolves
// against the table's own columns, as admitted. An unparsable stored expression is XX003
// (generated-columns.md §9) — only for a column the statement computes.
func (db *engine) resolveGeneratedExprs(table *catTable, need []bool, ptypes *paramTypes) ([]*rExpr, error) {
	out := make([]*rExpr, len(table.Columns))
	s := singleScope(db, rawGeneratedTable(table))
	for i := range table.Columns {
		col := &table.Columns[i]
		ge := col.Generated
		// A write computes a virtual column only to check its NOT NULL (§3.1 step 3).
		if ge == nil || (need != nil && !need[i]) || (isVirtual(col) && !col.NotNull) {
			continue
		}
		if ge.Unparsed {
			return nil, unparsableGeneratedError(table.Name, col.Name)
		}
		if err := s.bindStored(ge.HostDeps); err != nil {
			return nil, err
		}
		var node *rExpr
		if col.Type.isScalar() {
			sty := col.Type.ScalarTy()
			n, _, err := resolve(s, ge.Expr, &sty, &aggCtx{collecting: false}, ptypes)
			if err != nil {
				return nil, err
			}
			node = n
		} else {
			n, err := resolveContainerAssignTy(s, col.Type, col.Name, ge.Expr, &aggCtx{collecting: false}, ptypes)
			if err != nil {
				return nil, err
			}
			node = n
		}
		// Reopen soundness (builtin-registration.md §7 step 7a): every host call must match a
		// dependency recorded with the column, else XX002 before the write mutates anything.
		if err := verifyGeneratedHostDeps(table.Name, col.Name, node, db.hostRegistry(), ge.HostDeps); err != nil {
			return nil, err
		}
		out[i] = node
	}
	return out, nil
}

// verifyGeneratedHostDeps is verifyCheckHostDeps for a stored generated column (builtin-registration.md
// §7 step 7a): a host call whose registration no longer matches the column's recorded dependencies is
// XX002. Only a write computing the column resolves its expression, so reads never reach it.
func verifyGeneratedHostDeps(table, column string, node *rExpr, reg *hostRegistry, deps []hostFuncDep) error {
	if call := staleHostCall(node, reg, deps); call != "" {
		return newError(CollationVersionMismatch, "generated column "+column+" of table "+table+
			" depends on host function "+call+" whose registered component/version no longer matches the file;"+
			" the column must be recomputed")
	}
	return nil
}

// computeGenerated computes each stored generated column's resolved expression (generated[i], read
// only where column i is generated — a caller may pass the INSERT default slots) over row in column
// order, coercing each result to its column's type and typmod (generated-columns.md §3.1 step 2).
// row holds the built base row; a stored generated slot is overwritten, a virtual one stays NULL.
// Then the generated columns' NOT NULL (§3.1 step 3), in column order, before the first base-column
// violation nullCol already holds (-1 for none): a stored column's computed value, a virtual
// column's expression evaluated over the row (an error propagates). The first NULL becomes the
// returned nullCol.
func (db *engine) computeGenerated(columns []catColumn, colTypes []colType, generated []*rExpr, row storedRow, rng *stmtRng, meter *costMeter, relation string, nullCol int) (int, error) {
	any := false
	for i := range generated {
		if generated[i] != nil && columns[i].Generated != nil {
			any = true
			break
		}
	}
	if !any {
		return nullCol, nil
	}
	if err := meter.Checkpoint(); err != nil {
		return nullCol, err
	}
	env := &evalEnv{exec: db, rng: rng}
	for i, g := range generated {
		col := &columns[i]
		if g == nil || col.Generated == nil || isVirtual(col) {
			continue
		}
		v, err := g.eval(row, env, meter)
		if err != nil {
			return nullCol, err
		}
		if v.kind == ValNull {
			row[i] = NullValue()
		} else {
			cv, err := coerceForStore(v, colTypes[i], columnTypmod(col), false, col.Name, db.meteredInputZone(meter))
			if err != nil {
				return nullCol, assignmentHint(stampTable(err, relation))
			}
			row[i] = cv
		}
		// A generated column of a domain type checks its computed value (domain.md §4).
		if err := db.enforceColumnDomain(col, row[i], rng, meter); err != nil {
			return nullCol, err
		}
	}
	for i, g := range generated {
		col := &columns[i]
		if nullCol >= 0 && nullCol <= i {
			break
		}
		if g == nil || col.Generated == nil || !col.NotNull {
			continue
		}
		isNull := row[i].kind == ValNull
		if isVirtual(col) {
			v, err := g.eval(row, env, meter)
			if err != nil {
				return nullCol, err
			}
			isNull = v.kind == ValNull
			if !isNull {
				if _, err := coerceForStore(v, colTypes[i], columnTypmod(col), false, col.Name, db.meteredInputZone(meter)); err != nil {
					return nullCol, assignmentHint(stampTable(err, relation))
				}
			}
		}
		if isNull {
			return i, nil
		}
	}
	return nullCol, nil
}

// generatedRecomputeSet is which generated columns an UPDATE recomputes (generated-columns.md
// §3.2): exactly the stored ones whose expression references one of the assigned columns, plus every
// virtual NOT NULL column (checked, never stored). assigned[i] marks column i a SET target. Returns
// nil when the table has no generated column the statement touches.
func generatedRecomputeSet(table *catTable, assigned []bool) []bool {
	var need []bool
	for i := range table.Columns {
		ge := table.Columns[i].Generated
		if ge == nil {
			continue
		}
		// A virtual NOT NULL column is checked on every updated row (§3.2); a virtual column is
		// otherwise never computed by a write.
		if isVirtual(&table.Columns[i]) {
			if table.Columns[i].NotNull {
				if need == nil {
					need = make([]bool, len(table.Columns))
				}
				need[i] = true
			}
			continue
		}
		for _, r := range checkReferencedColumns(ge.Expr, table.Columns) {
			if assigned[r] {
				if need == nil {
					need = make([]bool, len(table.Columns))
				}
				need[i] = true
				break
			}
		}
	}
	return need
}

// generatedInsertError is the 428C9 for an INSERT supplying a non-DEFAULT value to a generated
// column.
func generatedInsertError(column string) *EngineError {
	return newError(GeneratedAlways, "cannot insert a non-DEFAULT value into column "+column).
		withDetail("Column \"" + column + "\" is a generated column.").
		noHint()
}

// generatedUpdateError is the 428C9 for an UPDATE assigning a non-DEFAULT value to a generated
// column.
func generatedUpdateError(column string) *EngineError {
	return newError(GeneratedAlways, "column "+column+" can only be updated to DEFAULT").
		withDetail("Column \"" + column + "\" is a generated column.").
		noHint()
}

// checkFkGeneratedActions rejects a foreign key whose referencing columns include a generated column
// with an action that writes them (generated-columns.md §2, "Foreign keys"): ON UPDATE CASCADE /
// SET NULL / SET DEFAULT and ON DELETE SET NULL / SET DEFAULT are 42601, PostgreSQL's rule.
func checkFkGeneratedActions(table *catTable, local []int, onDelete, onUpdate fkAction) error {
	if !slices.ContainsFunc(local, func(i int) bool { return table.Columns[i].Generated != nil }) {
		return nil
	}
	if onUpdate == fkCascade || onUpdate == fkSetNull || onUpdate == fkSetDefault {
		return newError(SyntaxError, "invalid ON UPDATE action for foreign key constraint containing generated column")
	}
	if onDelete == fkSetNull || onDelete == fkSetDefault {
		return newError(SyntaxError, "invalid ON DELETE action for foreign key constraint containing generated column")
	}
	return nil
}

// generatedReaderOf is the first generated column (in column order) whose expression references
// column ci, or -1.
func generatedReaderOf(table *catTable, ci int) int {
	for i := range table.Columns {
		if g := table.Columns[i].Generated; g != nil && slices.Contains(checkReferencedColumns(g.Expr, table.Columns), ci) {
			return i
		}
	}
	return -1
}

// insertTargetedError is the 428C9 for an INSERT target column that only takes DEFAULT: a stored
// generated column (generated-columns.md §3.1) or a GENERATED ALWAYS identity column
// (sequences.md §13.3).
func insertTargetedError(col *catColumn) *EngineError {
	if col.Generated != nil {
		return generatedInsertError(col.Name)
	}
	return newGeneratedAlwaysInsert(col.Name)
}

// ============================================================================
// Virtual generated columns (generated-columns.md §2, §5).
// ============================================================================

// isVirtual reports whether col is a virtual generated column.
func isVirtual(col *catColumn) bool {
	return col.Generated != nil && col.GeneratedVirtual
}

// isVirtualAt reports whether flat column idx of s is a virtual generated column — a reference to it
// resolves to its expansion (generated-columns.md §5.1), never to its (always-NULL) slot.
func isVirtualAt(s *scope, idx int) bool {
	return isVirtual(s.columnAt(idx))
}

// rawGeneratedTable is table with every generated column marked stored: the scope a generation
// expression is admitted and computed against resolves a reference to a generated column as the
// column itself, never as an expansion (generated-columns.md §2.3 step 2), so a reference is caught
// by the 42P17 rule instead of expanding (or recursing, for a self-reference).
func rawGeneratedTable(table *catTable) *catTable {
	if !slices.ContainsFunc(table.Columns, func(c catColumn) bool { return isVirtual(&c) }) {
		return table
	}
	t := *table
	t.Columns = slices.Clone(table.Columns)
	for i := range t.Columns {
		t.Columns[i].GeneratedVirtual = false
	}
	return &t
}

// nullPropagating reports whether a generation expression is null-propagating
// (generated-columns.md §5.3): NULL whenever every column it reads is NULL, by a conservative
// syntactic rule.
func nullPropagating(e *exprNode) bool {
	switch e.Kind {
	case exprColumn, exprQualifiedColumn:
		return true
	case exprCast:
		return nullPropagating(&e.Cast.Inner)
	case exprUnary:
		return e.Unary.Op == opNeg && nullPropagating(&e.Unary.Operand)
	case exprBinary:
		switch e.Binary.Op {
		case opAdd, opSub, opMul, opDiv, opMod, opEq, opNe, opLt, opGt, opLe, opGe:
			return nullPropagating(&e.Binary.Lhs) || nullPropagating(&e.Binary.Rhs)
		}
	}
	return false
}

// virtualNullExtensionError is the 0A000 for a virtual column read on a NULL-extendable relation
// that the expansion cannot guard (generated-columns.md §5.3).
func virtualNullExtensionError(column string) error {
	return newError(FeatureNotSupported, fmt.Sprintf(
		"cannot read virtual generated column \"%s\" of a relation an outer join may NULL-extend", column,
	)).hinted("Declare a NOT NULL column on the table, or read the column below the join.")
}

// relAt is the relation of s whose flat range holds idx (the first, as columnAt).
func relAt(s *scope, idx int) *scopeRel {
	for i := range s.rels {
		r := &s.rels[i]
		if idx >= r.offset && idx < r.offset+len(r.table.Columns) {
			return r
		}
	}
	panic("a resolved flat column index is always in range")
}

// groupKeyNames is the flat index a GROUP BY key's canonical AST names when it is a bare or
// qualified column of this scope, else -1 — so `GROUP BY t.b` and a select-list `b` name one key
// (generated-columns.md §5.4).
func groupKeyNames(s *scope, e exprNode) int {
	var r resolved
	var err error
	switch e.Kind {
	case exprColumn:
		r, err = s.resolveBare(e.Column)
	case exprQualifiedColumn:
		r, err = s.resolveQualified(e.Qualifier, e.Column)
	default:
		return -1
	}
	if err != nil || r.level != 0 || r.layered {
		return -1
	}
	return r.index
}

// resolveVirtualColumn resolves a reference to the virtual generated column at flat idx of the
// scope level hops out (generated-columns.md §5): its generation expression over the same relation
// instance, coerced to the column's type and typmod (§5.2), guarded on a NULL-extendable relation
// (§5.3), under the grouping rule (§5.4).
func resolveVirtualColumn(s *scope, ag *aggCtx, level, idx int, name string) (*rExpr, resolvedType, error) {
	anc := s.ancestor(level)
	rel := relAt(anc, idx)
	table := rel.catalogTable()
	col := &table.Columns[idx-rel.offset]
	ge := col.Generated
	if ge.Unparsed {
		return nil, resolvedType{}, unparsableGeneratedError(table.Name, col.Name)
	}
	snap := s.catalog.readSnap()
	colRT := resolvedTypeOfCol(col.Type, snap)
	// The grouping rule (§5.4): a GROUP BY key naming the column reads its slot; otherwise the
	// column is groupable only through its table's primary key.
	sub := &aggCtx{}
	if level == 0 && ag != nil && ag.collecting {
		for p, gk := range ag.groupKeyExprs {
			if gk != nil && groupKeyNames(s, gk.canon) == idx {
				return &rExpr{kind: reColumn, index: p}, gk.ty, nil
			}
		}
		pkGrouped := len(table.PK) > 0 && rel.cte == nil
		for _, o := range table.PK {
			if !slices.Contains(ag.groupKeys, rel.offset+o) {
				pkGrouped = false
			}
		}
		if !pkGrouped {
			return nil, resolvedType{}, groupingErrorColumn(name)
		}
		sub = &aggCtx{collecting: true, groupKeys: ag.groupKeys, groupKeyExprs: ag.groupKeyExprs}
	}
	// The body: the relation alone, at its own offset, under its catalog names.
	body := &scope{
		catalog:       s.catalog,
		allowSubquery: true,
		parent:        anc.parent,
		ctes:          anc.ctes,
		grouped:       anc.grouped,
		groupKeys:     anc.groupKeys,
		rels:          []scopeRel{{label: table.Name, table: table, offset: rel.offset, db: rel.db}},
	}
	// Virtual expressions admit only built-ins. Keep that selection even
	// when a later registration is a better match for the same SQL.
	if err := body.bindStored(nil); err != nil {
		return nil, resolvedType{}, err
	}
	tm := columnTypmod(col)
	ct := resolveColType(col.Type, snap.types, snap.enums)
	var guard *exprNode
	if rel.nullable && !nullPropagating(&ge.Expr) {
		for i := range table.Columns {
			c := &table.Columns[i]
			if c.NotNull && !isVirtual(c) {
				guard = &exprNode{Kind: exprColumn, Column: c.Name}
				break
			}
		}
		if guard == nil {
			return nil, resolvedType{}, virtualNullExtensionError(col.Name)
		}
	}
	var node, test *rExpr
	var rt resolvedType
	err := atDepth(body, level, func(bs *scope) error {
		var err error
		if col.Type.isScalar() {
			sty := col.Type.ScalarTy()
			node, rt, err = resolve(bs, ge.Expr, &sty, sub, &paramTypes{})
		} else {
			node, err = resolveContainerAssignTy(bs, col.Type, col.Name, ge.Expr, sub, &paramTypes{})
			rt = colRT
		}
		if err != nil {
			return err
		}
		if guard != nil {
			test, _, err = resolve(bs, *guard, nil, sub, &paramTypes{})
		}
		return err
	})
	if err != nil {
		return nil, resolvedType{}, err
	}
	if !resolvedTypeEqual(rt, colRT) || tm != (typmod{}) {
		node = &rExpr{kind: reAssignCoerce, operand: node, assignTy: &ct, assignTm: tm, assignCol: col.Name}
	}
	if test != nil {
		isNull := &rExpr{kind: reIsNull, operand: test}
		node = &rExpr{kind: reCase, caseArms: []rCaseArm{{cond: isNull, result: &rExpr{kind: reConstNull}}}, caseEls: node}
	}
	return node, colRT, nil
}

// atDepth runs f in top as seen from level scopes below it: each intermediate scope has no
// relations, so a name binds in top as a correlated reference level hops out.
func atDepth(top *scope, level int, f func(*scope) error) error {
	if level == 0 {
		return f(top)
	}
	return atDepth(&scope{parent: top, catalog: top.catalog, bindings: top.bindings, allowSubquery: true}, level-1, f)
}

// virtualColumnAST is a qualified reference to the column at flat idx (its relation's label and the
// column's name), for a key a `*` ordinal names (generated-columns.md §5.4).
func virtualColumnAST(s *scope, idx int) exprNode {
	rel := relAt(s, idx)
	return exprNode{Kind: exprQualifiedColumn, Qualifier: rel.label, Column: rel.table.Columns[idx-rel.offset].Name}
}

// virtualUDTDetail is PostgreSQL's detail for a virtual column's user-defined type
// (generated-columns.md §2.1).
const virtualUDTDetail = "Virtual generated columns that make use of user-defined types are not yet supported."

// typeHasUserType reports whether a column type is or contains (as an array element) a
// user-defined type — a composite or an enum. A domain is the column's Domain use, checked by the
// caller.
func typeHasUserType(ty dataType) bool {
	switch {
	case ty.Comp != nil, ty.Enum != nil:
		return true
	case ty.Array != nil:
		return typeHasUserType(*ty.Array)
	}
	return false
}

// checkVirtualColumnType is a virtual generated column's type check (generated-columns.md §2.1,
// PostgreSQL's CheckAttributeType with its virtual flag): a domain is 0A000; a composite recurses
// into its fields (by field name), an array into its element, a range into its subtype; then a
// composite or enum is 0A000.
func (db *engine) checkVirtualColumnType(name string, ty dataType, domain *domainUse) error {
	if domain != nil {
		return newError(FeatureNotSupported, fmt.Sprintf("virtual generated column \"%s\" cannot have a domain type", name))
	}
	switch {
	case ty.Comp != nil:
		if ct := db.compositeType(ty.Comp.Name); ct != nil {
			for i := range ct.Fields {
				f := &ct.Fields[i]
				if err := db.checkVirtualColumnType(f.Name, f.Type, f.Domain); err != nil {
					return err
				}
			}
		}
	case ty.Array != nil:
		if err := db.checkVirtualColumnType(name, *ty.Array, nil); err != nil {
			return err
		}
	case ty.Range != nil:
		if err := db.checkVirtualColumnType(name, *ty.Range, nil); err != nil {
			return err
		}
	}
	if ty.Comp != nil || ty.Enum != nil {
		return newError(FeatureNotSupported, fmt.Sprintf("virtual generated column \"%s\" cannot have a user-defined type", name)).
			withDetail(virtualUDTDetail)
	}
	return nil
}

// typeNameIsUser reports whether a type name (`mood`, `mood[]`, a domain) names a user-defined type.
func (db *engine) typeNameIsUser(name string) bool {
	base := strings.TrimRight(name, "[]")
	snap := db.readSnap()
	// A host type is not a user-defined type here: it is the environment's, like a built-in
	// (host-types.md §4).
	ut, ok := snap.userType(base)
	return ok && ut.Host == nil || snap.domain(base) != nil
}

// exprUsesUserType reports whether a virtual generation expression reaches a user-defined type
// (generated-columns.md §2.3 step 5): a reference to a column of one (or of a domain), or a cast or
// typed literal to one.
func (db *engine) exprUsesUserType(e *exprNode, columns []catColumn) bool {
	hit := false
	switch e.Kind {
	case exprColumn, exprQualifiedColumn:
		for i := range columns {
			if columns[i].Name == e.Column {
				hit = columns[i].Domain != nil || typeHasUserType(columns[i].Type)
				break
			}
		}
	case exprCast:
		hit = db.typeNameIsUser(e.Cast.TypeName)
	case exprTypedLiteral:
		hit = db.typeNameIsUser(e.TypeLitName)
	}
	if hit {
		return true
	}
	for _, c := range generatedExprChildren(e) {
		if db.exprUsesUserType(c, columns) {
			return true
		}
	}
	return false
}

// virtualUseError is the 0A000 for persisting a value derived from a virtual generated column
// (generated-columns.md §2.2): what is `primary keys`, `unique constraints`, `indexes`, or `foreign
// key constraints`.
func virtualUseError(what string) error {
	return newError(FeatureNotSupported, what+" on virtual generated columns are not supported")
}

// readsVirtual reports whether e reads a virtual generated column of columns.
func readsVirtual(e exprNode, columns []catColumn) bool {
	for _, i := range checkReferencedColumns(e, columns) {
		if isVirtual(&columns[i]) {
			return true
		}
	}
	return false
}

// anyVirtual reports whether any of the column ordinals names a virtual generated column.
func anyVirtual(columns []catColumn, ordinals []int) bool {
	for _, c := range ordinals {
		if isVirtual(&columns[c]) {
			return true
		}
	}
	return false
}

// virtualAlterError is a 0A000 refusing an ALTER COLUMN form on a virtual generated column, with
// PostgreSQL's detail (generated-columns.md §6.2, §6.3).
func virtualAlterError(message, column, table string) error {
	return newError(FeatureNotSupported, message).
		withDetail(fmt.Sprintf("Column \"%s\" of relation \"%s\" is a virtual generated column.", column, table))
}

// checkGeneratedRetype is ALTER COLUMN … TYPE of a generated column (generated-columns.md §6.4): its
// expression must coerce to target's type by the assignment rule, else 42804, PostgreSQL's message.
func (db *engine) checkGeneratedRetype(table *catTable, ci int, target *catColumn) error {
	ge := target.Generated
	if ge.Unparsed {
		return unparsableGeneratedError(table.Name, target.Name)
	}
	t := *rawGeneratedTable(table)
	t.Columns = slices.Clone(t.Columns)
	t.Columns[ci] = *target
	t.Columns[ci].GeneratedVirtual = false
	s := singleScope(db, &t)
	if err := s.bindStored(ge.HostDeps); err != nil {
		return err
	}
	pt := &paramTypes{indexContext: true}
	mismatch := func() error {
		return newError(DatatypeMismatch, fmt.Sprintf(
			"generation expression for column %s cannot be cast automatically to type %s",
			target.Name, target.Type.CanonicalName(),
		)).noHint()
	}
	var node *rExpr
	if target.Type.isScalar() {
		sty := target.Type.ScalarTy()
		n, rt, err := resolve(s, ge.Expr, &sty, &aggCtx{}, pt)
		if err != nil {
			return err
		}
		if !assignableTo(rt, sty) {
			return mismatch()
		}
		node = n
	} else {
		n, err := resolveContainerAssignTy(s, target.Type, target.Name, ge.Expr, &aggCtx{}, pt)
		if err != nil {
			if ee, ok := err.(*EngineError); ok && ee.State == DatatypeMismatch {
				return mismatch()
			}
			return err
		}
		node = n
	}
	if len(ge.HostDeps) == 0 && !rexprCallsHost(node) && !rexprCallsFuncDef(node) {
		return nil
	}
	// The stored values keep the implementations that computed them, so the recorded ones must still
	// be registered (XX002 otherwise). Re-collect the dependencies after coercion
	// to the new result type (builtin-registration.md §7 step 7a).
	if f, _ := staleHostDep(db.hostRegistry(), ge.HostDeps); f != "" {
		return newError(CollationVersionMismatch, "generated column "+target.Name+" of table "+table.Name+
			" depends on host function "+f+" whose registered component/version no longer matches the file; the column must be recomputed")
	}
	var deps []hostFuncDep
	if err := collectHostDeps(node, db.hostRegistry(), true, "a column generation expression", &deps); err != nil {
		return err
	}
	sortHostDeps(deps)
	g := *ge
	g.HostDeps = deps
	target.Generated = &g
	return nil
}

// checkVirtualNotNull verifies the NOT NULL of the virtual generated columns at checks (end-state
// ordinals, ascending) over every end-state row of an ALTER TABLE (generated-columns.md §4.1): the
// rewritten rows when the table was rewritten, else the stored rows. A NULL expansion is 23502.
func (db *engine) checkVirtualNotNull(table *catTable, checks []int, dbScope *string, storeName string, rewritten []entry, meter *costMeter) error {
	s := singleScope(db, table)
	nodes := make([]*rExpr, len(checks))
	for k, i := range checks {
		node, _, err := collectColumn(s, &aggCtx{}, i, table.Columns[i].Name)
		if err != nil {
			return err
		}
		nodes[k] = node
	}
	store := db.lkpStoreScoped(dbScope, storeName)
	rows := rewritten
	if rows == nil {
		mask := make([]bool, len(table.Columns))
		for i := range mask {
			mask[i] = true
		}
		scanned, pages, slabs, err := store.ScanWithUnits(mask)
		if err != nil {
			return err
		}
		meter.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
		rows = scanned
	}
	env := &evalEnv{exec: db, rng: db.session.statementRng()}
	for _, e := range rows {
		if err := meter.Step(); err != nil {
			return err
		}
		if rewritten == nil {
			meter.Charge(costs.StorageRowRead)
		}
		row, err := store.resolveInlineColumns(e.Row)
		if err != nil {
			return err
		}
		for k, node := range nodes {
			v, err := node.eval(row, env, meter)
			if err != nil {
				return err
			}
			if v.IsNull() {
				return newNotNullViolation(table.Columns[checks[k]].Name)
			}
		}
	}
	return nil
}

// collectVirtualFunctionPrivs adds the functions called by the virtual generated columns of every
// table a statement reads or writes — directly, or inside a view body it reads (transitively) — to its
// privilege requirements (generated-columns.md §5.6): a reference evaluates the expression, so EXECUTE
// is the statement's, as for a view body. Every virtual column of such a table counts, referenced or
// not, which keeps the check static.
func (db *engine) collectVirtualFunctionPrivs(req *privReq) {
	relations := append([]relationRef(nil), req.relations...)
	for _, t := range req.tables {
		if t.priv == PrivInsert || t.priv == PrivUpdate || t.priv == PrivDelete {
			relations = append(relations, relationRef{name: t.name})
		}
	}
	var throughViews []relationRef
	db.walkReadViews(append([]relationRef(nil), relations...), func(_ *viewDef, body *privReq) bool {
		throughViews = append(throughViews, body.relations...)
		return false
	})
	relations = append(relations, throughViews...)
	locals := map[string]bool{}
	seen := map[string]bool{}
	for _, ref := range relations {
		var table *catTable
		if ref.db == nil {
			table, _ = db.lkpTable(ref.name)
		} else if snap := db.snapForScope(*ref.db); snap != nil {
			table, _ = snap.table(ref.name)
		}
		if table == nil || seen[table.Name] {
			continue
		}
		seen[table.Name] = true
		for i := range table.Columns {
			c := &table.Columns[i]
			if isVirtual(c) && !c.Generated.Unparsed {
				collectExprPrivs(&c.Generated.Expr, req, locals)
			}
		}
	}
}
