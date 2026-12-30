package jed

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Name/expression resolution — the parser-AST → resolved-expression (rExpr) pass. This file holds the
// resolution scope for multi-table FROM (scopeRel/scope and resolveBare/resolveQualified/columnAt),
// parameter-type inference (paramTypes/bindParams), projection & ORDER BY resolution
// (resolveProjections/outputName/orderAliasMatch), the master resolve() dispatcher over expression
// nodes, binary-operator resolution (resolveBinary/resolveOperandPair and the gcd/lcm helpers), and
// collation derivation (deriveCollation/combineDeriv). Function-call overload resolution lives in
// resolve_func.go.

// ============================================================================
// Resolution scope (multi-table FROM — spec/design/grammar.md §15).
//
// A scope is the ordered list of relations a SELECT's FROM clause puts in scope, each
// carrying the flat COLUMN OFFSET at which its columns begin in the concatenated (joined)
// row. A resolved column reference bakes a single flat index offset+local into reColumn, so
// the joined row is just each relation's row concatenated in FROM order and the evaluator is
// unchanged. A single-table SELECT / UPDATE / DELETE is a one-relation scope (offset 0).
//
// NOTE (forward-compat): the scope keys resolution ONLY on column name and type — never on a
// column's NotNull / PrimaryKey flags. A column on the nullable side of a future outer join
// is NULL-extended at runtime regardless of its declared nullability (grammar.md §15).
// ============================================================================

// scopeRel is one relation in a FROM scope: its label (alias, else table name — the exact
// name, matched byte-exactly), the table, and the flat offset of its first column. A
// qualifierOnly relation is visible ONLY to qualified references — the RETURNING old/new
// row-version pseudo-relations (grammar.md §32): bare-column resolution skips it (no new
// ambiguity), every other statement never builds one.
type scopeRel struct {
	label         string
	table         *catTable
	offset        int
	qualifierOnly bool
	// db is the relation's explicit database qualifier (attached-databases.md §3), carried from the
	// tableRef so the store is re-looked-up in the right database at exec (a store is resolved by name
	// per-access, recon). nil for a bare (implicit-scope) name — then the scoped funnels fall through
	// to the temp-first walk, so this is behavior-neutral for every unqualified query.
	db *string
	// cte is non-nil (pointing to the index into the statement's CTE list — spec/design/cte.md)
	// when this relation is a reference to a CTE rather than a base table: its table is the
	// binding's synthetic relation and exec delivers its rows from the cteCtx. nil for a base
	// table / SRF / pseudo-relation.
	cte *int
	// base is the original catalog table for a base relation. A FROM column alias list
	// relabels table for the query, but stored definitions still bind against base.
	base *catTable
	// view is the view this relation is a reference to (spec/design/views.md §4), else "". A traced
	// view body records the columns resolved against it, so re-validation after CREATE OR REPLACE
	// VIEW can tell whether a dependent binds a column the replacement appended (§8).
	view string
	// layer is the target of a write through a view (spec/design/views.md §15.2): the names this
	// relation exposes are the layer's columns, not table's, and each resolves through the layer to a
	// base column or a read-only select item. table stays the base table, so flat indices keep the
	// base row's layout. Nil for every other relation.
	layer *writeLayer
	// viewBody marks the FROM item of a view body a write through the view resolves (layerBodyScope):
	// its layer is what the item exposes, not the statement's target.
	viewBody bool
	// nullable is whether an outer join of this relation's FROM may NULL-extend it
	// (spec/design/grammar.md §15 "Whole-row references"). A whole-row reference to a NULL-extendable
	// relation is NULL on a NULL-extended row, read off one of its NOT NULL columns.
	nullable bool
	// absent marks a RETURNING version the statement never has (rowVersions): every virtual generated
	// column and computed view column of it reads NULL (generated-columns.md §5.3).
	absent bool
	// rowNames retains a view's whole-row field names under a column alias list.
	rowNames []string
	// aliasedJoin marks an aliased parenthesized join (`(t JOIN u ON …) j`), a join the hint walk
	// skips as a candidate; joinInner are its inner relations, which it visits in the join's place as
	// hidden ones (spec/design/error-fields.md §11.8). Hint-only: never read by resolution.
	aliasedJoin bool
	joinInner   []unseenRel
}

func (r *scopeRel) catalogTable() *catTable {
	if r.base != nil {
		return r.base
	}
	return r.table
}

// resolved is how a column reference resolved against the scope CHAIN (spec/design/grammar.md
// §26): level==0 is a LOCAL column of this query (a flat index into the joined row); level>=1
// is a correlated OUTER reference to an enclosing query (level hops outward, index the flat
// column index within that ancestor's row).
type resolved struct {
	level int
	index int
	// layered marks column col of the layered relation rel (a write through a view, views.md
	// §15.2), found level scopes out; index is then unused. Resolved to an expression by
	// resolveLayerRef.
	layered bool
	rel     int
	col     int
}

// scope is the relations a query's FROM clause puts in scope, in FROM order, plus the enclosing
// scope chain (for correlated references) and the catalog (so a subquery's own FROM resolves).
type scope struct {
	// A stored expression sees only the overloads it selected at admission.
	bindings *hostRegistry
	rels     []scopeRel
	// parent is the enclosing query's scope, for correlated resolution (nil at top level).
	parent *scope
	// catalog lets a subquery's inner FROM tables be looked up during planning.
	catalog *engine
	// allowSubquery is true inside a SELECT (and its nested subqueries), false for UPDATE/DELETE
	// (a subquery there is 0A000 this slice).
	allowSubquery bool
	// ctes is the statement's CTE bindings visible here (spec/design/cte.md §2). Inherited
	// DIRECTLY down into nested scopes (a subquery sees the same ctes), NOT via the parent chain —
	// so CTE lookup never counts as a correlation level. Empty for every non-WITH statement.
	ctes []*cteBinding
	// merges are the USING/NATURAL merged columns (spec/design/grammar.md §15) — a bare reference
	// to a merge name resolves to its index (checked before the per-relation search, so it is never
	// the underlying copies' 42702 ambiguity). Empty except in a SELECT whose FROM has a USING join.
	merges []mergeCol
	// hidden is the flat indices SUPERSEDED by a merge — the underlying left+right copies, omitted
	// from `*` expansion (still reachable qualified) — plus the copies an unaliased parenthesized
	// join carries after its star columns. Empty unless the FROM has a USING/NATURAL join.
	hidden []int
	// subRels are the relation labels an UNALIASED parenthesized join keeps visible
	// (spec/design/grammar.md §15): `(a JOIN b ON …)` is one FROM relation, yet `a.x` and `b.*`
	// still name its inner relations. Reached only by qualified references; never physical.
	subRels []subRel
	// star is the flat indices bare `*` expands to, in order (grammar.md §15): PostgreSQL's per-join
	// layout — each USING/NATURAL join's merged columns, then its left input's remaining columns,
	// then its right input's — concatenated across comma items. Nil for a scope with no FROM join
	// planning (then `*` is every non-hidden column in FROM order).
	star []int
	// storageCollation marks a PERSISTED index expression's scope (an expression key or a
	// partial-index predicate — spec/design/collation.md §1 "Function results"): collation
	// derivation keeps the storage rule (a column, COLLATE, ||; a function result carries none), so
	// stored key bytes and partial-index membership never change meaning under the query-side
	// function propagation.
	storageCollation bool
	// hostProbes memoizes hostSlotArgs's probe of a function argument resolved against this scope,
	// keyed by its AST node (host-types.md §5.2): each argument is probed at most once per scope, so
	// nested calls resolve in quadratic, not exponential, time.
	hostProbes map[*exprNode]hostProbe
	// srfRow is the row type of the set-returning host call being resolved as a FROM-clause row
	// source (host_srf.go): a TABLE function's columns or a record function's column-definition list,
	// which the call's context describes as its result. Read only for a set function's own node.
	srfRow *resolvedType
	// hostOperandSteps memoizes, per built-in operator AST node resolved against this scope, whether
	// its operands as written declined and extensibility.md §4.2.2's step 3 then resolved it
	// (hostOperandStep), so a later resolution takes that path directly.
	hostOperandSteps map[any]bool
	// hostRegex records which tier won for a plain infix ~ in this scope.
	// The built-in tier's possible operand conversion is a separate decision.
	hostRegex map[*regexExpr]bool
	// subqueryDerivs records each scalar subquery resolved against this scope, keyed by its AST
	// node, with its output column's collation derivation (spec/design/collation.md §1 "Scalar
	// subqueries") and typmod (spec/design/create-table-as.md §2). resolve records them when it plans
	// the body, so deriveCollation / deriveTypmod — which work on the AST — can read them without
	// planning the body again. Nil until the first record (lazily allocated); a lookup always follows
	// the resolve of the same node, which overwrites any stale entry.
	subqueryDerivs map[*queryExpr]subqueryOutput
	// lateralView is set on a LATERAL FENCE only (spec/design/grammar.md §15): the empty scope a
	// parenthesized join's body is planned against when the join is not the first item of its FROM.
	// The fence hides the relations to the join's left from the body's ON clauses and non-LATERAL
	// items (PostgreSQL's lateral-only namespace entries), while this view — the prefix of those
	// relations, at the same correlation level — is what the body's LATERAL items and table
	// functions resolve against. Only a parenthesized-join body reads it; any other SELECT planned
	// against a fence strips it.
	lateralView *scope
	// lateralHit is set when a column reference resolves to one of THIS scope's relations. Read on a
	// parenthesized join's lateral prefix to learn whether the join's body correlates to the
	// relations on its left (grammar.md §15).
	lateralHit bool
	// lateralRefused is set on a LATERAL prefix whose relations are the left side of a RIGHT or FULL
	// join (PostgreSQL's p_lateral_ok = false, spec/design/grammar.md §44): a reference that resolves
	// to one of them is 42P10. A reference that passes them to an outer level is unaffected.
	lateralRefused bool
	// sharesParentLevel is set on a LATERAL prefix inside a parenthesized join's body
	// (spec/design/grammar.md §15): its parent — the fence's view — holds relations PostgreSQL places
	// in the same FROM namespace, so a bare column matching in both is ambiguous (42702), not shadowed.
	sharesParentLevel bool
	// hints is what a name-resolution hint needs beyond the visible relations (error-fields.md
	// §11.8). It never affects resolution.
	hints scopeHints
	// mergeAction is the flat slot merge_action() reads: set only on a MERGE's RETURNING scope
	// (spec/design/merge.md §7). Elsewhere (nil) the function is 42601.
	mergeAction *int
	// grouped marks this scope as GROUPED for the subqueries planned under it, with groupKeys the
	// flat input indices of its grouping keys in group-row slot order (the planner's master list,
	// functionally dependent columns included — aggregates.md §4). Set only while a collecting
	// aggCtx plans a subquery (planSubquery): the projection, HAVING, ORDER BY and window keys of a
	// grouped query evaluate over the GROUP row (keys, then aggregates), so a correlated reference
	// into this scope from such a subquery must name a grouping column — else 42803, as in
	// PostgreSQL — and reads that key's slot (resolveColumnRef). A subquery in WHERE or an aggregate
	// argument sees the flat input row (grouped is false there).
	grouped   bool
	groupKeys []int
}

// lateralFence is the fence a parenthesized join's body is planned against (spec/design/grammar.md
// §15): an empty level over parent, so the body's ON clauses and non-LATERAL items see no relation to
// the join's left, carrying view — the prefix of those relations, one scope at the same correlation
// level — for the body's LATERAL items and table functions.
func lateralFence(parent, view *scope, catalog *engine, ctes []*cteBinding) *scope {
	return &scope{parent: parent, catalog: catalog, allowSubquery: true, ctes: ctes, lateralView: view}
}

// withoutLateralView is this fence without its lateral view: the same empty level, read by a SELECT
// that is not the parenthesized join the fence was built for (§15).
func (s *scope) withoutLateralView() *scope {
	return &scope{parent: s.parent, catalog: s.catalog, allowSubquery: true, ctes: s.ctes}
}

// subqueryOutput is a scalar subquery's recorded output column (scope.subqueryDerivs): its
// derivation as seen from outside the subquery, and its typmod.
type subqueryOutput struct {
	d  deriv
	tm typmod
}

// subRel is one inner relation label of an unaliased parenthesized join (grammar.md §15): its
// table's columns live at the flat slots `slots` of the join's single FROM relation (slot k holds
// column k). rel is the owning FROM ordinal, so a partial ON scope sees only the labels of the
// relations it spans.
type subRel struct {
	label string
	table *catTable
	slots []int
	rel   int
	// aliasedJoin and joinInner are scopeRel's: an aliased parenthesized join nested in the
	// unaliased one, which the hint walk replaces by its hidden inner relations (error-fields.md
	// §11.8).
	aliasedJoin bool
	joinInner   []unseenRel
}

// subRelsWithin returns the sub-relation labels owned by FROM ordinals lo..hi inclusive.
func subRelsWithin(subs []subRel, lo, hi int) []subRel {
	var out []subRel
	for _, sr := range subs {
		if sr.rel >= lo && sr.rel <= hi {
			out = append(out, sr)
		}
	}
	return out
}

// mergeCol is a USING/NATURAL merged column (spec/design/grammar.md §15): name is the (exact)
// join column and index the flat row index a bare reference resolves to — the surviving side (the
// left column for INNER/LEFT, the right for RIGHT; FULL JOIN USING, a COALESCE, is deferred 0A000).
// Both underlying copies are recorded in the scope's hidden set.
type mergeCol struct {
	name  string
	index int
}

// singleScope is a one-relation scope with no parent (the single-table UPDATE / DELETE case).
// Subqueries ARE allowed: a correlated reference resolves to the target row via the per-row
// outer environment (the subquery's parent is this scope), an uncorrelated one folds once
// (spec/design/grammar.md §26). SELECT builds its own scope in planSelect.
func singleScope(catalog *engine, t *catTable) *scope {
	return &scope{rels: []scopeRel{{label: t.Name, table: t, offset: 0}}, catalog: catalog, allowSubquery: true}
}

// indexScope is the scope a PERSISTED index expression (an expression key or a partial-index
// predicate) resolves against: singleScope with the storage collation rule (storageCollation).
func indexScope(catalog *engine, t *catTable) *scope {
	s := singleScope(catalog, t)
	s.storageCollation = true
	return s
}

// emptyScope is the column-less scope a DEFAULT expression resolves against (constraints.md
// §2): a default may not reference a column (rejected as 0A000 by the structural pre-walk
// before resolution) and may not contain a subquery, so there are no relations and subqueries
// are disallowed.
func emptyScope(catalog *engine) *scope {
	return &scope{catalog: catalog, allowSubquery: false}
}

// returningScope is the scope a RETURNING list resolves against (grammar.md §32): the target
// table at offset 0 (bare and table-qualified references read the BASE row), plus the old/new
// row-version pseudo-relations as QUALIFIER-ONLY rels over the concatenated projection row
// [base | other]. versions.baseIsOld says which version the base row is: false for INSERT/UPDATE
// (base = the new row, `old` reads the other half), true for DELETE (base = the old row,
// `new` reads the other half) — the absent version is the all-NULL row the caller appends.
// Explicit WITH (OLD AS o, NEW AS n) aliases are installed first and hide that version's standard
// name; an unaliased default is suppressed when its label is already occupied (including by the
// target table). Explicit aliases may not collide with the target or each other (42712). A target
// alias (upsert.md §5, grammar.md §64) replaces the target's label, so the table (or view) name is no
// longer a visible qualifier — referencing it is 42P01 with the table-alias hint (error-fields.md
// §11.2).
func returningScope(catalog *engine, t *catTable, versions rowVersions, returning *returningClause, vw *viewWrite, alias *string) (*scope, error) {
	n := len(t.Columns)
	oldOffset, newOffset := n, 0
	if versions.baseIsOld {
		oldOffset, newOffset = 0, n
	}
	rels := []scopeRel{targetRel(t, vw, alias)}
	for _, explicit := range []struct {
		alias    *string
		offset   int
		presence versionPresence
	}{{returning.OldAlias, oldOffset, versions.old}, {returning.NewAlias, newOffset, versions.new}} {
		if explicit.alias != nil {
			alias := *explicit.alias
			for _, rel := range rels {
				if rel.label == alias {
					return nil, newError(DuplicateAlias, "table name "+alias+" specified more than once")
				}
			}
			rels = append(rels, versionRel(t, vw, alias, explicit.offset, explicit.presence))
		}
	}
	for _, pseudo := range []struct {
		label    string
		offset   int
		aliased  bool
		presence versionPresence
	}{{"old", oldOffset, returning.OldAlias != nil, versions.old}, {"new", newOffset, returning.NewAlias != nil, versions.new}} {
		occupied := false
		for _, rel := range rels {
			occupied = occupied || rel.label == pseudo.label
		}
		if !pseudo.aliased && !occupied {
			rels = append(rels, versionRel(t, vw, pseudo.label, pseudo.offset, pseudo.presence))
		}
	}
	return &scope{rels: rels, catalog: catalog, allowSubquery: true}, nil
}

// versionPresence says which returned rows of a statement have a row version (`old` or `new`).
type versionPresence int

const (
	versionAlways versionPresence = iota
	versionSometimes
	versionNever
)

// rowVersions is a statement's RETURNING row versions (generated-columns.md §5.3).
type rowVersions struct {
	// baseIsOld is whether the target's own row is the old version (DELETE) rather than the new one.
	baseIsOld bool
	old, new  versionPresence
}

// updateVersions and deleteVersions are the versions of an UPDATE and a DELETE.
var (
	updateVersions = rowVersions{}
	deleteVersions = rowVersions{baseIsOld: true, new: versionNever}
)

// insertVersions is the versions of an INSERT: only ON CONFLICT DO UPDATE returns a row that had one
// before.
func insertVersions(ins *insert) rowVersions {
	if ins.OnConflict != nil && ins.OnConflict.DoUpdate {
		return rowVersions{old: versionSometimes}
	}
	return rowVersions{old: versionNever}
}

// versionRel is a qualifier-only row-version relation (old / new) at flat offset over the target's
// columns — a view's columns for a write through a view.
func versionRel(t *catTable, vw *viewWrite, label string, offset int, presence versionPresence) scopeRel {
	rel := scopeRel{
		label: label, table: t, offset: offset, qualifierOnly: true,
		nullable: presence == versionSometimes, absent: presence == versionNever,
	}
	if vw != nil {
		rel.layer = vw.top
	}
	return rel
}

// targetRel is the target relation of a write's scopes at offset 0: labeled by the statement's target
// alias when given (upsert.md §5, grammar.md §64), else by the view's name for a write through a view (views.md §15.2), else by the table's
// name. The catalog name is recorded (base / view) so a reference by the hidden table or view name
// gets the table-alias hint (error-fields.md §11.2).
func targetRel(t *catTable, vw *viewWrite, alias *string) scopeRel {
	rel := scopeRel{label: t.Name, table: t, offset: 0, base: t}
	if vw != nil {
		rel.label, rel.view, rel.base, rel.layer = vw.view, vw.view, nil, vw.top
	}
	if alias != nil {
		rel.label = *alias
	}
	return rel
}

// onConflictExcludedScope is the scope a DO UPDATE's SET/WHERE resolve against
// (spec/design/upsert.md §5): the target table at offset 0 — labeled by the INSERT's AS alias when
// given — whose bare and label-qualified references read the EXISTING conflicting row, plus
// `excluded` as a QUALIFIER-ONLY relation at offset n over the combined row [existing | proposed]
// (excluded.col reads the proposed row). A target labeled `excluded` (a table so named, or AS
// excluded) keeps BOTH relations under the one label, so excluded.col is 42P09 (PostgreSQL's rule
// — resolveQualified). For an INSERT through a view (vw, views.md §15.7) both relations expose the
// view's columns over their halves of the combined row.
func onConflictExcludedScope(catalog *engine, t *catTable, vw *viewWrite, alias *string) *scope {
	n := len(t.Columns)
	excluded := scopeRel{label: "excluded", table: t, offset: n, qualifierOnly: true}
	if vw != nil {
		excluded.layer = vw.top
	}
	rels := []scopeRel{targetRel(t, vw, alias), excluded}
	return &scope{rels: rels, catalog: catalog, allowSubquery: true}
}

// outerOf lifts a parent-scope resolution into the child's frame: one more hop outward.
func outerOf(r resolved) resolved {
	r.level++
	return r
}

// resolveBare resolves a bare name in expression position: a column (resolveBareColumn) when any
// scope in the chain has one, else a WHOLE-ROW reference to a scalar function relation of that
// label (resolveScalarFuncRow) — PostgreSQL's transformColumnRef order, which tries every level for
// a column before trying the name as a relation. 42703 when neither matches.
func (s *scope) resolveBare(name string) (resolved, error) {
	r, err := s.resolveBareColumn(name)
	if err == nil {
		return r, nil
	}
	if e, ok := err.(*EngineError); !ok || e.State != UndefinedColumn {
		return resolved{}, err
	}
	if r, ok, ferr := s.resolveScalarFuncRow(name); ferr != nil || ok {
		return r, ferr
	}
	return resolved{}, err
}

// hit records a reference resolved to this scope's relation label (lateralHit), or refuses it when
// this scope is the left side of a RIGHT/FULL join — PostgreSQL's check_lateral_ref_ok, raised at the
// first matching relation (grammar.md §44).
func (s *scope) hit(label string) error {
	if err := s.refuse(label); err != nil {
		return err
	}
	s.lateralHit = true
	return nil
}

// refuse is 42P10 when this scope is the left side of a RIGHT/FULL join (hit).
func (s *scope) refuse(label string) error {
	if s.lateralRefused {
		return newError(InvalidColumnReference, "invalid reference to FROM-clause entry for table "+label).
			withDetail("The combining JOIN type must be INNER or LEFT for a LATERAL reference.")
	}
	return nil
}

// parentLevelHasColumn reports whether the fence views PostgreSQL places in this scope's FROM
// namespace (sharesParentLevel, grammar.md §15) have a visible column name, raising that namespace's
// errors in its order — outermost first: a second match is 42702, a refused first match 42P10.
func (s *scope) parentLevelHasColumn(name string) (bool, error) {
	if !s.sharesParentLevel || s.parent == nil {
		return false, nil
	}
	return s.parent.levelHasColumn(name)
}

// levelHasColumn is parentLevelHasColumn, then this scope's own columns.
func (s *scope) levelHasColumn(name string) (bool, error) {
	seen, err := s.parentLevelHasColumn(name)
	if err != nil {
		return false, err
	}
	matched := func(label string) error {
		if seen {
			return ambiguousColumn(name)
		}
		if err := s.refuse(label); err != nil {
			return err
		}
		seen = true
		return nil
	}
	for _, m := range s.merges {
		if m.name == name {
			if err := matched("unnamed_join"); err != nil {
				return false, err
			}
			break
		}
	}
	for _, r := range s.rels {
		if r.qualifierOnly {
			continue
		}
		if r.layer != nil {
			for _, c := range r.layer.columns {
				if c.Name == name {
					if err := matched(r.label); err != nil {
						return false, err
					}
				}
			}
			continue
		}
		for local, c := range r.table.Columns {
			idx := r.offset + local
			if c.Name == name && !slices.Contains(s.hidden, idx) {
				if err := matched(s.refusedLabel(&r, idx)); err != nil {
					return false, err
				}
			}
		}
	}
	return seen, nil
}

// refusedLabel is the label PostgreSQL names a relation by when a bare column idx of this scope is
// refused (hit): its label, else unnamed_join for an unaliased parenthesized join's column, else
// unnamed_subquery (an unaliased derived table).
func (s *scope) refusedLabel(r *scopeRel, idx int) string {
	if r.label != "" {
		return r.label
	}
	for _, sr := range s.subRels {
		if slices.Contains(sr.slots, idx) {
			return "unnamed_join"
		}
	}
	return "unnamed_subquery"
}

// resolveScalarFuncRow resolves a bare name that labels a scalar set-returning function's relation
// as a whole-row reference to it (spec/design/functions.md §10): a scalar function's row IS its one
// column, so `SELECT e FROM jsonb_array_elements(…) AS e` reads the element (PostgreSQL's
// makeWholeRowVar for a scalar function). The nearest relation of that label wins; a nearer relation
// of any other kind (a record whole-row reference) is not a match here.
func (s *scope) resolveScalarFuncRow(name string) (resolved, bool, error) {
	w, ok, err := s.resolveWholeRow(name)
	if err != nil {
		// A record reference's own refusal (no NOT NULL column) is the record path's to raise.
		if e, isEngine := err.(*EngineError); isEngine && e.State == FeatureNotSupported {
			return resolved{}, false, nil
		}
		return resolved{}, false, err
	}
	if !ok || !w.scalar {
		return resolved{}, false, nil
	}
	return w.col, true, nil
}

// isRecordWholeRow reports whether a bare name is a RECORD whole-row reference here rather than a
// column: no column of the name is in scope, and it labels a FROM relation (spec/design/grammar.md
// §15 "Whole-row references"). A scalar function relation's whole-row reference is its column, so
// not this.
func (s *scope) isRecordWholeRow(name string) bool {
	_, err := s.resolveBareColumn(name)
	if e, ok := err.(*EngineError); !ok || e.State != UndefinedColumn {
		return false
	}
	w, ok, werr := s.resolveWholeRow(name)
	return werr == nil && ok && !w.scalar && !w.fieldsOnly && w.unreadable == nil
}

// wholeRow is a whole-row reference resolved against the scope chain (resolveWholeRow). A scalar one
// is a scalar function relation's row: its one column, col. Otherwise it is a record of fields, in
// column order; when presence is set the relation may be NULL-extended: the reference is NULL on a
// row where that NOT NULL column is NULL, as PostgreSQL's whole-row value of a NULL-extended
// relation is.
type wholeRow struct {
	scalar   bool
	col      resolved
	fields   []wholeRowField
	presence *resolved
	// unreadable is the 0A000 of the record of a relation that may be NULL-extended and has no NOT NULL
	// column to tell a NULL-extended row by. Its fields are readable.
	unreadable error
	// fieldsOnly marks the FROM item of a view body during a write through the view: its fields are
	// columns, but it has no whole-row value.
	fieldsOnly bool
}

// wholeRowField is one field of a record whole-row reference: its name in the record (a base table's
// catalog column name) and its column. The name the relation EXPOSES is the column's (columnOf).
type wholeRowField struct {
	name string
	col  resolved
}

// outer lifts a parent-scope resolution into the child's frame (outerOf).
func (w wholeRow) outer() wholeRow {
	if w.scalar {
		return wholeRow{scalar: true, col: outerOf(w.col)}
	}
	fields := make([]wholeRowField, len(w.fields))
	for i, f := range w.fields {
		fields[i] = wholeRowField{name: f.name, col: outerOf(f.col)}
	}
	out := wholeRow{fields: fields, unreadable: w.unreadable, fieldsOnly: w.fieldsOnly}
	if w.presence != nil {
		p := outerOf(*w.presence)
		out.presence = &p
	}
	return out
}

// resolveWholeRow resolves a bare name that labels a FROM relation as a WHOLE-ROW reference to it
// (spec/design/grammar.md §15 "Whole-row references", PostgreSQL's makeWholeRowVar): a scalar
// function's row is its one column; any other relation's is a record of the columns `rel.*` would
// expand to, using catalog names for base tables and views. Searched THIS scope, then outward
// (nearest wins). A relation an outer join may NULL-extend reads its NULL-extended rows off a NOT
// NULL column; with no such column the record is unreadable. A RETURNING pseudo-relation and a
// write-through-view target have no whole-row value here, and the FROM item of the view's body only
// fields. ok is false when no relation has the label.
func (s *scope) resolveWholeRow(name string) (wholeRow, bool, error) {
	if name == "" {
		return wholeRow{}, false, nil
	}
	for i := range s.rels {
		r := &s.rels[i]
		if r.qualifierOnly || (r.layer != nil && !r.viewBody) || r.label != name {
			continue
		}
		if err := s.hit(name); err != nil {
			return wholeRow{}, true, err
		}
		if r.layer != nil {
			fields := make([]wholeRowField, len(r.layer.columns))
			for c := range fields {
				fields[c] = wholeRowField{name: r.layer.columns[c].Name, col: resolved{layered: true, rel: i, col: c}}
			}
			return wholeRow{fields: fields, fieldsOnly: true}, true, nil
		}
		if r.table.ScalarFunc {
			return wholeRow{scalar: true, col: resolved{level: 0, index: r.offset}}, true, nil
		}
		// A persisted index expression's dependencies are the columns it names
		// (index-dependencies.md), which a reference to every column would outgrow on ADD COLUMN.
		if s.storageCollation {
			return wholeRow{}, true, newError(FeatureNotSupported,
				"a whole-row reference to "+name+" is not supported in an index expression or predicate")
		}
		shown := len(r.table.Columns) - starHiddenCount(r, s.ctes)
		slots := make([]int, shown)
		for c := range shown {
			slots[c] = r.offset + c
		}
		return wholeRowRecord(name, r.catalogTable(), slots, r.rowNames, r.nullable), true, nil
	}
	// An unaliased parenthesized join keeps its inner relations' labels visible. Whether an inner
	// relation was NULL-extended inside the join is not recorded, so it is presumed so.
	for _, sr := range s.subRels {
		if sr.label != name {
			continue
		}
		if err := s.hit(name); err != nil {
			return wholeRow{}, true, err
		}
		if sr.table.ScalarFunc {
			return wholeRow{scalar: true, col: resolved{level: 0, index: sr.slots[0]}}, true, nil
		}
		return wholeRowRecord(name, sr.table, sr.slots, nil, true), true, nil
	}
	if s.parent != nil {
		w, ok, err := s.parent.resolveWholeRow(name)
		if err != nil || !ok {
			return wholeRow{}, ok, err
		}
		return w.outer(), true, nil
	}
	return wholeRow{}, false, nil
}

// wholeRowRecord is the record whole-row reference to table, whose columns sit at the flat slots.
func wholeRowRecord(label string, table *catTable, slots []int, names []string, nullable bool) wholeRow {
	fields := make([]wholeRowField, len(slots))
	for j, slot := range slots {
		name := table.Columns[j].Name
		if j < len(names) {
			name = names[j]
		}
		fields[j] = wholeRowField{name: name, col: resolved{level: 0, index: slot}}
	}
	w := wholeRow{fields: fields}
	if nullable {
		if j := presenceColumn(table); j >= 0 && j < len(slots) {
			p := resolved{level: 0, index: slots[j]}
			w.presence = &p
			return w
		}
		w.unreadable = newError(FeatureNotSupported,
			"a whole-row reference to "+label+", which an outer join may NULL-extend, needs a NOT NULL column of "+label)
	}
	return w
}

// fieldRow is the whole-row reference a field is selected from when base, the operand of a `(base).f`
// or `(base).*`, is one: a name that is no column at any level but labels a FROM relation. ok is false
// for any other base, a scalar function's one column included: its fields are its value's.
func (s *scope) fieldRow(base *exprNode) (wholeRow, bool, error) {
	if base.Kind != exprColumn {
		return wholeRow{}, false, nil
	}
	_, err := s.resolveBareColumn(base.Column)
	if e, isEngine := err.(*EngineError); !isEngine || e.State != UndefinedColumn {
		return wholeRow{}, false, nil
	}
	w, ok, err := s.resolveWholeRow(base.Column)
	if err != nil {
		return wholeRow{}, true, err
	}
	return w, ok && !w.scalar, nil
}

// columnRef is the column e names: a bare or qualified column reference, or a field selected directly
// from a whole-row reference, which IS the relation's column (spec/design/grammar.md §15 "Whole-row
// references"). ok is false when e is any other expression.
func (s *scope) columnRef(e *exprNode) (r resolved, ok bool, err error) {
	switch e.Kind {
	case exprColumn:
		r, err = s.resolveBare(e.Column)
		return r, true, err
	case exprQualifiedColumn:
		r, err = s.resolveQualified(e.Qualifier, e.Column)
		return r, true, err
	}
	return s.fieldColumn(e)
}

// fieldColumn is columnRef for a field access alone: ok is false for a bare or qualified column too.
// `(t).name` is the column `t.name` names.
func (s *scope) fieldColumn(e *exprNode) (r resolved, ok bool, err error) {
	if e.Kind != exprFieldAccess {
		return resolved{}, false, nil
	}
	if _, isRow, err := s.fieldRow(e.Base); err != nil || !isRow {
		return resolved{}, isRow, err
	}
	r, err = s.resolveQualified(e.Base.Column, e.Field)
	return r, true, err
}

// columnRefAt is columnRef with a bare or qualified reference's error located (error_hint.go).
func (s *scope) columnRefAt(e *exprNode) (r resolved, ok bool, err error) {
	switch e.Kind {
	case exprColumn:
		r, err = s.resolveBareAt(e.Column, e.Pos)
		return r, true, err
	case exprQualifiedColumn:
		r, err = s.resolveQualifiedAt(e.Qualifier, e.Column, e.Pos)
		return r, true, err
	}
	return s.fieldColumn(e)
}

// resolveBareColumn resolves a bare column name against THIS scope, then OUTWARD through the parent
// chain. Within one scope: two+ relations have it → 42702 ambiguous; exactly one → local; none
// → fall through to the parent. A name found only in an ancestor is an outer reference (nearest
// scope wins — an inner match shadows an outer one). 42703 only if no scope in the chain has it.
// A qualifier-only rel (the RETURNING old/new pseudo-relations) is invisible here — no new
// ambiguity (grammar.md §32). A USING column resolves through this directly (a column only).
func (s *scope) resolveBareColumn(name string) (resolved, error) {
	// A USING/NATURAL MERGE column resolves to its surviving side (grammar.md §15), seeded here so
	// the bare name binds the merged column rather than its two (hidden) underlying copies — which
	// is why such a join column is unambiguous. A non-hidden column elsewhere with the same name
	// still makes the reference ambiguous (a third relation sharing the name).
	// A match in the fence views of the same FROM namespace comes first (§15).
	levelSeen, err := s.parentLevelHasColumn(name)
	if err != nil {
		return resolved{}, err
	}
	found := -1
	for _, m := range s.merges {
		if m.name == name {
			found = m.index
			break
		}
	}
	if found >= 0 {
		if levelSeen {
			return resolved{}, ambiguousColumn(name)
		}
		if err := s.hit("unnamed_join"); err != nil {
			return resolved{}, err
		}
	}
	var layered *resolved
	for ri, r := range s.rels {
		if r.qualifierOnly {
			continue
		}
		// A write through a view exposes the view's columns (views.md §15.2).
		if r.layer != nil {
			for col, c := range r.layer.columns {
				if c.Name == name {
					if levelSeen || found >= 0 || layered != nil {
						return resolved{}, ambiguousColumn(name)
					}
					if err := s.hit(r.label); err != nil {
						return resolved{}, err
					}
					layered = &resolved{layered: true, rel: ri, col: col}
				}
			}
			continue
		}
		// Count EVERY matching column, not just the first per relation: a synthetic relation (a CTE
		// or derived table) may carry two columns of the same name, and a bare reference to that name
		// is ambiguous (42702) exactly as a match across two relations is (cte.md §2, grammar.md §42).
		// Base tables have unique column names, so this only ever fires for a duplicate-output-name
		// synthetic relation.
		for local, c := range r.table.Columns {
			idx := r.offset + local
			// A merge's underlying copies are superseded by the merge above — skip them.
			if slices.Contains(s.hidden, idx) {
				continue
			}
			if c.Name == name {
				if levelSeen || found >= 0 || layered != nil {
					return resolved{}, ambiguousColumn(name)
				}
				if err := s.hit(s.refusedLabel(&r, idx)); err != nil {
					return resolved{}, err
				}
				found = idx
			}
		}
	}
	if layered != nil {
		return *layered, nil
	}
	if found >= 0 {
		s.traceFlat(found)
		return resolved{level: 0, index: found}, nil
	}
	if s.parent != nil {
		r, err := s.parent.resolveBareColumn(name)
		if err != nil {
			return resolved{}, err
		}
		return outerOf(r), nil
	}
	return resolved{}, undefinedColumn(name)
}

// starLabel is the label a frozen `*` column renders with (spec/design/views.md §5): hasLabel false
// (a bare "column") for a USING/NATURAL merged column and for a relation with no label (an unaliased
// derived table); an unaliased parenthesized join's column takes its inner relation's label; any
// other column its relation's label.
func (s *scope) starLabel(idx int) (string, bool) {
	for _, m := range s.merges {
		if m.index == idx {
			return "", false
		}
	}
	for _, r := range s.rels {
		if idx >= r.offset && idx < r.offset+len(r.table.Columns) {
			if r.label != "" {
				return r.label, true
			}
			for _, sr := range s.subRels {
				if slices.Contains(sr.slots, idx) {
					return sr.label, true
				}
			}
			return "", false
		}
	}
	return "", false
}

// traceFlat records a resolved column of this scope as a view dependency when a view body is being
// traced and the column belongs to a catalog base table (spec/design/views.md §6). A no-op on every
// ordinary statement.
func (s *scope) traceFlat(idx int) {
	if s.catalog == nil || s.catalog.viewTrace == nil {
		return
	}
	for _, r := range s.rels {
		if idx >= r.offset && idx < r.offset+len(r.table.Columns) {
			s.catalog.traceRelColumn(&r, idx-r.offset)
			return
		}
	}
}

// hasSubRel reports whether label is an inner label of an unaliased parenthesized join of this
// scope (grammar.md §15).
func (s *scope) hasSubRel(label string) bool {
	for _, sr := range s.subRels {
		if sr.label == label {
			return true
		}
	}
	return false
}

// resolveQualified resolves a qualified rel.col against THIS scope, then outward. A qualifier
// naming a relation here binds — a missing column is then 42703 (no fall-through). Only an
// unknown qualifier walks outward (42P01 if no ancestor has it).
func (s *scope) resolveQualified(qualifier, name string) (resolved, error) {
	q := qualifier
	// Two relations under one label at this level — only the DO UPDATE scope of a target labeled
	// `excluded` builds one (every FROM rejects a duplicate label up front, 42712): PostgreSQL's
	// 42P09 (upsert.md §5).
	labeled := 0
	for _, r := range s.rels {
		if r.label == q {
			labeled++
		}
	}
	// A relation label that is also an inner label of a joined source (a MERGE target aliased like
	// one of its source join's relations — merge.md §2) is likewise ambiguous: PostgreSQL's 42P09,
	// never a silent bind to the target.
	if labeled == 1 && s.hasSubRel(q) {
		labeled++
	}
	if labeled > 1 {
		return resolved{}, newError(AmbiguousAlias, "table reference "+qualifier+" is ambiguous")
	}
	for ri, r := range s.rels {
		if r.label == q && r.layer != nil {
			if err := s.hit(qualifier); err != nil {
				return resolved{}, err
			}
			found := -1
			for col, c := range r.layer.columns {
				if c.Name == name {
					if found >= 0 {
						return resolved{}, ambiguousColumn(name)
					}
					found = col
				}
			}
			if found < 0 {
				return resolved{}, undefinedColumn(name)
			}
			return resolved{layered: true, rel: ri, col: found}, nil
		}
	}
	for _, r := range s.rels {
		if r.label == q {
			// PostgreSQL refuses the relation itself, before looking up the column.
			if err := s.hit(qualifier); err != nil {
				return resolved{}, err
			}
			// A synthetic relation (a derived table, an aliased parenthesized join) may carry two
			// columns of one name; a qualified reference to it is ambiguous (42702) exactly as a bare
			// one is (PG). A USING/NATURAL copy hidden by a merge yields to the visible column.
			found, visible, ambiguous := -1, -1, false
			for local, c := range r.table.Columns {
				if c.Name != name {
					continue
				}
				idx := r.offset + local
				if found < 0 {
					found = idx
				}
				if !slices.Contains(s.hidden, idx) {
					ambiguous = ambiguous || visible >= 0
					visible = idx
				}
			}
			switch {
			case found < 0:
				return resolved{}, undefinedColumn(name)
			case ambiguous:
				return resolved{}, ambiguousColumn(name)
			case visible >= 0:
				s.traceFlat(visible)
				return resolved{level: 0, index: visible}, nil
			}
			s.traceFlat(found)
			return resolved{level: 0, index: found}, nil
		}
	}
	for _, sr := range s.subRels {
		if sr.label == q {
			if err := s.hit(qualifier); err != nil {
				return resolved{}, err
			}
			local := sr.table.ColumnIndex(name)
			if local < 0 {
				return resolved{}, undefinedColumn(name)
			}
			return resolved{level: 0, index: sr.slots[local]}, nil
		}
	}
	if s.parent != nil {
		r, err := s.parent.resolveQualified(qualifier, name)
		if err != nil {
			return resolved{}, err
		}
		return outerOf(r), nil
	}
	return resolved{}, missingFromEntry(qualifier)
}

// width returns the flat column count of this scope (the input-row width), the column count a
// `SELECT *` expands to and the base for an ORDER BY ordinal over `*` (grammar.md §10).
func (s *scope) width() int {
	n := 0
	for i := range s.rels {
		n += len(s.rels[i].table.Columns)
	}
	return n
}

// columnAt returns the column at a flat index in THIS scope (index known valid).
func (s *scope) columnAt(flat int) *catColumn {
	for i := range s.rels {
		r := s.rels[i]
		n := len(r.table.Columns)
		if flat >= r.offset && flat < r.offset+n {
			return &r.table.Columns[flat-r.offset]
		}
	}
	panic("a resolved flat column index is always in range")
}

// naturalCommonCols is the USING column list a NATURAL join derives (grammar.md §15): the column
// names common to the join's LEFT input (leftNames, its `*` columns in output order) and the right
// relation, in LEFT order with each name taken once (its first occurrence). An empty result
// degenerates the join to a CROSS join. (A merged column on the left keeps its underlying name, so
// a re-merge via a NATURAL chain is found here too.)
func naturalCommonCols(leftNames []string, right *scopeRel) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range leftNames {
		lc := name
		if !seen[lc] {
			seen[lc] = true
			if right.table.ColumnIndex(name) >= 0 {
				out = append(out, name)
			}
		}
	}
	return out
}

// ancestor returns the scope `level` hops outward (1 = immediate parent).
func (s *scope) ancestor(level int) *scope {
	cur := s
	for i := 0; i < level; i++ {
		cur = cur.parent
	}
	return cur
}

// columnOf returns the column a resolution refers to — local here, or outer in an ancestor.
func (s *scope) columnOf(r resolved) *catColumn {
	if r.layered {
		return &s.ancestor(r.level).rels[r.rel].layer.columns[r.col]
	}
	return s.ancestor(r.level).columnAt(r.index)
}

// undefinedColumn is 42703 — a column name that no relation in scope defines.
func undefinedColumn(name string) error {
	return newError(UndefinedColumn, "column does not exist: "+name)
}

// resolveFieldOf builds field selection `(base).field` over an already-resolved `base` node and
// its static type (spec/design/composite.md §S4): `base` must be composite — else 42809
// (wrong_object_type, PG's "column notation applied to non-composite") — and `field` must name one
// of its fields by exact name (PG folds the identifier), else 42703 (undefined_column).
// Returns the reField node carrying the fixed field ordinal, plus the field's static type.
func resolveFieldOf(baseNode *rExpr, baseTy resolvedType, field string) (*rExpr, resolvedType, error) {
	if baseTy.kind != rtComposite {
		return nil, resolvedType{}, newError(WrongObjectType, fmt.Sprintf(
			"column notation .%s applied to type %s, which is not a composite type",
			field, rtName(baseTy),
		))
	}
	for i, f := range baseTy.comp.fields {
		if f.name == field {
			return &rExpr{kind: reField, operand: baseNode, index: i}, f.ty, nil
		}
	}
	return nil, resolvedType{}, undefinedColumn(field)
}

// ambiguousColumn is 42702 — a bare column name that more than one relation in scope defines.
func ambiguousColumn(name string) error {
	return newError(AmbiguousColumn, "column reference "+name+" is ambiguous")
}

// missingFromEntry is 42P01 — a qualifier that names no relation in the FROM clause.
func missingFromEntry(qualifier string) error {
	return newError(UndefinedTable, "missing FROM-clause entry for table "+qualifier)
}

// paramTypes accumulates the inferred type of each bind parameter ($N) across every clause of a
// statement (spec/design/api.md §5). types[i] is the inferred scalar type of $(i+1); a nil entry
// marks a parameter referenced before any context fixed its type.
type paramTypes struct {
	// Only the root prepared scan may publish its stage-one input.
	templateSource *selectStmt
	logical        *selectPlan
	// A deferred cursor resolves its output metadata without selecting physical paths.
	metadataOnly bool
	// A traced view body collects the SQL definitions selected by resolution (views.md §6.3).
	// A probe that loses overload selection must discard its calls too.
	viewCalls []string
	// operatorCost is the coercion cost of the operator or host call last chosen by a coercion pass
	// (0 for an exact match), read by resolveBinary to rank a symbol's reserved and host operators
	// together (builtin-registration.md D1 item 2). Every path choosing an operator sets it once its
	// operands are resolved — one that skips the matcher (jsonb `-`) to 0 — so a nested operator's
	// cost never stands for the enclosing one.
	operatorCost int
	// hostCastCost is the coercion cost of the implicit casts converting a host operand of the
	// built-in operator last resolved by extensibility.md §4.2.2 step 3 (retryWithHostOperands).
	hostCastCost int
	// resolveDepth and castOperands track the CAST(x AS t) nodes being resolved, innermost last,
	// to record each operand's resolved type (resolve; spec/design/error-fields.md §10.2).
	resolveDepth int
	castOperands []castOperandSlot
	// types is each parameter's inferred type: a scalar, or a container — an array, range, or named
	// composite (spec/design/api.md §5) — as the resolved column type the binder coerces into.
	types []*colType
	// uncacheable is set during resolution when a node is created that makes the resolved plan
	// un-reusable across executions: an uncorrelated subquery (the fold rewrites it to a
	// per-execution slot) or a precompiled-regex node (whose one-shot
	// rxCompileCharged cost flag mutates during eval, so a reused plan would under-charge the 2nd+
	// execute). A prepared statement's plan cache fills only when this stayed false — flagging at the
	// node's birth is complete regardless of where in the plan tree it lands (spec/design/api.md §2.4).
	uncacheable bool
	// Non-nil only during a parameterless prepared SELECT probe. Keep the
	// identity of every subquery for the post-optimization cache checks.
	probeBodies []*selectPlan
	// Dependencies accumulate recursively at operation resolution (index-dependencies.md).
	// Session timezone, clock, entropy, sequences, session bindings, and runtime text-to-date
	// inputs make a persisted expression nonimmutable (42P17). This is separate from plan
	// cacheability: ordinary queries can evaluate these operations afresh on every execution.
	nonimmutable bool
	// attemptUnsafe is set when a node is resolved whose evaluation leaves something a discarded lane
	// attempt cannot take back (cost.md §6.1): a volatile built-in (entropy, the per-call clock, the
	// sequence functions), a host function, or a precompiled regex (its one-shot compile charge).
	// planSubquery scopes it per subquery so an uncorrelated one knows whether a discarded attempt may
	// simply forget it ran (grammar.md §26).
	attemptUnsafe bool
	// lastSubqueryAttemptSafe is planSubquery's verdict for the subquery it just planned: true when
	// nothing in it set attemptUnsafe. Read by the caller as it builds the reSubquery node.
	lastSubqueryAttemptSafe bool
	indexContext            bool
	timezoneDeps            timeZoneDeps
	// insertTargets, while an INSERT … SELECT's source is planned, is the target column types of its
	// SELECT's output columns.
	insertTargets *insertTargets
	// frame, when set, also receives every type noted here (the EXPLAIN typing pass, plan_params.go).
	frame *planFrame
}

// note records that $(idx0+1) appears with scalar context type ty (nil = no context here). It
// unifies with any prior inference (noteCol).
func (p *paramTypes) note(idx0 int, ty *scalarType) error {
	if ty == nil {
		return p.noteCol(idx0, nil)
	}
	ct := scalarColType(*ty)
	return p.noteCol(idx0, &ct)
}

// noteCol records that $(idx0+1) appears with context type ty, a scalar or a container (nil = no
// context here). It unifies with any prior inference: equal types agree, two integer widths widen to
// the wider, an incompatible pair is 42804.
func (p *paramTypes) noteCol(idx0 int, ty *colType) error {
	for idx0 >= len(p.types) {
		p.types = append(p.types, nil)
	}
	p.frame.noteType(idx0, ty)
	if ty == nil {
		return nil
	}
	if p.types[idx0] == nil {
		t := *ty
		p.types[idx0] = &t
		return nil
	}
	u, err := unifyParamType(*p.types[idx0], *ty, idx0)
	if err != nil {
		return err
	}
	p.types[idx0] = &u
	return nil
}

// probeMark is the resolution state before a probe: a speculative resolution of an operand, made
// only to learn its type, whose result is discarded when the path it probes for does not apply
// (resolveBuiltinRegisteredCast, resolveCastFromHost, resolveBinary, hostSlotArgs). The path taken
// resolves the operand again, perhaps in another context, so nothing the probe changed may survive
// it — the aggregates it collected, and everything it noted in the parameter state: an inferred
// parameter type, the plan flags, a time zone dependency, the type it recorded in an enclosing
// CAST's operand slot (the CAST's error location), and the plan frame's observations. rewindProbe
// restores all of them, so the statement resolves exactly as it would without the probe.
type probeMark struct {
	ag     aggMark
	params paramMark
}

// paramMark is a copy of the paramTypes state resolution changes. resolveDepth is balanced across
// any resolve, and indexContext and frame are the statement's.
type paramMark struct {
	viewCalls    int
	types        []*colType
	castOperands []castOperandSlot
	uncacheable  bool
	probeBodies  []*selectPlan
	nonimmutable bool
	attempt      bool
	lastAttempt  bool
	timezoneDeps timeZoneDeps
	frameTypes   []*colType
	sensitive    bool
	nullRead     bool
}

// markProbe records the state a probe starts from. The slices are copied: noting a type or a zone
// writes into them in place.
func markProbe(ag *aggCtx, params *paramTypes) probeMark {
	m := probeMark{ag: ag.mark()}
	if params == nil {
		return m
	}
	m.params = paramMark{
		viewCalls:    len(params.viewCalls),
		types:        slices.Clone(params.types),
		castOperands: slices.Clone(params.castOperands),
		uncacheable:  params.uncacheable,
		probeBodies:  params.probeBodies,
		nonimmutable: params.nonimmutable,
		attempt:      params.attemptUnsafe,
		lastAttempt:  params.lastSubqueryAttemptSafe,
		timezoneDeps: timeZoneDeps{Dynamic: params.timezoneDeps.Dynamic, Zones: slices.Clone(params.timezoneDeps.Zones)},
	}
	if f := params.frame; f != nil {
		m.params.frameTypes = slices.Clone(f.types)
		m.params.sensitive, m.params.nullRead = f.sensitive, f.nullRead
	}
	return m
}

// rewindProbe undoes every change a probe made since m (probeMark).
func rewindProbe(ag *aggCtx, params *paramTypes, m probeMark) {
	ag.rewind(m.ag)
	if params == nil {
		return
	}
	// Copied again, so a mark rewound twice (resolveBinary's) restores the same state each time.
	p := m.params
	params.viewCalls = params.viewCalls[:p.viewCalls]
	params.types = slices.Clone(p.types)
	params.castOperands = slices.Clone(p.castOperands)
	params.uncacheable = p.uncacheable
	params.probeBodies = p.probeBodies
	params.nonimmutable = p.nonimmutable
	params.attemptUnsafe = p.attempt
	params.lastSubqueryAttemptSafe = p.lastAttempt
	params.timezoneDeps = timeZoneDeps{Dynamic: p.timezoneDeps.Dynamic, Zones: slices.Clone(p.timezoneDeps.Zones)}
	if f := params.frame; f != nil {
		f.types = slices.Clone(p.frameTypes)
		f.sensitive, f.nullRead = p.sensitive, p.nullRead
	}
}

// noteInputZone records a resolve-time literal fold that read an offset-less timestamptz in the
// session zone (timezones.md §9.3): the folded instant depends on the zone, so the plan must not be
// shared through a cache (a cached plan serves every session) and must not persist (an index
// expression or predicate is re-resolved per statement, in whatever zone that statement runs under —
// 42P17).
func (p *paramTypes) noteInputZone(iz *inputZone) {
	if iz.consulted {
		p.uncacheable = true
		p.nonimmutable = true
	}
}

// finalize returns the ordered parameter types. A slot referenced but never typed — including a
// gap in $1..$N — is 42P18 indeterminate_datatype.
func (p *paramTypes) finalize() ([]colType, error) {
	out := make([]colType, 0, len(p.types))
	for i, t := range p.types {
		if t == nil {
			return nil, newError(IndeterminateDatatype,
				fmt.Sprintf("could not determine data type of parameter $%d", i+1))
		}
		out = append(out, *t)
	}
	return out, nil
}

// isScalar reports whether t is a scalar column type (not an array, range, or composite).
func (t colType) isScalar() bool {
	return !t.Composite && t.Elem == nil && t.RangeElem == nil && t.Enum == nil && t.Host == nil
}

// unifyParamType unifies two inferred types for the same parameter: equal agrees; two integer
// widths widen to the wider; any other mismatch is 42804 (spec/design/api.md §5).
func unifyParamType(a, b colType, idx0 int) (colType, error) {
	if a.isScalar() && b.isScalar() {
		if a.Scalar == b.Scalar {
			return a, nil
		}
		if a.Scalar.IsInteger() && b.Scalar.IsInteger() {
			if a.Scalar.Rank() >= b.Scalar.Rank() {
				return a, nil
			}
			return b, nil
		}
	} else if reflect.DeepEqual(a, b) {
		return a, nil
	}
	return colType{}, newError(DatatypeMismatch,
		fmt.Sprintf("inconsistent types inferred for parameter $%d", idx0+1))
}

// bindParams coerces each supplied bind value to its inferred parameter type, two-phase /
// all-or-nothing like INSERT (spec/design/api.md §5): a count mismatch is 42601 and every value
// is validated up front (22003/42804/22P02/23502 via storeValue) before any row is touched.
func bindParams(supplied []Value, types []colType, iz *inputZone) ([]Value, error) {
	return bindParamsWithLabels(supplied, types, paramLabels(len(types)), iz)
}

func paramLabels(n int) []string {
	labels := make([]string, n)
	for i := range labels {
		labels[i] = fmt.Sprintf("$%d", i+1)
	}
	return labels
}

func bindParamsWithLabels(supplied []Value, types []colType, labels []string, iz *inputZone) ([]Value, error) {
	if len(supplied) != len(types) {
		return nil, newError(SyntaxError, fmt.Sprintf(
			"bind parameter count mismatch: statement expects %d, got %d", len(types), len(supplied),
		))
	}
	bound := make([]Value, len(types))
	for i, ty := range types {
		var v Value
		var err error
		sv := supplied[i]
		// A native integer needs only a range check. Leave mismatches
		// to the ordinary conversion for the labelled error.
		if sv.kind == ValInt && sv.ref == nil && ty.isScalar() && ty.Scalar.IsInteger() && sv.num >= ty.Scalar.Min() && sv.num <= ty.Scalar.Max() {
			bound[i] = sv
			continue
		}
		if err := checkHostParam(sv); err != nil {
			return nil, err
		}
		if sv, err = readHostJSONParam(sv, iz); err != nil {
			return nil, err
		}
		if ty.isScalar() {
			// A text value bound to a timestamptz parameter reads an offset-less string in the session
			// zone, as PostgreSQL's text-format parameter input does (timezones.md §9.3).
			v, err = hostTimeParam(sv, hostTimeKind(ty))
			if err == nil {
				v, err = storeValue(v, ty.Scalar, typmod{}, false, labels[i], iz)
			}
		} else {
			v, err = hostTimeArrayParam(sv, ty)
			if err == nil {
				v, err = bindContainerParam(v, ty, labels[i], iz)
			}
		}
		if err != nil {
			return nil, err
		}
		bound[i] = v
	}
	return bound, nil
}

// checkHostParam checks array shapes and text throughout a supplied value.
// Text is checked as PostgreSQL checks a text-format parameter's
// encoding: a text value with an invalid UTF-8 sequence or a NUL byte is 22021 (types.md §11), so no
// such value is ever compared, stored, or rendered. The ergonomic binder (toValue) checks a Go string
// the same way; this covers a Value a host builds itself.
func checkHostParam(v Value) error {
	switch v.kind {
	case ValText, ValBpchar:
		_, err := decodeUTF8Text(v.str())
		return err
	case ValArray:
		a := v.arrayVal()
		if err := checkArrayShape(a.Dims, a.Lbounds, len(a.Elements), arrayExistingUpper); err != nil {
			return err
		}
		for _, element := range a.Elements {
			if err := checkHostParam(element); err != nil {
				return err
			}
		}
	case ValComposite:
		for _, field := range *v.composite() {
			if err := checkHostParam(field); err != nil {
				return err
			}
		}
	case ValRange:
		rv := v.rangeVal()
		for _, bound := range []*Value{rv.Lower, rv.Upper} {
			if bound != nil {
				if err := checkHostParam(*bound); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// readHostJSONParam reads every json, jsonb and jsonpath value in a supplied parameter (at any depth
// of an array or composite) through its type's input, as a string literal assigned to the type is
// (api.md §5): a json value's text is checked by json_in (22P02), a jsonb value is rebuilt by jsonb_in
// from its text, and a jsonpath value is compiled by jsonpath_in and replaced by its canonical text
// (42601). So no malformed json, non-canonical jsonb or non-canonical jsonpath from the host is ever
// evaluated or stored. Any other value is returned as is, with no copy.
func readHostJSONParam(v Value, iz *inputZone) (Value, error) {
	out, _, err := readHostJSONIn(v, iz)
	return out, err
}

// readHostJSONIn is readHostJSONParam, reporting whether the value changed (a container is rebuilt
// only then).
func readHostJSONIn(v Value, iz *inputZone) (Value, bool, error) {
	switch v.kind {
	case ValJSON, ValJSONPath:
		r, err := readHostJSONValue(v, iz)
		if err != nil {
			return Value{}, false, err
		}
		return r, v.kind == ValJSONPath && r.str() != v.str(), nil
	case ValJSONB:
		node, err := jsonbIn(jsonbOut(v.jsonb()))
		if err != nil {
			return Value{}, false, err
		}
		return JSONBValue(node), true, nil
	case ValArray:
		a := v.arrayVal()
		out, changed, err := readHostJSONList(a.Elements, iz)
		if err != nil || !changed {
			return v, false, err
		}
		return arrayValueOf(&ArrayVal{Dims: a.Dims, Lbounds: a.Lbounds, Elements: out}), true, nil
	case ValComposite:
		out, changed, err := readHostJSONList(*v.composite(), iz)
		if err != nil || !changed {
			return v, false, err
		}
		return CompositeValue(out), true, nil
	}
	// A range's bounds are never json values: no range type over one exists.
	return v, false, nil
}

// readHostJSONList is readHostJSONIn over a container's values: a new slice when any changed.
func readHostJSONList(vals []Value, iz *inputZone) ([]Value, bool, error) {
	var out []Value
	for i, e := range vals {
		r, changed, err := readHostJSONIn(e, iz)
		if err != nil {
			return nil, false, err
		}
		if changed && out == nil {
			out = append(make([]Value, 0, len(vals)), vals[:i]...)
		}
		if out != nil {
			out = append(out, r)
		}
	}
	return out, out != nil, nil
}

// readHostJSONValue reads a json or jsonpath value from the host — a bind parameter or a host
// function's result — through its type's input (api.md §5, extensibility.md §4.2): json_in checks a
// json value's text (22P02 with its texts) and keeps it verbatim; jsonpath_in compiles a jsonpath value
// and replaces it by its canonical text (42601 for a malformed path, jsonpath.md §1). Any other value
// is returned as is.
func readHostJSONValue(v Value, iz *inputZone) (Value, error) {
	switch v.kind {
	case ValJSON:
		if err := validateJSON(v.str()); err != nil {
			return Value{}, err
		}
		return v, nil
	case ValJSONPath:
		r, err := jsonpathIn(v.str(), iz)
		if err != nil {
			return Value{}, err
		}
		if r.str() == v.str() {
			return v, nil
		}
		return r, nil
	}
	return v, nil
}

// jsonpathIn is jsonpath_in (jsonpath.md §1, §2): text compiled to a path and kept as the path's
// canonical text; a malformed path is 42601. It is the input of every jsonpath value that does not
// come from a compiled literal or cast — a string assigned to a jsonpath column or parameter, and a
// host's value. iz supplies the session's casing table (nil: the ASCII table, as the type-level input).
func jsonpathIn(text string, iz *inputZone) (Value, error) {
	var prop *propertyTable
	if iz != nil {
		prop = iz.prop
	}
	jp, err := compile(text, prop)
	if err != nil {
		return Value{}, err
	}
	return JSONPathValue(jp.Render()), nil
}

// hostTimeArrayParam is hostTimeParam for a container parameter: a one-dimensional array bound from
// a Go []time.Time (every element a host time) re-coerces each element to the array's scalar element
// type; any other value is returned as is.
func hostTimeArrayParam(v Value, ty colType) (Value, error) {
	if k := hostTimeKind(ty); k != 0 {
		// A built-in datetime entry's parameter (date): the time's own conversion.
		return hostTimeParam(v, k)
	}
	if v.kind != ValArray || ty.Elem == nil || (!ty.Elem.isScalar() && hostTimeKind(*ty.Elem) == 0) {
		return v, nil
	}
	elems := v.arrayVal().Elements
	converted := false
	for _, e := range elems {
		if _, ok := e.ref.(time.Time); ok {
			converted = true
			break
		}
	}
	if !converted {
		return v, nil
	}
	out := make([]Value, len(elems))
	for i, e := range elems {
		var err error
		out[i], err = hostTimeParam(e, hostTimeKind(*ty.Elem))
		if err != nil {
			return Value{}, err
		}
	}
	return ArrayValue(out), nil
}

// bindContainerParam coerces a host value to an array, range, or composite parameter type
// (spec/design/api.md §5). A text value is read by the type's input function, as a string literal
// assigned to the type is; a range value is canonicalized as a range constructor's result is; every
// other value takes the storage coercion of a column of the type.
func bindContainerParam(v Value, ty colType, label string, iz *inputZone) (Value, error) {
	if ty.Host != nil {
		return storeHost(v, ty.Host, false, label, iz)
	}
	if v.kind == ValText && ty.Enum == nil {
		switch {
		case ty.Elem != nil:
			return coerceStringToArray(v.str(), *ty.Elem, iz)
		case ty.RangeElem != nil:
			elem, _ := rangeElemOfCol(*ty.RangeElem)
			rv, err := coerceStringToRange(v.str(), elem.desc(), iz)
			if err != nil {
				return Value{}, err
			}
			return RangeValue(rv), nil
		default:
			return coerceRecordTextToValue(v.str(), ty, iz)
		}
	}
	if v.kind == ValRange && ty.RangeElem != nil {
		rv := v.rangeVal()
		if rv.Empty {
			return v, nil
		}
		elem, _ := rangeElemOfCol(*ty.RangeElem)
		lower, err := coerceRangeParamBound(rv.Lower, elem, label, iz)
		if err != nil {
			return Value{}, err
		}
		upper, err := coerceRangeParamBound(rv.Upper, elem, label, iz)
		if err != nil {
			return Value{}, err
		}
		out, err := finalizeRange(elem.desc(), lower, upper, rv.LowerInc, rv.UpperInc)
		if err != nil {
			return Value{}, err
		}
		return RangeValue(out), nil
	}
	return coerceForStore(v, ty, typmod{}, false, label, iz)
}

// coerceRangeParamBound coerces a bound range value's finite bound to the element type (nil, an
// infinite bound, stays nil).
func coerceRangeParamBound(b *Value, elem rangeElem, label string, iz *inputZone) (*Value, error) {
	if b == nil {
		return nil, nil
	}
	v, err := elem.coerce(*b, label, iz)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// resolvedTypeOf is the resolved (static) type of a column of scalar type ty.
func resolvedTypeOf(ty scalarType) resolvedType {
	switch {
	case ty.IsText():
		return resolvedType{kind: rtText}
	case ty.IsBpchar():
		return resolvedType{kind: rtBpchar}
	case ty.IsBool():
		return resolvedType{kind: rtBool}
	case ty.IsDecimal():
		return resolvedType{kind: rtDecimal}
	case ty.IsInterval():
		// The interval class's carrier (a node computing an interval) is its one type's
		// (builtin-registration.md §3.6 item 5).
		return intervalRT
	case ty.IsFloat32():
		return resolvedType{kind: rtFloat32}
	case ty.IsFloat64():
		return resolvedType{kind: rtFloat64}
	default:
		return resolvedType{kind: rtInt, intTy: ty}
	}
}

// resolvedTypeOfCol is the resolved static type of a column of open type ty (spec/design/composite.md
// §5): a scalar via resolvedTypeOf, or a composite resolved against the snapshot's type catalog (the
// reference is guaranteed present — resolved at load / CREATE TYPE). Recursive for nested composites.
func resolvedTypeOfCol(ty dataType, snap *snapshot) resolvedType {
	if ty.Array != nil {
		elem := resolvedTypeOfCol(*ty.Array, snap)
		return resolvedType{kind: rtArray, elem: &elem}
	}
	if ty.Range != nil {
		elem := resolvedTypeOfCol(*ty.Range, snap)
		return resolvedType{kind: rtRange, elem: &elem}
	}
	if ty.Record != nil {
		// An anonymous record round-trips to the nameless composite a ROW(…) resolves to.
		fields := make([]compositeRField, len(*ty.Record))
		for i, f := range *ty.Record {
			fields[i] = compositeRField{name: f.Name, ty: resolvedTypeOfCol(f.Type, snap)}
		}
		return resolvedType{kind: rtComposite, comp: &compositeRType{fields: fields}}
	}
	if ty.Enum != nil {
		et := snap.enumType(ty.Enum.Name)
		if et == nil {
			panic("BUG: enum type reference " + ty.Enum.Name + " not resolved at load / CREATE TABLE")
		}
		return resolvedType{kind: rtEnum, enum: et}
	}
	if ty.hostPath() {
		return resolvedType{kind: rtHost, host: resolveColType(ty, nil, nil).Host}
	}
	if ty.Comp == nil {
		return resolvedTypeOf(ty.Scalar)
	}
	def := snap.compositeType(ty.Comp.Name)
	fields := make([]compositeRField, len(def.Fields))
	for i, f := range def.Fields {
		fields[i] = compositeRField{name: f.Name, ty: resolvedTypeOfCol(f.Type, snap)}
	}
	return resolvedType{kind: rtComposite, comp: &compositeRType{named: true, name: def.Name, fields: fields}}
}

// resolveProjections resolves SELECT items into evaluable projections (any result type is
// allowed in the select list, including boolean — SELECT a = b), each paired with its output
// column name (spec/design/grammar.md §8), collation derivation (spec/design/collation.md §1), and
// typmod (spec/design/create-table-as.md §2).
// `*` expands across ALL relations in FROM order, each relation's columns in catalog order (§15).
func resolveProjections(s *scope, items selectItems, ag *aggCtx, params *paramTypes) ([]*rExpr, []string, []resolvedType, []deriv, []outputDecl, error) {
	// For a sole star the written list is empty. Reserve the visible
	// width once instead of growing five parallel slices per expansion.
	n := len(items.Items)
	if items.All {
		if s.star != nil {
			n = len(s.star)
		} else if len(s.rels) == 1 {
			n = s.width()
		}
	}
	ps := make([]*rExpr, 0, n)
	names := make([]string, 0, n)
	types := make([]resolvedType, 0, n)
	derivs := make([]deriv, 0, n)
	typmods := make([]outputDecl, 0, n)
	list := items.itemList()
	for j := range list {
		it := &list[j]
		// `*` and `t.*` expand to one output column per column (grammar.md §15).
		if it.Expr.Kind == exprStar || it.Expr.Kind == exprQualifiedStar {
			star, err := expandStar(s, &it.Expr)
			if err != nil {
				return nil, nil, nil, nil, nil, err
			}
			layered := false
			for _, c := range star {
				if c.ref.layered {
					layered = true
				} else {
					if err := starColumnAvailable(s, c.col.Type); err != nil {
						return nil, nil, nil, nil, nil, err
					}
					s.ancestor(c.ref.level).traceFlat(c.ref.index)
				}
				// Each expanded column obeys the grouping rule exactly as a written reference would
				// (aggregates.md §4): in a grouped projection it must be a grouping column (else 42803)
				// and reads its group-row slot, never the flat input index.
				node, ty, err := resolveColumnRef(s, ag, c.ref, c.col.Name)
				if err != nil {
					return nil, nil, nil, nil, nil, err
				}
				if !c.ref.layered {
					ty = resolvedTypeOfCol(c.col.Type, s.catalog.readSnap())
				}
				ps = append(ps, node)
				names = append(names, c.col.Name)
				types = append(types, ty)
				derivs = append(derivs, catColumnDeriv(c.col))
				typmods = append(typmods, columnDecl(c.col))
			}
			// A written star in a view body is frozen into its expansion (views.md §5): `rel.*` into
			// `"rel" . "col"` references.
			if it.Expr.StarPos != 0 && !layered && s.catalog != nil && s.catalog.viewTracing() {
				form := starBare
				if it.Expr.Kind == exprQualifiedStar {
					form = starQualified
				}
				cols := make([]starColumn, len(star))
				for k, c := range star {
					label, hasLabel := it.Expr.Qualifier, true
					if form == starBare {
						label, hasLabel = s.starLabel(c.ref.index)
					}
					cols[k] = starColumn{label: label, hasLabel: hasLabel, column: c.col.Name}
				}
				s.catalog.traceStar(it.Expr.StarPos, form, cols)
			}
			continue
		}
		// `(expr).*` expands a composite base into one output column per field, in declaration
		// order (spec/design/composite.md §S4). The base is resolved once and each output column is
		// a reField node over a shared base node — the base is pure, so sharing the resolved node is
		// safe (no clone needed, unlike Rust where RExpr isn't Clone). A non-composite base is 42809.
		if it.Expr.Kind == exprFieldStar {
			// Over a whole-row reference it is the relation's columns, as `t.*` is (§15).
			row, isRow, err := s.fieldRow(it.Expr.Base)
			if err != nil {
				return nil, nil, nil, nil, nil, err
			}
			if isRow {
				cols := make([]starColumn, len(row.fields))
				for k, f := range row.fields {
					if !f.col.layered {
						s.ancestor(f.col.level).traceFlat(f.col.index)
					}
					col := s.columnOf(f.col)
					cols[k] = starColumn{label: it.Expr.Base.Column, hasLabel: true, column: col.Name}
					node, ty, err := resolveColumnRef(s, ag, f.col, col.Name)
					if err != nil {
						return nil, nil, nil, nil, nil, err
					}
					ps = append(ps, node)
					names = append(names, col.Name)
					types = append(types, ty)
					derivs = append(derivs, catColumnDeriv(col))
					typmods = append(typmods, columnDecl(col))
				}
				if s.catalog != nil {
					s.catalog.traceStar(it.Expr.StarPos, starOfRow, cols)
				}
				continue
			}
			grouped := ag.collecting && slices.ContainsFunc(ag.groupKeyExprs, func(k *groupKeyExpr) bool { return k != nil })
			var baseNode *rExpr
			var baseTy resolvedType
			if grouped {
				var fields []compositeRField
				fields, err = newOutputColumns(s, items, params).fieldStarFields(it.Expr.Base)
				baseTy = resolvedType{kind: rtComposite, comp: &compositeRType{fields: fields}}
			} else {
				baseNode, baseTy, err = resolve(s, *it.Expr.Base, nil, ag, params)
			}
			if err != nil {
				return nil, nil, nil, nil, nil, err
			}
			if baseTy.kind != rtComposite {
				return nil, nil, nil, nil, nil, fieldStarTypeError(baseTy)
			}
			// In a grouped query a field may be a grouping key of its own (`GROUP BY 1, 2` over a
			// `(c).*`), so each is resolved as the field access it stands for.
			var fieldItems []selectItem
			if grouped {
				fieldItems = fieldStarColumns(it.Expr.Base, baseTy.comp.fields)
			}
			// Each field keeps its declared typmod (PostgreSQL's FieldSelect).
			var fieldTypmods []outputDecl
			if def := compositeOfExpr(s, *it.Expr.Base); def != nil {
				for j := range def.Fields {
					fieldTypmods = append(fieldTypmods, fieldDecl(&def.Fields[j]))
				}
			}
			for i, f := range baseTy.comp.fields {
				node := &rExpr{kind: reField, operand: baseNode, index: i}
				if grouped {
					if node, _, err = resolve(s, fieldItems[i].Expr, nil, ag, params); err != nil {
						return nil, nil, nil, nil, nil, err
					}
				}
				ps = append(ps, node)
				names = append(names, f.name)
				types = append(types, f.ty)
				derivs = append(derivs, deriv{})
				tm := outputDecl{}
				if i < len(fieldTypmods) {
					tm = fieldTypmods[i]
				}
				typmods = append(typmods, tm)
			}
			continue
		}
		node, ty, err := resolve(s, it.Expr, nil, ag, params)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		ps = append(ps, node)
		types = append(types, ty)
		// The output column's collation derivation (spec/design/collation.md §1 "Derived relations"),
		// which a derived table / CTE over this body carries into its synthetic column.
		d := deriv{}
		if ty.collatable() {
			if d, err = deriveCollation(s, it.Expr); err != nil {
				return nil, nil, nil, nil, nil, err
			}
		}
		derivs = append(derivs, d)
		typmods = append(typmods, deriveOutputDecl(s, it.Expr))
		if it.Alias != nil {
			names = append(names, *it.Alias)
		} else {
			names = append(names, outputName(s, it.Expr))
		}
	}
	return ps, names, types, derivs, typmods, nil
}

// outputName is the output column name of an un-aliased select item (grammar.md §8/§15): a
// bare or qualified column reference takes the catalog's canonical name (never the qualifier,
// never the SELECT spelling); every other expression takes the fixed "?column?". The column
// is known to exist — resolve validated it.
func outputName(s *scope, e exprNode) string {
	switch e.Kind {
	case exprColumn:
		// A whole-row reference to a scalar function relation (no column of the name) is named by
		// the reference itself (PG).
		if r, err := s.resolveBareColumn(e.Column); err == nil {
			return s.columnOf(r).Name
		}
		return e.Column
	case exprQualifiedColumn:
		if r, err := s.resolveQualified(e.Qualifier, e.Column); err == nil {
			return s.columnOf(r).Name
		}
		return e.Column
	case exprFuncCall:
		// An un-aliased aggregate call is named by its exact function name (PG; §8).
		return e.FuncCall.Name
	case exprCoalesce:
		// The fixed keyword lowercased (PG; grammar.md §51) — no expression printer needed.
		return "coalesce"
	case exprGreatestLeast:
		// The fixed keyword lowercased (PG; grammar.md §52).
		if e.Greatest {
			return "greatest"
		}
		return "least"
	case exprNullIf:
		// The fixed keyword lowercased (PG; grammar.md §58).
		return "nullif"
	case exprFieldAccess:
		// A field selection takes the FIELD name (PG names the output column after the selected
		// field, exact — spec/design/composite.md §S4).
		return e.Field
	case exprSubscript:
		// A subscript takes the base array's name (PG names `a[1]` after `a`); `a[1][2]` recurses to
		// the same base. A non-column base falls through to `?column?`.
		return outputName(s, *e.Base)
	case exprCast:
		// A cast takes its operand's name when the operand has one (PG: `amount::text` is named
		// `amount`, so a trailing `ORDER BY amount` sorts the cast's output). A cast of an unnamed
		// operand keeps `?column?`, where PG uses the type's name (grammar.md §8).
		return outputName(s, e.Cast.Inner)
	default:
		return "?column?"
	}
}

// resolveBooleanFilter resolves a WHERE / ON expression; it must resolve to boolean (or an
// untyped NULL, which is always unknown → no rows). An integer- or text-valued one is 42804.
func resolveBooleanFilter(s *scope, e *exprNode, params *paramTypes) (*rExpr, error) {
	node, err := resolveBooleanFilterUnfolded(s, e, params)
	if err != nil {
		return nil, err
	}
	return foldConstants(s, node), nil
}

// resolveBooleanFilterUnfolded is resolveBooleanFilter before constant folding: a persisted
// predicate's host dependencies are collected and verified over it, so a folded immutable host call
// is still recorded (planner.md §3.7).
func resolveBooleanFilterUnfolded(s *scope, e *exprNode, params *paramTypes) (*rExpr, error) {
	// WHERE / ON filters run before any grouping, so an aggregate here is 42803 (Forbidden).
	node, ty, err := resolve(s, *e, nil, &aggCtx{collecting: false}, params)
	if err != nil {
		return nil, err
	}
	if ty.kind != rtBool && ty.kind != rtNull {
		return nil, positionError(typeError("argument of WHERE must be boolean"), exprLocation(*e))
	}
	return node, nil
}

// resolveOrderedFilter resolves a WHERE or join ON clause and cost-orders its top-level conjuncts
// (orderFilterConjuncts).
func resolveOrderedFilter(s *scope, e *exprNode, params *paramTypes) (*rExpr, error) {
	node, err := resolveBooleanFilter(s, e, params)
	if err != nil {
		return nil, err
	}
	return orderFilterConjuncts(node), nil
}

// orderFilterConjuncts stable-sorts a WHERE / ON / HAVING clause's top-level AND chain by estimated
// per-row evaluation cost, PostgreSQL's order_qual_clauses (planner.md §3.0): a conjunct without a
// correlated subquery before one with, then fewer estimated operator_eval (estimator.md §8.2) first,
// ties in source order. An already-ordered chain is returned unchanged; a reordered one is rebuilt
// left-deep.
func orderFilterConjuncts(e *rExpr) *rExpr {
	type conjunctKey struct {
		correlated bool
		nodes      int64
	}
	less := func(a, b conjunctKey) bool {
		if a.correlated != b.correlated {
			return !a.correlated
		}
		return a.nodes < b.nodes
	}
	conjuncts := flattenConjuncts(e)
	keys := make([]conjunctKey, len(conjuncts))
	sorted := true
	for i, c := range conjuncts {
		keys[i] = conjunctKey{hasCorrelatedSubquery(c), estimatorOperatorNodes(c)}
		if i > 0 && less(keys[i], keys[i-1]) {
			sorted = false
		}
	}
	if sorted {
		return e
	}
	order := make([]int, len(conjuncts))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		switch {
		case less(keys[a], keys[b]):
			return -1
		case less(keys[b], keys[a]):
			return 1
		}
		return 0
	})
	out := conjuncts[order[0]]
	for _, i := range order[1:] {
		out = &rExpr{kind: reAnd, lhs: out, rhs: conjuncts[i]}
	}
	return out
}

// hasCorrelatedSubquery reports whether e contains a subquery that is re-run per row (one that
// references this query level or an enclosing one, so the uncorrelated fold leaves it in place).
func hasCorrelatedSubquery(e *rExpr) bool {
	if e.kind == reSubquery && e.subPlan != nil && queryPlanReferencesOuter(e.subPlan, 0) {
		return true
	}
	if (e.kind == reAnd || e.kind == reOr) && e.lhs.kind == e.kind {
		// A left-deep AND / OR chain (an IN list's desugar, grammar.md §20) is walked along its
		// left spine iteratively, not by recursing into each lhs, so the stack does not grow with
		// the chain (cost.md §7f).
		node := e
		for node.kind == e.kind {
			if hasCorrelatedSubquery(node.rhs) {
				return true
			}
			node = node.lhs
		}
		return hasCorrelatedSubquery(node)
	}
	for child := range e.children {
		if hasCorrelatedSubquery(child) {
			return true
		}
	}
	return false
}

// resolveWholeRowRecord resolves a record whole-row reference (spec/design/grammar.md §15
// "Whole-row references"): ROW(…) over the relation's columns, typed as an anonymous record whose
// fields carry the column names — so row_to_json(t) keys its members by them — and NULL where
// presence (a NOT NULL column) is NULL, a NULL-extended row. e is the whole expression: a GROUP BY t
// key it matches reads that slot.
func resolveWholeRowRecord(s *scope, ag *aggCtx, e exprNode, w wholeRow) (*rExpr, resolvedType, error) {
	if slot, ty, ok := matchGroupExpr(ag, e); ok {
		return &rExpr{kind: reColumn, index: slot}, ty, nil
	}
	if w.unreadable != nil {
		return nil, resolvedType{}, w.unreadable
	}
	nodes := make([]*rExpr, len(w.fields))
	fields := make([]compositeRField, len(w.fields))
	for i, f := range w.fields {
		node, ty, err := resolveColumnRef(s, ag, f.col, s.columnOf(f.col).Name)
		if err != nil {
			return nil, resolvedType{}, err
		}
		nodes[i] = node
		fields[i] = compositeRField{name: f.name, ty: ty}
	}
	ty := resolvedType{kind: rtComposite, comp: &compositeRType{fields: fields}}
	row := &rExpr{kind: reRow, sargs: nodes}
	if w.presence == nil {
		return row, ty, nil
	}
	test, _, err := resolveColumnRef(s, ag, *w.presence, s.columnOf(*w.presence).Name)
	if err != nil {
		return nil, resolvedType{}, err
	}
	return nullUnlessPresent(test, row, ty), ty, nil
}

// resolveColumnRef turns a chain resolution into a resolved node + type (§26). A Local column
// obeys the grouping rule (collectColumn); an Outer (correlated) reference is a per-outer-row
// CONSTANT, so it bypasses that rule and resolves to an reOuterColumn reading the enclosing row at
// eval; its type is the ancestor column's.
func resolveColumnRef(s *scope, ag *aggCtx, r resolved, name string) (*rExpr, resolvedType, error) {
	// A column whose type is or contains an unavailable host type cannot be read (host-types.md §9).
	if !r.layered && s.catalog != nil {
		snap := s.catalog.readSnap()
		if e := s.columnOf(r).Type.unavailableHost(snap.compositeType); e != nil {
			return nil, resolvedType{}, e.unavailableErr()
		}
	}
	// A GROUP BY key that is an enclosing query's column or a virtual one reads its group slot
	// (query.group_by_correlated, generated-columns.md §5.4) — so a ROLLUP grand-total row sees it NULL,
	// as in PostgreSQL.
	if slot, ty, ok := matchGroupColumn(ag, r); ok {
		return &rExpr{kind: reColumn, index: slot}, ty, nil
	}
	if r.layered {
		return resolveLayerRef(s, ag, r, name)
	}
	if r.level == 0 {
		return collectColumn(s, ag, r.index, name)
	}
	return outerColumnRef(s, ag, r.level, r.index, resolvedTypeOfCol(s.columnOf(r).Type, s.catalog.readSnap()), name)
}

// outerColumnRef builds the correlated reference to flat column idx of the scope `level` hops out
// (§26). An ancestor that is GROUPED (scope.grouped — its projection / HAVING / ORDER BY planned this
// subquery) hands the subquery its GROUP row, so the column must be one of its grouping keys (else
// 42803, PostgreSQL's "subquery uses ungrouped column") and the node reads that key's slot; an
// ungrouped ancestor hands its input row, read at the flat index. The index is thus always a slot of
// the row the evaluator finds `level` frames out.
func outerColumnRef(s *scope, ag *aggCtx, level, idx int, ty resolvedType, name string) (*rExpr, resolvedType, error) {
	// A virtual generated column reads as its expansion (generated-columns.md §5).
	if isVirtualAt(s.ancestor(level), idx) {
		return resolveVirtualColumn(s, ag, level, idx, name)
	}
	slot := idx
	if anc := s.ancestor(level); anc.grouped {
		slot = slices.Index(anc.groupKeys, idx)
		if slot < 0 {
			return nil, resolvedType{}, newError(GroupingError, "subquery uses ungrouped column "+name+" from outer query")
		}
	}
	return &rExpr{kind: reOuterColumn, level: level, index: slot}, ty, nil
}

// planSubquery plans a subquery operand against the scope chain (§26). Rejects a non-SELECT
// context (UPDATE/DELETE/INSERT — allowSubquery=false) with 0A000. A $N inside the subquery is
// allowed: the shared params table is threaded into the inner plan, so a parameter typed by an
// inner context (WHERE inner.col = $1) infers statement-wide and unifies with any outer use of the
// same $N. A parameter with NO type context anywhere stays uninferred and finalize raises 42P18 (a
// documented divergence from PostgreSQL, which defaults such a $N to text — grammar.md §26). The
// inner query is resolved ONCE, with `s` as its parent, so correlated references become
// reOuterColumn and errors fire even over an empty outer.
func planSubquery(s *scope, inner queryExpr, ag *aggCtx, params *paramTypes) (queryPlan, error) {
	if !s.allowSubquery {
		return queryPlan{}, newError(FeatureNotSupported, "subqueries are only supported in a SELECT statement")
	}
	// Every form funnels through here, even in a projection or a nested
	// expression. Only the prepared SELECT path vets correlated probes.
	beforeBodies := len(params.probeBodies)
	// The inner query sees whether THIS level evaluates its row grouped (scope.grouped): a
	// collecting context plans the subquery over the group row, any other over the input row.
	savedGrouped, savedKeys := s.grouped, s.groupKeys
	s.grouped, s.groupKeys = ag != nil && ag.collecting, nil
	if s.grouped {
		s.groupKeys = ag.groupKeys
	}
	defer func() { s.grouped, s.groupKeys = savedGrouped, savedKeys }()
	outerUnsafe := params.attemptUnsafe
	params.attemptUnsafe = false
	// A subquery inherits the enclosing scope's CTE bindings directly (cte.md §2): a CTE is
	// visible inside a nested subquery without counting as a correlation level.
	// Only count the nested bindings visible on entry. Planning bumps their counters even
	// for references in deeper bodies, but a shadowing definition has its own counter.
	nestedRefs := func() int {
		total := 0
		for _, cte := range s.ctes {
			if cte.nested {
				total += cte.refs
			}
		}
		return total
	}
	before := nestedRefs()
	plan, err := s.catalog.planQuery(inner, s, s.ctes, params)
	plan.readsNestedCTE = nestedRefs() != before
	if params.probeBodies == nil || plan.sel == nil || len(params.probeBodies) != beforeBodies || plan.readsNestedCTE {
		params.uncacheable = true
	} else {
		params.probeBodies = append(params.probeBodies, plan.sel)
	}
	params.lastSubqueryAttemptSafe = !params.attemptUnsafe
	params.attemptUnsafe = params.attemptUnsafe || outerUnsafe
	return plan, err
}

// planRowSubquery plans a ROW-VALUED subquery (grammar.md §26) whose left operand is a row
// constructor of `arity` fields: the body must yield exactly `arity` columns (fewer / more is 42601,
// PostgreSQL's "subquery has too few / too many columns"). Returns the plan and the anonymous
// composite type its rows take (fields f1…fN over the column types, like a ROW(…) constructor).
func planRowSubquery(s *scope, inner queryExpr, arity int, ag *aggCtx, params *paramTypes) (queryPlan, resolvedType, error) {
	plan, err := planSubquery(s, inner, ag, params)
	if err != nil {
		return queryPlan{}, resolvedType{}, err
	}
	colTypes := plan.columnTypes()
	if len(colTypes) != arity {
		which := "many"
		if len(colTypes) < arity {
			which = "few"
		}
		return queryPlan{}, resolvedType{}, newError(SyntaxError, fmt.Sprintf("subquery has too %s columns", which))
	}
	fields := make([]compositeRField, len(colTypes))
	for i, ty := range colTypes {
		fields[i] = compositeRField{name: fmt.Sprintf("f%d", i+1), ty: ty}
	}
	return plan, resolvedType{kind: rtComposite, comp: &compositeRType{fields: fields}}, nil
}

// planMembershipSubquery plans the body of an IN / ANY / ALL subquery, returning the plan, the
// element type each body row contributes, and whether it is ROW-VALUED. A row-constructor `lhs`
// makes it row-valued (planRowSubquery); any other `lhs` needs exactly one body column (42601
// otherwise).
func planMembershipSubquery(s *scope, lhs exprNode, inner queryExpr, ag *aggCtx, params *paramTypes) (queryPlan, resolvedType, bool, error) {
	if lhs.Kind == exprRow {
		plan, ty, err := planRowSubquery(s, inner, len(lhs.RowItems), ag, params)
		if err != nil {
			return queryPlan{}, resolvedType{}, false, err
		}
		return plan, ty, true, nil
	}
	plan, err := planSubquery(s, inner, ag, params)
	if err != nil {
		return queryPlan{}, resolvedType{}, false, err
	}
	if len(plan.columnTypes()) != 1 {
		return queryPlan{}, resolvedType{}, false, newError(SyntaxError, "subquery has too many columns")
	}
	return plan, plan.columnTypes()[0], false, nil
}

// resolveSubscriptInt resolves one array-subscript bound to an integer rExpr (a literal adapts to
// int4; a non-integer is 42804). A NULL-typed bound is accepted — it evaluates to a NULL subscript
// → NULL result (spec/design/array.md §6).
func resolveSubscriptInt(s *scope, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, error) {
	idxCtx := scalarInt32
	node, ty, err := resolve(s, e, &idxCtx, ag, params)
	if err != nil {
		return nil, err
	}
	// PostgreSQL coerces a subscript to int4 by assignment: an integer constant beyond it is 22003.
	if node, ty, err = narrowAssignedConst(node, ty, idxCtx, e); err != nil {
		return nil, err
	}
	if ty.kind != rtInt && ty.kind != rtNull {
		return nil, typeError(fmt.Sprintf("array subscript must be an integer, not %s", rtName(ty)))
	}
	return node, nil
}

// resolveSubscriptIntPtr resolves an optional (possibly-omitted) slice bound; nil stays nil.
func resolveSubscriptIntPtr(s *scope, e *exprNode, ag *aggCtx, params *paramTypes) (*rExpr, error) {
	if e == nil {
		return nil, nil
	}
	return resolveSubscriptInt(s, *e, ag, params)
}

// resolve resolves one Expr into an rExpr plus its static type. ctx (non-nil) is the
// type an untyped integer literal should adapt to (spec/design/types.md §6); nil
// defaults a bare literal to i64.
func resolve(s *scope, e exprNode, ctx *scalarType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if params == nil {
		r, ty, err := resolveNode(s, e, ctx, ag, params)
		if err != nil {
			return nil, resolvedType{}, locateNodeError(err, e)
		}
		return r, ty, nil
	}
	// A CAST(x AS t) of a non-literal is located by whether it is a no-op, decided from x's
	// resolved type (spec/design/error-fields.md §10.2): the operand's resolution one level down
	// records it in the slot pushed here.
	params.resolveDepth++
	depth := params.resolveDepth
	decide := e.Kind == exprCast && castLocationDecided(e)
	if decide {
		params.castOperands = append(params.castOperands, castOperandSlot{depth: depth + 1, kind: e.Cast.Inner.Kind, pos: e.Cast.Inner.Pos})
	}
	r, ty, err := resolveNode(s, e, ctx, ag, params)
	var slot castOperandSlot
	if decide {
		slot = params.castOperands[len(params.castOperands)-1]
		params.castOperands = params.castOperands[:len(params.castOperands)-1]
	}
	params.resolveDepth--
	if err != nil {
		return nil, resolvedType{}, locateNodeError(err, e)
	}
	if decide {
		atomic.StoreUint32(&e.Cast.noop, castVerdict(s, e, slot, ty))
	}
	if n := len(params.castOperands); n > 0 {
		if top := &params.castOperands[n-1]; top.depth == depth && top.kind == e.Kind && top.pos == e.Pos {
			top.ty, top.seen = ty, true
		}
	}
	return r, ty, nil
}

// castOperandSlot is a CAST(x AS t) being resolved: where its operand x resolves (the resolve depth,
// and x's kind and position), and x's type once it has.
type castOperandSlot struct {
	depth int
	kind  exprKind
	pos   srcPos
	ty    resolvedType
	seen  bool
}

// castLocationDecided reports whether the cast e is a CAST(x AS t) whose location depends on whether
// it is a no-op: not a `::` cast (located at its operand) and not of a string or NULL literal
// (coerced in place, located at the literal).
func castLocationDecided(e exprNode) bool {
	in := e.Cast.Inner
	return e.Pos != 0 && !(in.Kind == exprLiteral && in.Literal != nil &&
		(in.Literal.Kind == literalText || in.Literal.Kind == literalNull))
}

// castVerdict decides whether the CAST(x AS t) e, resolved to castTy, is a no-op — PostgreSQL's
// coerce_to_target_type returning x itself (spec/design/error-fields.md §10.2): x's type is exactly
// the target's and its typmod equals the target's. A numeric literal has PostgreSQL's literal type,
// a bind parameter is never a no-op, and a domain is its own type: a cast to domain d is a no-op only
// for an operand of d, and an operand of a domain is never a no-op to another type.
func castVerdict(s *scope, e exprNode, slot castOperandSlot, castTy resolvedType) uint32 {
	verdict := func(noop bool) uint32 {
		if noop {
			return castNoop
		}
		return castConverts
	}
	in := e.Cast.Inner
	if isDomainCastTarget(s, e.Cast.TypeName) {
		return verdict(operandDomain(s, in) == e.Cast.TypeName)
	}
	var inTy resolvedType
	switch {
	case in.Kind == exprParam:
		return castConverts
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalInt:
		if in.Literal.Int >= math.MinInt32 && in.Literal.Int <= math.MaxInt32 {
			inTy = resolvedTypeOf(scalarInt32)
		} else {
			inTy = resolvedTypeOf(scalarInt64)
		}
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalDecimal:
		inTy = resolvedType{kind: rtDecimal}
	case slot.seen:
		inTy = slot.ty
	case in.Kind == exprRow:
		// A ROW(…) cast to a composite type casts field by field and never resolves the ROW as one
		// value (resolveRowToComposite): an anonymous record into a named type always converts.
		return castConverts
	default:
		return castUnresolved
	}
	if operandDomain(s, in) != "" {
		return castConverts
	}
	return verdict(resolvedTypeEqual(inTy, castTy) && deriveTypmod(s, in).equal(deriveTypmod(s, e)))
}

// operandDomain is the domain e is typed by syntactically — a column declared with a domain, or a
// cast to one — or "" (spec/design/error-fields.md §10.2).
func operandDomain(s *scope, e exprNode) string {
	if r, ok, err := s.columnRef(&e); ok {
		if err == nil {
			if d := s.columnOf(r).Domain; d != nil {
				return d.typeText()
			}
		}
		return ""
	}
	switch e.Kind {
	case exprCast:
		if isDomainCastTarget(s, e.Cast.TypeName) {
			return e.Cast.TypeName
		}
	}
	return ""
}

// firstPass is an operand's first, hint-free resolution, kept so a second, hinted pass can reuse it
// (reResolve). Two-pass operand resolution (`||`, the containment operators, the polymorphic array
// functions, …) resolves an operand once to learn its type, then again with the element type its
// sibling fixed. Resolving the whole operand twice would resolve every nested two-pass operand twice
// per level, so a nested chain would cost 2^depth before any cost is metered (cost.md §7).
type firstPass struct {
	node *rExpr
	ty   resolvedType
	// shape holds the child results a hint passes through to, for an ARRAY[…], COLLATE, or unary
	// minus whose children the hint can change; the zero value (shapeOpaque) otherwise.
	shape firstShape
}

type firstShapeKind uint8

const (
	shapeOpaque firstShapeKind = iota
	// shapeArray: an ARRAY[…] constructor — each item's type and shape (its node is the array's
	// element, sargs[i]).
	shapeArray
	// shapeWrap: a COLLATE (the node is the operand's) or a unary minus (the node's operand) — the
	// operand's type and shape.
	shapeWrap
)

type firstShape struct {
	kind  firstShapeKind
	items []typedShape // shapeArray
	inner *typedShape  // shapeWrap
}

// typedShape is a child's first-pass type and shape (its node lives in the parent's node).
type typedShape struct {
	ty    resolvedType
	shape firstShape
}

// opaqueFirst takes a resolution as final: a second pass resolves its expression afresh only if it is
// hint-sensitive.
func opaqueFirst(node *rExpr, ty resolvedType) firstPass {
	return firstPass{node: node, ty: ty}
}

// hintSensitive reports whether resolving e under a hint can differ from resolving it with none. The
// hint (ctx) reaches only an integer, decimal, or string literal and a bind parameter, through an
// ARRAY[…], a COLLATE, or a unary minus. (IN / BETWEEN pass ctx to their desugared OR / AND / NOT,
// which ignore it.) Every other node resolves its children with hints of its own, so its resolution
// is the same under any hint: the same node, type, errors, and parameter types (a repeated parameter
// inference is an idempotent join, paramTypes.noteCol).
func hintSensitive(e exprNode) bool {
	switch e.Kind {
	case exprParam:
		return true
	case exprLiteral:
		k := e.Literal.Kind
		return k == literalInt || k == literalDecimal || k == literalText
	case exprArray:
		for i := range e.RowItems {
			if hintSensitive(e.RowItems[i]) {
				return true
			}
		}
		return false
	case exprCollate:
		return hintSensitive(e.Collate.Inner)
	case exprUnary:
		return e.Unary.Op == opNeg && hintSensitive(e.Unary.Operand)
	}
	return false
}

// resolveFirst resolves e with no hint, as resolve(s, e, nil, …), keeping what reResolve needs.
func resolveFirst(s *scope, e exprNode, ag *aggCtx, params *paramTypes) (firstPass, error) {
	f, err := resolveFirstNode(s, e, ag, params)
	if err != nil {
		return firstPass{}, locateNodeError(err, e)
	}
	return f, nil
}

func resolveFirstNode(s *scope, e exprNode, ag *aggCtx, params *paramTypes) (firstPass, error) {
	// A node matching a GROUP BY expression resolves to its group slot under any hint.
	if !hintSensitive(e) || isGroupExpr(ag, e) {
		node, ty, err := resolveNode(s, e, nil, ag, params)
		return opaqueFirst(node, ty), err
	}
	switch {
	case e.Kind == exprArray:
		nodes := make([]*rExpr, len(e.RowItems))
		elemTypes := make([]resolvedType, len(e.RowItems))
		shapes := make([]typedShape, len(e.RowItems))
		for i := range e.RowItems {
			f, err := resolveFirst(s, e.RowItems[i], ag, params)
			if err != nil {
				return firstPass{}, err
			}
			nodes[i] = f.node
			elemTypes[i] = f.ty
			shapes[i] = typedShape{ty: f.ty, shape: f.shape}
		}
		node, ty, err := arrayCtorNode(s, e.RowItems, nodes, elemTypes, ag, params)
		if err != nil {
			return firstPass{}, err
		}
		// An item converted to a host common type (host-types.md §5.3) is kept as converted.
		for i := range shapes {
			shapes[i].ty = elemTypes[i]
		}
		return firstPass{node: node, ty: ty, shape: firstShape{kind: shapeArray, items: shapes}}, nil
	case e.Kind == exprCollate:
		f, err := resolveFirst(s, e.Collate.Inner, ag, params)
		if err != nil {
			return firstPass{}, err
		}
		node, ty, err := collateNode(s, e.Collate.Collation, f.node, f.ty)
		if err != nil {
			return firstPass{}, err
		}
		return firstPass{node: node, ty: ty, shape: firstShape{kind: shapeWrap, inner: &typedShape{ty: f.ty, shape: f.shape}}}, nil
	case e.Kind == exprUnary && e.Unary.Op == opNeg:
		if isUnknownLiteral(e.Unary.Operand) {
			return firstPass{}, ambiguousOperator("-", false)
		}
		f, err := resolveFirst(s, e.Unary.Operand, ag, params)
		if err != nil {
			return firstPass{}, err
		}
		node, ty, err := negNode(f.node, f.ty)
		if err != nil {
			return firstPass{}, err
		}
		return firstPass{node: node, ty: ty, shape: firstShape{kind: shapeWrap, inner: &typedShape{ty: f.ty, shape: f.shape}}}, nil
	}
	node, ty, err := resolveNode(s, e, nil, ag, params)
	return opaqueFirst(node, ty), err
}

// reResolve resolves e under the hint ctx, as resolve(s, e, ctx, …), given its resolveFirst result.
// Only the literals and parameters the hint reaches are resolved again; every other subexpression
// keeps its first resolution, so each is resolved once however deeply two-pass operands nest.
func reResolve(s *scope, e exprNode, ctx *scalarType, first firstPass, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if !hintSensitive(e) {
		return first.node, first.ty, nil
	}
	r, ty, err := reResolveNode(s, e, ctx, first, ag, params)
	if err != nil {
		return nil, resolvedType{}, locateNodeError(err, e)
	}
	return r, ty, nil
}

// isGroupExpr reports whether e matches a GROUP BY expression (resolveNode's group-slot rule).
func isGroupExpr(ag *aggCtx, e exprNode) bool {
	_, _, ok := matchGroupExpr(ag, e)
	return ok
}

func reResolveNode(s *scope, e exprNode, ctx *scalarType, first firstPass, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	switch {
	case e.Kind == exprArray && first.shape.kind == shapeArray && first.node.kind == reArray:
		nodes := make([]*rExpr, len(e.RowItems))
		elemTypes := make([]resolvedType, len(e.RowItems))
		for i := range e.RowItems {
			item := first.shape.items[i]
			f := firstPass{node: first.node.sargs[i], ty: item.ty, shape: item.shape}
			node, ty, err := reResolve(s, e.RowItems[i], ctx, f, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = node
			elemTypes[i] = ty
		}
		return arrayCtorNode(s, e.RowItems, nodes, elemTypes, ag, params)
	case e.Kind == exprCollate && first.shape.kind == shapeWrap:
		f := firstPass{node: first.node, ty: first.shape.inner.ty, shape: first.shape.inner.shape}
		inner, ty, err := reResolve(s, e.Collate.Inner, ctx, f, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return collateNode(s, e.Collate.Collation, inner, ty)
	case e.Kind == exprUnary && e.Unary.Op == opNeg && first.shape.kind == shapeWrap && first.node.kind == reNeg:
		f := firstPass{node: first.node.operand, ty: first.shape.inner.ty, shape: first.shape.inner.shape}
		operand, ty, err := reResolve(s, e.Unary.Operand, ctx, f, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return negNode(operand, ty)
	}
	// A literal, a parameter, or a node resolved whole the first time: resolve it afresh.
	return resolveNode(s, e, ctx, ag, params)
}

// arrayCtorNode builds an ARRAY[…] constructor from its resolved items (spec/design/array.md §1). The
// item types unify; items that are themselves arrays make a nested (multidim-stacking) constructor
// whose result is the SAME array type (dimension-agnostic, §2/§4), otherwise a flat 1-D array of the
// unified element.
//
// The elements unify as COALESCE's arguments do (types.md §4): a bpchar / text mix converts to the
// first's type, an f32 element of an f64 array is wrapped in the ordinary f32 → f64 cast (charged,
// as a COALESCE arm's — cost.md "Mixed-width floats"), and an integer element of a decimal array
// converts scale-0 for nothing — a constant at resolve, any other element at eval (caseDecimal).
// elemTypes is updated for each element whose node now has the common type.
// A host-registered element type among others unifies by select_common_type, each other element
// converted to it (host-types.md §5.3).
func arrayCtorNode(s *scope, items []exprNode, nodes []*rExpr, elemTypes []resolvedType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	common, hostUnified, err := unifyHostInputs(s, items, argNodePtrs(nodes), elemTypes, arrayElementPair, "ARRAY", fixedMismatch("array elements must all be of the same type"), ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if !hostUnified {
		adaptBpcharArms(items, argNodePtrs(nodes), elemTypes, identityOrder(len(nodes)))
		common, err = unifyArrayElementTypes(elemTypes)
		if err != nil {
			return nil, resolvedType{}, positionError(err, mismatchLocation(elemTypes, items, arrayElementTypesUnify))
		}
	}
	if common.kind == rtArray {
		return &rExpr{kind: reArray, sargs: nodes, nested: true}, common, nil
	}
	widenInts := false
	for i, t := range elemTypes {
		switch {
		case isFloatKind(common.kind) && !resolvedTypeEqual(t, common) && t.kind != rtNull:
			st, _ := floatCommonType(common)
			nodes[i], elemTypes[i] = castToFloat(nodes[i], t, st), common
		case common.kind == rtDecimal && t.kind == rtInt && nodes[i].kind == reConstInt:
			nodes[i], elemTypes[i] = &rExpr{kind: reConstDecimal, literal: DecimalValue(decimalFromInt64(nodes[i].cInt))}, common
		case common.kind == rtDecimal && t.kind == rtInt:
			widenInts = true
		}
	}
	return &rExpr{kind: reArray, sargs: nodes, caseDecimal: widenInts}, resolvedType{kind: rtArray, elem: &common}, nil
}

// collateNode is `expr COLLATE "name"` over its resolved operand (spec/design/collation.md §1): the
// operand must be collatable (text / text[], 42804, PG-matching) and the named collation must exist
// ("C" or loaded, else 42704). A runtime PASSTHROUGH — a collation only changes the ORDERING
// comparisons / ORDER BY, derived from the AST at those sites — so it returns the operand unchanged.
func collateNode(s *scope, collation string, inner *rExpr, ty resolvedType) (*rExpr, resolvedType, error) {
	if !ty.collatable() && ty.kind != rtNull {
		return nil, resolvedType{}, typeError(fmt.Sprintf("collations are not supported by type %s", rtName(ty)))
	}
	if _, err := resolveCollationName(s.catalog, collation); err != nil {
		return nil, resolvedType{}, err
	}
	return inner, ty, nil
}

// negNode is unary minus over its resolved operand (prefixNode).
func negNode(rop *rExpr, ty resolvedType) (*rExpr, resolvedType, error) {
	return prefixNode("-", rop, ty)
}

// prefixNode is prefix operator sym over its resolved operand: the reserved prefix operator taking the
// operand's type (`-` over an integer, decimal and float keeping the width, and an interval —
// interval.md §5; `~` over an integer — functions.md §2.1), bound through its kernel
// (builtin-registration.md §7 step 6c item 3), from the process-wide reserved tier every registry
// shares. An unknown-typed operand (an untyped $N) matches every one of them and none is best:
// PostgreSQL's 42725; any other type, or a symbol with no reserved prefix operator, has no operator
// (42883).
func prefixNode(sym string, rop *rExpr, ty resolvedType) (*rExpr, resolvedType, error) {
	ch, ok := builtinTier().prefixOperatorFor(sym, ty)
	if !ok {
		if ty.kind == rtNull && builtinPrefixSymbol(sym) {
			return nil, resolvedType{}, ambiguousOperator(sym, false)
		}
		return nil, resolvedType{}, noPrefixOperator(sym, ty)
	}
	node, rty := bindReservedOperator(ch, rop, nil)
	return node, rty, nil
}

// builtinPrefixSymbol reports whether sym spells a built-in prefix operator (`-`, `~`).
func builtinPrefixSymbol(sym string) bool {
	for _, o := range builtinTier().symbolRows(sym) {
		if o.Kind == "arithmetic" && o.Arity == 1 {
			return true
		}
	}
	return false
}

// noOperator is PostgreSQL's "operator does not exist" (42883) for the binary operator sym over an
// operand pair it has no implementation for (spec/design/error-fields.md §10.2): the error every
// operator type mismatch reports, as PostgreSQL's operator lookup does.
func noOperator(sym string, lt, rt resolvedType) error {
	return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s %s", rtName(lt), sym, rtName(rt)))
}

// ambiguousOperator is PostgreSQL's "operator is not unique" (42725) for an arithmetic operator sym
// whose every operand is untyped — a bare string literal or NULL (isUnknownLiteral): several of its
// operators match unknown operands and none is best (error-fields.md §11.7). binary selects the
// infix form `unknown + unknown`, else the prefix `- unknown`.
func ambiguousOperator(sym string, binary bool) error {
	if binary {
		return newError(AmbiguousFunction, fmt.Sprintf("operator is not unique: unknown %s unknown", sym))
	}
	return newError(AmbiguousFunction, fmt.Sprintf("operator is not unique: %s unknown", sym))
}

// noPrefixOperator is noOperator for a prefix operator.
func noPrefixOperator(sym string, t resolvedType) error {
	return newError(UndefinedFunction, fmt.Sprintf("operator does not exist: %s %s", sym, rtName(t)))
}

// comparisonOperatorError is the operator error for a pair classifyComparable rejected: its type
// mismatch is the operator's 42883 (noOperator). An error the check decided otherwise — a row
// comparison of unequal sizes (no hint), a non-comparable type's own 42883 — passes through.
func comparisonOperatorError(err error, sym string, lt, rt resolvedType) error {
	var ee *EngineError
	if errors.As(err, &ee) && ee.State == DatatypeMismatch && !ee.hintDecided {
		return noOperator(sym, lt, rt)
	}
	return err
}

// likeOperatorSymbol is PostgreSQL's operator name for a LIKE form: `~~`, `~~*`, `!~~`, `!~~*`.
func likeOperatorSymbol(like *likeExpr) string {
	sym := "~~"
	if like.Insensitive {
		sym = "~~*"
	}
	if like.Negated {
		sym = "!" + sym
	}
	return sym
}

// regexOperatorSymbol is a regular-expression match's operator name: `~`, `~*`, `!~`, `!~*` (SIMILAR
// TO is `~` over the translated pattern, as in PostgreSQL).
func regexOperatorSymbol(rx *regexExpr) string {
	sym := "~"
	if rx.Insensitive {
		sym = "~*"
	}
	if rx.Negated {
		sym = "!" + sym
	}
	return sym
}

// locateNodeError decides the position of an error leaving node e's resolution
// (spec/design/error-fields.md §10.2). A function call's 42883 / 42725 points at its name; an
// operator's 42883 (no operator for these operand types) points at the operator and carries
// PostgreSQL's operator hint (§11.7). AND / OR / NOT name the offending operand instead, at their
// raise site. A string literal's input error points at the
// literal. An error an operand raised was already decided by that operand's own resolution, so the
// enclosing node never claims it.
func locateNodeError(err error, e exprNode) error {
	var ee *EngineError
	if !errors.As(err, &ee) {
		return err
	}
	operatorError := ee.State == UndefinedFunction || ee.State == DatatypeMismatch || ee.State == AmbiguousFunction
	var pos srcPos
	operatorHint := ""
	switch e.Kind {
	case exprFuncCall:
		if ee.State == UndefinedFunction || ee.State == AmbiguousFunction || ee.State == WrongObjectType {
			pos = e.Pos
		}
	case exprBinary:
		if operatorError && e.Binary.Op != opAnd && e.Binary.Op != opOr {
			operatorHint = hintOperatorNoMatch
			if isUnknownLiteral(e.Binary.Lhs) && isUnknownLiteral(e.Binary.Rhs) {
				operatorHint = hintOperatorAmbiguous
			}
			pos = e.Pos
		}
	case exprUnary:
		if operatorError && (e.Unary.Op == opNeg || e.Unary.Op == opGenericPrefix) {
			operatorHint = hintOperatorNoMatchPrefix
			if isUnknownLiteral(e.Unary.Operand) {
				operatorHint = hintOperatorAmbiguous
			}
			pos = e.Pos
		}
	case exprIsDistinct, exprNullIf, exprLike, exprRegex, exprInSubquery, exprQuantified, exprQuantifiedSubquery:
		if operatorError {
			operatorHint = hintOperatorNoMatch
			pos = e.Pos
		}
	case exprLiteral:
		// A string literal adapting to its context (a uuid / bytea / date / json … sibling) is
		// input-converted here, like PostgreSQL's parse-time coercion of an unknown literal.
		if e.Literal.Kind == literalText {
			pos = e.Pos
		}
	case exprCast:
		// A cast's unknown target type points at the type name; a cast with no conversion for its
		// operand type at the `::` / CAST token (42846, as PostgreSQL; a 42804 of the operand's).
		switch ee.State {
		case UndefinedObject:
			pos = e.Cast.TypePos
		case DatatypeMismatch, CannotCoerce:
			pos = e.Cast.CastPos
		}
	case exprTypedLiteral:
		if ee.State == UndefinedObject {
			pos = e.TypeLitPos
		}
	case exprExtract:
		// EXTRACT is PostgreSQL's extract(…) function: a source type with none is its lookup failure.
		if ee.State == UndefinedFunction {
			pos = e.Pos
		}
	}
	// The operator's own type error — not one an operand decided, nor one positioned inside a
	// subquery — is PostgreSQL's "operator does not exist", or "operator is not unique" (§11.7).
	if operatorHint != "" && !ee.located && ee.Position == 0 {
		if ee.State == AmbiguousFunction {
			operatorHint = hintOperatorAmbiguous
		}
		ee.defaultHint(operatorHint)
	}
	return locateError(err, pos)
}

// isUnknownLiteral reports whether e is an operand PostgreSQL types as unknown: a bare string literal
// or NULL. An arithmetic operator over only such operands is PostgreSQL's ambiguous operator (42725,
// ambiguousOperator), and any other operator over them with no implementation carries the same hint
// (spec/design/error-fields.md §11.7).
func isUnknownLiteral(e exprNode) bool {
	return e.Kind == exprLiteral && (e.Literal.Kind == literalText || e.Literal.Kind == literalNull)
}

// exprLocation is an expression's location for an error that names the whole expression —
// PostgreSQL's exprLocation, the leftmost character the expression was written at, its folded
// grouping parentheses excluded (spec/design/error-fields.md §10.2). 0 when jed did not record it
// (stored text, or a CAST(x AS t) never resolved, whose location depends on the conversion): the
// error then carries no position rather than a wrong one.
func exprLocation(e exprNode) srcPos {
	switch e.Kind {
	case exprColumn, exprQualifiedColumn, exprLiteral, exprTypedLiteral, exprUnary, exprCase, exprFuncCall,
		exprParam, exprRow, exprArray, exprCoalesce, exprGreatestLeast, exprExtract, exprScalarSubquery, exprArraySubquery,
		exprExists, exprJsonCtor, exprJsonExists, exprJsonValue, exprJsonQuery:
		return e.Pos
	case exprCast:
		// A `::` cast is located at its operand (the leftmost token). CAST(x AS t) is located at a
		// string or NULL literal operand (PostgreSQL coerces it in place); any other CAST(x AS t) at
		// x when the resolver found it a no-op and at CAST otherwise — unlocated if it was never
		// resolved.
		if !castLocationDecided(e) {
			return exprLocation(e.Cast.Inner)
		}
		switch atomic.LoadUint32(&e.Cast.noop) {
		case castNoop:
			return exprLocation(e.Cast.Inner)
		case castConverts:
			return e.Pos
		}
		return 0
	case exprCollate:
		return exprLocation(e.Collate.Inner)
	case exprFieldAccess, exprSubscript:
		return exprLocation(*e.Base)
	case exprIsNull:
		return exprLocation(e.IsNullOf.Operand)
	case exprIsJson:
		return exprLocation(e.IsJsonOf.Operand)
	case exprIsBool:
		return exprLocation(e.IsBoolOf.Operand)
	case exprBinary:
		return exprLocation(e.Binary.Lhs)
	case exprIsDistinct:
		return exprLocation(e.IsDistinct.Lhs)
	case exprIn:
		return exprLocation(e.In.Lhs)
	case exprBetween:
		return exprLocation(e.Between.Lhs)
	case exprLike:
		return exprLocation(e.Like.Lhs)
	case exprRegex:
		return exprLocation(e.Regex.Lhs)
	case exprInSubquery:
		return exprLocation(e.InSubquery.Lhs)
	case exprQuantified:
		return exprLocation(e.Quantified.Lhs)
	case exprQuantifiedSubquery:
		return exprLocation(e.QuantifiedSubquery.Lhs)
	}
	return 0
}

// resolveParamNode resolves the bare parameter e as type ct (nil = no context here), whose resolved
// form is rty, recording the inference.
func resolveParamNode(s *scope, e exprNode, ct *colType, rty resolvedType, params *paramTypes) (*rExpr, resolvedType, error) {
	// A view body has no parameters (views.md §1.1/§4.1): 42P02 where the planner meets it, so
	// earlier resolution errors keep PostgreSQL's order.
	if s != nil && s.catalog != nil && s.catalog.viewTracing() {
		return nil, resolvedType{}, newError(UndefinedParameter, fmt.Sprintf("there is no parameter $%d", e.Param))
	}
	idx0 := int(e.Param) - 1
	if err := params.noteCol(idx0, ct); err != nil {
		return nil, resolvedType{}, err
	}
	var frame *planFrame
	if s != nil {
		frame = s.catalog.currentPlanFrame()
	}
	return &rExpr{kind: reParam, index: idx0, plan: frame}, rty, nil
}

// resolvedOfParamType is the resolved form of a parameter type (a scalar, an enum, or an array,
// range, or named composite).
func resolvedOfParamType(ct colType) resolvedType {
	switch {
	case ct.Enum != nil:
		return resolvedType{kind: rtEnum, enum: ct.Enum}
	case ct.Host != nil:
		return resolvedType{kind: rtHost, host: ct.Host}
	case ct.Elem != nil:
		e := resolvedOfParamType(*ct.Elem)
		return resolvedType{kind: rtArray, elem: &e}
	case ct.RangeElem != nil:
		e := resolvedOfParamType(*ct.RangeElem)
		return resolvedType{kind: rtRange, elem: &e}
	case ct.Composite:
		fields := make([]compositeRField, len(ct.Fields))
		for i, f := range ct.Fields {
			fields[i] = compositeRField{name: f.Name, ty: resolvedOfParamType(f.Type)}
		}
		return resolvedType{kind: rtComposite, comp: &compositeRType{named: true, name: ct.Name, fields: fields}}
	}
	return resolvedTypeOf(ct.Scalar)
}

// resolveUnder resolves e with type t as its context (resolve's hint): a type with a scalar member
// gives it as the hint; a scalarless built-in (uuid, builtin-registration.md §3.6 item 5) or a host
// type is adopted by a bare string literal or $N (adoptUnknownTo), as a host type's sibling is, and
// anything else resolves with no hint.
func resolveUnder(s *scope, e exprNode, t resolvedType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	return reResolveUnder(s, e, t, firstPass{}, ag, params)
}

// reResolveUnder is resolveUnder given e's resolveFirst result, as reResolve (first.node nil: none):
// a scalar type is reResolve's hint; for a type with no scalar member (uuid, bytea) only a bare
// string literal or $N is resolved again, adopting the type, and anything else keeps its first
// resolution.
func reResolveUnder(s *scope, e exprNode, t resolvedType, first firstPass, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if st, ok := scalarOfResolved(t); ok {
		if first.node == nil {
			return resolve(s, e, &st, ag, params)
		}
		return reResolve(s, e, &st, first, ag, params)
	}
	literal := e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalText
	if literal || e.Kind == exprParam {
		var r *rExpr
		rt, err := adoptUnknownTo(s, e, literal, t, &r, ag, params)
		return r, rt, err
	}
	if first.node != nil {
		return first.node, first.ty, nil
	}
	return resolve(s, e, nil, ag, params)
}

// resolveArg resolves a function argument whose slot offers hint (functions.md §9.1). A bare $N that
// an earlier occurrence in resolution order already typed is typed: it keeps that type, and the hint
// does not apply. Anything else resolves as resolve(s, e, hint, …), so an untyped $N adopts the hint,
// or stays unknown-typed without one.
func resolveArg(s *scope, e exprNode, hint *scalarType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if e.Kind == exprParam {
		if idx0 := int(e.Param) - 1; idx0 < len(params.types) && params.types[idx0] != nil {
			ct := *params.types[idx0]
			r, t, err := resolveParamNode(s, e, &ct, resolvedOfParamType(ct), params)
			if err != nil {
				return nil, resolvedType{}, locateNodeError(err, e)
			}
			return r, t, nil
		}
	}
	return resolve(s, e, hint, ag, params)
}

// inlineDatetimeElem reports whether t is an inline built-in of an integer class or the interval
// class (date, time, interval): the element types whose scalar element casts survive their scalar
// member's retirement.
func inlineDatetimeElem(t resolvedType) bool {
	if t.kind != rtHost || !t.host.inline || !t.host.preloaded() {
		return false
	}
	c := t.host.class()
	return layoutClasses[c].integer || c == layoutInterval
}

// resolveArgAdopting is resolveArg with t as the slot's type: a scalar's is resolveArg's hint; for a
// type with no scalar member (date, builtin-registration.md §3.6 item 5) a bare $N an earlier
// occurrence typed keeps its type, and any other operand resolves under t (resolveUnder: a bare
// string literal read by its input, a bare $N typed as t).
func resolveArgAdopting(s *scope, e exprNode, t resolvedType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if st, ok := scalarOfResolved(t); ok {
		return resolveArg(s, e, &st, ag, params)
	}
	if e.Kind == exprParam {
		if idx0 := int(e.Param) - 1; idx0 < len(params.types) && params.types[idx0] != nil {
			return resolveArg(s, e, nil, ag, params)
		}
	}
	return resolveUnder(s, e, t, ag, params)
}

// adoptUnknownArg types an unknown-typed function argument as ct (functions.md §9.1): a bare $N
// records the type (replacing *r); a bare NULL keeps its node, now the NULL of that type. It returns
// the argument's new type.
func adoptUnknownArg(s *scope, e exprNode, ct colType, r **rExpr, params *paramTypes) (resolvedType, error) {
	rty := resolvedOfParamType(ct)
	if e.Kind == exprParam {
		node, t, err := resolveParamNode(s, e, &ct, rty, params)
		if err != nil {
			return resolvedType{}, locateNodeError(err, e)
		}
		*r = node
		return t, nil
	}
	return rty, nil
}

// adoptContainerParam types e as the container type other of the operand beside it, when e is a bare
// parameter facing an array, range, or named composite (spec/design/api.md §5, container-typed
// parameters), or a bare string literal facing an array or range. The literal is PostgreSQL's
// unknown, so it takes its sibling's type and folds through that type's input function
// (x = '{1,2}', r && '[2,6)' — types.md §5). A string literal beside a composite stays text:
// PostgreSQL reads it as an anonymous record, which it rejects. ok is false when neither applies.
func adoptContainerParam(s *scope, e exprNode, other resolvedType, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	if e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalText {
		return adaptStringLiteralToContainer(s, e.Literal.Str, e.Pos, other, params)
	}
	if e.Kind != exprParam {
		return nil, resolvedType{}, false, nil
	}
	ct, ok := containerParamType(s, other)
	if !ok {
		return nil, resolvedType{}, false, nil
	}
	node, ty, err := resolveParamNode(s, e, &ct, other, params)
	return node, ty, true, err
}

// adaptStringLiteralToContainer folds the bare string literal str as a value of the array or range
// type other, through array_in / range_in (22P02 on malformed input, positioned at the literal). ok
// is false when other is neither.
func adaptStringLiteralToContainer(s *scope, str string, pos srcPos, other resolvedType, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	switch other.kind {
	case rtArray:
		elemCol, ok := arrayParamElem(s, *other.elem)
		if !ok {
			return nil, resolvedType{}, false, nil
		}
		iz := s.catalog.inputZone()
		val, err := coerceStringToArray(str, elemCol, iz)
		if err != nil {
			return nil, resolvedType{}, true, positionError(err, pos)
		}
		params.noteInputZone(iz)
		return valueToRExpr(val), other, true, nil
	case rtRange:
		elem, ok := rangeElemOfResolved(other.elem)
		if !ok {
			return nil, resolvedType{}, false, nil
		}
		iz := s.catalog.inputZone()
		node, rt, err := coerceStringToRangeExpr(str, elem.desc(), iz)
		if err != nil {
			return nil, resolvedType{}, true, positionError(err, pos)
		}
		params.noteInputZone(iz)
		return node, rt, true, nil
	case rtEnum:
		// An enum reads the literal by enum_in (spec/design/enum.md §2).
		l, err := other.enum.parse(str)
		if err != nil {
			return nil, resolvedType{}, true, positionError(err, pos)
		}
		return &rExpr{kind: reConstEnum, literal: enumValue(l)}, other, true, nil
	case rtHost:
		// A host type reads the literal by its input (host-types.md §3); a literal naming the
		// transaction clock (date's 'today') is its STABLE clock node (date.md §6).
		if node, ok := hostClockLiteral(other.host, str, params); ok {
			return node, other, true, nil
		}
		iz := sessionZone(s, other.host)
		v, err := parseHostIn(other.host, str, iz)
		if err != nil {
			return nil, resolvedType{}, true, positionError(err, pos)
		}
		noteSessionZone(params, iz)
		return hostConstNode(v), other, true, nil
	}
	return nil, resolvedType{}, false, nil
}

// unifiedParamType is the type a bare parameter takes as a CASE result, or a COALESCE / GREATEST /
// LEAST argument: the expression's unified type when it is a scalar or an enum (api.md §5,
// spec/design/enum.md §2), else nil (no context).
func unifiedParamType(unified resolvedType) *colType {
	if unified.kind == rtEnum {
		return &colType{Enum: unified.enum, Name: unified.enum.Name, Scalar: scalarNone}
	}
	if unified.kind == rtHost {
		ct := hostColType(unified.host)
		return &ct
	}
	if h := scalarForParamHint(unified); h != nil {
		ct := scalarColType(*h)
		return &ct
	}
	return nil
}

// containerParamType is the parameter type of a container-typed context: an array whose element is a
// scalar or a named composite, a range, or a named composite. ok is false for anything else (a
// scalar, an anonymous record, an untyped NULL).
func containerParamType(s *scope, rt resolvedType) (colType, bool) {
	switch rt.kind {
	case rtArray:
		var elem colType
		if h := ctxOf(*rt.elem); h != nil {
			elem = scalarColType(*h)
		} else if rt.elem.kind == rtComposite && rt.elem.comp.named {
			elem = resolveColType(compositeT(rt.elem.comp.name), s.catalog.readSnap().types, s.catalog.readSnap().enums)
		} else if rt.elem.kind == rtEnum {
			elem = colType{Enum: rt.elem.enum, Name: rt.elem.enum.Name, Scalar: scalarNone}
		} else if rt.elem.kind == rtHost {
			elem = hostColType(rt.elem.host)
		} else {
			return colType{}, false
		}
		return colType{Elem: &elem}, true
	case rtRange:
		es, ok := rangeElemOfResolved(rt.elem)
		if !ok {
			return colType{}, false
		}
		elem := *es.col()
		return colType{RangeElem: &elem}, true
	case rtComposite:
		if !rt.comp.named {
			return colType{}, false
		}
		return resolveColType(compositeT(rt.comp.name), s.catalog.readSnap().types, s.catalog.readSnap().enums), true
	case rtEnum:
		// An enum parameter takes a text value read by enum_in (spec/design/enum.md §2).
		return colType{Enum: rt.enum, Name: rt.enum.Name, Scalar: scalarNone}, true
	case rtHost:
		// A host parameter takes a host value or a text value read by the input (host-types.md §3).
		return hostColType(rt.host), true
	}
	return colType{}, false
}

// resolveBuiltinPrefix resolves prefix operator sym, which has built-in rows (`-`, `~`), over operand,
// resolved under the hint ctx: the built-in operator, then the host prefix operators of the symbol,
// then the built-in one over a host operand converted through its implicit cast.
func resolveBuiltinPrefix(s *scope, sym string, operand exprNode, ctx *scalarType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	m := markProbe(ag, params)
	if isUnknownLiteral(operand) {
		// Every built-in one takes an unknown operand and none is best; one of a host's `~` may.
		if sym != "-" && len(hostRegistryOf(s).prefixOperatorsFor(sym)) > 0 {
			if r, t, ok, err := resolveHostPrefixOperator(s, sym, operand, ag, params); err != nil || ok {
				return r, t, err
			}
			rewindProbe(ag, params, m)
		}
		return nil, resolvedType{}, ambiguousOperator(sym, false)
	}
	rop, ty, err := resolve(s, operand, ctx, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	node, nty, err := prefixNode(sym, rop, ty)
	if err != nil {
		reg := hostRegistryOf(s)
		// The host prefix operators of the symbol (builtin-registration.md §3.4 item 2), after the
		// built-in one, as a binary operator's are (extensibility.md §4.2.2 step 2).
		if reg != nil && len(reg.prefixOperatorsFor(sym)) > 0 {
			rewindProbe(ag, params, m)
			r, t, ok, herr := resolveHostPrefixOperator(s, sym, operand, ag, params)
			if herr != nil || ok {
				return r, t, herr
			}
			rewindProbe(ag, params, m)
			if rop, ty, err = resolve(s, operand, ctx, ag, params); err != nil {
				return nil, resolvedType{}, err
			}
			node, nty, err = prefixNode(sym, rop, ty)
		}
		// A host operand converts through its implicit cast into the operator's family
		// (extensibility.md §4.2.2 step 3, host-types.md §5.2); the first error stands otherwise.
		fams, known := operatorFamilies(reg.reservedTier().symbolRows(sym), func(o *operatorDesc) bool { return o.Kind == "arithmetic" && o.Arity == 1 }, 0)
		if c := hostFamiliesCast(reg, ty, fams, known); c != nil {
			if cn, ct, cerr := prefixNode(sym, hostCastNode(reg, c, rop), c.target.resolved()); cerr == nil {
				noteHostCall(params, reg, c.fn)
				return cn, ct, nil
			}
		}
	}
	return node, nty, err
}

func resolveNode(s *scope, e exprNode, ctx *scalarType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	// GROUP BY a general expression (aggregates.md §15): a non-column expression that structurally
	// matches a grouping-expression key resolves to that group's synthetic key slot — so `SELECT a+b
	// … GROUP BY a+b` projects the grouped value, like a grouping column. Columns keep their own path
	// (matched by index); an aggregate operand / FILTER resolves under the Forbidden mode (no
	// groupKeyExprs), so this is correctly inert there (its `a+b` is a per-row value, not the group key).
	if e.Kind != exprColumn && e.Kind != exprQualifiedColumn {
		if slot, ty, ok := matchGroupExpr(ag, e); ok {
			return &rExpr{kind: reColumn, index: slot}, ty, nil
		}
	}
	if r, rt, done, err := resolveDomainHook(s, e, ctx, ag, params); done {
		return r, rt, err
	}
	switch e.Kind {
	case exprParam:
		// A bind parameter is an adaptable operand (like an integer/string literal): it takes its
		// type from ctx — the sibling operand, target column, or CAST target. Record the inferred
		// type (nil = no context here; finalize 42P18s a parameter that never gets one).
		if ctx == nil {
			return resolveParamNode(s, e, nil, resolvedType{kind: rtNull}, params)
		}
		ct := scalarColType(*ctx)
		return resolveParamNode(s, e, &ct, resolvedTypeOf(*ctx), params)
	case exprColumn:
		// Resolve against the scope CHAIN (§26). A Local match obeys the grouping rule; an Outer
		// (correlated) match is a per-outer-row constant exempt from it (resolveColumnRef).
		r, err := s.resolveBareAt(e.Column, e.Pos)
		if err != nil {
			// No column of the name at any level: a whole-row reference to a relation of that label
			// (grammar.md §15 "Whole-row references"), else the original 42703.
			if missing, ok := err.(*EngineError); ok && missing.State == UndefinedColumn {
				w, found, werr := s.resolveWholeRow(e.Column)
				switch {
				case werr != nil:
					return nil, resolvedType{}, werr
				case !found || w.fieldsOnly:
					return nil, resolvedType{}, err
				case w.scalar:
					return resolveColumnRef(s, ag, w.col, e.Column)
				default:
					return resolveWholeRowRecord(s, ag, e, w)
				}
			}
			return nil, resolvedType{}, err
		}
		return resolveColumnRef(s, ag, r, e.Column)
	case exprQualifiedColumn:
		// A bare `rel.col` resolves strictly against the FROM relations — `qualifier` MUST name a
		// relation (else 42P01), matching PostgreSQL. Composite field access on a column is the
		// **parens-required** `(col).field` form (spec/design/composite.md §1/§S4), an
		// ExprFieldAccess, never this bare qualified-column path (PG raises 42P01 for the
		// unparenthesized `col.field` / `t.col.field` spellings).
		r, err := s.resolveQualifiedAt(e.Qualifier, e.Column, e.Pos)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return resolveColumnRef(s, ag, r, e.Column)
	case exprFieldAccess:
		// `(t).field` over a whole-row reference is the column t.field (grammar.md §15).
		if r, ok, err := s.fieldColumn(&e); err != nil {
			return nil, resolvedType{}, err
		} else if ok {
			return resolveColumnRef(s, ag, r, s.columnOf(r).Name)
		}
		// `(expr).field` — composite field selection (spec/design/composite.md §S4).
		node, ty, err := resolve(s, *e.Base, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return resolveFieldOf(node, ty, e.Field)
	case exprFieldStar:
		// `(expr).*` — whole-row expansion is a projection-list construct only; in a scalar
		// expression position it is unsupported (PG rejects row expansion here — 0A000).
		return nil, resolvedType{}, newError(FeatureNotSupported,
			"row expansion (.*) is not supported in this context")
	case exprQualifiedStar:
		// `t.*` is likewise projection-list only — resolveProjections expands it before ever
		// calling resolve(); reaching here means it appeared in a scalar position (which the parser
		// already rejects as 42601). Defensive parity with the FieldStar arm.
		return nil, resolvedType{}, newError(SyntaxError, "t.* is only allowed in a select list")
	case exprSubscript:
		// `base[..][..]` — array subscript (spec/design/array.md §6). The base must be an array
		// (else 42804). Each subscript bound is an integer (a literal adapts; a non-integer is
		// 42804). If any spec is a slice the result is the array type (a sub-array); otherwise it is
		// the element type. OOB / NULL → NULL is an evaluation-time rule, not a resolve error.
		baseNode, baseTy, err := resolve(s, *e.Base, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if baseTy.kind != rtArray {
			return nil, resolvedType{}, typeError(fmt.Sprintf(
				"cannot subscript a value of type %s, which is not an array", rtName(baseTy),
			))
		}
		elemTy := *baseTy.elem
		isSlice := false
		for _, sp := range e.Subscripts {
			if sp.IsSlice {
				isSlice = true
				break
			}
		}
		rsubs := make([]rSubscript, len(e.Subscripts))
		for i, sp := range e.Subscripts {
			if sp.IsSlice {
				lower, err := resolveSubscriptIntPtr(s, sp.Lower, ag, params)
				if err != nil {
					return nil, resolvedType{}, err
				}
				upper, err := resolveSubscriptIntPtr(s, sp.Upper, ag, params)
				if err != nil {
					return nil, resolvedType{}, err
				}
				rsubs[i] = rSubscript{isSlice: true, lower: lower, upper: upper}
			} else {
				idxNode, err := resolveSubscriptInt(s, *sp.Index, ag, params)
				if err != nil {
					return nil, resolvedType{}, err
				}
				rsubs[i] = rSubscript{index: idxNode}
			}
		}
		// A slice yields a sub-array (the array type); all-index access yields an element.
		resTy := elemTy
		if isSlice {
			resTy = baseTy
		}
		return &rExpr{kind: reSubscript, operand: baseNode, subs: rsubs, isSlice: isSlice}, resTy, nil
	case exprRow:
		// A ROW(...) constructor (spec/design/composite.md §1): resolve each field (no context — a
		// field defaults like a bare expression), build the anonymous (structural) composite type
		// (name unset; fields named f1, f2, …) the result types as. Storing it into a named composite
		// column is structural — the materialize/coerce path handles the field-by-field assignment.
		nodes := make([]*rExpr, len(e.RowItems))
		fields := make([]compositeRField, len(e.RowItems))
		for i := range e.RowItems {
			node, ty, err := resolve(s, e.RowItems[i], nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = node
			fields[i] = compositeRField{name: fmt.Sprintf("f%d", i+1), ty: ty}
		}
		return &rExpr{kind: reRow, sargs: nodes}, resolvedType{kind: rtComposite, comp: &compositeRType{fields: fields}}, nil
	case exprArray:
		// An ARRAY[...] constructor (spec/design/array.md §1): resolve each element (natural type),
		// unify to a common element type, build a reArray. A bare empty ARRAY[] has no element type
		// to infer — use '{}'::T[] instead (the cast supplies it).
		if len(e.RowItems) == 0 {
			return nil, resolvedType{}, typeError(
				"cannot determine the element type of an empty ARRAY[]; write '{}'::T[]",
			)
		}
		// An element-type hint (ctx) flows down to the elements so an array literal adapts its
		// untyped integer/decimal literals exactly as a scalar literal does — e.g. resolving
		// ARRAY[7,8] with an i32 context yields i32[], not the default i64[] (the polymorphic
		// array functions pass the bound element type here, array-functions.md §2). Almost every
		// other caller passes nil, so the default 1-D unification is unchanged.
		nodes := make([]*rExpr, len(e.RowItems))
		elemTypes := make([]resolvedType, len(e.RowItems))
		for i := range e.RowItems {
			node, ty, err := resolve(s, e.RowItems[i], ctx, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			nodes[i] = node
			elemTypes[i] = ty
		}
		return arrayCtorNode(s, e.RowItems, nodes, elemTypes, ag, params)
	case exprFuncCall:
		// A hypothetical-set aggregate (rank/dense_rank/percent_rank/cume_dist — aggregates.md §19) is
		// one of these window-function names used WITH a WITHIN GROUP clause; that clause routes it
		// here instead of the window path. OVER + WITHIN GROUP together is 0A000.
		if isHypotheticalSetName(e.FuncCall.Name) && e.FuncCall.WithinGroup != nil {
			if e.FuncCall.Over != nil || e.FuncCall.OverName != "" {
				return nil, resolvedType{}, newError(FeatureNotSupported,
					fmt.Sprintf("OVER is not supported for hypothetical-set aggregate %s", e.FuncCall.Name))
			}
			return resolveHypotheticalSetAggregate(s, e.FuncCall, ag, params)
		}
		// An ordered-set aggregate (mode/percentile_cont/percentile_disc — aggregates.md §13)
		// carries WITHIN GROUP and is resolved by its own path. OVER on one is 0A000 (PG itself does
		// not support an ordered-set aggregate as a window function); WITHOUT a WITHIN GROUP it is
		// 42883 (PG: "function mode() does not exist").
		if isOrderedSetAggregateName(e.FuncCall.Name) {
			if e.FuncCall.Over != nil || e.FuncCall.OverName != "" {
				return nil, resolvedType{}, newError(FeatureNotSupported,
					fmt.Sprintf("OVER is not supported for ordered-set aggregate %s", e.FuncCall.Name))
			}
			if e.FuncCall.WithinGroup == nil {
				return nil, resolvedType{}, noAggOverload(e.FuncCall.Name)
			}
			r, t, err := resolveOrderedSetAggregate(s, e.FuncCall, ag, params)
			if err != nil && isUndefinedFunction(err) && hostRegistryOf(s).isOrderedSetAggregate(e.FuncCall.Name) {
				// No built-in overload: the host ordered-set aggregates of the built-in name.
				return resolveHostOrderedSet(s, e.FuncCall, ag, params)
			}
			return r, t, err
		}
		// A scalar overload's call notation cannot apply to the aggregate. Check before
		// OVER and WITHIN GROUP bypass resolveFuncCall's checks.
		reg, fc := hostRegistryOf(s), e.FuncCall
		if (fc.Variadic || namedCall(fc.ArgNames)) && reg.sharedAggregateName(fc.Name) && reg.isHostAggregateCall(fc) {
			if err := rejectNamed(fc.Name, fc.ArgNames); err != nil {
				return nil, resolvedType{}, err
			}
			return nil, resolvedType{}, noFuncOverload(fc.Name)
		}
		// A host ordered-set aggregate's name, or WITHIN GROUP on a host aggregate's name
		// (extensibility.md §4.2.11): PostgreSQL's ordered-set call rules, OVER and a missing WITHIN
		// GROUP included.
		if reg.isOrderedSetAggregate(fc.Name) || (fc.WithinGroup != nil && (reservedOf(s).isAggregateName(fc.Name) || reg.isHostAggregateCall(fc))) {
			return resolveHostOrderedSet(s, fc, ag, params)
		}
		// A matching scalar overload on the combined list rejects WITHIN GROUP (aggregates.md §5).
		if fc.WithinGroup != nil {
			call := &funcCallExpr{Name: fc.Name, Args: append([]*exprNode(nil), fc.Args...)}
			for i := range fc.WithinGroup {
				key := aggSortKeyExpr(&fc.WithinGroup[i])
				call.Args = append(call.Args, &key)
			}
			if _, _, err := resolveFuncCall(s, call, &aggCtx{}, params); err != nil {
				return nil, resolvedType{}, err
			}
			return nil, resolvedType{}, newError(WrongObjectType, "WITHIN GROUP specified, but "+fc.Name+" is not an aggregate function")
		}
		// An `OVER name` the desugar pass did not reach (window.md §5.3) sits where a window function
		// cannot run (WHERE, HAVING, GROUP BY, a JOIN ON, …) — 42P20, PostgreSQL's context check, which
		// precedes its name lookup; in a window context it names no WINDOW-clause entry — 42704.
		if e.FuncCall.OverName != "" {
			if ag.windowing {
				return nil, resolvedType{}, newError(UndefinedObject, fmt.Sprintf("window \"%s\" does not exist", e.FuncCall.OverName))
			}
			return nil, resolvedType{}, newError(WindowingError, "window functions are not allowed here")
		}
		// A trailing OVER makes this a window-function call (spec/design/window.md §5.1).
		if e.FuncCall.Over != nil {
			if e.FuncCall.Name == "grouping" {
				// GROUPING is not a window function — GROUPING(a) OVER () is a syntax error in
				// PostgreSQL (42601); match it rather than treating GROUPING as an unknown window fn.
				return nil, resolvedType{}, newError(SyntaxError, "OVER is not supported for GROUPING")
			}
			// DISTINCT is not implemented for window functions (PG 0A000 — aggregates.md §5):
			// a window aggregate folds over a frame, where per-frame de-duplication is undefined.
			if e.FuncCall.Distinct {
				return nil, resolvedType{}, newError(FeatureNotSupported,
					"DISTINCT is not implemented for window functions")
			}
			// Nor is an in-aggregate ORDER BY (PG 0A000 — aggregates.md §22): the window frame, not an
			// input sort, orders a window aggregate's fold.
			if e.FuncCall.AggOrder != nil {
				return nil, resolvedType{}, newError(FeatureNotSupported,
					"aggregate ORDER BY is not implemented for window functions")
			}
			// FILTER over a window function (aggregates.md §20). A window AGGREGATE folds only the
			// frame rows for which the filter is TRUE; a pure (non-aggregate) window function with
			// FILTER is PG's own 0A000 ("FILTER is not implemented for non-aggregate window
			// functions"). The filter is threaded into the windowSpec and applied in the window stage.
			if fc.Filter != nil && !isAggregateCall(fc, reg) {
				return nil, resolvedType{}, newError(FeatureNotSupported,
					"FILTER is not implemented for non-aggregate window functions")
			}
			return resolveWindowCall(s, e.FuncCall, e.FuncCall.Filter, ag, params)
		}
		// Lookup precedes the missing OVER check (window.md §7).
		if reg.hasWindowFunction(fc.Name) {
			return nil, resolvedType{}, windowRequiresOver(fc.Name)
		}
		if rows := reservedOf(s).windowRows(fc.Name); len(rows) != 0 {
			if !isHypotheticalSetName(fc.Name) && rows[0].findKernel(len(fc.Args)) == nil {
				return nil, resolvedType{}, noFuncOverload(fc.Name)
			}
			return nil, resolvedType{}, windowRequiresOver(fc.Name)
		}
		r, t, err := resolveFuncCall(s, e.FuncCall, ag, params)
		if err == nil {
			// A host call's input collation (HostContext.Collation), from its arguments as written.
			err = noteHostInputCollation(s, r, e.FuncCall.Args)
		}
		return r, t, err
	case exprLiteral:
		switch e.Literal.Kind {
		case literalNull:
			return &rExpr{kind: reConstNull}, resolvedType{kind: rtNull}, nil
		case literalBool:
			return &rExpr{kind: reConstBool, cBool: e.Literal.Bool}, resolvedType{kind: rtBool}, nil
		case literalText:
			// A string literal is text by default (collation C). It adapts to a BYTEA or a UUID
			// context (types.md §6/§13/§14): decode the bytea input (hex or escape) or the
			// PG-flexible uuid input (uuid) — 22P02 on malformed; any other context — including none —
			// keeps it text.
			// A string literal is text by default (collation C). It adapts to a BYTEA context (hex or
			// escape input, 22P02), a UUID context (PG-flexible input, 22P02 — types.md §6/§13/§14), or a
			// TIMESTAMP/TIMESTAMPTZ context (parse the datetime, 22007/22008 — spec/design/timestamp.md).
			switch {
			case ctx != nil && ctx.IsInterval():
				// A string adapts to an INTERVAL context (PostgreSQL's interval input,
				// 22007/22008 — spec/design/interval.md), like timestamp adaptation.
				iv, err := parseInterval(e.Literal.Str)
				if err != nil {
					return nil, resolvedType{}, err
				}
				return &rExpr{kind: reConstInterval, literal: IntervalValue(iv)}, intervalRT, nil
			case ctx != nil && ctx.IsBpchar():
				// A string literal adapts to a bpchar context (a bpchar sibling — bpchar.md §5): the
				// unbounded bpchar of the string, as PostgreSQL's unknown literal becomes bpchar.
				return &rExpr{kind: reConstBpchar, cText: e.Literal.Str}, resolvedType{kind: rtBpchar}, nil
			}
			return &rExpr{kind: reConstText, cText: e.Literal.Str}, resolvedType{kind: rtText}, nil
		case literalDecimal:
			// A decimal literal is decimal by default, but ADAPTS to a FLOAT context: in a
			// f64/f32 column/operand context it coerces decimal→float at resolve (the
			// nearest binary value, round-ties-to-even — spec/design/float.md §4). Any other
			// context keeps it decimal (cap-checked, 22003 on an over-long coefficient/scale).
			if ctx != nil && ctx.IsFloat() {
				return floatConstFromDecimal(e.Literal.Dec, *ctx)
			}
			d, err := e.Literal.Dec.checkCap()
			if err != nil {
				return nil, resolvedType{}, err
			}
			return &rExpr{kind: reConstDecimal, literal: DecimalValue(d)}, resolvedType{kind: rtDecimal}, nil
		default: // LiteralInt
			// An integer literal is PostgreSQL-typed (types.md §6): i32 when it fits, else i64. It
			// takes a WIDER integer context (PostgreSQL's implicit int4 → int8 cast of a constant,
			// folded), or a FLOAT context (int→float at resolve — float.md §4), never a narrower
			// integer one: an assignment or cast narrows it at its own site (narrowAssignedConst).
			if ctx != nil && ctx.IsFloat() {
				if ctx.IsFloat32() {
					return &rExpr{kind: reConstFloat32, cFloat: float64(intToFloat32(e.Literal.Int))},
						resolvedType{kind: rtFloat32}, nil
				}
				return &rExpr{kind: reConstFloat64, cFloat: intToFloat64(e.Literal.Int)},
					resolvedType{kind: rtFloat64}, nil
			}
			ty := integerLiteralType(e.Literal.Int)
			if ctx != nil && ctx.IsInteger() && ctx.Rank() > ty.Rank() {
				ty = *ctx
			}
			if !ty.InRange(e.Literal.Int) {
				return nil, resolvedType{}, overflowErr(ty)
			}
			return &rExpr{kind: reConstInt, cInt: e.Literal.Int, result: ty},
				resolvedType{kind: rtInt, intTy: ty}, nil
		}
	case exprTypedLiteral:
		// A typed string literal `type '...'` (spec/design/grammar.md §36) — PostgreSQL's
		// `type 'string'`, equal to CAST('string' AS type) over a string-literal operand. Resolve
		// the type by name (unknown → 42704) and coerce the string to it at resolve, context-free.
		// No typmod rides on the literal (the parser's one-token lookahead admits none).
		//
		// A composite type name (`addr '(Main,90210)'`) coerces the string via record_in
		// (spec/design/composite.md §8) — the same primitive as `'(…)'::addr`.
		if ct := s.catalog.readSnap().compositeType(e.TypeLitName); ct != nil {
			s.catalog.traceType(ct.Name)
			iz := s.catalog.inputZone()
			node, rt, err := coerceStringToComposite(e.TypeLitText, ct, s.catalog, iz)
			params.noteInputZone(iz)
			return node, rt, positionError(err, e.Pos)
		}
		// A host type name (`inet '10.0.0.1'`) reads the string by the type's input (host-types.md §3).
		if h := hostTypeNamed(hostRegistryOf(s), e.TypeLitName); h != nil {
			// DATE 'today' / DATE 'now' / … — a literal naming the transaction clock is its STABLE
			// clock node (date.md §6).
			if node, ok := hostClockLiteral(h, e.TypeLitText, params); ok {
				return node, resolvedType{kind: rtHost, host: h}, nil
			}
			iz := sessionZone(s, h)
			v, err := parseHostIn(h, e.TypeLitText, iz)
			if err != nil {
				return nil, resolvedType{}, positionError(err, e.Pos)
			}
			noteSessionZone(params, iz)
			return hostConstNode(v), resolvedType{kind: rtHost, host: h}, nil
		}
		// An enum type name (`mood 'ok'`) reads the string by enum_in (enum.md §2).
		if et := s.catalog.readSnap().enumType(e.TypeLitName); et != nil {
			s.catalog.traceType(et.Name)
			l, err := et.parse(e.TypeLitText)
			if err != nil {
				return nil, resolvedType{}, positionError(err, e.Pos)
			}
			return &rExpr{kind: reConstEnum, literal: enumValue(l)}, resolvedType{kind: rtEnum, enum: et}, nil
		}
		// A range type name (`i32range '[1,5)'`, `int4range '…'`) coerces the string via range_in
		// against the element type (spec/design/ranges.md §5) — the same primitive as the cast.
		if desc, ok := rangeByName(e.TypeLitName); ok {
			iz := s.catalog.inputZone()
			node, rt, err := coerceStringToRangeExpr(e.TypeLitText, desc, iz)
			params.noteInputZone(iz)
			return node, rt, positionError(err, e.Pos)
		}
		target, _, err := resolveTypeAndTypmod(e.TypeLitName, nil)
		if err != nil {
			return nil, resolvedType{}, err
		}
		iz := s.catalog.inputZone()
		node, rt, err := coerceStringLiteral(e.TypeLitText, target, typmod{}, iz)
		params.noteInputZone(iz)
		return node, rt, positionError(err, e.Pos)
	case exprScalarSubquery, exprArraySubquery:
		// A subquery in expression position (§26): PLANNED ONCE against the scope chain here, so
		// its column-count / type errors fire even over an empty outer. planSubquery rejects a
		// non-SELECT context and a $N inside (both 0A000). The fold pass folds an uncorrelated one
		// to a constant; a correlated one is re-executed per outer row by the evaluator.
		plan, err := planSubquery(s, *e.Subquery, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if len(plan.columnTypes()) != 1 {
			return nil, resolvedType{}, newError(SyntaxError, "subquery must return only one column")
		}
		outType := plan.columnTypes()[0]
		kind := sqScalar
		if e.Kind == exprArraySubquery {
			kind = sqArray
			// ARRAY stacks array inputs and resolves an untyped NULL as text (array.md §1).
			if outType.kind != rtArray {
				elem := outType
				if elem.kind == rtNull {
					elem = resolvedType{kind: rtText}
				}
				outType = resolvedType{kind: rtArray, elem: &elem}
			}
		}
		noteSubqueryDeriv(s, e.Subquery, plan.columnDerivs()[0], plan.columnDecls()[0].typmod)
		return &rExpr{kind: reSubquery, subPlan: &plan, subKind: kind, attemptSafe: params.lastSubqueryAttemptSafe}, outType, nil
	case exprExists:
		// EXISTS ignores the select list entirely; the result is boolean, never NULL. A NOT
		// EXISTS parses as the unary NOT wrapping this, so negated here is always false.
		plan, err := planSubquery(s, *e.Subquery, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return &rExpr{kind: reSubquery, subPlan: &plan, subKind: sqExists, attemptSafe: params.lastSubqueryAttemptSafe}, resolvedType{kind: rtBool}, nil
	case exprInSubquery:
		// The LHS is an OUTER expression (resolved in the current scope / agg context); the
		// subquery yields the single membership column. The test is `lhs = element`, so the pair
		// must be comparable (42804), exactly like a literal IN. A row-constructor LHS makes it
		// ROW-VALUED: N body columns, each row one anonymous composite element.
		is := e.InSubquery
		rlhs, lt, err := resolve(s, is.Lhs, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		plan, elem, rowValued, err := planMembershipSubquery(s, is.Lhs, is.Query, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		attemptSafe := params.lastSubqueryAttemptSafe
		// Different host types are reconciled by an implicit cast, as for `=` (host-types.md §5.2).
		elemFn := -1
		if !rowValued {
			rlhs, lt, elem, elemFn = reconcileHostMembership(s, rlhs, lt, elem, params)
		}
		rlhs, lt, elem, elemConv := floatMembershipOperands(rlhs, lt, elem)
		if err := classifyComparable(lt, elem); err != nil {
			return nil, resolvedType{}, comparisonOperatorError(err, "=", lt, elem)
		}
		// `=` ignores the collation at eval (byte identity, collation.md §7), but a conflict between
		// the operand and the body column is still 42P22 (PostgreSQL's texteq demands one).
		if _, err := membershipCollation(s, is.Lhs, lt, elem, rowValued, &plan); err != nil {
			return nil, resolvedType{}, err
		}
		exact, promoted := subqueryElemPoints(lt, elem, rowValued)
		node := &rExpr{kind: reSubquery, subPlan: &plan, subKind: sqIn, lhs: rlhs, negated: is.Negated, rowValued: rowValued, elemExact: exact, elemPromoted: promoted, attemptSafe: attemptSafe, floatConv: elemConv}
		setMembershipElemCast(node, elemFn)
		return node, resolvedType{kind: rtBool}, nil
	case exprCollate:
		// `expr COLLATE "name"` (spec/design/collation.md §1) — a postfix collation operator. Resolve
		// the inner expression, require a collatable (text / text[]) type (42804, PG-matching), and validate
		// the named collation exists ("C" or loaded, else 42704). A runtime PASSTHROUGH: a collation
		// only changes the ORDERING comparisons / ORDER BY, derived from the AST at those sites
		// (explicitCollation / OrderKey.Collation), so resolving returns the inner node + type
		// unchanged. The hint flows through (COLLATE never changes the type).
		inner, ty, err := resolve(s, e.Collate.Inner, ctx, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return collateNode(s, e.Collate.Collation, inner, ty)
	case exprExtract:
		// EXTRACT(field FROM source) (timezones.md §9.2, grammar.md §50). The field is SYNTACTIC and
		// validated at RESOLVE (not per row): an unsupported field for the source type is 0A000, an
		// unrecognized field is 22023 — surfaced by probing the kernel with a zero value of the source's
		// family. The source must be a datetime type (else 42883); the result is numeric.
		srcR, srcT, err := resolve(s, e.Extract.Source, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		// A NULL source has no resolvable family; the value propagates to NULL at eval (the field is
		// not validated — a documented narrow edge vs. PG).
		if srcT.kind != rtNull {
			var probe extractSrc
			switch {
			case srcT.isTime():
				probe = extractSrc{kind: srcTime}
			case srcT.isInterval():
				probe = extractSrc{kind: srcIv}
			case srcT.isDate():
				probe = extractSrc{kind: srcDate}
			case srcT.isTimestamp():
				probe = extractSrc{kind: srcTs}
			case srcT.isTimestamptz():
				probe = extractSrc{kind: srcTstz}
			default:
				return nil, resolvedType{}, newError(UndefinedFunction,
					"function extract(text, "+rtName(srcT)+") does not exist").hinted(hintFunctionNoMatch)
			}
			if _, _, err := extractField(e.Extract.Field, probe); err != nil {
				return nil, resolvedType{}, err
			}
		}
		params.nonimmutable = params.nonimmutable || (srcT.isTimestamptz() && !strings.EqualFold(e.Extract.Field, "epoch"))
		return &rExpr{kind: reExtract, cText: e.Extract.Field, operand: srcR}, resolvedType{kind: rtDecimal}, nil
	case exprCast:
		if in := e.Cast.Inner; in.Kind == exprArray && len(in.RowItems) == 0 && strings.HasSuffix(e.Cast.TypeName, "[]") {
			// `ARRAY[]::T[]` is the empty array (array.md §1): the cast supplies the element type the
			// constructor has none to infer, as for `'{}'::T[]`.
			c := *e.Cast
			c.Inner = exprNode{Kind: exprLiteral, Pos: in.Pos, Literal: &literal{Kind: literalText, Str: "{}"}}
			e.Cast = &c
		}
		if r, t, done, err := resolveHostCast(s, e, ag, params); done {
			return r, t, err
		}
		// An array cast target `…::T[]` (spec/design/array.md §7). v1 supports only the
		// string-literal form `'{…}'::T[]` and a bare NULL; every other array cast (runtime
		// text→array, array→text, element-wise array→array) is a documented 0A000 narrowing.
		if base, ok := strings.CutSuffix(e.Cast.TypeName, "[]"); ok {
			// A host element written with a typmod (`…::bounded(2)[]`, host-types.md §2.5): the cast
			// to the unmodified array, then typmod_apply on every element under the explicit rule —
			// unless the operand already has that element typmod.
			if h := hostTypeNamed(hostRegistryOf(s), base); e.Cast.TypeMod != nil && h != nil && !h.preloaded() && h.hasTypmod() {
				htm, err := hostTypmodIn(h, e.Cast.TypeMod)
				if err != nil {
					return nil, resolvedType{}, err
				}
				if in := e.Cast.Inner; h.hasTypmodInput() && in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText {
					// A type with a typmod input reads each element under the typmod, in place of its
					// input and typmod_apply (host-types.md §2.5).
					iz := s.catalog.inputZone()
					val, err := coerceStringToArrayUnder(in.Literal.Str, hostColType(h), htm, iz)
					if err != nil {
						return nil, resolvedType{}, positionError(err, in.Pos)
					}
					params.noteInputZone(iz)
					elemRT := resolvedType{kind: rtHost, host: h}
					return valueToRExpr(val), resolvedType{kind: rtArray, elem: &elemRT}, nil
				}
				plain := *e.Cast
				plain.TypeMod = nil
				e2 := e
				e2.Cast = &plain
				node, rt, err := resolveNode(s, e2, ctx, ag, params)
				if err != nil {
					return nil, resolvedType{}, err
				}
				return hostTypmodNode(node, h, htm, deriveTypmod(s, e.Cast.Inner), true), rt, nil
			}
			snap := s.catalog.readSnap()
			var elemCol colType
			var elemRT resolvedType
			var elemTy dataType
			if elemScalar, scalarOK := scalarTypeFromName(base); scalarOK {
				elemCol = scalarColType(elemScalar)
				elemRT = resolvedTypeOf(elemScalar)
				elemTy = scalarT(elemScalar)
			} else if be := scalarlessBuiltinNamed(base); be != nil {
				// A scalarless built-in element (uuid[]): its entry (builtin-registration.md §3.6
				// item 5).
				elemCol = hostColType(be)
				elemRT = resolvedType{kind: rtHost, host: be}
				elemTy = hostT(be)
			} else if ut, ok := snap.userType(base); ok {
				s.catalog.traceType(base)
				elemCol = resolveColType(ut, snap.types, snap.enums)
				elemRT = resolvedTypeOfCol(ut, snap)
				elemTy = ut
			} else {
				return nil, resolvedType{}, newError(UndefinedObject, "type does not exist: "+base)
			}
			// The target's element typmod (`…::numeric(5,2)[]`, array.md §13), applied to every
			// element of the converted value under the explicit-cast rule.
			etm, err := arrayElementTypmod(elemTy, e.Cast.TypeMod)
			if err != nil {
				return nil, resolvedType{}, err
			}
			hasTm := etm != (typmod{})
			// arrayCast is the reArrayCast node to a T[] target carrying the element typmod.
			arrayCast := func(operand *rExpr) *rExpr {
				ec := elemCol
				return &rExpr{
					kind: reArrayCast, operand: operand, castElem: &ec,
					typmod: etm.Decimal, varchar: etm.VarcharLen, temporal: etm.Temporal,
				}
			}
			if in := e.Cast.Inner; in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText {
				iz := s.catalog.inputZone()
				val, err := coerceStringToArray(in.Literal.Str, elemCol, iz)
				if err == nil {
					val, err = castArrayTypmod(val, etm)
				}
				if err != nil {
					return nil, resolvedType{}, positionError(err, in.Pos)
				}
				params.noteInputZone(iz)
				return valueToRExpr(val), resolvedType{kind: rtArray, elem: &elemRT}, nil
			}
			if in := e.Cast.Inner; in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalNull {
				return &rExpr{kind: reConstNull}, resolvedType{kind: rtArray, elem: &elemRT}, nil
			}
			// A bind parameter cast to an array type takes that type (api.md §5), and a typmod'd
			// target coerces its elements.
			if e.Cast.Inner.Kind == exprParam {
				ct := colType{Elem: &elemCol}
				node, rt, err := resolveParamNode(s, e.Cast.Inner, &ct, resolvedType{kind: rtArray, elem: &elemRT}, params)
				if err != nil || !hasTm {
					return node, rt, err
				}
				return arrayCast(node), rt, nil
			}
			// A runtime (non-literal) operand: the two follow-on array-producing casts (array.md §7).
			// A text expression coerces per row via array_in (runtime text→T[]); an array of the SAME
			// element type is the identity (no node); an array of a DIFFERENT element type is an
			// element-wise array→array cast (each element through the scalar cast, when the element
			// pair is castable); a non-literal NULL adapts. Any other source has no cast (42846).
			rinner, ity, err := resolve(s, e.Cast.Inner, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			resultRT := resolvedType{kind: rtArray, elem: &elemRT}
			switch ity.kind {
			case rtNull:
				return rinner, resultRT, nil
			case rtText:
				return arrayCast(rinner), resultRT, nil
			case rtArray:
				// The identity cast — same element type — is no node, unless the target has a typmod
				// to apply to each element.
				if resolvedTypeEqual(*ity.elem, elemRT) {
					if !hasTm {
						return rinner, resultRT, nil
					}
					return arrayCast(rinner), resultRT, nil
				}
				// A host element on either side: the I/O casts and registered casts one level down
				// (host-types.md §5).
				// A bytea element keeps the scalar element casts (layout-classes.md §13.7), and so does
				// an inline built-in's (json's, whose values are its own kind).
				fromHost := ity.elem.kind == rtHost && !ity.elem.isBytea() && !ity.elem.host.inline
				toHost := elemCol.Host != nil && elemCol.Host != byteaHostType && !elemCol.Host.inline
				if fromHost || toHost {
					node, err := resolveHostArrayCast(s, *ity.elem, elemCol, elemRT, arrayCast(rinner), params)
					if err != nil {
						return nil, resolvedType{}, err
					}
					return node, resultRT, nil
				}
				// Element-wise text[] → enum[] (enum_in per element) and enum[] → text[] (the label
				// per element) — the enum casts one level down (enum.md §2); stable. Any other pair
				// with an enum element is 42846.
				if ity.elem.kind == rtEnum || elemCol.Enum != nil {
					ok := (ity.elem.kind == rtText && elemCol.Enum != nil) ||
						(ity.elem.kind == rtEnum && elemCol.Enum == nil && !elemCol.Composite &&
							elemCol.Elem == nil && elemCol.RangeElem == nil && elemCol.Scalar == scalarText)
					if !ok {
						return nil, resolvedType{}, castMissingError(ity, base+"[]")
					}
					params.nonimmutable = true
					return arrayCast(rinner), resultRT, nil
				}
				// A bytea element, or an inline built-in's of an integer or the interval class (date,
				// time, interval), has no scalar member (builtin-registration.md §3.6 item 5): its
				// signature is its entry's, and of the scalar element casts it takes those every type
				// takes, to text and bpchar. (A json-family element's are not built yet: 0A000.)
				srcS, srcScalar := resolvedToScalar(*ity.elem)
				srcSig, srcOK := sigOfResolved(*ity.elem)
				srcOK = srcOK && (srcScalar || ity.elem.isBytea() || inlineDatetimeElem(*ity.elem))
				tgtScalar := !elemCol.Composite && elemCol.Elem == nil && elemCol.RangeElem == nil
				if srcOK && tgtScalar {
					// The element pair's entry in the cast registry (layout-classes.md §13.9): a
					// preloaded one casts each element by the scalar element cast (the pairs
					// scalarPairCastable admits), a registered one by its function.
					reg := hostRegistryOf(s)
					tgtSig := scalarSig(elemCol.Scalar)
					if elemCol.Host != nil {
						tgtSig = hostSig(elemCol.Host)
					}
					castable := elemCol.Host == nil && (elemCol.Scalar.IsTextLike() || srcScalar && scalarPairCastable(srcS, elemCol.Scalar))
					if ce, ok := reg.lookupCast(srcSig, tgtSig); ok {
						if ce.preloaded() && !castable {
							// The element pair has a cast (casts.toml) the element-wise cast does
							// not run yet (date[] → timestamp[]): a deferral, not a missing cast.
							return nil, resolvedType{}, newError(FeatureNotSupported,
								"casting "+rtName(ity)+" to "+base+"[] is not supported yet")
						}
						if ce.preloaded() && castable {
							// timestamptz elements render in the session zone (STABLE).
							params.nonimmutable = params.nonimmutable || (ity.elem.isTimestamptz() && elemCol.Scalar.IsText())
							return arrayCast(rinner), resultRT, nil
						}
						if !ce.preloaded() {
							node := arrayCast(rinner)
							// As resolveHostArrayCast's element call.
							setHostElemCall(node, reg, ce.host.fn, params)
							return node, resultRT, nil
						}
					}
				}
				// A composite element on either side is the deferred composite cast surface (0A000).
				if ity.elem.kind == rtComposite || elemCol.Composite {
					return nil, resolvedType{}, newError(FeatureNotSupported,
						"casting between composite-element arrays is not supported yet")
				}
				// No cast exists between the elements: PostgreSQL's 42846 (or a deferral of a cast
				// PostgreSQL has, jsonb[] → i32[]).
				return nil, resolvedType{}, castMissingError(ity, base+"[]")
			default:
				// A non-array source: no cast to an array, as PostgreSQL (bpchar's I/O cast is a
				// deferral).
				return nil, resolvedType{}, castMissingError(ity, base+"[]")
			}
		}
		// A range cast target (`'[1,5)'::i32range`, `…::int4range`). Like array, v1 supports the
		// string-literal form and a bare NULL; every other range cast is a 0A000 narrowing
		// (spec/design/ranges.md §1/§5).
		if desc, ok := rangeByName(e.Cast.TypeName); ok {
			if e.Cast.TypeMod != nil {
				return nil, resolvedType{}, newError(FeatureNotSupported,
					"a type modifier on a range type is not supported")
			}
			elemRT := rangeElemOf(desc).resolved()
			if in := e.Cast.Inner; in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText {
				iz := s.catalog.inputZone()
				node, rt, err := coerceStringToRangeExpr(in.Literal.Str, desc, iz)
				params.noteInputZone(iz)
				return node, rt, positionError(err, in.Pos)
			}
			if in := e.Cast.Inner; in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalNull {
				return &rExpr{kind: reConstNull}, resolvedType{kind: rtRange, elem: &elemRT}, nil
			}
			// A bind parameter cast to a range type takes that type (api.md §5).
			if e.Cast.Inner.Kind == exprParam {
				elemCol := *rangeElemOf(desc).col()
				ct := colType{RangeElem: &elemCol}
				return resolveParamNode(s, e.Cast.Inner, &ct, resolvedType{kind: rtRange, elem: &elemRT}, params)
			}
			// A runtime operand: a range of the SAME element type is the identity (no node — the array
			// branch's rule, so `ROW(int4range(1,3), 1)::rr` casts its field), and a non-literal NULL
			// adapts; a runtime text is the documented 0A000 narrowing (PostgreSQL's I/O cast), and
			// every other source has no cast (42846, a range of another element type included).
			rinner, ity, err := resolve(s, e.Cast.Inner, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			resultRT := resolvedType{kind: rtRange, elem: &elemRT}
			if ity.kind == rtNull || (ity.kind == rtRange && resolvedTypeEqual(*ity.elem, elemRT)) {
				return rinner, resultRT, nil
			}
			if ity.kind != rtText && ity.kind != rtBpchar {
				return nil, resolvedType{}, castMissingError(ity, rtName(resultRT))
			}
			return nil, resolvedType{}, newError(FeatureNotSupported,
				"casting to a range type is only supported from a string literal this slice")
		}
		// An enum cast target (`'ok'::mood`, spec/design/enum.md §2): a string literal reads by
		// enum_in now; a runtime text / varchar operand reads per row (stable, like PostgreSQL's
		// enum_in); a bare NULL adapts; the same enum is the identity; a bind parameter takes the type
		// (its text read by enum_in). Any other operand is 42846.
		if et := s.catalog.readSnap().enumType(e.Cast.TypeName); et != nil {
			s.catalog.traceType(et.Name)
			if e.Cast.TypeMod != nil {
				return nil, resolvedType{}, newError(FeatureNotSupported,
					"a type modifier is not supported on an enum type")
			}
			targetRT := resolvedType{kind: rtEnum, enum: et}
			in := e.Cast.Inner
			if in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText {
				l, err := et.parse(in.Literal.Str)
				if err != nil {
					return nil, resolvedType{}, positionError(err, in.Pos)
				}
				return &rExpr{kind: reConstEnum, literal: enumValue(l)}, targetRT, nil
			}
			if in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalNull {
				return &rExpr{kind: reConstNull}, targetRT, nil
			}
			if in.Kind == exprParam {
				ct := colType{Enum: et, Name: et.Name, Scalar: scalarNone}
				return resolveParamNode(s, in, &ct, targetRT, params)
			}
			rinner, ity, err := resolve(s, in, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			switch {
			case ity.kind == rtNull:
				return rinner, targetRT, nil
			case ity.kind == rtEnum && ity.enum.Name == et.Name:
				return rinner, ity, nil
			case ity.kind == rtText:
				params.nonimmutable = true
				to := colType{Enum: et, Name: et.Name, Scalar: scalarNone}
				return &rExpr{kind: reCompositeCast, operand: rinner, castElem: &to}, targetRT, nil
			default:
				return nil, resolvedType{}, castMissingError(ity, et.Name)
			}
		}
		// A composite cast target (`'(…)'::addr`) — a CREATE TYPE name, not a built-in scalar
		// (spec/design/composite.md §8). A STRING LITERAL operand coerces via record_in (the
		// `'(…)'::addr` headline); a bare NULL adapts to the composite; a same-named composite
		// operand is the identity; a ROW(…) constructor casts field-by-field; a runtime text
		// expression parses through record_in per row (reCompositeCast). Any other source is 42804.
		// A type modifier on a composite is meaningless (0A000).
		if ct := s.catalog.readSnap().compositeType(e.Cast.TypeName); ct != nil {
			s.catalog.traceType(ct.Name)
			if e.Cast.TypeMod != nil {
				return nil, resolvedType{}, newError(FeatureNotSupported,
					"a type modifier is not supported on a composite type")
			}
			if in := e.Cast.Inner; in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText {
				iz := s.catalog.inputZone()
				node, rt, err := coerceStringToComposite(in.Literal.Str, ct, s.catalog, iz)
				params.noteInputZone(iz)
				return node, rt, positionError(err, in.Pos)
			}
			// An anonymous ROW(…) (or bare (a, b, …)) constructor casts structurally: each field is
			// explicitly cast to its field type (composite.md §8, PostgreSQL's record → composite
			// coercion under the explicit context).
			if e.Cast.Inner.Kind == exprRow {
				return resolveRowToComposite(s, e.Cast.Inner.RowItems, ct, rowCoercionExplicit, ag, params)
			}
			snap := s.catalog.readSnap()
			cty := compositeT(ct.Name)
			targetRT := resolvedTypeOfCol(cty, snap)
			// A bind parameter cast to a composite type takes that type (api.md §5).
			if e.Cast.Inner.Kind == exprParam {
				pct := resolveColType(cty, snap.types, snap.enums)
				return resolveParamNode(s, e.Cast.Inner, &pct, targetRT, params)
			}
			rinner, ity, err := resolve(s, e.Cast.Inner, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			switch {
			case ity.kind == rtNull:
				return rinner, targetRT, nil
			case ity.kind == rtComposite && ity.comp.named && ity.comp.name == ct.Name:
				// An identical named composite is the identity cast.
				return rinner, ity, nil
			case ity.kind == rtText:
				// A runtime text value parses through record_in per row (22P02 malformed, a field's
				// own input error otherwise). A timestamptz field reads an offset-less string in the
				// session zone, so the cast is then STABLE (42P17 in an index expression), like the
				// array_in cast.
				params.nonimmutable = params.nonimmutable || targetRT.containsTimestamptz()
				to := resolveColType(cty, snap.types, snap.enums)
				return &rExpr{kind: reCompositeCast, operand: rinner, castElem: &to}, targetRT, nil
			case ity.kind == rtComposite && !ity.comp.named:
				// An anonymous record that is not a ROW constructor (a derived column, a subquery) has
				// no field expressions to cast — PostgreSQL's "cannot cast type record to addr" (42846).
				return nil, resolvedType{}, recordCastError(ct.Name, "")
			default:
				return nil, resolvedType{}, newError(CannotCoerce, "cannot cast type "+rtName(ity)+" to "+ct.Name)
			}
		}
		target, tm, err := resolveTypeAndTypmod(e.Cast.TypeName, e.Cast.TypeMod)
		if err != nil {
			return nil, resolvedType{}, err
		}
		decTypmod, varcharLen := tm.Decimal, tm.VarcharLen
		// A string LITERAL operand is coerced to the target at resolve — CAST('42' AS int), the
		// same primitive as the `type 'string'` typed literal (grammar.md §36, types.md §5). The
		// ONLY text→T cast admitted ahead of the general cast slice; a non-literal text operand
		// still falls through to the deferred 0A000 below. A varchar(n) target truncates the literal
		// to n code points (types.md §15).
		if in := e.Cast.Inner; in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText {
			iz := s.catalog.inputZone()
			// The literal's input error points at the literal (PostgreSQL coerces it at parse time —
			// spec/design/error-fields.md §10.2).
			node, rt, err := coerceStringLiteral(in.Literal.Str, target, tm, iz)
			params.noteInputZone(iz)
			return node, rt, positionError(err, in.Pos)
		}
		// Casting TO text (casts.toml, types.md §5): every built-in scalar renders its own output form,
		// the text a result cell shows — json verbatim, jsonb canonical, uuid lowercase, bytea \x hex,
		// timestamptz in the SESSION zone (timezones.md §9.5). Explicit only — stricter than PG's
		// assignment cast to text (a documented divergence), so INSERT INTO text_col VALUES (1) /
		// text_col = 1 stay 42804. A varchar(n) length truncates the rendered text (types.md §15).
		// `$1::text` declares the parameter as text, like every other cast target (api.md §5).
		// A composite renders via record_out; a range source stays 0A000.
		// Casting TO bpchar (bpchar.md §6): text and bpchar keep their value; any scalar with a text
		// cast renders through it; then the char(n) length pads or cuts. `$1::char(n)` declares the
		// parameter as bpchar.
		if target.IsBpchar() {
			var innerCtx *scalarType
			if e.Cast.Inner.Kind == exprParam {
				t := scalarBpchar
				innerCtx = &t
			}
			rinner, ity, err := resolve(s, e.Cast.Inner, innerCtx, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			cast, err := castToBpchar(rinner, ity, varcharLen, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			return cast, resolvedType{kind: rtBpchar}, nil
		}
		if target.IsText() {
			var innerCtx *scalarType
			if e.Cast.Inner.Kind == exprParam {
				t := scalarText
				innerCtx = &t
			}
			rinner, ity, err := resolve(s, e.Cast.Inner, innerCtx, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			cast, err := castToText(rinner, ity, target, varcharLen, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			return cast, resolvedType{kind: rtText}, nil
		}
		// A boolean target (`CAST(x AS boolean)`, `x::boolean`) is the boolean cast slice
		// (spec/types/casts.toml, types.md §9). It needs the inner type to decide (only an i32 /
		// NULL / bool source is castable), so it is handled AFTER the inner is resolved, below.
		// A bind-parameter operand takes the cast TARGET as its inferred type — `$1::int` (and
		// `CAST($1 AS int)`) declares `$1` as int, the cast-target parameter-typing case
		// (spec/design/api.md §5, grammar.md §37). Every other operand resolves with NO literal
		// context (its value is range-checked / coerced against target at eval), so changing the
		// context only for a parameter leaves all existing CAST behavior untouched.
		var innerCtx *scalarType
		if e.Cast.Inner.Kind == exprParam {
			t := target
			innerCtx = &t
		} else if target.IsBool() && !intLiteralBeyondInt32(e.Cast.Inner) {
			// A boolean target accepts only an i32 source (the boolean cast slice): an untyped
			// integer literal operand adapts to i32 (CAST(5 AS boolean) / 5::boolean), matching PG.
			// A column/expression keeps its own type, and so does a literal beyond i32 range, which
			// is i64 (PostgreSQL's int8) and has no cast to boolean (42846, as PostgreSQL).
			t := scalarInt32
			innerCtx = &t
		}
		inner, ity, err := resolve(s, e.Cast.Inner, innerCtx, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		// The boolean cast slice (spec/types/casts.toml, types.md §9): PG ties boolean↔integer to i32
		// ONLY and makes both directions explicit. A boolean TARGET takes an i32 / NULL / bool source
		// (the eval maps 0→false, nonzero→true); a boolean SOURCE produces an i32 (true→1, false→0).
		// Both are handled here, ahead of the generic numeric cast below — resultRt assumes an
		// int/decimal/float target, so a boolean target must not fall through. A bool⇄i16 / bool⇄i64
		// pair is a forbidden 42804 (jed's datatype-mismatch convention; PG reports 42846, casts.toml).
		if target.IsBool() {
			// A runtime `text` source is the runtime-text-cast slice (grammar.md §36): the eval
			// parses the per-row string via the same parseBoolLiteral (PG boolin) the 't'::boolean
			// literal uses. A string LITERAL operand was already coerced above, so a text source
			// here is non-literal (a column / expression).
			if (ity.kind == rtInt && ity.intTy == scalarInt32) || ity.kind == rtNull || ity.kind == rtBool || ity.kind == rtText || ity.kind == rtBpchar {
				return &rExpr{kind: reCast, operand: inner, result: target, typmod: decTypmod, trap: castTrapClass(ity, target, decTypmod)},
					resolvedType{kind: rtBool}, nil
			}
			// Any other source has no cast to boolean (42846, as PostgreSQL; jsonb's is a deferral).
			return nil, resolvedType{}, castMissingError(ity, "boolean")
		}
		if ity.kind == rtBool {
			// boolean → i32 is the one boolean-source cast; any other target has none (42846).
			if target == scalarInt32 {
				return &rExpr{kind: reCast, operand: inner, result: target, typmod: decTypmod, trap: castTrapClass(ity, target, decTypmod)},
					resolvedType{kind: rtInt, intTy: scalarInt32}, nil
			}
			return nil, resolvedType{}, castMissingError(ity, target.CanonicalName())
		}
		// A runtime `text` source to a numeric target is the runtime-text-cast slice (grammar.md
		// §36): the only targets reaching this generic path are int / decimal / float (text /
		// bytea / uuid / datetime / interval / bool / json targets all return in their own blocks
		// above), so a text source here casts to a number. The eval coerces the per-row string via
		// the same parse functions the literal form uses (22P02 / 22003 per row). A string LITERAL
		// operand was already folded above, so this text is non-literal — fall through to the
		// numeric cast node below.
		// A source of any other kind has no cast to a numeric target (42846, as PostgreSQL;
		// builtin-registration.md §7 step 6c item 6, 6a): an enum (enum.md §2), a composite
		// (composite.md §8), an array, a range, or a host type with no registered cast
		// (resolveHostCast resolved every cast that exists). bytea's and jsonb's PostgreSQL casts to
		// the numeric types are deferrals (0A000, pgCastUnbuilt).
		switch ity.kind {
		case rtEnum, rtHost, rtComposite, rtArray, rtRange:
			return nil, resolvedType{}, castMissingError(ity, target.CanonicalName())
		}
		// Casting FROM json/jsonb (json↔jsonb, json[b]→text, text→json[b]) lands in J3
		// (spec/design/json.md §6); deferred this slice.
		// int→int (range check), int→decimal (widen), decimal→int (explicit, round),
		// decimal→decimal (re-scale), and NULL are all castable.
		// resolvedTypeOf maps the target to the right kind (incl. rtFloat32/rtFloat64). A float
		// source reaching here is int/decimal/float (others were deferred above); every cross-family
		// float cast is explicit (spec/design/float.md Â§6) â the only implicit float edge,
		// f32->f64, is the tower, never a CAST.
		resultRt := resolvedTypeOf(target)
		return &rExpr{kind: reCast, operand: inner, result: target, typmod: decTypmod, trap: castTrapClass(ity, target, decTypmod)}, resultRt, nil
	case exprUnary:
		switch {
		case e.Unary.Op == opNeg:
			return resolveBuiltinPrefix(s, "-", e.Unary.Operand, ctx, ag, params)
		case e.Unary.Op == opGenericPrefix && builtinPrefixSymbol(e.Unary.Sym):
			return resolveBuiltinPrefix(s, e.Unary.Sym, e.Unary.Operand, nil, ag, params)
		case e.Unary.Op == opGenericPrefix:
			return resolveGenericOperator(s, e.Unary.Sym, nil, e.Unary.Operand, ag, params)
		}
		// OpNot
		rop, ty, err := resolve(s, e.Unary.Operand, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if err := requireBool(ty, "NOT requires a boolean operand"); err != nil {
			return nil, resolvedType{}, positionError(err, exprLocation(e.Unary.Operand))
		}
		return notNode(s, rop), resolvedType{kind: rtBool}, nil
	case exprIsNull:
		rop, _, err := resolve(s, e.IsNullOf.Operand, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		name := "is_null"
		if e.IsNullOf.Negated {
			name = "is_not_null"
		}
		return mustBindOperator(reservedOf(s).soleKernel(name), rop, nil, scalarNone, 0),
			resolvedType{kind: rtBool}, nil
	case exprIsBool:
		// The operand is a boolean context (grammar.md §66): an untyped $N is boolean.
		t := e.IsBoolOf
		want := scalarBool
		rop, ty, err := resolve(s, t.Operand, &want, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if ty.kind != rtBool && ty.kind != rtNull {
			not := ""
			if t.Negated {
				not = "NOT "
			}
			return nil, resolvedType{}, positionError(typeError(fmt.Sprintf(
				"argument of IS %s%s must be type boolean, not type %s", not, strings.ToUpper(t.Test.name()), rtName(ty),
			)), exprLocation(t.Operand))
		}
		return &rExpr{kind: reIsBool, operand: rop, boolTest: t.Test, negated: t.Negated}, resolvedType{kind: rtBool}, nil
	case exprIsJson:
		// The operand must be a character string / json / jsonb (else 42804); a bare string literal
		// resolves as text. The predicate is always a definite boolean (NULL operand → NULL at eval).
		rop, ty, err := resolve(s, e.IsJsonOf.Operand, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		switch {
		case ty.kind == rtText, ty.isJson(), ty.isJsonb(), ty.kind == rtNull:
			// ok
		default:
			return nil, resolvedType{}, newError(DatatypeMismatch,
				fmt.Sprintf("cannot use type %s in IS JSON predicate", rtName(ty)))
		}
		return &rExpr{
				kind: reIsJson, operand: rop, negated: e.IsJsonOf.Negated,
				jpKind: e.IsJsonOf.Kind, jpUnique: e.IsJsonOf.UniqueKeys,
			},
			resolvedType{kind: rtBool}, nil
	case exprJsonCtor:
		// JSON(text) parses a character string to a `json` value (verbatim). The operand must be text
		// (a bare string literal stays text); a non-text operand → 42804. The result is `json`.
		textHint := scalarText
		rop, ty, err := resolve(s, e.JsonCtorOf.Operand, &textHint, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		rop, ty = textOperand(rop, ty)
		switch ty.kind {
		case rtText, rtNull:
			// ok
		default:
			return nil, resolvedType{}, newError(DatatypeMismatch,
				fmt.Sprintf("cannot use type %s as JSON() input", rtName(ty)))
		}
		return &rExpr{
				kind: reJsonCtor, operand: rop, jpUnique: e.JsonCtorOf.UniqueKeys,
			},
			jsonRT, nil
	case exprJsonExists:
		return resolveJSONSqlFn(s, jsExists, e.JsonExists.Ctx, e.JsonExists.Path, e.JsonExists.Passing, nil,
			jWWithout, true, nil, jsonExistsBehavior(e.JsonExists.OnError), ag, params)
	case exprJsonValue:
		return resolveJSONSqlFn(s, jsValue, e.JSONValue.Ctx, e.JSONValue.Path, e.JSONValue.Passing, e.JSONValue.Returning,
			jWWithout, true, e.JSONValue.OnEmpty, e.JSONValue.OnError, ag, params)
	case exprJsonQuery:
		return resolveJSONSqlFn(s, jsQuery, e.JsonQuery.Ctx, e.JsonQuery.Path, e.JsonQuery.Passing, e.JsonQuery.Returning,
			e.JsonQuery.Wrapper, e.JsonQuery.KeepQuotes, e.JsonQuery.OnEmpty, e.JsonQuery.OnError, ag, params)
	case exprIsDistinct:
		// NULL-safe equality: the SAME operand contract as `=` — resolve the pair (a
		// literal adapts to its sibling; a text literal stays text), then require the
		// operands be comparable (both integer-ish or both text-ish; a mixed pair has no
		// operator, 42883). The result is always a definite boolean (functions.md §3).
		rl, lt, rr, rt, err := resolveComparisonOperands(s, e.IsDistinct.Lhs, e.IsDistinct.Rhs, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		rl, lt, rr, rt = reconcileHostComparison(s, rl, lt, rr, rt, params)
		rl, lt, rr, rt = floatOperands(rl, lt, rr, rt)
		if err := classifyComparable(lt, rt); err != nil {
			return nil, resolvedType{}, comparisonOperatorError(err, "=", lt, rt)
		}
		rl, lt, rr, rt = narrowExactFloatConstant(rl, lt, rr, rt)
		rl, rr = promoteBpcharText(rl, lt, rr, rt)
		name := "is_distinct_from"
		if e.IsDistinct.Negated {
			name = "is_not_distinct_from"
		}
		return distinctOperatorNode(s, name, e.IsDistinct.Negated, rl, lt, rr, rt), resolvedType{kind: rtBool}, nil
	case exprIn:
		// An EMPTY list reaches here only from folding an IN-subquery whose result was empty
		// (grammar.md §26; the parser rejects literal `IN ()` → 42601). The value is a constant —
		// `x IN (empty)` = FALSE, `x NOT IN (empty)` = TRUE — for every x including NULL. Still
		// resolve the LHS so an undefined column / aggregate-context error fires, then return the
		// constant (a leaf — no operator_eval, cost.md §3).
		if len(e.In.List) == 0 {
			if _, _, err := resolve(s, e.In.Lhs, nil, ag, params); err != nil {
				return nil, resolvedType{}, err
			}
			return &rExpr{kind: reConstBool, cBool: e.In.Negated}, resolvedType{kind: rtBool}, nil
		}
		// Desugar to the OR-chain PostgreSQL DEFINES `IN` as: `x IN (a,b,c)` is
		// `x = a OR x = b OR x = c`; `NOT IN` is its negation (grammar.md §20). The list is
		// non-empty (the parser rejects `IN ()` → 42601). Each `x = elem` is resolved by the `=`
		// machinery verbatim, so the per-element operand typing (a too-wide literal → 22003, a
		// cross-family element → 42883) falls out; the OR / NOT nodes are built here exactly as
		// resolveBinary / the NOT arm build them (both operands bool — an `=` always is), so the
		// three-valued NULL semantics and cost fall out too. The chain is held flat, as one
		// reInList node over the per-element `=` resolutions — the chain in every observable, but
		// no walk descends once per element (cost.md §7f). The LHS is evaluated once per element
		// (the OR-chain model — a documented cost consequence, cost.md §3).
		// A bpchar left operand makes the list's common type bpchar (PostgreSQL resolves IN by
		// select_common_type over the operand and the list, the left operand first), so a text
		// element is read as bpchar rather than comparing as text (bpchar.md §5).
		bpcharLhs := false
		if !isAdaptableOperand(e.In.Lhs) {
			_, lt, err := resolve(s, e.In.Lhs, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			bpcharLhs = lt.kind == rtBpchar
		}
		operands := make([]*rExpr, 0, len(e.In.List))
		for _, elem := range e.In.List {
			if bpcharLhs && !isAdaptableOperand(elem) {
				_, et, err := resolve(s, elem, nil, ag, params)
				if err != nil {
					return nil, resolvedType{}, err
				}
				if et.kind == rtText {
					elem = exprNode{Kind: exprCast, Cast: &castExpr{Inner: elem, TypeName: "bpchar"}}
				}
			}
			eq, _, err := resolve(s, newBinaryExpr(opEq, e.In.Lhs, elem, e.Pos), nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			operands = append(operands, eq)
		}
		folded := operands[0]
		if len(operands) > 1 {
			folded = &rExpr{kind: reInList, sargs: operands}
		}
		if e.In.Negated {
			folded = notNode(s, folded)
		}
		return folded, resolvedType{kind: rtBool}, nil
	case exprBetween:
		// Desugar to `lhs >= lo AND lhs <= hi` (grammar.md §21). The Kleene AND gives the PG
		// result for a NULL bound: `5 BETWEEN 10 AND NULL` is `FALSE AND NULL` = FALSE (a FALSE
		// operand dominates), while `5 BETWEEN 1 AND NULL` is `TRUE AND NULL` = NULL. NOT BETWEEN
		// negates the whole conjunction. The LHS is evaluated twice (the desugar model — a
		// documented cost consequence, cost.md §3).
		// The desugared comparisons carry the BETWEEN's operator position (PostgreSQL's).
		ge := newBinaryExpr(opGe, e.Between.Lhs, e.Between.Lo, e.Pos)
		le := newBinaryExpr(opLe, e.Between.Lhs, e.Between.Hi, e.Pos)
		folded := newBinaryExpr(opAnd, ge, le, e.Pos)
		if e.Between.Negated {
			folded = exprNode{Kind: exprUnary, Unary: &unaryExpr{Op: opNot, Operand: folded}, Pos: e.Pos}
		}
		return resolve(s, folded, ctx, ag, params)
	case exprLike:
		// A host operand converts through its implicit cast when LIKE takes it as written in no
		// other way (extensibility.md §4.2.2 step 3, host-types.md §5.2).
		name := "like"
		if e.Like.Insensitive {
			name = "ilike"
		}
		return hostOperandStep(s, e.Like, []*exprNode{&e.Like.Lhs, &e.Like.Rhs},
			rowFamilies(reservedOf(s).namedRows(name), func(o *operatorDesc) bool { return o.Kind == "comparison" }),
			func(ops []exprNode) (*rExpr, resolvedType, error) {
				if ops == nil {
					return resolveLike(s, e.Like, ag, params)
				}
				like := *e.Like
				like.Lhs, like.Rhs = ops[0], ops[1]
				return resolveLike(s, &like, ag, params)
			}, ag, params)
	case exprRegex:
		// Only plain infix ~ participates in binary overload resolution. An
		// enclosing operand probe may resolve this expression repeatedly.
		// Remember the winning tier to avoid repeating the nested probes,
		// but always rebuild the call and collect its plan dependencies.
		if !e.Regex.Negated && !e.Regex.Insensitive && !e.Regex.Similar && len(hostRegistryOf(s).operatorsFor("~")) > 0 {
			rx := e.Regex
			if host, seen := s.hostRegex[rx]; !seen {
				r, t, err := resolveBinary(s, &binaryExpr{Op: opTilde, Lhs: rx.Lhs, Rhs: rx.Rhs}, ag, params)
				if err == nil {
					if s.hostRegex == nil {
						s.hostRegex = make(map[*regexExpr]bool)
					}
					s.hostRegex[rx] = r.hostOp || (r.kreg != nil && r.kreg.op)
				}
				return r, t, err
			} else if host {
				return resolveGenericOperator(s, "~", &rx.Lhs, rx.Rhs, ag, params)
			}
		}
		// As LIKE: a host operand converts as the operator's last step. SIMILAR TO is `~` over the
		// translated pattern.
		sym := "~"
		if e.Regex.Insensitive {
			sym = "~*"
		}
		return hostOperandStep(s, e.Regex, []*exprNode{&e.Regex.Lhs, &e.Regex.Rhs},
			rowFamilies(reservedOf(s).symbolRows(sym), func(o *operatorDesc) bool { return o.Kind == "comparison" }),
			func(ops []exprNode) (*rExpr, resolvedType, error) {
				if ops == nil {
					return resolveRegex(s, e.Regex, ag, params)
				}
				rx := *e.Regex
				rx.Lhs, rx.Rhs = ops[0], ops[1]
				return resolveRegex(s, &rx, ag, params)
			}, ag, params)
	case exprCase:
		// Resolve each branch's condition: searched form requires a boolean WHEN (42804
		// otherwise); simple form desugars to `operand = value` (reusing the `=` operand pairing
		// + comparability check, so the value adapts to the operand's type). The operand is
		// evaluated once per tested branch (the desugar model, like IN).
		arms := make([]rCaseArm, 0, len(e.Case.Whens))
		resultTypes := make([]resolvedType, 0, len(e.Case.Whens)+1)
		for _, w := range e.Case.Whens {
			var rcond *rExpr
			if e.Case.Operand != nil {
				// The comparison is reported at its WHEN keyword (spec/design/error-fields.md §10.2).
				eq := newBinaryExpr(opEq, *e.Case.Operand, w.Cond, w.Pos)
				rc, _, err := resolve(s, eq, nil, ag, params)
				if err != nil {
					return nil, resolvedType{}, err
				}
				rcond = rc
			} else {
				rc, cty, err := resolve(s, w.Cond, nil, ag, params)
				if err != nil {
					return nil, resolvedType{}, err
				}
				if err := requireBool(cty, "CASE WHEN condition must be boolean"); err != nil {
					return nil, resolvedType{}, positionError(err, exprLocation(w.Cond))
				}
				rcond = rc
			}
			rres, rty, err := resolve(s, w.Result, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			resultTypes = append(resultTypes, rty)
			arms = append(arms, rCaseArm{cond: rcond, result: rres})
		}
		var rels *rExpr
		if e.Case.Els != nil {
			r, ety, err := resolve(s, *e.Case.Els, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			rels = r
			resultTypes = append(resultTypes, ety)
		} else {
			rels = &rExpr{kind: reConstNull}
			resultTypes = append(resultTypes, resolvedType{kind: rtNull})
		}
		// A host-registered result type among others unifies by PostgreSQL's select_common_type,
		// which scans the ELSE first (host-types.md §5.3).
		last := len(resultTypes) - 1
		var unified resolvedType
		hostUnified := false
		{
			exprs := make([]exprNode, 0, len(arms)+1)
			nodes := make([]**rExpr, 0, len(arms)+1)
			types := make([]resolvedType, 0, len(arms)+1)
			if e.Case.Els != nil {
				exprs = append(exprs, *e.Case.Els)
			} else {
				exprs = append(exprs, exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}})
			}
			nodes = append(nodes, &rels)
			types = append(types, resultTypes[last])
			for i, w := range e.Case.Whens {
				exprs = append(exprs, w.Result)
				nodes = append(nodes, &arms[i].result)
				types = append(types, resultTypes[i])
			}
			u, done, err := unifyHostInputs(s, exprs, nodes, types, commonType, "CASE/WHEN", fixedMismatch("CASE result types must be compatible"), ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			// A literal read as the common type (types.md §5) is converted in place either way.
			resultTypes[last] = types[0]
			copy(resultTypes[:last], types[1:])
			if done {
				unified, hostUnified = u, true
			}
		}
		if !hostUnified {
			exprs := make([]exprNode, 0, len(arms)+1)
			nodes := make([]**rExpr, 0, len(arms)+1)
			for i, w := range e.Case.Whens {
				exprs = append(exprs, w.Result)
				nodes = append(nodes, &arms[i].result)
			}
			if e.Case.Els != nil {
				exprs = append(exprs, *e.Case.Els)
			} else {
				exprs = append(exprs, exprNode{Kind: exprLiteral, Literal: &literal{Kind: literalNull}})
			}
			nodes = append(nodes, &rels)
			// bpchar / text results unify by PostgreSQL's rule, which scans the ELSE first
			// (transformCaseExpr — bpchar.md §5).
			order := make([]int, 0, len(resultTypes))
			order = append(order, last)
			for i := 0; i < last; i++ {
				order = append(order, i)
			}
			adaptBpcharArms(exprs, nodes, resultTypes, order)
		}
		var err error
		if !hostUnified {
			unified, err = unifyCaseTypes(resultTypes, "CASE result types must be compatible")
		}
		if err != nil {
			// PostgreSQL scans the ELSE result first, then the THEN results in order.
			types := append([]resolvedType{resultTypes[len(resultTypes)-1]}, resultTypes[:len(resultTypes)-1]...)
			exprs := []exprNode{{Kind: exprLiteral, Literal: &literal{Kind: literalNull}}}
			if e.Case.Els != nil {
				exprs[0] = *e.Case.Els
			}
			for _, w := range e.Case.Whens {
				exprs = append(exprs, w.Result)
			}
			return nil, resolvedType{}, positionError(err, mismatchLocation(types, exprs, caseTypesUnify))
		}
		// A float CASE casts its f32 arms (to an f64 CASE) and its integer and decimal arms to the
		// float type (an ordinary cast, like GREATEST).
		if st, ok := floatCommonType(unified); ok {
			for i := range arms {
				arms[i].result = castToFloat(arms[i].result, resultTypes[i], st)
			}
			rels = castToFloat(rels, resultTypes[len(resultTypes)-1], st)
		}
		// A bare parameter in a result arm takes the unified scalar type. The first pass had no
		// result context, so it recorded the occurrence as unresolved; feed the common type back
		// before statement-wide parameter finalization (api.md §5, grammar.md §23).
		hint := unifiedParamType(unified)
		for _, w := range e.Case.Whens {
			if w.Result.Kind == exprParam {
				if err := params.noteCol(int(w.Result.Param)-1, hint); err != nil {
					return nil, resolvedType{}, err
				}
			}
		}
		if e.Case.Els != nil && e.Case.Els.Kind == exprParam {
			if err := params.noteCol(int(e.Case.Els.Param)-1, hint); err != nil {
				return nil, resolvedType{}, err
			}
		}
		return &rExpr{kind: reCase, result: resolvedToScalarMust(unified), caseArms: arms, caseEls: rels, caseDecimal: unified.kind == rtDecimal},
			unified, nil
	case exprCoalesce:
		// COALESCE(a, b, …) (grammar.md §51): each argument resolves in the same agg context (an
		// aggregate argument is legal wherever an aggregate is), and the argument types unify to
		// one common type exactly like CASE's result arms.
		args := make([]*rExpr, 0, len(e.Coalesce))
		argTypes := make([]resolvedType, 0, len(e.Coalesce))
		for _, a := range e.Coalesce {
			ra, aty, err := resolve(s, a, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			args = append(args, ra)
			argTypes = append(argTypes, aty)
		}
		// A host-registered argument type among others unifies by select_common_type (host-types.md
		// §5.3).
		unified, hostUnified, err := unifyHostInputs(s, e.Coalesce, argNodePtrs(args), argTypes, commonType, "COALESCE", fixedMismatch("COALESCE types must be compatible"), ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if !hostUnified {
			adaptBpcharArms(e.Coalesce, argNodePtrs(args), argTypes, identityOrder(len(args)))
			unified, err = unifyCaseTypes(argTypes, "COALESCE types must be compatible")
			if err != nil {
				return nil, resolvedType{}, positionError(err, mismatchLocation(argTypes, e.Coalesce, caseTypesUnify))
			}
		}
		// A float COALESCE casts its other arguments to the float type (as CASE).
		if st, ok := floatCommonType(unified); ok {
			for i, t := range argTypes {
				args[i] = castToFloat(args[i], t, st)
			}
		}
		// A bare parameter argument takes COALESCE's unified scalar type. Each argument was
		// initially resolved without sibling context, so record the derived type now.
		hint := unifiedParamType(unified)
		for _, a := range e.Coalesce {
			if a.Kind == exprParam {
				if err := params.noteCol(int(a.Param)-1, hint); err != nil {
					return nil, resolvedType{}, err
				}
			}
		}
		return &rExpr{kind: reCoalesce, result: resolvedToScalarMust(unified), sargs: args, caseDecimal: unified.kind == rtDecimal},
			unified, nil
	case exprGreatestLeast:
		// GREATEST/LEAST(a, b, …) (grammar.md §52): each argument resolves in the same agg context,
		// and the argument types unify by CASE's rule (unifyCaseTypes). The winner is chosen by the
		// unified type's total order at eval, so — unlike CASE/COALESCE, which never compare — the
		// common type must also be orderable: the classifyComparable gate below.
		name := "least"
		if e.Greatest {
			name = "greatest"
		}
		args := make([]*rExpr, 0, len(e.GreatestLeast))
		argTypes := make([]resolvedType, 0, len(e.GreatestLeast))
		for _, a := range e.GreatestLeast {
			ra, aty, err := resolve(s, a, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			args = append(args, ra)
			argTypes = append(argTypes, aty)
		}
		// A host-registered argument type among others unifies by select_common_type (host-types.md
		// §5.3).
		unified, hostUnified, err := unifyHostInputs(s, e.GreatestLeast, argNodePtrs(args), argTypes, commonType, strings.ToUpper(name), fixedMismatch(strings.ToUpper(name)+" types must be compatible"), ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if !hostUnified {
			adaptBpcharArms(e.GreatestLeast, argNodePtrs(args), argTypes, identityOrder(len(args)))
			unified, err = unifyCaseTypes(argTypes, strings.ToUpper(name)+" types must be compatible")
			if err != nil {
				return nil, resolvedType{}, positionError(err, mismatchLocation(argTypes, e.GreatestLeast, caseTypesUnify))
			}
		}
		// The winner is chosen by the unified type's total order, so a non-orderable type
		// (json/jsonpath) or an incomparable pair is 42883/42804 HERE — never silently mis-ordered
		// by valueCmp's cross-family totality fallback.
		if err := classifyComparable(unified, unified); err != nil {
			return nil, resolvedType{}, err
		}
		// A bare parameter takes the unified scalar type (like CASE/COALESCE — grammar.md §42).
		hint := unifiedParamType(unified)
		for _, a := range e.GreatestLeast {
			if a.Kind == exprParam {
				if err := params.noteCol(int(a.Param)-1, hint); err != nil {
					return nil, resolvedType{}, err
				}
			}
		}
		// A float set casts its other arguments to the float type (an ordinary cast, whose cost stays
		// observable) so the comparator sees one type.
		if st, ok := floatCommonType(unified); ok {
			for i, t := range argTypes {
				args[i] = castToFloat(args[i], t, st)
			}
		}
		// Text / text[] arguments derive one comparison collation (42P21/42P22 on conflict — §52).
		var coll *compiledCollation
		if unified.collatable() {
			d := deriv{}
			for _, a := range e.GreatestLeast {
				ad, e2 := deriveCollation(s, a)
				if e2 != nil {
					return nil, resolvedType{}, e2
				}
				d, e2 = combineDeriv(d, ad)
				if e2 != nil {
					return nil, resolvedType{}, e2
				}
			}
			if coll, err = resolveDeriv(s.catalog, d); err != nil {
				return nil, resolvedType{}, err
			}
		}
		return &rExpr{kind: reGreatestLeast, sargs: args, caseDecimal: unified.kind == rtDecimal, greatest: e.Greatest, collation: coll},
			unified, nil
	case exprNullIf:
		return resolveNullIf(s, e, ag, params)
	case exprQuantified:
		return resolveQuantified(s, e.Quantified, ag, params)
	case exprQuantifiedSubquery:
		return resolveQuantifiedSubquery(s, e.QuantifiedSubquery, ag, params)
	default: // ExprBinary
		return resolveBinary(s, e.Binary, ag, params)
	}
}

// resolveCollationName resolves a collation NAME to its table (spec/design/collation.md §1). C is the
// built-in byte / code-point order → nil (the unchanged fast path); any other name resolves through
// the reference-only read path (the database's resolved set, then the binary's vendored set), else
// 42704.
func resolveCollationName(catalog *engine, name string) (*compiledCollation, error) {
	if name == "C" {
		return nil, nil
	}
	if c := catalog.readSnap().resolveCollation(name); c != nil {
		return c, nil
	}
	return nil, newError(UndefinedObject, fmt.Sprintf("collation \"%s\" does not exist", name))
}

// A text expression's collation derivation (spec/design/collation.md §1, PG's rules). kind:
// derivNone (no collation — a non-text expr or a bare literal), derivImplicit (a column's frozen
// collation — C counts as a distinct implicit collation), derivExplicit (an explicit COLLATE),
// derivIndeterminate (two different implicit collations met — 42P22 when consumed; it dominates an
// implicit neighbour), or derivConflicted (a collatable column whose inputs settled to NO collation —
// PostgreSQL's InvalidOid: a UNION ALL / VALUES column over conflicting implicit collations, or a
// derived column over an indeterminate body output — it yields to any neighbour, but consuming it
// alone is 42P22).
const (
	derivNone = iota
	derivImplicit
	derivExplicit
	derivIndeterminate
	derivConflicted
)

// pos is the derivation's location (spec/design/error-fields.md §10.2): a column reference's
// position, a COLLATE keyword's, or — for a node that takes its derivation from its inputs — the
// input's it came from. For derivIndeterminate it is the input that brought the second implicit
// collation, PostgreSQL's location2. 0 is no location (a derived relation's output column over a
// conflict, a synthesized node).
type deriv struct {
	name string
	kind uint8
	pos  srcPos
}

// derivAt is d located at pos (a column reference's derivation).
func derivAt(d deriv, pos srcPos) deriv {
	if d.kind == derivImplicit || d.kind == derivExplicit {
		d.pos = pos
	}
	return d
}

// deriveCollation derives the collation + derivation level of a (text) expression subtree. A COLLATE
// is explicit; a column reference is implicit (its frozen collation, C if none); || combines its
// operands. Every other text-valued node carries its inputs' collation, PostgreSQL's general rule: a
// scalar function whose catalog result is text (functionResultCollatable), a cast to text, the CASE
// results, COALESCE / GREATEST / LEAST, an input-typed aggregate or window function
// (aggResultCollatable), and a scalar subquery (its output column, implicit). A host function,
// aggregate or operator does so by its declared result type (collation.md §1 "Function results"):
// when a host registration the call can resolve to (its name and arity, or its symbol) returns a
// collatable type. A literal and every other shape derive none (no collation — takes a neighbour's).
// A persisted index expression's scope (storageCollation) keeps the earlier rule (column, COLLATE,
// ||).
func deriveCollation(s *scope, e exprNode) (deriv, error) {
	if r, ok, err := s.columnRef(&e); ok {
		return derivAt(columnDeriv(s, r, err), e.Pos), nil
	}
	switch e.Kind {
	case exprCollate:
		return deriv{name: e.Collate.Collation, kind: derivExplicit, pos: e.Collate.CollatePos}, nil
	case exprBinary:
		// A generic infix operator (grammar.md §4) resolves only to host operators, by its symbol.
		sym := e.Binary.Sym
		if e.Binary.Op != opGeneric {
			sym = binaryOpSymbol(e.Binary.Op)
		}
		if e.Binary.Op == opConcat || (!s.storageCollation && hostRegistryOf(s).operatorResultCollatable(sym)) {
			l, err := deriveCollation(s, e.Binary.Lhs)
			if err != nil {
				return deriv{}, err
			}
			r, err := deriveCollation(s, e.Binary.Rhs)
			if err != nil {
				return deriv{}, err
			}
			return combineDeriv(l, r)
		}
		return deriv{}, nil
	}
	if s.storageCollation {
		return deriv{}, nil
	}
	switch e.Kind {
	case exprFuncCall:
		f := e.FuncCall
		switch {
		case !f.Star && f.Filter == nil && f.Over == nil && f.OverName == "" && f.WithinGroup == nil &&
			(reservedOf(s).functionResultCollatable(f.Name) || hostRegistryOf(s).functionResultCollatable(f.Name, len(f.Args))):
			return combineDerivPtrs(s, f.Args)
		case !f.Star && f.WithinGroup == nil &&
			(reservedOf(s).aggResultCollatable(f.Name) || hostRegistryOf(s).aggregateResultCollatable(f.Name, len(f.Args))):
			// An input-typed aggregate / window function (min/max, lag/lead/first_value/…): its value
			// arguments. FILTER, OVER and an in-aggregate ORDER BY contribute nothing.
			return combineDerivPtrs(s, f.Args)
		case f.WithinGroup != nil && (f.Name == "mode" || f.Name == "percentile_disc"):
			// An ordered-set aggregate returning its key's type (mode / percentile_disc): the one key.
			if len(f.WithinGroup) == 0 {
				return deriv{}, nil
			}
			kd, err := orderKeyDeriv(s, &f.WithinGroup[0])
			if err != nil {
				return deriv{}, err
			}
			return combineDeriv(deriv{}, kd)
		}
		return deriv{}, nil
	case exprCast:
		// A cast to text / text[] keeps its operand's derivation (a non-collatable operand derives
		// none); a varchar(n) length coercion is a node of its own (PostgreSQL), so it combines like a
		// function and a conflicted operand yields.
		if !castTargetCollatable(e.Cast.TypeName) {
			if !isDomainCastTarget(s, e.Cast.TypeName) {
				return deriv{}, nil
			}
			er, err := s.catalog.readSnap().eraseDecl(e.Cast.TypeName, nil)
			if err != nil || er == nil || !castTargetCollatable(er.TypeName) {
				return deriv{}, nil
			}
			d, err := deriveCollation(s, e.Cast.Inner)
			if err != nil || !er.HasColl || d.kind == derivExplicit {
				return d, err
			}
			return deriv{name: er.Collation, kind: derivImplicit, pos: e.Pos}, nil
		}
		d, err := deriveCollation(s, e.Cast.Inner)
		if err != nil {
			return deriv{}, err
		}
		if e.Cast.TypeMod != nil {
			return combineDeriv(deriv{}, d)
		}
		return d, nil
	case exprCase:
		// CASE combines its results only — never the simple-CASE operand or a WHEN condition.
		d := deriv{}
		for i := range e.Case.Whens {
			rd, err := deriveCollation(s, e.Case.Whens[i].Result)
			if err != nil {
				return deriv{}, err
			}
			if d, err = combineDeriv(d, rd); err != nil {
				return deriv{}, err
			}
		}
		if e.Case.Els != nil {
			ed, err := deriveCollation(s, *e.Case.Els)
			if err != nil {
				return deriv{}, err
			}
			return combineDeriv(d, ed)
		}
		return d, nil
	case exprArray:
		// ARRAY[e1, …] combines its elements, like a function's arguments (collation.md §1 "A text[]
		// carries its elements' collation").
		return combineDerivList(s, e.RowItems)
	case exprSubscript:
		// A subscript or slice carries its array's collation (the subscripts are integers).
		d, err := deriveCollation(s, *e.Base)
		if err != nil {
			return deriv{}, err
		}
		return combineDeriv(deriv{}, d)
	case exprCoalesce:
		return combineDerivList(s, e.Coalesce)
	case exprGreatestLeast:
		return combineDerivList(s, e.GreatestLeast)
	case exprNullIf:
		return combineDerivList(s, e.NullIf)
	case exprScalarSubquery, exprArraySubquery:
		// A scalar subquery: its output column's collation, recorded when resolve planned it.
		if o, ok := s.subqueryDerivs[e.Subquery]; ok {
			return derivAt(o.d, subqueryOutputLocation(e.Subquery)), nil
		}
		return deriv{}, nil
	default:
		return deriv{}, nil
	}
}

// subqueryOutputLocation is the location of a scalar subquery's collation derivation
// (error-fields.md §10.2): its first output column's expression, as PostgreSQL's
// assign_collations_walker takes exprLocation of the subquery's first target entry. A set-operation
// body's is its first arm's (PostgreSQL's set-op output Var carries the left input's column
// location); a `*`-expanded column's is the `*`, a `t.*` one's the qualifier.
func subqueryOutputLocation(q *queryExpr) srcPos {
	for q != nil && q.Select == nil {
		switch {
		case q.SetOp != nil:
			q = &q.SetOp.Lhs
		case q.With != nil:
			q = q.With.Body
		default:
			return 0
		}
	}
	if q == nil {
		return 0
	}
	items := q.Select.Items
	if items.All {
		return items.StarSrcPos
	}
	if len(items.Items) == 0 {
		return 0
	}
	e := items.Items[0].Expr
	if e.Kind == exprQualifiedStar || e.Kind == exprStar {
		return e.Pos
	}
	return exprLocation(e)
}

// combineDerivPtrs combines the derivations of a node's inputs, starting from none — so a lone
// conflicted input yields (PostgreSQL gives such a node its default collation).
func combineDerivPtrs(s *scope, args []*exprNode) (deriv, error) {
	d := deriv{}
	for _, a := range args {
		ad, err := deriveCollation(s, *a)
		if err != nil {
			return deriv{}, err
		}
		if d, err = combineDeriv(d, ad); err != nil {
			return deriv{}, err
		}
	}
	return d, nil
}

// combineDerivList is combineDerivPtrs over an inline argument list (COALESCE / GREATEST / LEAST).
func combineDerivList(s *scope, args []exprNode) (deriv, error) {
	d := deriv{}
	for i := range args {
		ad, err := deriveCollation(s, args[i])
		if err != nil {
			return deriv{}, err
		}
		if d, err = combineDeriv(d, ad); err != nil {
			return deriv{}, err
		}
	}
	return d, nil
}

// typmod is a type modifier — a column's, a cast target's, or a query output column's
// (spec/design/create-table-as.md §2): the numeric(p,s) precision and scale, the varchar(n) length,
// or the timestamp precision / interval qualifier and precision, that a `CREATE TABLE … AS` column
// keeps. All nil is no typmod. Only a decimal, text, timestamp, timestamptz, or interval scalar
// carries one, or an array of one, whose typmod is its element's (array.md §13). The zero value is
// no typmod.
type typmod struct {
	Decimal    *decimalTypmod
	VarcharLen *uint32
	Temporal   *temporalTypmod
	// Host is a host type's typmod (host-types.md §2.5) — of a host scalar, or of an array's host
	// element. A catalog column, field or domain carries it in its type (hostTypeRef.Typmod), so
	// columnTypmod and fieldTypmod read it from there.
	Host *int32
}

// outputDecl keeps the declaration a query column passes to a derived relation, view or CTAS
// (create-table-as.md §2). The expression's resolved type remains the erased base type.
type outputDecl struct {
	typmod
	domain *domainUse
}

func columnDecl(c *catColumn) outputDecl {
	return outputDecl{typmod: columnTypmod(c), domain: c.Domain}
}

func fieldDecl(f *compositeField) outputDecl {
	return outputDecl{typmod: fieldTypmod(f), domain: f.Domain}
}

func deriveOutputDecl(s *scope, e exprNode) outputDecl {
	if r, ok, err := s.columnRef(&e); ok {
		if err != nil {
			return outputDecl{}
		}
		return columnDecl(s.columnOf(r))
	}
	switch e.Kind {
	case exprFieldAccess:
		if def := compositeOfExpr(s, *e.Base); def != nil {
			for i := range def.Fields {
				if def.Fields[i].Name == e.Field {
					return fieldDecl(&def.Fields[i])
				}
			}
		}
	case exprCollate:
		return deriveOutputDecl(s, e.Collate.Inner)
	case exprCast, exprTypedLiteral:
		name := e.TypeLitName
		if e.Kind == exprCast {
			name = e.Cast.TypeName
		}
		if isDomainCastTarget(s, name) {
			base, element := cutArraySuffix(name)
			d := s.catalog.readSnap().domain(base)
			return outputDecl{
				typmod: typmod{Decimal: d.Decimal, VarcharLen: d.VarcharLen, Temporal: d.Temporal, Host: hostTypmodOf(d.Type)},
				domain: &domainUse{Name: base, Element: element},
			}
		}
	}
	return outputDecl{typmod: deriveTypmod(s, e)}
}

// Common typmod and domain are independent: two different domains can have the same base modifier.
func commonOutputDecl(inputs []outputDecl) outputDecl {
	if len(inputs) == 0 {
		return outputDecl{}
	}
	out := inputs[0]
	for _, t := range inputs[1:] {
		if !t.typmod.equal(out.typmod) {
			out.typmod = typmod{}
		}
		if !sameDomainUse(t.domain, out.domain) {
			out.domain = nil
		}
	}
	return out
}

// columnTypmod is a column's declared typmod (a catalog column, or a synthetic one that recorded its
// body's).
func columnTypmod(col *catColumn) typmod {
	return typmod{Decimal: col.Decimal, VarcharLen: col.VarcharLen, Temporal: col.Temporal, Host: hostTypmodOf(col.Type)}
}

// fieldTypmod is the typmod of a composite field (PostgreSQL's FieldSelect keeps it).
func fieldTypmod(f *compositeField) typmod {
	return typmod{Decimal: f.Decimal, VarcharLen: f.VarcharLen, Temporal: f.Temporal, Host: hostTypmodOf(f.Type)}
}

// colFieldTypmod is the typmod of a resolved composite field (the codec/coercion path's view of one).
func colFieldTypmod(f *colField) typmod {
	return typmod{Decimal: f.Typmod, VarcharLen: f.VarcharLen, Temporal: f.Temporal, Host: f.HostTypmod}
}

// equal reports whether two typmods are the same (by value — the pointers may differ).
func (t typmod) equal(o typmod) bool {
	if (t.Decimal == nil) != (o.Decimal == nil) || (t.VarcharLen == nil) != (o.VarcharLen == nil) {
		return false
	}
	if (t.Host == nil) != (o.Host == nil) || (t.Host != nil && *t.Host != *o.Host) {
		return false
	}
	if t.Decimal != nil && *t.Decimal != *o.Decimal {
		return false
	}
	if !temporalTypmodEqual(t.Temporal, o.Temporal) {
		return false
	}
	return t.VarcharLen == nil || *t.VarcharLen == *o.VarcharLen
}

// commonTypmod is the common typmod of several inputs (PostgreSQL's select_common_typmod, and
// exprTypmod for CASE / COALESCE / GREATEST / LEAST): their typmod when every input has the same one,
// else none. Each typmod kind belongs to its own types, so equal typmods mean one type family.
func commonTypmod(inputs []typmod) typmod {
	if len(inputs) == 0 {
		return typmod{}
	}
	for _, t := range inputs[1:] {
		if !t.equal(inputs[0]) {
			return typmod{}
		}
	}
	return inputs[0]
}

// deriveTypmod is the typmod an expression keeps (spec/design/create-table-as.md §2, PostgreSQL's
// exprTypmod): a column reference keeps its column's, a cast to numeric(p,s) / varchar(n) (or an
// array of one) has the cast's, an array subscript or slice keeps its base's, ARRAY[…] its
// elements' common typmod, a COLLATE keeps its operand's, CASE (with an ELSE), COALESCE, GREATEST, and LEAST keep their
// inputs' common typmod, a scalar subquery keeps its output column's, and a composite field selection
// keeps the field's. Every other expression — an operator, a function, an aggregate, a literal, a
// parameter, a cast without a typmod — has none.
func deriveTypmod(s *scope, e exprNode) typmod {
	if r, ok, err := s.columnRef(&e); ok {
		if err != nil {
			return typmod{}
		}
		return columnTypmod(s.columnOf(r))
	}
	switch e.Kind {
	case exprCollate:
		return deriveTypmod(s, e.Collate.Inner)
	case exprCast:
		// A cast to T(m) or T(m)[] has m (for an array, its element typmod — array.md §13).
		if e.Cast.TypeMod == nil {
			return typmod{}
		}
		base := strings.TrimSuffix(e.Cast.TypeName, "[]")
		if h := hostTypeNamed(hostRegistryOf(s), base); h != nil {
			// A host type's typmod is its typmod_in's (host-types.md §2.5); a built-in with no scalar
			// member's, its codec's (time(p)).
			if h.preloaded() {
				if tm, err := h.declTypmod(e.Cast.TypeMod); err == nil {
					return tm
				}
				return typmod{}
			}
			if !h.hasTypmod() {
				return typmod{}
			}
			if htm, err := hostTypmodIn(h, e.Cast.TypeMod); err == nil {
				return typmod{Host: htm}
			}
			return typmod{}
		}
		if _, tm, err := resolveTypeAndTypmod(base, e.Cast.TypeMod); err == nil {
			return tm
		}
		return typmod{}
	case exprSubscript:
		// An element or slice of an array keeps the array's element typmod (PostgreSQL's
		// exprTypmod — array.md §13).
		return deriveTypmod(s, *e.Base)
	case exprArray:
		// ARRAY[…] keeps the typmod every element has (array.md §13).
		return commonTypmodList(s, e.RowItems)
	case exprCase:
		// CASE without an ELSE can yield a NULL of no typmod (PostgreSQL returns none).
		if e.Case.Els == nil {
			return typmod{}
		}
		tms := []typmod{deriveTypmod(s, *e.Case.Els)}
		for i := range e.Case.Whens {
			tms = append(tms, deriveTypmod(s, e.Case.Whens[i].Result))
		}
		return commonTypmod(tms)
	case exprCoalesce:
		return commonTypmodList(s, e.Coalesce)
	case exprGreatestLeast:
		return commonTypmodList(s, e.GreatestLeast)
	case exprNullIf:
		// NULLIF returns its first argument, so it keeps that argument's typmod (PostgreSQL's
		// exprTypmod); an integer `a` widened to decimal has none, as integers carry none.
		return deriveTypmod(s, e.NullIf[0])
	case exprScalarSubquery, exprArraySubquery:
		// A scalar subquery: its output column's typmod, recorded when resolve planned it.
		if o, ok := s.subqueryDerivs[e.Subquery]; ok {
			return o.tm
		}
		return typmod{}
	case exprFieldAccess:
		if def := compositeOfExpr(s, *e.Base); def != nil {
			for i := range def.Fields {
				if def.Fields[i].Name == e.Field {
					return fieldTypmod(&def.Fields[i])
				}
			}
		}
		return typmod{}
	default:
		return typmod{}
	}
}

// commonTypmodList is commonTypmod over an inline argument list (COALESCE / GREATEST / LEAST).
func commonTypmodList(s *scope, args []exprNode) typmod {
	tms := make([]typmod, len(args))
	for i := range args {
		tms[i] = deriveTypmod(s, args[i])
	}
	return commonTypmod(tms)
}

// compositeOfExpr is the catalog composite type of an expression whose type is statically a named
// composite and whose fields' typmods are known: a composite column, a composite field of one, or a
// cast to a composite. nil for any other expression (its fields' typmods are then not tracked).
func compositeOfExpr(s *scope, e exprNode) *compositeType {
	named := func(ty dataType) *compositeType {
		if ty.Comp == nil || s.catalog == nil {
			return nil
		}
		return s.catalog.readSnap().compositeType(ty.Comp.Name)
	}
	if r, ok, err := s.columnRef(&e); ok {
		if err != nil {
			return nil
		}
		return named(s.columnOf(r).Type)
	}
	switch e.Kind {
	case exprFieldAccess:
		def := compositeOfExpr(s, *e.Base)
		if def == nil {
			return nil
		}
		for i := range def.Fields {
			if def.Fields[i].Name == e.Field {
				return named(def.Fields[i].Type)
			}
		}
		return nil
	case exprCast:
		if e.Cast.TypeMod != nil || s.catalog == nil {
			return nil
		}
		return s.catalog.readSnap().compositeType(e.Cast.TypeName)
	default:
		return nil
	}
}

// orderKeyDeriv is the derivation of an ORDER BY / WITHIN GROUP key: a trailing COLLATE is explicit,
// else the key expression's (or bare / qualified column's) own derivation.
func orderKeyDeriv(s *scope, key *orderKey) (deriv, error) {
	if key.Collation != "" {
		return deriv{name: key.Collation, kind: derivExplicit, pos: key.CollatePos}, nil
	}
	if key.Expr != nil {
		return deriveCollation(s, *key.Expr)
	}
	if key.Qualifier != "" {
		r, err := s.resolveQualified(key.Qualifier, key.Column)
		return derivAt(columnDeriv(s, r, err), key.Pos), nil
	}
	r, err := s.resolveBare(key.Column)
	return derivAt(columnDeriv(s, r, err), key.Pos), nil
}

// aggResultCollatable reports whether an aggregate / window function's result is its input's type,
// so it carries its value arguments' collation (spec/design/collation.md §1 "Aggregates and window
// functions"): read from the shared catalog — an aggregate or window-only function whose result is
// same_as_input. A non-text argument derives nothing, so sum/avg over numbers are unaffected.
func (t *reservedTier) aggResultCollatable(name string) bool {
	for _, a := range t.aggregateRows(name) {
		if a.Result == "same_as_input" {
			return true
		}
	}
	for _, w := range t.windowRows(name) {
		if w.Result == "same_as_input" {
			return true
		}
	}
	return false
}

// noteSubqueryDeriv records a scalar subquery's output-column derivation on the scope it was resolved
// against (scope.subqueryDerivs), as the subquery expression derives it (collation.md §1 "Scalar
// subqueries"; subqueryOutputDeriv). The output column's typmod rides along unchanged
// (create-table-as.md §2).
func noteSubqueryDeriv(s *scope, q *queryExpr, body deriv, tm typmod) {
	if s.subqueryDerivs == nil {
		s.subqueryDerivs = make(map[*queryExpr]subqueryOutput)
	}
	s.subqueryDerivs[q] = subqueryOutput{d: subqueryOutputDeriv(body), tm: tm}
}

// subqueryOutputDeriv is a subquery output column's derivation as seen from outside it (collation.md
// §1): implicit for a body collation, none for none, indeterminate for a conflicted or indeterminate
// body output.
func subqueryOutputDeriv(body deriv) deriv {
	switch body.kind {
	case derivImplicit, derivExplicit:
		return deriv{name: body.name, kind: derivImplicit}
	case derivIndeterminate, derivConflicted:
		return deriv{kind: derivIndeterminate}
	default:
		return deriv{}
	}
}

// membershipCollation is the comparison collation of `lhs IN / op ANY|ALL (SELECT …)`
// (spec/design/collation.md §1): the left operand's derivation combined with the body column's, which
// is implicit outside the subquery. A conflict is 42P22. nil for a non-collatable or row-valued comparison.
func membershipCollation(s *scope, lhs exprNode, lt, elem resolvedType, rowValued bool, plan *queryPlan) (*compiledCollation, error) {
	if rowValued || !lt.collatable() || !elem.collatable() {
		return nil, nil
	}
	ld, err := deriveCollation(s, lhs)
	if err != nil {
		return nil, err
	}
	d, err := combineDeriv(ld, subqueryOutputDeriv(plan.columnDerivs()[0]))
	if err != nil {
		return nil, err
	}
	return resolveDeriv(s.catalog, d)
}

// sortTargetCollation is the collation a sort / grouping target sorts under (collation.md §1 "A sort
// or grouping target must not be indeterminate"): a key expression combining two different implicit
// collations is 42P21 here, at plan time (PostgreSQL's parse-time check), while a key that only reads
// a conflicted column stays 42P22 at resolveDeriv.
func sortTargetCollation(catalog *engine, d deriv) (*compiledCollation, error) {
	if err := rejectIndeterminateTarget(d); err != nil {
		return nil, err
	}
	return resolveDeriv(catalog, d)
}

// rejectIndeterminateTarget is 42P21 for an indeterminate sort / grouping target (see
// sortTargetCollation), positioned at the input that brought the second collation
// (error-fields.md §10.2).
func rejectIndeterminateTarget(d deriv) error {
	if d.kind == derivIndeterminate {
		return newError(CollationMismatch, "collation mismatch between implicit collations").
			hinted(hintCollationImplicitMismatch).withPosition(int32(d.pos))
	}
	return nil
}

// functionResultCollatable reports whether a scalar function's result carries its arguments'
// collation (spec/design/collation.md §1 "Function results"): read from the shared function catalog
// — any kind = "function" overload whose result is text, text[], or anyarray. A non-collatable
// argument derives no collation, so an overload taking only non-text arguments (the range
// lower/upper, array_append over i32[]) contributes nothing.
func (t *reservedTier) functionResultCollatable(name string) bool {
	for _, o := range t.functionRows(name) {
		if o.Result == "text" || o.Result == "text[]" || o.Result == "anyarray" || o.Result == "anycompatiblearray" {
			return true
		}
	}
	return false
}

// castTargetCollatable reports whether a cast's target type name is collatable — text (any of its
// spellings, varchar(n) included) or an array of text.
// resolveDomainHook resolves the casts the domain design adds (spec/design/domain.md §4): a cast to
// a domain (its erased base's cast wrapped in the domain's plan), a cast to a composite type with
// domain-typed fields (wrapped in the fields' plan), and a typed literal of either (the equal cast).
// done is false for any other expression.
func resolveDomainHook(s *scope, e exprNode, ctx *scalarType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, bool, error) {
	switch e.Kind {
	case exprCast:
		if e.Cast.noDomainWrap {
			return nil, resolvedType{}, false, nil
		}
		if isDomainCastTarget(s, e.Cast.TypeName) {
			r, rt, err := resolveDomainCast(s, e, ctx, ag, params)
			return r, rt, true, err
		}
		plan, err := compositeCastDomainPlan(s, e.Cast.TypeName, params)
		if err != nil {
			return nil, resolvedType{}, true, err
		}
		if plan == nil {
			return nil, resolvedType{}, false, nil
		}
		inner := *e.Cast
		inner.noDomainWrap = true
		e2 := e
		e2.Cast = &inner
		r, rt, err := resolveNode(s, e2, ctx, ag, params)
		if err != nil {
			return nil, resolvedType{}, true, err
		}
		return &rExpr{kind: reDomainCoerce, operand: r, coerce: &coercion{domain: plan}}, rt, true, nil
	case exprTypedLiteral:
		ct := s.catalog.readSnap().compositeType(e.TypeLitName)
		hasDomainField := ct != nil && slices.ContainsFunc(ct.Fields, func(f compositeField) bool { return f.Domain != nil })
		if !isDomainCastTarget(s, e.TypeLitName) && !hasDomainField {
			return nil, resolvedType{}, false, nil
		}
		cast := exprNode{Kind: exprCast, Pos: e.Pos, Cast: &castExpr{
			Inner:    exprNode{Kind: exprLiteral, Pos: e.Pos, Literal: &literal{Kind: literalText, Str: e.TypeLitText}},
			TypeName: e.TypeLitName, CastPos: e.Pos, TypePos: e.TypeLitPos,
		}}
		r, rt, err := resolve(s, cast, ctx, ag, params)
		return r, rt, true, err
	}
	return nil, resolvedType{}, false, nil
}

// isDomainCastTarget reports whether a cast target names a domain or an array of one.
func isDomainCastTarget(s *scope, typeName string) bool {
	base := strings.TrimSuffix(typeName, "[]")
	if _, ok := builtinTypeNamed(base); ok {
		return false
	}
	return s.catalog.readSnap().domain(base) != nil
}

// resolveDomainCast is a cast to a domain (domain.md §4): the cast to its erased base, wrapped in
// the domain's check plan. A domain cast is immutable when its checks are.
func resolveDomainCast(s *scope, e exprNode, ctx *scalarType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	er, err := s.catalog.readSnap().eraseDecl(e.Cast.TypeName, e.Cast.TypeMod)
	if err != nil {
		return nil, resolvedType{}, err
	}
	s.catalog.traceType(er.Domain.Name)
	c := *e.Cast
	c.TypeName, c.TypeMod = er.TypeName, er.TypeMod
	base := e
	base.Cast = &c
	node, rt, err := resolve(s, base, ctx, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	node, err = domainCoerce(s.catalog, node, er.Domain, params)
	return node, rt, err
}

// domainCoerce wraps node, a value of du's erased base, in the domain's check plan.
func domainCoerce(db *engine, node *rExpr, du domainUse, params *paramTypes) (*rExpr, error) {
	plan, err := db.domainPlanFor(dataType{}, &du, params)
	if err != nil {
		return nil, err
	}
	return &rExpr{kind: reDomainCoerce, operand: node, coerce: &coercion{domain: plan, label: du.typeText(), labeled: true}}, nil
}

// compositeCastDomainPlan is the domain plan a cast to a composite type with domain-typed fields —
// or an array of one — runs on the converted value (domain.md §4), or nil.
func compositeCastDomainPlan(s *scope, typeName string, params *paramTypes) (*domainPlan, error) {
	base, array := strings.CutSuffix(typeName, "[]")
	if _, ok := builtinTypeNamed(base); ok {
		return nil, nil
	}
	if s.catalog.readSnap().compositeType(base) == nil {
		return nil, nil
	}
	ty := compositeT(base)
	if array {
		ty = arrayT(ty)
	}
	return s.catalog.domainPlanFor(ty, nil, params)
}

func castTargetCollatable(name string) bool {
	t, ok := scalarTypeFromName(strings.TrimSuffix(name, "[]"))
	return ok && t.IsTextLike()
}

// commonCollation is the common collation of one set-operation / VALUES output column
// (spec/design/collation.md §1 "Set operations", PostgreSQL's select_common_collation): the inputs
// combine like an operator's operands (two different explicit collations are 42P21). Two different
// implicit collations — or an indeterminate input — conflict: noneOK (UNION ALL, VALUES) settles the
// column to derivConflicted, otherwise it is 42P21 now. An explicit result becomes the column's
// IMPLICIT collation (a reference to the output column is a plain column reference).
func commonCollation(inputs []deriv, noneOK bool) (deriv, error) {
	d := deriv{}
	for _, x := range inputs {
		var err error
		d, err = combineDeriv(d, x)
		if err != nil {
			return deriv{}, err
		}
	}
	switch d.kind {
	case derivExplicit:
		return deriv{name: d.name, kind: derivImplicit, pos: d.pos}, nil
	case derivIndeterminate:
		if noneOK {
			return deriv{kind: derivConflicted}, nil
		}
		var names []string
		for _, x := range inputs {
			if x.kind == derivImplicit {
				names = append(names, x.name)
			}
		}
		msg := "collation mismatch between implicit collations"
		if len(names) >= 2 && names[0] != names[1] {
			msg = fmt.Sprintf("collation mismatch between implicit collations \"%s\" and \"%s\"", names[0], names[1])
		}
		return deriv{}, newError(CollationMismatch, msg).hinted(hintCollationImplicitMismatch).
			withPosition(int32(d.pos))
	default:
		return d, nil
	}
}

// columnDeriv is the implicit derivation of a resolved column reference: a text column carries its
// frozen collation (C → "C", a distinct implicit collation); a non-text or unresolvable reference
// is derivNone.
func columnDeriv(s *scope, r resolved, err error) deriv {
	if err != nil {
		return deriv{}
	}
	return catColumnDeriv(s.columnOf(r))
}

// catColumnDeriv is a column's derivation: implicit for a text / text[] column (its frozen collation, C if
// none), unless it is a synthetic relation's column whose body output derived no collation
// (catColumn.NoCollation) or settled to none over a conflict (catColumn.CollationConflict —
// spec/design/collation.md §1 "Derived relations").
func catColumnDeriv(col *catColumn) deriv {
	if !col.Type.IsCollatable() {
		return deriv{}
	}
	if col.NoCollation {
		return deriv{}
	}
	if col.CollationConflict {
		return deriv{kind: derivConflicted}
	}
	name := col.Collation
	if name == "" {
		name = "C"
	}
	return deriv{name: name, kind: derivImplicit}
}

// columnCollation is the concrete collation a sort over a bare column reference uses absent an
// explicit COLLATE: the column's derivation resolved (nil = byte order).
func columnCollation(s *scope, r resolved) (*compiledCollation, error) {
	return resolveDeriv(s.catalog, catColumnDeriv(s.columnOf(r)))
}

// combineDeriv combines two operands' derivations (spec/design/collation.md §1/§7, PG's rules).
// Explicit dominates; two DIFFERENT explicit collations conflict eagerly (42P21, at the second's
// COLLATE); two different implicit collations yield derivIndeterminate (deferred to 42P22 on use),
// located at b — the input that brought the second — and a conflict keeps that location as it
// combines further (error-fields.md §10.2); explicit resolves it.
func combineDeriv(a, b deriv) (deriv, error) {
	// A conflicted (no-collation) input yields to anything — PostgreSQL's InvalidOid strength.
	if a.kind == derivConflicted {
		return b, nil
	}
	if b.kind == derivConflicted {
		return a, nil
	}
	if a.kind == derivExplicit && b.kind == derivExplicit {
		if a.name != b.name {
			return deriv{}, newError(CollationMismatch,
				fmt.Sprintf("collation mismatch between explicit collations \"%s\" and \"%s\"", a.name, b.name)).noHint().
				withPosition(int32(b.pos))
		}
		return a, nil
	}
	if a.kind == derivExplicit {
		return a, nil
	}
	if b.kind == derivExplicit {
		return b, nil
	}
	if a.kind == derivIndeterminate {
		return deriv{kind: derivIndeterminate, pos: a.pos}, nil
	}
	if b.kind == derivIndeterminate {
		return deriv{kind: derivIndeterminate, pos: b.pos}, nil
	}
	if a.kind == derivImplicit && b.kind == derivImplicit {
		if a.name == b.name {
			return a, nil
		}
		return deriv{kind: derivIndeterminate, pos: b.pos}, nil
	}
	if a.kind == derivImplicit {
		return a, nil
	}
	return b, nil
}

// resolveDeriv resolves a derivation to the concrete collation a comparison / ORDER BY uses. none
// and C → nil (byte order, the fast path); a loaded name → its table (42704 if it vanished);
// derivIndeterminate / derivConflicted → 42P22 (the collation is required but ambiguous).
func resolveDeriv(catalog *engine, d deriv) (*compiledCollation, error) {
	switch d.kind {
	case derivIndeterminate, derivConflicted:
		return nil, newError(IndeterminateCollation,
			"could not determine which collation to use for string comparison").hinted(hintIndeterminateCollation)
	case derivImplicit, derivExplicit:
		return resolveCollationName(catalog, d.name)
	default:
		return nil, nil
	}
}

// collatedCmp compares two non-NULL text values under a loaded collation (spec/design/collation.md
// §6/§7): order by the UCA sort keys, whose memcmp order IS the collation order. The caller charges
// the collate cost and handles NULLs.
func collatedCmp(coll *compiledCollation, a, b string) (int, error) {
	ka, err := sortKey(coll, a)
	if err != nil {
		return 0, err
	}
	kb, err := sortKey(coll, b)
	if err != nil {
		return 0, err
	}
	return bytes.Compare(ka, kb), nil
}

// collatedArrayCmp is arrayTotalCmp over two text[] values with their text elements compared under
// coll (spec/design/collation.md §1, array.md §5). Each walked pair of present elements charges
// collate per code point of both (collation.md §11) when m is non-nil — the comparison operators and
// GREATEST/LEAST; the unmetered sort/min/max paths pass nil. A NULL element or the array shape
// decides without a charge.
func collatedArrayCmp(coll *compiledCollation, a, b *ArrayVal, m *costMeter) (int, error) {
	n := len(a.Elements)
	if len(b.Elements) < n {
		n = len(b.Elements)
	}
	for i := 0; i < n; i++ {
		x, y := a.Elements[i], b.Elements[i]
		xn, yn := x.kind == ValNull, y.kind == ValNull
		switch {
		case xn && yn:
			continue
		case xn: // NULL sorts last
			return 1, nil
		case yn:
			return -1, nil
		}
		// A bpchar element compares its stripped value (bpchar.md §4).
		xs, ys := x.stringView(), y.stringView()
		if m != nil {
			m.Charge(costs.Collate * int64(utf8.RuneCountInString(xs)+utf8.RuneCountInString(ys)))
			if err := m.Guard(); err != nil {
				return 0, err
			}
		}
		c, err := collatedCmp(coll, xs, ys)
		if err != nil {
			return 0, err
		}
		if c != 0 {
			return c, nil
		}
	}
	return arrayShapeCmp(a, b), nil
}

// collationSortKey is a collated sort's decoration for one value (spec/design/collation.md §8): a
// text value's UCA sort key, a text[] value's collated array key (encoding.md §2.14 — memcmp-ordered
// exactly like collatedArrayCmp), nil for NULL. An unmapped code point is 0A000.
func collationSortKey(coll *compiledCollation, v Value) ([]byte, error) {
	switch v.kind {
	case ValText:
		return sortKey(coll, v.str())
	case ValBpchar:
		// A bpchar sorts by its stripped value (bpchar.md §4).
		return sortKey(coll, bpcharTrim(v.str()))
	case ValArray:
		return encodeArrayKey(scalarText, v.arrayVal(), coll)
	default:
		return nil, nil
	}
}

// collatedOrValueCmp compares two non-NULL values under coll when it is set and they are text or
// text[] (collatedValueCmp, unmetered), else by the value order — the min/max fold and the
// hypothetical-set key comparison.
func collatedOrValueCmp(coll *compiledCollation, a, b Value) (int, error) {
	if coll != nil && ((a.isStringKind() && b.isStringKind()) || (a.kind == ValArray && b.kind == ValArray)) {
		return collatedValueCmp(coll, a, b, nil)
	}
	return valueCmp(a, b), nil
}

// collatedValueCmp compares two non-NULL values of one collatable type under coll: text by its sort
// key, text[] element-wise (collatedArrayCmp, metered when m is non-nil). The caller handles NULL and
// charges a text pair's collate itself.
func collatedValueCmp(coll *compiledCollation, a, b Value, m *costMeter) (int, error) {
	if a.kind == ValArray {
		return collatedArrayCmp(coll, a.arrayVal(), b.arrayVal(), m)
	}
	// A bpchar operand compares its stripped value (bpchar.md §4).
	return collatedCmp(coll, a.stringView(), b.stringView())
}

// resolveBuiltinBinary is the built-in resolution of a binary operator (resolveBinary adds the host
// operators).
func resolveBuiltinBinary(s *scope, b *binaryExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	switch b.Op {
	case opTilde:
		return resolveRegex(s, &regexExpr{Lhs: b.Lhs, Rhs: b.Rhs}, ag, params)
	case opAdd, opSub, opMul, opDiv, opMod:
		// Two untyped operands (a string literal or NULL each) match several arithmetic operators and
		// none is best: PostgreSQL's 42725 (error-fields.md §11.7).
		if isUnknownLiteral(b.Lhs) && isUnknownLiteral(b.Rhs) {
			return nil, resolvedType{}, ambiguousOperator(binaryOpSymbol(b.Op), true)
		}
		// jsonb `-` is the delete operator (json-sql-functions.md §1, J6), NOT arithmetic — its right
		// operand is a key/index/keys, never an arithmetic value. Peek the LHS type; a jsonb LHS with
		// `-` routes to the delete resolver. (Only `-` has a jsonb meaning; `+ * / %` over a jsonb
		// operand fall through and 42804 in the numeric path.)
		//
		// A non-adaptable LHS resolves with no hint either way, so the peek's resolution is the
		// operand pair's: resolving it a second time would double the work at every level of an
		// `a - b - c …` chain (cost.md §7). An adaptable LHS (a literal / $N) is a leaf.
		var peekL *rExpr
		var peekT resolvedType
		if b.Op == opSub {
			rl, lt, err := resolve(s, b.Lhs, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			if lt.isJsonb() {
				r, t, err := resolveJSONbDelete(s, false, b.Rhs, rl, ag, params)
				// Chosen by the operand type alone, at no coercion cost: the cost a nested operator
				// left while the right operand resolved is not this operator's (resolveBinary).
				params.operatorCost = 0
				return r, t, err
			}
			if !isAdaptableOperand(b.Lhs) {
				peekL, peekT = rl, lt
			}
		}
		// `timestamp[tz] + 'lit'` and `'lit' + timestamp[tz]` (types.md §6): the only `+` over a
		// timestamp takes an interval, so the string literal adapts to INTERVAL, as PostgreSQL
		// resolves the unknown literal (`-` keeps the sibling's type: `ts - '2023-01-01'` is a
		// timestamp difference). The non-literal side resolves first, once: a non-timestamp LHS is
		// reused as the pair's peeked LHS; a non-timestamp RHS is paired with the literal here.
		var preRl, preRr *rExpr
		var preLt, preRt resolvedType
		if b.Op == opAdd && isStringLiteral(b.Lhs) != isStringLiteral(b.Rhs) {
			litIsLhs := isStringLiteral(b.Lhs)
			lit, other := b.Lhs, b.Rhs
			if !litIsLhs {
				lit, other = b.Rhs, b.Lhs
			}
			if !isAdaptableOperand(other) {
				ro, ot, err := resolve(s, other, nil, ag, params)
				if err != nil {
					return nil, resolvedType{}, err
				}
				switch {
				case ot.isTimestamp() || ot.isTimestamptz() || ot.isTime():
					rlit, litT, err := resolveUnder(s, lit, intervalRT, ag, params)
					if err != nil {
						return nil, resolvedType{}, err
					}
					if litIsLhs {
						preRl, preLt, preRr, preRt = rlit, litT, ro, ot
					} else {
						preRl, preLt, preRr, preRt = ro, ot, rlit, litT
					}
				case !litIsLhs:
					peekL, peekT = ro, ot
				case ot.kind == rtHost && ot.host.inline && ot.host.selectLiteral:
					// A string-native built-in with no scalar member (interval) reads the literal by
					// its input, as its scalar's context did (builtin-registration.md §3.6 item 5).
					rlit, litT, err := resolveUnder(s, lit, ot, ag, params)
					if err != nil {
						return nil, resolvedType{}, err
					}
					preRl, preLt, preRr, preRt = rlit, litT, ro, ot
				default:
					rlit, litT, err := resolve(s, lit, ctxOf(ot), ag, params)
					if err != nil {
						return nil, resolvedType{}, err
					}
					preRl, preLt, preRr, preRt = rlit, litT, ro, ot
				}
			}
		}
		// Arithmetic is overloaded across integer and decimal. Resolve the operand pair (a numeric
		// literal keeps PostgreSQL's type, resolveOperatorOperands), then pick the family: both
		// integer → the integer pair's registration; at least one decimal → decimal arithmetic (the
		// integer operand widens at eval); a text/boolean operand has no operator, 42883.
		var rl, rr *rExpr
		var lt, rt resolvedType
		var err error
		if preRl != nil {
			rl, lt, rr, rt = preRl, preLt, preRr, preRt
		} else if peekL != nil {
			rl, lt, rr, rt, err = resolveOperatorOperandsWithLhs(s, peekL, peekT, b.Rhs, ag, params)
		} else {
			rl, lt, rr, rt, err = resolveOperatorOperands(s, b.Lhs, b.Rhs, ag, params)
		}
		if err != nil {
			return nil, resolvedType{}, err
		}
		// The operator matcher chooses among the symbol's operators (builtin-registration.md §7 step
		// 6c item 3): the integer, decimal and float pairs, the temporal pairs, interval scaling and the
		// range set operations (`+` union, `-` difference, `*` intersection).
		return resolveArithmeticOperator(s, b.Op, rl, lt, rr, rt, [2]resolvedType{lt, rt}, params)
	case opEq, opNe, opLt, opGt, opLe, opGe:
		// Comparison is overloaded across families: integer×integer or text×text. Resolve
		// the operands (a literal adapts to its sibling; text literals stay text), then
		// require they be comparable — a mixed integer/text pair is 42804. The runtime
		// comparison (Eq3/Lt3/Gt3) dispatches on the value kinds.
		//
		// `ROW(a, b) op (SELECT x, y …)` — a row constructor compared with a subquery is a
		// ROW-VALUED subquery (grammar.md §26): the body must have exactly as many columns as the
		// row, and its single row compares as an anonymous composite. Only this direction — a
		// subquery on the left stays a scalar subquery (42601 for >1 column), like PostgreSQL.
		var rl, rr *rExpr
		var lt, rt resolvedType
		var err error
		if b.Lhs.Kind == exprRow && b.Rhs.Kind == exprScalarSubquery {
			rl, lt, err = resolve(s, b.Lhs, nil, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			plan, ty, perr := planRowSubquery(s, *b.Rhs.Subquery, len(b.Lhs.RowItems), ag, params)
			if perr != nil {
				return nil, resolvedType{}, perr
			}
			rr = &rExpr{kind: reSubquery, subPlan: &plan, subKind: sqScalar, rowValued: true, attemptSafe: params.lastSubqueryAttemptSafe}
			rt = ty
			rl, lt, rr, rt = floatOperands(rl, lt, rr, rt)
		} else {
			rl, lt, rr, rt, err = resolveComparisonOperands(s, b.Lhs, b.Rhs, ag, params)
			if err != nil {
				return nil, resolvedType{}, err
			}
			rl, lt, rr, rt = reconcileHostComparison(s, rl, lt, rr, rt, params)
			rl, lt, rr, rt = floatOperands(rl, lt, rr, rt)
		}
		if err := classifyComparable(lt, rt); err != nil {
			return nil, resolvedType{}, comparisonOperatorError(err, binaryOpSymbol(b.Op), lt, rt)
		}
		rl, lt, rr, rt = narrowExactFloatConstant(rl, lt, rr, rt)
		rl, rr = promoteBpcharText(rl, lt, rr, rt)
		// Derive the comparison's collation (spec/design/collation.md §1/§7). Only a text×text or
		// text[]×text[] comparison is collatable; a COLLATE on a non-collatable operand was already
		// rejected 42804 at the Collate node. Each operand's derivation (explicit COLLATE / implicit column collation / none)
		// is combined per PG's rules: two different EXPLICIT collations conflict (42P21); two different
		// IMPLICIT collations are indeterminate (42P22 when consumed here). Derived for ALL comparison
		// ops incl =/<> (PG raises the conflict regardless), even though =/<> ignore the collation at
		// eval (byte equality, §7).
		var coll *compiledCollation
		if lt.collatable() && rt.collatable() {
			ld, err := deriveCollation(s, b.Lhs)
			if err != nil {
				return nil, resolvedType{}, err
			}
			rd, err := deriveCollation(s, b.Rhs)
			if err != nil {
				return nil, resolvedType{}, err
			}
			d, err := combineDeriv(ld, rd)
			if err != nil {
				return nil, resolvedType{}, err
			}
			if coll, err = resolveDeriv(s.catalog, d); err != nil {
				return nil, resolvedType{}, err
			}
		}
		// A comparison row's kernel (builtin-registration.md §7 step 6c item 1 (b)); a type no catalog
		// comparison row names compares by its own order (D8).
		node := comparisonOperatorNode(s, b.Op, rl, lt, rr, rt, params)
		node.collation = coll
		return node, resolvedType{kind: rtBool}, nil
	case opConcat:
		return resolveConcat(s, b.Lhs, b.Rhs, ag, params)
	case opBitAnd, opBitOr, opBitXor:
		// The integer bitwise operators (functions.md §2.1), their operands typed as an arithmetic
		// pair's. An error names the operand types as written.
		if isUnknownLiteral(b.Lhs) && isUnknownLiteral(b.Rhs) {
			return nil, resolvedType{}, ambiguousOperator(binaryOpSymbol(b.Op), true)
		}
		rl, lt, rr, rt, err := resolveBitwiseOperands(s, b.Lhs, b.Rhs, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		named := [2]resolvedType{bitwiseOperandType(b.Lhs, lt, rt), bitwiseOperandType(b.Rhs, rt, lt)}
		return resolveArithmeticOperator(s, b.Op, rl, lt, rr, rt, named, params)
	// The containment/overlap operators (@>/<@/&&, shared by arrays and ranges) and the five
	// range positional/adjacency operators (<</>>/&</&>/-|-) all dispatch here: the operand type
	// chooses the array axis (array-functions.md §10) or the range axis (range-functions.md §3),
	// and << / >> with no range operand are the integer shifts (functions.md §2.1).
	case opContains, opContainedBy, opOverlaps,
		opStrictlyLeft, opStrictlyRight, opNotExtendRight, opNotExtendLeft, opAdjacent:
		return resolveSetOp(s, b.Op, b.Lhs, b.Rhs, ag, params)
	// The jsonb accessor operators (spec/design/json-sql-functions.md §1, J4).
	case opJsonGet, opJsonGetText, opJsonGetPath, opJsonGetPathText:
		return resolveJSONAccess(s, b.Op, b.Lhs, b.Rhs, ag, params)
	// The jsonb key-existence operators (spec/design/json-sql-functions.md §1, J5).
	case opJsonHasKey:
		return resolveJSONHasKey(s, hkOne, b.Lhs, b.Rhs, ag, params)
	case opJsonHasAnyKey:
		return resolveJSONHasKey(s, hkAny, b.Lhs, b.Rhs, ag, params)
	case opJsonHasAllKeys:
		return resolveJSONHasKey(s, hkAll, b.Lhs, b.Rhs, ag, params)
	// `jsonb @? jsonpath` = jsonb_path_exists, `jsonb @@ jsonpath` = jsonb_path_match
	// (jsonpath.md §6). Both reuse the jsonpath kernels.
	case opJsonPathExists, opJsonPathMatch:
		sym, fnKind := "@?", jpfExistsSilent
		if b.Op == opJsonPathMatch {
			sym, fnKind = "@@", jpfMatchSilent
		}
		ctx, ct, err := resolveUnder(s, b.Lhs, jsonbRT, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if !ct.isJsonb() && ct.kind != rtNull {
			return nil, resolvedType{}, newError(UndefinedFunction,
				fmt.Sprintf("operator does not exist: %s %s jsonpath", rtName(ct), sym))
		}
		path, pt, err := resolveUnder(s, b.Rhs, jsonpathRT, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if !pt.isJsonPath() && pt.kind != rtNull {
			return nil, resolvedType{}, newError(UndefinedFunction,
				fmt.Sprintf("operator does not exist: jsonb %s (a non-jsonpath)", sym))
		}
		return &rExpr{kind: reJsonPathFn, jpFnKind: fnKind, sargs: []*rExpr{ctx, path}},
			resolvedType{kind: rtBool}, nil
	// The jsonb delete-at-path operator `#-` (spec/design/json-sql-functions.md §1, J6). `||` and
	// `-` (delete) are dispatched by operand type in resolveConcat / the arithmetic arm.
	case opJsonDeletePath:
		rbase, baseTy, err := resolveUnder(s, b.Lhs, jsonbRT, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if !baseTy.isJsonb() && baseTy.kind != rtNull {
			return nil, resolvedType{}, newError(UndefinedFunction,
				fmt.Sprintf("operator does not exist: %s #- text[]", rtName(baseTy)))
		}
		return resolveJSONbDelete(s, true, b.Rhs, rbase, ag, params)
	default: // OpAnd, OpOr
		rl, lt, err := resolve(s, b.Lhs, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		rr, rt, err := resolve(s, b.Rhs, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		// A non-boolean operand is located at that operand (PostgreSQL's coerce_to_boolean).
		if err := requireBool(lt, "AND/OR requires boolean operands"); err != nil {
			return nil, resolvedType{}, positionError(err, exprLocation(b.Lhs))
		}
		if err := requireBool(rt, "AND/OR requires boolean operands"); err != nil {
			return nil, resolvedType{}, positionError(err, exprLocation(b.Rhs))
		}
		name := "and"
		if b.Op == opOr {
			name = "or"
		}
		return mustBindOperator(reservedOf(s).soleKernel(name), rl, rr, scalarNone, 0), resolvedType{kind: rtBool}, nil
	}
}

// resolveOperandPair resolves the two operands of a binary operator, giving a bare
// *integer* literal the other operand's integer type as context (so `small + 1` types `1`
// as i16, and `small + 100000` traps 22003 at resolve). A text literal needs no context
// (it is always text); when the sibling is text, an integer literal gets no integer
// context (ctxOf returns nil) and defaults to i64 — the caller's family check then
// reports the mismatch. This does NOT enforce a family — resolveIntPair (arithmetic) and
// classifyComparable (comparison) layer that on top.
// resolveTextOperandPair resolves the operand pair of a text-only operator (LIKE/ILIKE, the regex
// matches): as resolveOperandPair, except a bind parameter operand adopts text, the only operand
// type the operator declares, whatever its sibling ('x%' LIKE $1, $1 LIKE $2 — api.md §5).
func resolveTextOperandPair(s *scope, lhs, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, *rExpr, resolvedType, error) {
	lhsParam, rhsParam := lhs.Kind == exprParam, rhs.Kind == exprParam
	if !lhsParam && !rhsParam {
		rl, lt, rr, rt, err := resolveOperandPair(s, lhs, rhs, ag, params)
		if err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		// A string literal beside a bpchar operand stays text: the pattern of a bpchar LIKE / regex
		// is text, PostgreSQL's bpcharlike(bpchar, text) (bpchar.md §7).
		asText := func(e exprNode, node *rExpr, t resolvedType) (*rExpr, resolvedType) {
			if e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalText && t.kind == rtBpchar {
				return &rExpr{kind: reConstText, cText: e.Literal.Str}, resolvedType{kind: rtText}
			}
			return node, t
		}
		rl, lt = asText(lhs, rl, lt)
		rr, rt = asText(rhs, rr, rt)
		return rl, lt, rr, rt, nil
	}
	text := scalarText
	hint := func(isParam bool) *scalarType {
		if isParam {
			return &text
		}
		return nil
	}
	rl, lt, err := resolve(s, lhs, hint(lhsParam), ag, params)
	if err != nil {
		return nil, resolvedType{}, nil, resolvedType{}, err
	}
	rr, rt, err := resolve(s, rhs, hint(rhsParam), ag, params)
	if err != nil {
		return nil, resolvedType{}, nil, resolvedType{}, err
	}
	return rl, lt, rr, rt, nil
}

func resolveOperandPair(s *scope, lhs, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, *rExpr, resolvedType, error) {
	lhsLit := isAdaptableOperand(lhs)
	rhsLit := isAdaptableOperand(rhs)
	var rl, rr *rExpr
	var lt, rt resolvedType
	var err error
	switch {
	case lhsLit && rhsLit:
		// Each numeric literal keeps its own type (types.md §6), a parameter its literal sibling's.
		if rl, lt, err = resolve(s, lhs, literalPairHint(lhs, rhs), ag, params); err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		rr, rt, err = resolve(s, rhs, literalPairHint(rhs, lhs), ag, params)
	case lhsLit:
		if rr, rt, err = resolve(s, rhs, nil, ag, params); err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		// A bare parameter facing a container takes the container's type (api.md §5).
		var adopted bool
		if rl, lt, adopted, err = adoptContainerParam(s, lhs, rt, params); !adopted && err == nil {
			rl, lt, err = resolve(s, lhs, ctxOf(rt), ag, params)
		}
	default:
		if rl, lt, err = resolve(s, lhs, nil, ag, params); err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		return resolveOperandPairWithLhs(s, rl, lt, rhs, ag, params)
	}
	if err != nil {
		return nil, resolvedType{}, nil, resolvedType{}, err
	}
	return rl, lt, rr, rt, nil
}

// resolveOperandPairWithLhs is resolveOperandPair for a non-adaptable LHS already resolved (with no
// hint) to (rl, lt).
func resolveOperandPairWithLhs(s *scope, rl *rExpr, lt resolvedType, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, *rExpr, resolvedType, error) {
	var rr *rExpr
	var rt resolvedType
	var err error
	if isAdaptableOperand(rhs) {
		var adopted bool
		if rr, rt, adopted, err = adoptContainerParam(s, rhs, lt, params); !adopted && err == nil {
			rr, rt, err = resolve(s, rhs, ctxOf(lt), ag, params)
		}
	} else {
		rr, rt, err = resolve(s, rhs, nil, ag, params)
	}
	if err != nil {
		return nil, resolvedType{}, nil, resolvedType{}, err
	}
	return rl, lt, rr, rt, nil
}

// resolveOperatorOperands resolves the operand pair of an arithmetic or comparison operator (`+ - *
// / %`, `= <> < <= > >=`, IS [NOT] DISTINCT FROM and the forms built on `=`) as PostgreSQL types
// it (builtin-registration.md §8 item 14): a numeric literal keeps its own type rather than its
// sibling's width — an integer literal is i32, or i64 when it does not fit (PostgreSQL's int4 and
// int8), a decimal literal decimal — and the operator's per-pair registration runs at the pair as
// written (`i16col + 1` is int2 + int4, an i32). A numeric literal beside a float enters the float
// island as f64, the cheaper of its two literal rows (compare.toml), so `f32col = 1.1` is f32 = f64
// as PostgreSQL's float48eq is. An unknown operand (a bind parameter, a string literal) assumes the
// other operand's type, a parameter beside a numeric literal that literal's type.
func resolveOperatorOperands(s *scope, lhs, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, *rExpr, resolvedType, error) {
	lhsLit := isAdaptableOperand(lhs)
	if !lhsLit {
		rl, lt, err := resolve(s, lhs, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		return resolveOperatorOperandsWithLhs(s, rl, lt, rhs, ag, params)
	}
	if !isAdaptableOperand(rhs) {
		rr, rt, err := resolve(s, rhs, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		rl, lt, err := resolveOperatorOperand(s, lhs, rt, ag, params)
		if err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		return rl, lt, rr, rt, nil
	}
	// Two adaptable operands: each numeric literal takes its own type, and a parameter the other
	// operand's literal type; a parameter beside a parameter or a string literal keeps the i64
	// default.
	rl, lt, err := resolve(s, lhs, literalPairHint(lhs, rhs), ag, params)
	if err != nil {
		return nil, resolvedType{}, nil, resolvedType{}, err
	}
	rr, rt, err := resolve(s, rhs, literalPairHint(rhs, lhs), ag, params)
	if err != nil {
		return nil, resolvedType{}, nil, resolvedType{}, err
	}
	return rl, lt, rr, rt, nil
}

// resolveOperatorOperandsWithLhs is resolveOperatorOperands for a non-adaptable LHS already resolved
// (with no hint) to (rl, lt).
func resolveOperatorOperandsWithLhs(s *scope, rl *rExpr, lt resolvedType, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, *rExpr, resolvedType, error) {
	var rr *rExpr
	var rt resolvedType
	var err error
	if isAdaptableOperand(rhs) {
		rr, rt, err = resolveOperatorOperand(s, rhs, lt, ag, params)
	} else {
		rr, rt, err = resolve(s, rhs, nil, ag, params)
	}
	if err != nil {
		return nil, resolvedType{}, nil, resolvedType{}, err
	}
	return rl, lt, rr, rt, nil
}

// resolveOperatorOperand resolves an adaptable operand e of an arithmetic or comparison operator
// whose other operand has type other (resolveOperatorOperands): a bare parameter facing a container
// takes the container's type (api.md §5); otherwise e resolves with operatorOperandHint's type.
func resolveOperatorOperand(s *scope, e exprNode, other resolvedType, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	node, ty, adopted, err := adoptContainerParam(s, e, other, params)
	if err != nil || adopted {
		return node, ty, err
	}
	return resolve(s, e, operatorOperandHint(e, other), ag, params)
}

// operatorOperandHint is the type an adaptable operand e of an arithmetic or comparison operator takes
// beside an operand of type other (resolveOperatorOperands): an integer literal beside an integer or
// a NULL is i32 or i64 by its value, a numeric literal beside a float f64; anything else assumes the
// other operand's type (ctxOf).
func operatorOperandHint(e exprNode, other resolvedType) *scalarType {
	if e.Kind == exprLiteral && e.Literal != nil {
		switch {
		case (e.Literal.Kind == literalInt || e.Literal.Kind == literalDecimal) && isFloatKind(other.kind):
			f := scalarFloat64
			return &f
		case e.Literal.Kind == literalInt && (other.kind == rtInt || other.kind == rtNull):
			t := integerLiteralType(e.Literal.Int)
			return &t
		}
	}
	return ctxOf(other)
}

// literalPairHint is the type adaptable operand e takes beside the adaptable operand other
// (resolveOperatorOperands): an integer literal its own type; a parameter an integer or decimal
// literal sibling's type; anything else the i64 default (a decimal or string literal ignores it).
func literalPairHint(e, other exprNode) *scalarType {
	var t scalarType
	switch {
	case e.Kind == exprLiteral && e.Literal.Kind == literalInt:
		t = integerLiteralType(e.Literal.Int)
	case e.Kind == exprParam && other.Kind == exprLiteral && other.Literal.Kind == literalInt:
		t = integerLiteralType(other.Literal.Int)
	case e.Kind == exprParam && other.Kind == exprLiteral && other.Literal.Kind == literalDecimal:
		t = scalarDecimal
	default:
		t = scalarInt64
	}
	return &t
}

// resolveBitwiseOperands is resolveOperatorOperands for `&` `|` `#` (functions.md §2.1): their operators
// take only integers, which a string literal is never read as, so one stays text beside any operand.
func resolveBitwiseOperands(s *scope, lhs, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, *rExpr, resolvedType, error) {
	switch {
	case isStringLiteral(lhs):
		rl, lt, err := resolve(s, lhs, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		return resolveOperatorOperandsWithLhs(s, rl, lt, rhs, ag, params)
	case isStringLiteral(rhs) && !isAdaptableOperand(lhs):
		rl, lt, err := resolve(s, lhs, nil, ag, params)
		if err != nil {
			return nil, resolvedType{}, nil, resolvedType{}, err
		}
		rr, rt, err := resolve(s, rhs, nil, ag, params)
		return rl, lt, rr, rt, err
	}
	return resolveOperatorOperands(s, lhs, rhs, ag, params)
}

// bitwiseOperandType is the type a bitwise operator's error names operand e by, resolved to ty beside
// an operand of type other: a numeric literal's own type, not the float type it takes beside a float,
// and unknown for a parameter no integer operand typed.
func bitwiseOperandType(e exprNode, ty, other resolvedType) resolvedType {
	if e.Kind == exprParam && other.kind != rtInt && other.kind != rtNull {
		return resolvedType{kind: rtNull}
	}
	return numericLiteralType(e, ty)
}

// numericLiteralType is the type of an integer or decimal literal e before any adaptation to its
// sibling; ty, e's resolved type, for any other expression.
func numericLiteralType(e exprNode, ty resolvedType) resolvedType {
	if e.Kind == exprLiteral && e.Literal != nil {
		switch e.Literal.Kind {
		case literalInt:
			return resolvedTypeOf(integerLiteralType(e.Literal.Int))
		case literalDecimal:
			return resolvedType{kind: rtDecimal}
		}
	}
	return ty
}

// integerLiteralType is the type PostgreSQL gives an integer literal of value v: int4 when it fits,
// else int8 (a magnitude beyond i64 never lexes, grammar.md §4).
func integerLiteralType(v int64) scalarType {
	if scalarInt32.InRange(v) {
		return scalarInt32
	}
	return scalarInt64
}

// resolveIntOrDecimalPair resolves a two-numeric scalar function (gcd/lcm) by reusing the arithmetic
// operand-pair resolution (literal adaptation), then settling the result type. Both operands must be
// integer or decimal (a float/other operand → 42883); the result is the promoted integer type when
// both are integer, else decimal (an integer operand promotes, as PG does).
func resolveIntOrDecimalPair(s *scope, name string, lhs, rhs exprNode, ag *aggCtx, params *paramTypes) (*rExpr, *rExpr, scalarType, error) {
	rl, lt, rr, rt, err := resolveOperandPair(s, lhs, rhs, ag, params)
	if err != nil {
		return nil, nil, 0, err
	}
	if !decimalArgument(lt) || !decimalArgument(rt) {
		return nil, nil, 0, noFuncOverload(name)
	}
	if lt.kind == rtDecimal || rt.kind == rtDecimal {
		return rl, rr, scalarResultType("decimal", nil), nil
	}
	return rl, rr, promote(lt, rt), nil
}

// valueToDecimal returns a non-NULL integer/decimal value as a Decimal (the integer→decimal
// promotion gcd/lcm/div use).
func valueToDecimal(v Value) Decimal {
	if v.kind == ValInt {
		return decimalFromInt64(v.num)
	}
	return *v.decimal()
}

// gcdI64 is the gcd of two int64 by the Euclidean algorithm, NON-NEGATIVE. ok is false iff the
// magnitude is math.MinInt64 (its abs overflows int64) — the caller maps that to 22003, like PG.
// The b == -1 guard avoids the math.MinInt64 % -1 overflow (the remainder is always 0).
func gcdI64(a, b int64) (int64, bool) {
	for b != 0 {
		t := int64(0)
		if b != -1 {
			t = a % b
		}
		a, b = b, t
	}
	if a == math.MinInt64 {
		return 0, false
	}
	if a < 0 {
		a = -a
	}
	return a, true
}

// gcdDecimal is the gcd of two decimals by the Euclidean algorithm over Rem, NON-NEGATIVE at scale
// max(sₐ, s_b) (PG numeric gcd). The values share a fixed scale through the chain, so it reduces to
// an integer gcd and terminates; the final pad to the target scale is exact.
func gcdDecimal(a, b Decimal) (Decimal, error) {
	target := a.scale
	if b.scale > target {
		target = b.scale
	}
	x, y := a, b
	for !y.IsZero() {
		r, err := x.rem(y)
		if err != nil {
			return Decimal{}, err
		}
		x, y = y, r
	}
	return x.abs().roundToScale(target), nil
}

// lcmI64 is the lcm of two int64, NON-NEGATIVE: |a/gcd·b| with checked arithmetic. ok is false on
// int64 overflow (the product, or the final abs) — the caller maps that (or an out-of-result-type
// magnitude) to 22003, like PG. lcm(_, 0) = 0.
func lcmI64(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	g, ok := gcdI64(a, b)
	if !ok {
		return 0, false
	}
	q := a / g
	prod := q * b
	if b != 0 && prod/b != q { // overflow check on the multiply
		return 0, false
	}
	if prod == math.MinInt64 {
		return 0, false
	}
	if prod < 0 {
		prod = -prod
	}
	return prod, true
}

// lcmDecimal is the lcm of two decimals, NON-NEGATIVE at scale max(sₐ, s_b): |a/gcd·b| (the a/gcd
// division is exact). lcm(_, 0) = 0. A magnitude over the decimal value cap traps 22003 via the mul.
func lcmDecimal(a, b Decimal) (Decimal, error) {
	target := a.scale
	if b.scale > target {
		target = b.scale
	}
	if a.IsZero() || b.IsZero() {
		return Decimal{scale: target}, nil // zero at the target scale (empty Limbs)
	}
	g, err := gcdDecimal(a, b)
	if err != nil {
		return Decimal{}, err
	}
	q, err := a.div(g)
	if err != nil {
		return Decimal{}, err
	}
	prod, err := q.mul(b)
	if err != nil {
		return Decimal{}, err
	}
	return prod.abs().roundToScale(target), nil
}

// satAdd1 is n+1 saturating at MaxInt64 (so an out-of-int4 count+1 stays out of range for the
// width_bucket range-check rather than wrapping to a negative).
func satAdd1(n int64) int64 {
	if n == math.MaxInt64 {
		return math.MaxInt64
	}
	return n + 1
}

// widenFloatToF64 wraps an f32-typed node in an f32 → f64 cast (an ordinary cast, whose cost stays
// observable) — how CASE / COALESCE / GREATEST / LEAST widen a mixed-width float set to its unified
// f64. Any other node is returned unchanged.
func widenFloatToF64(node *rExpr, t resolvedType) *rExpr {
	if t.kind == rtFloat32 {
		return &rExpr{kind: reCast, operand: node, result: scalarFloat64}
	}
	return node
}

// castToFloat wraps an integer- or decimal-typed node in its implicit cast to the float type to
// (casts.toml; builtin-registration.md §8 item 19): the nearest binary64 / binary32, 22003 where a
// decimal overflows or underflows it, as PostgreSQL's int → float and numeric → float casts. An
// ordinary cast node, charged like one; a constant operand folds. An f32 node widens to f64 as
// widenFloatToF64; any other node (an f64, a NULL) is returned unchanged.
func castToFloat(node *rExpr, t resolvedType, to scalarType) *rExpr {
	switch {
	case isIntOrDecimalKind(t.kind):
		return &rExpr{kind: reCast, operand: node, result: to}
	case to == scalarFloat64:
		return widenFloatToF64(node, t)
	}
	return node
}

// floatCommonType is the float scalar of a common type t that is a float, ok=false otherwise.
func floatCommonType(t resolvedType) (scalarType, bool) {
	switch t.kind {
	case rtFloat32:
		return scalarFloat32, true
	case rtFloat64:
		return scalarFloat64, true
	}
	return 0, false
}

// isIntOrDecimalKind reports an integer- or decimal-typed value: what an implicit cast brings to a
// float (casts.toml).
func isIntOrDecimalKind(k rtKind) bool { return k == rtInt || k == rtDecimal }

// floatOperands is PostgreSQL's operator choice for an integer or decimal operand beside a float
// (builtin-registration.md §8 item 19): the float8 operator, the integer or decimal operand cast to
// f64 — beside an f32 too, PostgreSQL's float84eq / float84pl, the cast reaching its preferred float8
// — and the float operand as it is. Two composites whose fields pair an integer or decimal with a
// float convert those fields (rowFloatConvs). Any other pair is returned unchanged.
func floatOperands(rl *rExpr, lt resolvedType, rr *rExpr, rt resolvedType) (*rExpr, resolvedType, *rExpr, resolvedType) {
	f64 := resolvedType{kind: rtFloat64}
	switch {
	case isFloatKind(lt.kind) && isIntOrDecimalKind(rt.kind):
		return rl, lt, castToFloat(rr, rt, scalarFloat64), f64
	case isIntOrDecimalKind(lt.kind) && isFloatKind(rt.kind):
		return castToFloat(rl, lt, scalarFloat64), f64, rr, rt
	case lt.kind == rtComposite && rt.kind == rtComposite:
		lc, rc, lt2, rt2 := rowFloatConvs(lt, rt)
		return withFloatConv(rl, lc), lt2, withFloatConv(rr, rc), rt2
	}
	return rl, lt, rr, rt
}

// floatConv is the implicit cast to f64 (float.md §6) applied to the integer or decimal parts of a
// value compared with floats: the value itself (toF64), or the fields of a composite (fields[i] nil
// leaves field i as it is), recursing through a nested composite.
type floatConv struct {
	toF64  bool
	fields []*floatConv
}

// apply converts v: 22003 where a decimal overflows or underflows f64, exactly as the cast node
// (castToFloat). A NULL value or field stays NULL.
func (c *floatConv) apply(v Value) (Value, error) {
	if c == nil || v.kind == ValNull {
		return v, nil
	}
	if c.toF64 {
		return evalCast(v, scalarFloat64, nil, nil)
	}
	if v.kind != ValComposite {
		return v, nil
	}
	src := *v.composite()
	out := make([]Value, len(src))
	for i, f := range src {
		if i < len(c.fields) && c.fields[i] != nil {
			w, err := c.fields[i].apply(f)
			if err != nil {
				return Value{}, err
			}
			out[i] = w
			continue
		}
		out[i] = f
	}
	return CompositeValue(out), nil
}

// rowFloatConvs pairs the fields of two composite types for a comparison (composite.md §5): a field
// pair of an integer or decimal and a float converts the integer or decimal side to f64, as
// PostgreSQL's row comparison casts it for the float8 operator; nested composites recurse. It returns
// each side's conversion (nil for none) and its type after it (an anonymous row with those fields
// f64). Any other pair is returned unchanged.
func rowFloatConvs(lt, rt resolvedType) (*floatConv, *floatConv, resolvedType, resolvedType) {
	if lt.kind != rtComposite || rt.kind != rtComposite || len(lt.comp.fields) != len(rt.comp.fields) {
		return nil, nil, lt, rt
	}
	n := len(lt.comp.fields)
	lfields, rfields := make([]*floatConv, n), make([]*floatConv, n)
	ltys := slices.Clone(lt.comp.fields)
	rtys := slices.Clone(rt.comp.fields)
	lAny, rAny := false, false
	f64 := resolvedType{kind: rtFloat64}
	for i := range n {
		a, b := ltys[i].ty, rtys[i].ty
		switch {
		case isIntOrDecimalKind(a.kind) && isFloatKind(b.kind):
			lfields[i], ltys[i].ty, lAny = &floatConv{toF64: true}, f64, true
		case isFloatKind(a.kind) && isIntOrDecimalKind(b.kind):
			rfields[i], rtys[i].ty, rAny = &floatConv{toF64: true}, f64, true
		case a.kind == rtComposite && b.kind == rtComposite:
			lc, rc, a2, b2 := rowFloatConvs(a, b)
			if lc != nil {
				lfields[i], ltys[i].ty, lAny = lc, a2, true
			}
			if rc != nil {
				rfields[i], rtys[i].ty, rAny = rc, b2, true
			}
		}
	}
	var lc, rc *floatConv
	if lAny {
		lc, lt = &floatConv{fields: lfields}, resolvedType{kind: rtComposite, comp: &compositeRType{fields: ltys}}
	}
	if rAny {
		rc, rt = &floatConv{fields: rfields}, resolvedType{kind: rtComposite, comp: &compositeRType{fields: rtys}}
	}
	return lc, rc, lt, rt
}

// withFloatConv wraps node in its composite field conversion (reRowFloat), node itself when conv is
// nil.
func withFloatConv(node *rExpr, conv *floatConv) *rExpr {
	if conv == nil {
		return node
	}
	return &rExpr{kind: reRowFloat, operand: node, floatConv: conv}
}

// narrowExactFloatConstant rewrites a comparison of an f32 operand with an f64 constant that is
// exactly an f32 value (`f32col = 2.5`, PostgreSQL's float48eq) to the f32 comparison with that
// constant: the same comparison, since widening f32 to f64 is exact and order-preserving, so a float
// key keeps its bounds (builtin-registration.md §8 item 14). Any other pair is returned unchanged.
func narrowExactFloatConstant(rl *rExpr, lt resolvedType, rr *rExpr, rt resolvedType) (*rExpr, resolvedType, *rExpr, resolvedType) {
	narrow := func(c *rExpr) (*rExpr, bool) {
		if c.kind != reConstFloat64 {
			return c, false
		}
		f := float32(c.cFloat)
		if float64(f) != c.cFloat {
			return c, false
		}
		return &rExpr{kind: reConstFloat32, cFloat: float64(f)}, true
	}
	f32 := resolvedType{kind: rtFloat32}
	switch {
	case lt.kind == rtFloat32 && rt.kind == rtFloat64:
		if n, ok := narrow(rr); ok {
			return rl, lt, n, f32
		}
	case lt.kind == rtFloat64 && rt.kind == rtFloat32:
		if n, ok := narrow(rl); ok {
			return n, f32, rr, rt
		}
	}
	return rl, lt, rr, rt
}

// operandOrSibling is an operator operand's type, or for a bare NULL its sibling's: PostgreSQL's
// unknown operand assumes the other operand's type.
func operandOrSibling(t, sibling resolvedType) resolvedType {
	if t.kind == rtNull {
		return sibling
	}
	return t
}

// castToText converts a resolved operand of type ity to text (casts.toml, types.md §5) — the
// explicit `x::text` cast and the `text || anynonarray` operand rendering (string-functions.md §5)
// share it. target is the text-family cast target (text, or varchar whose length varcharLen
// truncates). A composite renders via record_out (reCompositeCast); a range source stays 0A000.
func castToText(rinner *rExpr, ity resolvedType, target scalarType, varcharLen *uint32, params *paramTypes) (*rExpr, error) {
	cast := &rExpr{kind: reCast, operand: rinner, result: target, varchar: varcharLen}
	switch ity.kind {
	case rtNull:
		// A NULL adapts (NULL → NULL, no truncation needed).
		return rinner, nil
	case rtText:
		// text → text: the identity, UNLESS a varchar(n) length is present — then it becomes a
		// reCast node that silently truncates to n code points at eval.
		if varcharLen != nil {
			return cast, nil
		}
		return rinner, nil
	case rtBpchar:
		// bpchar → text strips the trailing spaces (bpchar.md §6).
		cast.trap = castTrapClass(ity, scalarText, nil)
		return cast, nil
	case rtInt, rtDecimal, rtFloat32, rtFloat64, rtBool, rtHost:
		if ity.rendersInZone() {
			// timestamptz → text reads the session zone, so it is STABLE (42P17 in an index
			// expression), as PG's timestamptz_out is.
			params.nonimmutable = true
			return cast, nil
		}
		// The planner's trap classification (casts.toml, planner.md §3.5).
		cast.trap = castTrapClass(ity, scalarText, nil)
		return cast, nil
	case rtArray:
		// array → text (spec/design/array.md §7): array_out renders {…} per row. Explicit only,
		// like the scalar casts above. Handled by reArrayCast. A timestamptz anywhere in the
		// element type renders in the session zone, so the cast is then STABLE (timezones.md
		// §9.5).
		params.nonimmutable = params.nonimmutable || (ity.elem != nil && ity.elem.containsTimestamptz())
		return &rExpr{kind: reArrayCast, operand: rinner}, nil
	case rtComposite:
		// composite → text (spec/design/composite.md §8): record_out renders (…) per row. Explicit
		// only, like the array cast; a timestamptz anywhere in the type renders in the session zone,
		// so the cast is then STABLE. An anonymous ROW(…) renders the same way. A varchar(n) length
		// wraps the render in the ordinary truncating text cast.
		params.nonimmutable = params.nonimmutable || ity.containsTimestamptz()
		node := &rExpr{kind: reCompositeCast, operand: rinner}
		if varcharLen != nil {
			return &rExpr{kind: reCast, operand: node, result: target, varchar: varcharLen}, nil
		}
		return node, nil
	case rtEnum:
		// enum → text / varchar(n) renders the label (enum_out, spec/design/enum.md §2). Stable, as
		// PostgreSQL's enum_out, so it is not admitted in an index expression (42P17).
		params.nonimmutable = true
		node := &rExpr{kind: reCompositeCast, operand: rinner}
		if varcharLen != nil {
			return &rExpr{kind: reCast, operand: node, result: target, varchar: varcharLen}, nil
		}
		return node, nil
	default:
		return nil, newError(FeatureNotSupported, "casting to text is not supported yet")
	}
}

// castToBpchar converts a resolved operand of type ity to bpchar with the char(n) length length (the
// explicit cast — spec/design/bpchar.md §6): a bpchar or text value keeps its string, any other scalar
// with a text cast renders through castToText, then the length pads or cuts at eval.
func castToBpchar(rinner *rExpr, ity resolvedType, length *uint32, params *paramTypes) (*rExpr, error) {
	toBpchar := func(inner *rExpr, from resolvedType) *rExpr {
		return &rExpr{
			kind: reCast, operand: inner, result: scalarBpchar, varchar: length,
			trap: castTrapClass(from, scalarBpchar, nil),
		}
	}
	switch {
	case ity.kind == rtNull:
		return rinner, nil
	case ity.kind == rtBpchar && length == nil:
		return rinner, nil
	case ity.kind == rtBpchar || ity.kind == rtText:
		return toBpchar(rinner, ity), nil
	}
	text, err := castToText(rinner, ity, scalarText, nil, params)
	if err != nil {
		return nil, err
	}
	return toBpchar(text, ity), nil
}

// bpcharToText is the implicit bpchar → text cast over a resolved bpchar operand (bpchar.md §6): a
// text-only operator or function reads the value with its trailing spaces stripped.
func bpcharToText(e *rExpr) *rExpr {
	return &rExpr{
		kind: reCast, operand: e, result: scalarText,
		trap: castTrapClass(resolvedType{kind: rtBpchar}, scalarText, nil),
	}
}

// textOperand is a resolved operand of a text-only operator or function as text: a bpchar operand
// through bpcharToText, anything else unchanged.
func textOperand(e *rExpr, t resolvedType) (*rExpr, resolvedType) {
	if t.kind == rtBpchar {
		return bpcharToText(e), resolvedType{kind: rtText}
	}
	return e, t
}

// matchSubject is the subject of LIKE / ILIKE / SIMILAR TO / a regex match over a bpchar value
// (bpchar.md §7): the PADDED value is matched, so the node passes it through an identity bpchar cast
// classified as lossy — the match can separate equal bpchar values ('a' = 'a  '), so the planner
// must not push the predicate into a body that matches rows (planner.md §3.2). Any other subject is
// unchanged.
func matchSubject(e *rExpr, t resolvedType) (*rExpr, resolvedType) {
	if t.kind != rtBpchar {
		return e, t
	}
	return &rExpr{kind: reCast, operand: e, result: scalarBpchar, trap: trapNoneLossy},
		resolvedType{kind: rtText}
}

// promoteBpcharText makes a bpchar × text comparison compare as text (spec/design/bpchar.md §5,
// compare.toml promote-to-text): the bpchar operand takes the implicit bpchar → text cast, which
// strips its trailing spaces. Any other pair is returned unchanged.
func promoteBpcharText(rl *rExpr, lt resolvedType, rr *rExpr, rt resolvedType) (*rExpr, *rExpr) {
	switch {
	case lt.kind == rtBpchar && rt.kind == rtText:
		return bpcharToText(rl), rr
	case lt.kind == rtText && rt.kind == rtBpchar:
		return rl, bpcharToText(rr)
	}
	return rl, rr
}

// adaptBpcharArms unifies the bpchar and text arms of a CASE / COALESCE / GREATEST / LEAST
// (spec/design/bpchar.md §5): when the arms are all text / bpchar / NULL and at least one is bpchar,
// the common type is the type of the FIRST arm in order that is not a bare string literal
// (PostgreSQL's select_common_type: an unknown literal is skipped, and the two types cast implicitly
// both ways, so the first one never switches). Each arm then converts to it: a bpchar arm to text is
// stripped, a text value to bpchar is retyped, a string literal becomes a bpchar constant. Any other
// arm set is left alone. exprs, nodes and types are parallel.
func adaptBpcharArms(exprs []exprNode, nodes []**rExpr, types []resolvedType, order []int) {
	hasBpchar := false
	for _, t := range types {
		switch t.kind {
		case rtBpchar:
			hasBpchar = true
		case rtText, rtNull:
		default:
			return
		}
	}
	if !hasBpchar {
		return
	}
	literal := func(i int) bool {
		e := exprs[i]
		return e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalText
	}
	target := rtBpchar
	for _, i := range order {
		if types[i].kind != rtNull && !literal(i) {
			target = types[i].kind
			break
		}
	}
	for i := range types {
		if types[i].kind == rtNull || types[i].kind == target {
			continue
		}
		node := *nodes[i]
		switch {
		case target == rtBpchar && node.kind == reConstText:
			*nodes[i] = &rExpr{kind: reConstBpchar, cText: node.cText}
		case target == rtBpchar:
			*nodes[i] = &rExpr{
				kind: reCast, operand: node, result: scalarBpchar,
				trap: castTrapClass(resolvedType{kind: rtText}, scalarBpchar, nil),
			}
		default:
			*nodes[i] = bpcharToText(node)
		}
		types[i] = resolvedType{kind: target}
	}
}

// identityOrder is 0, 1, …, n-1 — the scan order of a COALESCE / GREATEST / LEAST argument list.
func identityOrder(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// argNodePtrs is a pointer to each node of args, for an in-place rewrite.
func argNodePtrs(args []*rExpr) []**rExpr {
	out := make([]**rExpr, len(args))
	for i := range args {
		out[i] = &args[i]
	}
	return out
}

// castMissingError is the refusal of an explicit cast whose source has no cast to its target (named
// to): 42846 cannot_coerce "cannot cast type S to T", as PostgreSQL's coerce_type
// (builtin-registration.md §7 step 6c item 6, 6a; types.md §5). A cast PostgreSQL has that jed has
// not built (pgCastUnbuilt) is 0A000 instead.
func castMissingError(from resolvedType, to string) *EngineError {
	src := rtName(from)
	if pgCastUnbuilt(src, to) {
		return newError(FeatureNotSupported, "casting "+src+" to "+to+" is not supported yet")
	}
	return newError(CannotCoerce, "cannot cast type "+src+" to "+to)
}

// pgCastUnbuilt reports whether PostgreSQL has an explicit cast from the type named src to the type
// named to that jed has not built, so its refusal is a deferral, not a missing cast: the I/O casts
// from and to a string type, PostgreSQL 18's bytea ⇄ integer casts, and jsonb's casts to boolean and
// the numeric types — one array level down too, as PostgreSQL casts an array element-wise.
func pgCastUnbuilt(src, to string) bool {
	if s, ok := strings.CutSuffix(src, "[]"); ok {
		if t, ok := strings.CutSuffix(to, "[]"); ok {
			src, to = s, t
		}
	}
	switch {
	case src == "text" || src == "bpchar" || to == "text" || to == "bpchar":
		return true
	case src == "bytea":
		return to == "i16" || to == "i32" || to == "i64"
	case to == "bytea":
		return src == "i16" || src == "i32" || src == "i64"
	case src == "jsonb":
		switch to {
		case "boolean", "decimal", "i16", "i32", "i64", "f32", "f64":
			return true
		}
	}
	return false
}

// resolveNullIf resolves NULLIF(a, b) (grammar.md §58) — PostgreSQL's
// `CASE WHEN a = b THEN NULL ELSE a END` with `a` evaluated once. The operands resolve exactly as an
// `=` pair (an adaptable literal or parameter takes its type from its sibling) and pass the `=`
// comparability gate; a text pair derives the comparison collation like `=` does (42P21/42P22),
// though equality ignores it.
func resolveNullIf(s *scope, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	rl, lt, rr, rt, err := resolveOperatorOperands(s, e.NullIf[0], e.NullIf[1], ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	// Different host types are reconciled as `=` reconciles them (host-types.md §5.2); `a` cast to
	// `b`'s type is then the result, PostgreSQL's "the first argument of the implied = operator".
	rl, lt, rr, rt = reconcileHostComparison(s, rl, lt, rr, rt, params)
	// An integer or decimal beside a float is cast to f64 (the float8 `=`), so NULLIF(i32, f64) is an
	// f64, as in PostgreSQL.
	rl, lt, rr, rt = floatOperands(rl, lt, rr, rt)
	if err := classifyComparable(lt, rt); err != nil {
		return nil, resolvedType{}, comparisonOperatorError(err, "=", lt, rt)
	}
	if lt.collatable() && rt.collatable() {
		ld, err := deriveCollation(s, e.NullIf[0])
		if err != nil {
			return nil, resolvedType{}, err
		}
		rd, err := deriveCollation(s, e.NullIf[1])
		if err != nil {
			return nil, resolvedType{}, err
		}
		d, err := combineDeriv(ld, rd)
		if err != nil {
			return nil, resolvedType{}, err
		}
		if _, err := resolveDeriv(s.catalog, d); err != nil {
			return nil, resolvedType{}, err
		}
	}
	// The result is `a`'s type after PostgreSQL's `=` resolution: an unknown (NULL) `a` takes `b`'s
	// type (text when both are NULL), and an integer `a` facing a decimal `b` becomes decimal (there
	// is no `int = numeric` operator). Every other comparable pair keeps `a`'s type: the integer
	// widths and f32/f64 have cross-type operators.
	result, coerceDecimal := lt, false
	switch {
	case lt.kind == rtNull && rt.kind == rtNull:
		result = resolvedType{kind: rtText}
	case lt.kind == rtNull:
		result = rt
	case lt.kind == rtInt && rt.kind == rtDecimal:
		result, coerceDecimal = resolvedType{kind: rtDecimal}, true
	}
	// A mixed-width float pair compares at f64; the result keeps a's width.
	widen := (lt.kind == rtFloat32 && rt.kind == rtFloat64) || (lt.kind == rtFloat64 && rt.kind == rtFloat32)
	return &rExpr{kind: reNullIf, result: resolvedToScalarMust(result), sargs: []*rExpr{rl, rr}, caseDecimal: coerceDecimal, nullifWidenFloat: widen},
		result, nil
}

// resolveLike resolves `lhs [NOT] [I]LIKE rhs` (grammar.md §22).
func resolveLike(s *scope, like *likeExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	// LIKE is text×text → boolean (grammar.md §22). Resolve the pair (a string literal stays
	// text), then require BOTH operands be text (or a bare NULL); a non-text operand is
	// 42804. We do NOT use classifyComparable here — it would wrongly accept bytea×bytea.
	rl, lt, rr, rt, err := resolveTextOperandPair(s, like.Lhs, like.Rhs, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	// A bpchar subject matches padded; a bpchar pattern is text (bpchar.md §7).
	rl, lt = matchSubject(rl, lt)
	rr, rt = textOperand(rr, rt)
	if requireTextOrNull(lt) != nil || requireTextOrNull(rt) != nil {
		return nil, resolvedType{}, noOperator(likeOperatorSymbol(like), lt, rt)
	}
	// The row's kernel (builtin-registration.md §7 step 6c item 1 (b)); NOT LIKE negates its node.
	name := "like"
	if like.Insensitive {
		name = "ilike"
	}
	node := mustBindOperator(reservedOf(s).soleKernel(name), rl, rr, scalarNone, 0)
	node.negated = like.Negated
	return node, resolvedType{kind: rtBool}, nil
}

// resolveRegex resolves `lhs ~ rhs` and its forms, SIMILAR TO's included (grammar.md §22b, §22c).
func resolveRegex(s *scope, rx *regexExpr, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	// ~ / ~* / !~ / !~* — text×text → boolean (grammar.md §22b, regex.md). Same operand typing
	// as LIKE: resolve the pair, require both text (or a bare NULL); a non-text operand is 42804.
	rl, lt, rr, rt, err := resolveTextOperandPair(s, rx.Lhs, rx.Rhs, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	rl, lt = matchSubject(rl, lt)
	rr, rt = textOperand(rr, rt)
	if requireTextOrNull(lt) != nil || requireTextOrNull(rt) != nil {
		return nil, resolvedType{}, noOperator(regexOperatorSymbol(rx), lt, rt)
	}
	// SIMILAR TO (regex.md §8f.2): a similar_to_escape call over constant text is translated now,
	// so the pattern precompiles below (and a translation error surfaces at resolve).
	if rx.Similar && rr.kind == reScalarFunc && rr.sfunc == sfSimilarToEscape {
		constant := true
		for _, a := range rr.sargs {
			constant = constant && a.kind == reConstText
		}
		if constant {
			var escape *string
			if len(rr.sargs) > 1 {
				escape = &rr.sargs[1].cText
			}
			translated, err := similarToEscape(rr.sargs[0].cText, escape)
			if err != nil {
				return nil, resolvedType{}, err
			}
			rr = &rExpr{kind: reConstText, cText: translated}
		}
	}
	// `~` and `~*` are catalog rows, bound through their kernels (builtin-registration.md §7 step 6c
	// item 1 (b)); SIMILAR TO, which has no row of its own, builds the same node over its translated
	// pattern. `!~` / NOT SIMILAR TO negate the node.
	var node *rExpr
	if rx.Similar {
		node, err = regexMatchNode(s, rl, rr, rx.Insensitive, true, params)
	} else {
		name := "regex_match"
		if rx.Insensitive {
			name = "regex_imatch"
		}
		node, err = bindOperator(reservedOf(s).soleKernel(name), rl, rr, scalarNone, 0, s, params)
	}
	if err != nil {
		return nil, resolvedType{}, err
	}
	node.negated = rx.Negated
	return node, resolvedType{kind: rtBool}, nil
}

// regexMatchNode is the node of a regular-expression match of rl against pattern rr (`~`, `~*`,
// SIMILAR TO over its translated pattern). A CONSTANT pattern is precompiled ONCE (regex.md §5); a
// non-constant pattern compiles per row at eval. For ~* the constant is case-folded before compiling
// (the ILIKE mechanism). A malformed pattern surfaces 2201B (and an oversized one 54001) here, at
// resolve, for the constant case.
func regexMatchNode(s *scope, rl, rr *rExpr, insensitive, similar bool, params *paramTypes) (*rExpr, error) {
	var prog *regexProgram
	if rr.kind == reConstText {
		pat := rr.cText
		if insensitive {
			pat = foldRegexPattern(pat, s.catalog.session.env.propertyTable())
		}
		var err error
		if similar {
			prog, err = compileSimilar(pat)
		} else {
			prog, err = compileRegex(pat)
		}
		if err != nil {
			return nil, err
		}
	}
	// A precompiled (constant-pattern) program carries the one-shot rxCompileCharged cost flag
	// mutated on first eval — a reused plan would under-charge the 2nd+ execute, so never cache it.
	if prog != nil {
		params.uncacheable = true
		params.attemptUnsafe = true
	}
	return &rExpr{kind: reRegex, lhs: rl, rhs: rr, insensitive: insensitive, rxSimilar: similar, rxProgram: prog}, nil
}

// notNode is NOT over a resolved boolean operand: the not row's kernel.
func notNode(s *scope, operand *rExpr) *rExpr {
	return mustBindOperator(reservedOf(s).soleKernel("not"), operand, nil, scalarNone, 0)
}

// resolveCastToDate resolves a cast into date, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; date.md §6, types.md §5): a string literal is read by its
// input, a clock-relative one ('today', 'now', …) the STABLE clock node; runtime text / bpchar parses
// per row (STABLE — 42P17 in an index expression, like PostgreSQL's date_in); a timestamp takes its
// day (immutable), a timestamptz its day in the session zone (stable). A date operand is the
// identity, with no node; `$1::date` declares the parameter as date; a NULL adapts. Any other source
// is a forbidden pair (42804). date takes no typmod (0A000).
func resolveCastToDate(s *scope, h *hostTypeEntry, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	if e.Cast.TypeMod != nil {
		if _, err := h.declTypmod(e.Cast.TypeMod); err != nil {
			return nil, resolvedType{}, err
		}
	}
	target := resolvedType{kind: rtHost, host: h}
	in := e.Cast.Inner
	switch {
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText:
		if node, ok := hostClockLiteral(h, in.Literal.Str, params); ok {
			return node, target, nil
		}
		v, err := parseHostIn(h, in.Literal.Str, nil)
		if err != nil {
			return nil, resolvedType{}, positionError(err, in.Pos)
		}
		return valueToRExpr(v), target, nil
	case in.Kind == exprParam:
		ct := hostColType(h)
		return resolveParamNode(s, in, &ct, target, params)
	}
	rinner, ity, err := resolve(s, in, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if ity.kind == rtHost && ity.host != h {
		// A host type's registered cast into date (host-types.md §5.2).
		reg := hostRegistryOf(s)
		if src, ok := sigOfResolved(ity); ok {
			if hc := reg.cast(src, hostSig(h)); hc != nil {
				noteHostCall(params, reg, hc.fn)
				return hostCastNode(reg, hc, rinner), target, nil
			}
		}
	}
	switch {
	case ity.kind == rtNull:
		return rinner, target, nil
	case ity.kind == rtHost && ity.host == h:
		return rinner, target, nil
	case ity.kind == rtText || ity.kind == rtBpchar || ity.isTimestamp() || ity.isTimestamptz():
		params.nonimmutable = params.nonimmutable ||
			ity.kind == rtText || ity.kind == rtBpchar || ity.isTimestamptz()
		to := hostColType(h)
		return &rExpr{kind: reDateConvert, operand: rinner, result: scalarNone, castElem: &to}, target, nil
	default:
		return nil, resolvedType{}, castMissingError(ity, h.name)
	}
}

// resolveCastToTimestamp resolves a cast into timestamp, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; timestamp.md §3, timezones.md §9.3): a string literal is read
// by its input (a timestamp(p) target rounds the constant); runtime text / bpchar parses per row
// (STABLE — 42P17 in an index expression, like PostgreSQL's timestamp_in); a date is its midnight
// (immutable); a timestamptz its wall clock in the session zone (stable); a timestamp operand is the
// identity (a timestamp(p) target rounds it). `$1::timestamp` declares the parameter as timestamp; a
// NULL adapts. Any other source is a forbidden pair (42804).
func resolveCastToTimestamp(s *scope, h *hostTypeEntry, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	var tm typmod
	if e.Cast.TypeMod != nil {
		var err error
		if tm, err = h.declTypmod(e.Cast.TypeMod); err != nil {
			return nil, resolvedType{}, err
		}
	}
	target := resolvedType{kind: rtHost, host: h}
	// A timestamp(p) target rounds the converted value (timestamp.md §8).
	scale := func(node *rExpr) *rExpr {
		if tm.Temporal == nil {
			return node
		}
		c := inlineCastNode(h, node)
		c.temporal = tm.Temporal
		return c
	}
	in := e.Cast.Inner
	switch {
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText:
		v, err := parseHostIn(h, in.Literal.Str, nil)
		if err == nil {
			v, err = h.applyInlineTypmod(v, tm)
		}
		if err != nil {
			return nil, resolvedType{}, positionError(err, in.Pos)
		}
		return valueToRExpr(v), target, nil
	case in.Kind == exprParam:
		ct := hostColType(h)
		pinner, _, err := resolveParamNode(s, in, &ct, target, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return scale(pinner), target, nil
	}
	rinner, ity, err := resolve(s, in, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if ity.kind == rtHost && ity.host != h {
		// A host type's registered cast into timestamp, then the target's typmod (host-types.md §5.2).
		reg := hostRegistryOf(s)
		if src, ok := sigOfResolved(ity); ok {
			if hc := reg.cast(src, hostSig(h)); hc != nil {
				noteHostCall(params, reg, hc.fn)
				return scale(hostCastNode(reg, hc, rinner)), target, nil
			}
		}
	}
	switch {
	case ity.kind == rtNull:
		return rinner, target, nil
	case ity.kind == rtHost && ity.host == h:
		return scale(rinner), target, nil
	case ity.kind == rtText || ity.kind == rtBpchar || ity.isTimestamptz() || ity.isDate():
		// A cross-family or runtime-text conversion (timezones.md §9.3): text parses per row
		// (STABLE, as PostgreSQL's timestamp_in), timestamptz reads the session zone.
		params.nonimmutable = params.nonimmutable || ity.kind == rtText || ity.kind == rtBpchar || ity.isTimestamptz()
		to := hostColType(h)
		return scale(&rExpr{kind: reDateConvert, operand: rinner, result: scalarNone, castElem: &to}), target, nil
	default:
		return nil, resolvedType{}, castMissingError(ity, h.name)
	}
}

// resolveCastToTimestamptz resolves a cast into timestamptz, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; timestamp.md §3, timezones.md §9.3): a string literal is read
// by its session-zone input (an offset-less one in the session zone, which makes the plan
// uncacheable and non-immutable — noteInputZone; a timestamptz(p) target rounds the constant);
// runtime text / bpchar parses per row in the session zone (STABLE — 42P17 in an index expression,
// like PostgreSQL's timestamptz_in); a date or a timestamp reads its wall clock in the session zone
// (stable); a timestamptz operand is the identity (a timestamptz(p) target rounds it).
// `$1::timestamptz` declares the parameter as timestamptz; a NULL adapts. Any other source is a
// forbidden pair (42804).
func resolveCastToTimestamptz(s *scope, h *hostTypeEntry, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	var tm typmod
	if e.Cast.TypeMod != nil {
		var err error
		if tm, err = h.declTypmod(e.Cast.TypeMod); err != nil {
			return nil, resolvedType{}, err
		}
	}
	target := resolvedType{kind: rtHost, host: h}
	// A timestamptz(p) target rounds the converted value (timestamp.md §8).
	scale := func(node *rExpr) *rExpr {
		if tm.Temporal == nil {
			return node
		}
		c := inlineCastNode(h, node)
		c.temporal = tm.Temporal
		return c
	}
	in := e.Cast.Inner
	switch {
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText:
		iz := s.catalog.inputZone()
		v, err := parseHostIn(h, in.Literal.Str, iz)
		if err == nil {
			v, err = h.applyInlineTypmod(v, tm)
		}
		params.noteInputZone(iz)
		if err != nil {
			return nil, resolvedType{}, positionError(err, in.Pos)
		}
		return valueToRExpr(v), target, nil
	case in.Kind == exprParam:
		ct := hostColType(h)
		pinner, _, err := resolveParamNode(s, in, &ct, target, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return scale(pinner), target, nil
	}
	rinner, ity, err := resolve(s, in, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if ity.kind == rtHost && ity.host != h {
		// A host type's registered cast into timestamptz, then the target's typmod (host-types.md §5.2).
		reg := hostRegistryOf(s)
		if src, ok := sigOfResolved(ity); ok {
			if hc := reg.cast(src, hostSig(h)); hc != nil {
				noteHostCall(params, reg, hc.fn)
				return scale(hostCastNode(reg, hc, rinner)), target, nil
			}
		}
	}
	switch {
	case ity.kind == rtNull:
		return rinner, target, nil
	case ity.kind == rtHost && ity.host == h:
		return scale(rinner), target, nil
	case ity.kind == rtText || ity.kind == rtBpchar || ity.isTimestamp() || ity.isDate():
		// A cross-family or runtime-text conversion (timezones.md §9.3): each reads the session zone.
		params.nonimmutable = true
		to := hostColType(h)
		return scale(&rExpr{kind: reDateConvert, operand: rinner, result: scalarNone, castElem: &to}), target, nil
	default:
		return nil, resolvedType{}, castMissingError(ity, h.name)
	}
}

// resolveCastToTime resolves a cast into time, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; time.md §7): a string literal is read by its input (a
// time(p) target rounds the constant); runtime text / bpchar parses per row (STABLE — 42P17 in an
// index expression, like PostgreSQL's time_in); timestamp / interval take their time of day
// (immutable); timestamptz does so in the session zone (stable); a time operand is the identity (a
// time(p) target rounds it). `$1::time` declares the parameter as time; a NULL adapts. Any other
// source is a forbidden pair (42804).
func resolveCastToTime(s *scope, h *hostTypeEntry, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	var tm typmod
	if e.Cast.TypeMod != nil {
		var err error
		if tm, err = h.declTypmod(e.Cast.TypeMod); err != nil {
			return nil, resolvedType{}, err
		}
	}
	target := resolvedType{kind: rtHost, host: h}
	scale := func(node *rExpr) *rExpr {
		if tm.Temporal == nil {
			return node
		}
		c := inlineCastNode(h, node)
		c.temporal = tm.Temporal
		return c
	}
	in := e.Cast.Inner
	switch {
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText:
		v, err := parseHostIn(h, in.Literal.Str, nil)
		if err == nil {
			v, err = h.applyInlineTypmod(v, tm)
		}
		if err != nil {
			return nil, resolvedType{}, positionError(err, in.Pos)
		}
		return valueToRExpr(v), target, nil
	case in.Kind == exprParam:
		ct := hostColType(h)
		pinner, _, err := resolveParamNode(s, in, &ct, target, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return scale(pinner), target, nil
	}
	rinner, ity, err := resolve(s, in, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if ity.kind == rtHost && ity.host != h {
		// A host type's registered cast into time, then the target's typmod (host-types.md §5.2).
		reg := hostRegistryOf(s)
		if src, ok := sigOfResolved(ity); ok {
			if hc := reg.cast(src, hostSig(h)); hc != nil {
				noteHostCall(params, reg, hc.fn)
				return scale(hostCastNode(reg, hc, rinner)), target, nil
			}
		}
	}
	switch {
	case ity.kind == rtNull:
		return rinner, target, nil
	case ity.kind == rtHost && ity.host == h:
		return scale(rinner), target, nil
	case ity.kind == rtText || ity.kind == rtBpchar || ity.isTimestamp() || ity.isTimestamptz() || ity.isInterval():
		params.nonimmutable = params.nonimmutable ||
			ity.kind == rtText || ity.kind == rtBpchar || ity.isTimestamptz()
		to := hostColType(h)
		return scale(&rExpr{kind: reDateConvert, operand: rinner, result: scalarNone, castElem: &to}), target, nil
	default:
		return nil, resolvedType{}, castMissingError(ity, h.name)
	}
}

// resolveCastToInterval resolves a cast into interval, a built-in with no scalar member
// (builtin-registration.md §3.6 item 5; interval.md §6, types.md §5): a string literal is read under
// the target's qualifier (interval.md §6.1); runtime text / bpchar parses the per-row string with the
// literal's own parseInterval (22007/22008 per row), then cuts it to the qualifier — STABLE, like
// PostgreSQL's interval_in, so it flags the plan non-immutable (42P17 in an index expression); a time
// is the span since midnight (time.md §7). An interval operand is the identity (a qualified target
// cuts it); `$1::interval` declares the parameter as interval; a NULL adapts. Any other source is a
// forbidden pair (42804).
func resolveCastToInterval(s *scope, h *hostTypeEntry, e exprNode, ag *aggCtx, params *paramTypes) (*rExpr, resolvedType, error) {
	var tm typmod
	if e.Cast.TypeMod != nil {
		var err error
		if tm, err = h.declTypmod(e.Cast.TypeMod); err != nil {
			return nil, resolvedType{}, err
		}
	}
	target := resolvedType{kind: rtHost, host: h}
	carrier := hostClassCarrier(h.class())
	// A qualified or precise target cuts the converted value — PostgreSQL's interval_scale
	// (interval.md §6.1): a non-literal operand gets a scaling reCast over its conversion.
	scale := func(node *rExpr) *rExpr {
		if tm.Temporal == nil {
			return node
		}
		return &rExpr{kind: reCast, operand: node, result: carrier, temporal: tm.Temporal}
	}
	in := e.Cast.Inner
	switch {
	case in.Kind == exprLiteral && in.Literal != nil && in.Literal.Kind == literalText:
		v, err := h.readUnderTypmod(in.Literal.Str, tm, nil)
		if err != nil {
			return nil, resolvedType{}, positionError(err, in.Pos)
		}
		return valueToRExpr(v), target, nil
	case in.Kind == exprParam:
		ct := hostColType(h)
		pinner, _, err := resolveParamNode(s, in, &ct, target, params)
		if err != nil {
			return nil, resolvedType{}, err
		}
		return scale(pinner), target, nil
	}
	rinner, ity, err := resolve(s, in, nil, ag, params)
	if err != nil {
		return nil, resolvedType{}, err
	}
	if ity.kind == rtHost && ity.host != h {
		// A host type's registered cast into interval, then the target's typmod (host-types.md §5.2).
		reg := hostRegistryOf(s)
		if src, ok := sigOfResolved(ity); ok {
			if hc := reg.cast(src, hostSig(h)); hc != nil {
				noteHostCall(params, reg, hc.fn)
				return scale(hostCastNode(reg, hc, rinner)), target, nil
			}
		}
	}
	switch {
	case ity.kind == rtNull:
		return rinner, target, nil
	case ity.kind == rtHost && ity.host == h:
		return scale(rinner), target, nil
	case ity.isTime():
		// time → interval: the span since midnight (time.md §7), then any qualifier/precision cut.
		return scale(&rExpr{kind: reDateConvert, operand: rinner, result: carrier}), target, nil
	case ity.kind == rtText || ity.kind == rtBpchar:
		// A qualified target cuts the parsed text (interval.md §6.1), so the one reCast both parses
		// and scales.
		params.nonimmutable = true
		return &rExpr{kind: reCast, operand: rinner, result: carrier, temporal: tm.Temporal}, target, nil
	default:
		return nil, resolvedType{}, castMissingError(ity, h.name)
	}
}

// intLiteralBeyondInt32 reports whether e is an integer literal outside i32's range, which keeps its
// own type (i64) where an i32 context would trap it (types.md §6).
func intLiteralBeyondInt32(e exprNode) bool {
	return e.Kind == exprLiteral && e.Literal != nil && e.Literal.Kind == literalInt &&
		(e.Literal.Int < math.MinInt32 || e.Literal.Int > math.MaxInt32)
}
