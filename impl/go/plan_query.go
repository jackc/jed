package jed

import (
	"errors"
	"fmt"
	"slices"
)

// Query-expression orchestration — the layer above planSelect that composes SELECT, set operations,
// CTEs, and VALUES into a runnable query (spec/design/recursive-cte.md). This file holds the
// executeSelect/executeSetOp/executeWith entry points, CTE binding/planning and materialization
// (planCteBindings/materializeCtes/materializeRecursive) including WITH-on-DML, recursive-CTE
// analysis (analyzeRecursiveCte/recursionWalk/recursiveCteOrder), the planQuery/planSetOp/planValues planners and their
// execQueryPlan/execSetOpPlan/execValuesPlan executors, and set-operation type unification + combine.

// selectResult is the full result of running a SELECT (runSelect): the output column names and
// their resolved types, the rows in result order, and the accrued cost. Internal to the
// executor — executeSelect drops the types into the public outcome, while INSERT ... SELECT uses
// the types to gate assignability up front (spec/design/grammar.md §24).
type selectResult struct {
	columnNames []string
	columnTypes []resolvedType
	rows        [][]Value
	cost        int64
}

// executeSelect runs a SELECT as a top-level statement: runSelect, then wrap as a query outcome
// (the projection types are internal — only INSERT ... SELECT consumes them).
func (db *engine) executeSelect(sel *selectStmt, params []Value) (outcome, error) {
	r, err := db.runSelect(sel, params)
	if err != nil {
		return outcome{}, err
	}
	return outcome{Kind: outcomeQuery, ColumnNames: r.columnNames, ColumnTypes: typeNames(r.columnTypes), Rows: r.rows, Cost: r.cost}, nil
}

// executeSetOp runs a set operation as a top-level statement: runSetOp, then wrap as a query
// outcome. Cost is lhs.cost + rhs.cost — the combine, sort, and window are unmetered (cost.md §3).
func (db *engine) executeSetOp(so *setOp, params []Value) (outcome, error) {
	r, err := db.runSetOp(so, params)
	if err != nil {
		return outcome{}, err
	}
	return outcome{Kind: outcomeQuery, ColumnNames: r.columnNames, ColumnTypes: typeNames(r.columnTypes), Rows: r.rows, Cost: r.cost}, nil
}

// executeWith runs a WITH query (spec/design/cte.md) — the host-API entry point; runWith does the
// CTE orchestration.
func (db *engine) executeWith(wq *withQuery, params []Value) (outcome, error) {
	// A WITH containing any data-modifying part (a data-modifying CTE or a data-modifying primary)
	// runs through the writable-CTE orchestrator (spec/design/writable-cte.md): it pins the
	// pre-statement snapshot and runs the parts in lexical order, all-or-nothing. A pure-query WITH
	// keeps the existing read-only path (cte.md) unchanged.
	if withHasDml(wq) {
		return db.executeWithDml(wq, params)
	}
	r, err := db.runWith(wq, params)
	if err != nil {
		return outcome{}, err
	}
	return outcome{Kind: outcomeQuery, ColumnNames: r.columnNames, ColumnTypes: typeNames(r.columnTypes), Rows: r.rows, Cost: r.cost}, nil
}

// planCteBindings plans every CTE in a WITH list into bindings (spec/design/cte.md §2,
// writable-cte.md). Each body is planned against the prefix of EARLIER bindings and against parent —
// the scope enclosing the query that owns the WITH (nil at the statement top level; a nested WITH
// passes its own parent, so a body may correlate to an enclosing query level but never sees the
// owning query's FROM, cte.md §7). A body is never correlated to a reference site. Under WITH
// RECURSIVE a query CTE that references its own name is the recursive shape (its binding is pushed BEFORE planning the
// recursive term, so the self-reference resolves to it). A data-modifying CTE body resolves only its
// RETURNING schema here (its effect runs later, in the orchestrator) — a data-modifying body is never
// the recursive UNION shape, so it is always non-recursive. The refs counters are bumped as later
// query bodies / a query primary reference each binding (a data-modifying part's references are
// static-counted by the orchestrator, since it is not planned here).
//
// primary is the query that owns the list: a CTE that the later bodies and primary name exactly once
// is a candidate to be inlined at its reference (planner.md §3.4). Its definition is planned with
// reference expansion off, so a chain of such CTEs plans each body a bounded number of times.
func (db *engine) planCteBindings(ctes []cte, recursive bool, inherited []*cteBinding, parent *scope, ptypes *paramTypes, primary ctePrimary) ([]*cteBinding, error) {
	bindings := make([]*cteBinding, 0, len(ctes))
	// Duplicate names are rejected in list order, before anything is planned, so a name indexes at
	// most one binding.
	seen := make(map[string]struct{}, len(ctes))
	for i := range ctes {
		if _, dup := seen[ctes[i].Name]; dup {
			return nil, newError(DuplicateAlias,
				"WITH query name "+ctes[i].Name+" specified more than once")
		}
		seen[ctes[i].Name] = struct{}{}
	}
	// A RECURSIVE list is planned in dependency order, so a CTE may read one declared after it; a
	// cycle between CTEs is mutual recursion, 0A000 (recursive-cte.md §3). The bindings keep that
	// order, which is also their materialization order.
	order := make([]int, len(ctes))
	for i := range order {
		order[i] = i
	}
	if recursive {
		o, err := recursiveCteOrder(ctes)
		if err != nil {
			return nil, err
		}
		order = o
	}
	candidates := cteInlineCandidates(ctes, order, primary)
	for _, i := range order {
		cte := &ctes[i]
		lname := cte.Name
		searchCycle := cte.Search != nil || cte.Cycle != nil
		isRecursive, unionAll := false, false
		if recursive {
			if q := cte.Body.AsQuery(); q != nil {
				rec, ua, err := analyzeRecursiveCte(lname, *q, searchCycle, db.hostRegistry())
				if err != nil {
					return nil, err
				}
				isRecursive, unionAll = rec, ua
			}
		}
		if isRecursive {
			// The body is `anchor UNION[ALL] recursive_term` (analyzeRecursiveCte verified).
			so := cte.Body.AsQuery().SetOp
			// The recursive CTE's name shadows an inherited binding throughout its body. In
			// particular, an anchor reference must not fall through to an outer same-named CTE:
			// PostgreSQL treats it as an illegal recursive reference, not an inherited one.
			if hasCteBinding(inherited, lname) && countSelfRefsQuery(so.Lhs, lname) > 0 {
				return nil, newError(InvalidRecursion, fmt.Sprintf(
					"recursive reference to query \"%s\" must not appear within its non-recursive term", lname,
				))
			}
			// A SEARCH / CYCLE clause types its cycle mark before the body is planned (PostgreSQL's
			// order — recursive-cte.md §9).
			var mark *cycleMark
			if cte.Cycle != nil {
				m, err := db.resolveCycleMark(cte.Cycle, ptypes)
				if err != nil {
					return nil, err
				}
				mark = m
			}
			visible := append(append([]*cteBinding{}, inherited...), bindings...)
			anchorPlan, err := db.planQuery(so.Lhs, parent, visible, ptypes)
			if err != nil {
				return nil, err
			}
			table, err := cteSyntheticTable(lname, &anchorPlan, cte.Columns)
			if err != nil {
				return nil, err
			}
			// SEARCH / CYCLE add columns after the CTE's own (recursive-cte.md §9).
			var sc *searchCyclePlan
			if searchCycle {
				sc, err = db.planSearchCycle(cte, table, anchorPlan.columnTypes(), mark, ptypes)
				if err != nil {
					return nil, err
				}
				names := make([]string, 0, len(table.Columns)+len(sc.names))
				for _, c := range table.Columns {
					names = append(names, c.Name)
				}
				names = append(names, sc.names...)
				types := append(append([]resolvedType{}, anchorPlan.columnTypes()...), sc.types...)
				derivs := append([]deriv{}, anchorPlan.columnDerivs()...)
				typmods := append([]outputDecl{}, anchorPlan.columnDecls()...)
				for range sc.types {
					derivs = append(derivs, deriv{})
					typmods = append(typmods, outputDecl{})
				}
				table, err = cteSyntheticTableCols(lname, names, types, derivs, typmods, nil)
				if err != nil {
					return nil, err
				}
			}
			added := 0
			if sc != nil {
				added = len(sc.names)
			}
			bindings = append(bindings, &cteBinding{
				name: lname, table: table, plan: anchorPlan, hint: cte.Materialized, starHidden: added,
				selectionRows: new(int64), // the recursive edge has no population estimate
				nested:        primary.query != nil,
			})
			bi := len(bindings) - 1
			visible = append(append([]*cteBinding{}, inherited...), bindings...)
			// Under SEARCH / CYCLE the recursive term carries the self-reference's added columns as
			// hidden trailing outputs — the parent row's, from which the executor computes the child's.
			rhs := so.Rhs
			if sc != nil {
				rhs = withCarriedColumns(so.Rhs, cte.Name, sc.names)
			}
			rhsPlan, err := db.planQuery(rhs, parent, visible, ptypes)
			if err != nil {
				return nil, err
			}
			bindings[bi].starHidden = 0
			convert, err := db.checkRecursiveColumnTypes(so.Lhs, rhs, &bindings[bi].plan, &rhsPlan, lname, unionAll, added, parent, ptypes)
			if err != nil {
				return nil, err
			}
			bindings[bi].recursive = &recursiveTerm{plan: rhsPlan, unionAll: unionAll, searchCycle: sc, convert: convert}
			bindings[bi].selectionRows = nil // subsequent consumers see the seed
			continue
		}

		if q := cte.Body.AsQuery(); q != nil {
			visible := append(append([]*cteBinding{}, inherited...), bindings...)
			// Named exactly once and not MATERIALIZED: a candidate to be inlined at
			// its reference (planner.md §3.4). Its definition then expands no reference of its own; an
			// uncorrelated candidate keeps that definition, a correlated one is planned again with
			// expansion on (it stays an ordinary CTE).
			candidate := candidates[i]
			var plan queryPlan
			planDefinition := func() error {
				p, perr := db.planQuery(*q, parent, visible, ptypes)
				plan = p
				return perr
			}
			var err error
			if candidate {
				err = db.withoutCteExpansion(planDefinition)
			} else {
				err = planDefinition()
			}
			if err != nil {
				return nil, err
			}
			pull := !ptypes.metadataOnly && !recursive && len(ctes) == 1 && cte.Materialized != nil && *cte.Materialized &&
				singleReaderLimit(primary, lname, plan.sel)
			atReference := (candidate || pull) && !queryPlanReferencesOuter(&plan, 0)
			if candidate && !atReference {
				if err := db.planAgain(visible, planDefinition); err != nil {
					return nil, err
				}
			}
			table, err := cteSyntheticTable(lname, &plan, cte.Columns)
			if err != nil {
				return nil, err
			}
			binding := &cteBinding{
				name: lname, table: table, plan: plan, hint: cte.Materialized, atReference: atReference,
				nested: primary.query != nil,
			}
			if atReference {
				binding.bodyAst = q
			}
			bindings = append(bindings, binding)
			if searchCycle {
				return nil, notRecursiveError(cte)
			}
			continue
		}
		// A data-modifying CTE (writable-cte.md): resolve its RETURNING schema for the synthetic
		// relation + capture the statement to run later.
		visible := append(append([]*cteBinding{}, inherited...), bindings...)
		// RETURNING resolution is metadata only. The write's references are counted
		// statically, and its actual plan owns any inline expansion.
		var table *catTable
		var dm *dmCte
		err := db.planAgain(visible, func() error {
			return db.withoutCteExpansion(func() error {
				var err error
				table, dm, err = db.planDmCte(lname, &cte.Body, visible, cte.Columns, ptypes)
				return err
			})
		})
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, &cteBinding{
			name: lname, table: table, dm: dm, hint: cte.Materialized,
		})
		if searchCycle {
			return nil, notRecursiveError(cte)
		}
	}
	return bindings, nil
}

// notRecursiveError is SEARCH / CYCLE on a CTE that does not reference itself (recursive-cte.md §9),
// reported after its body is planned, as in PostgreSQL.
func notRecursiveError(c *cte) error {
	var pos srcPos
	if c.Search != nil {
		pos = c.Search.Pos
	} else if c.Cycle != nil {
		pos = c.Cycle.Pos
	}
	return newError(SyntaxError, "WITH query is not recursive").withPosition(int32(pos))
}

// ctePrimary is the query that owns a WITH list — its main body, which (with the later CTE bodies)
// holds the static references that decide whether a CTE is inlined at its reference (planner.md
// §3.4). Exactly one field is set: body for a statement-level WITH (whose primary may be
// data-modifying), query for a nested WITH's query body.
type ctePrimary struct {
	body  *cteBody
	query *queryExpr
}

func hasCteBinding(bindings []*cteBinding, name string) bool {
	for _, binding := range bindings {
		if binding.name == name {
			return true
		}
	}
	return false
}

// planDmCte plans a data-modifying CTE body (spec/design/writable-cte.md): resolve its RETURNING
// schema (against the EARLIER bindings, so a RETURNING sublink may reference an earlier CTE) to build
// the synthetic relation, and capture the statement to execute later. A body with no RETURNING yields
// a zero-column relation flagged noReturning (a FROM reference to it is 0A000, §5). The target must
// be a base table — a CTE name / missing table is 42P01 (§1).
func (db *engine) planDmCte(lname string, body *cteBody, bindings []*cteBinding, rename []string, ptypes *paramTypes) (*catTable, *dmCte, error) {
	// A MERGE body or a joined write (spec/design/merge.md §1, grammar.md §64): its relation is its RETURNING schema. It is planned here
	// only for that schema, so the CTE references the planning counts are restored — the orchestrator
	// static-counts a data-modifying part's references (§3).
	if written := body.Merge; written != nil {
		m, mv, err := db.mergeTarget(written)
		if err != nil {
			return nil, nil, err
		}
		tdef := db.mergeTable(m)
		dm := &dmCte{merge: written}
		if m.Returning == nil {
			dm.noReturning = true
			table, err := cteSyntheticTableCols(lname, nil, nil, nil, nil, rename)
			if err != nil {
				return nil, nil, err
			}
			return table, dm, nil
		}
		plan, err := db.planMergeDetached(m, tdef, mv, bindings, ptypes)
		if err != nil {
			return nil, nil, err
		}
		ret := plan.returning
		table, err := cteSyntheticTableCols(lname, ret.names, ret.types, ret.derivs, ret.typmods, rename)
		if err != nil {
			return nil, nil, err
		}
		return table, dm, nil
	}
	var tableName string
	var tablePos srcPos
	var returning *returningClause
	var versions rowVersions
	var alias *string
	dm := &dmCte{}
	switch {
	case body.Insert != nil:
		tableName, returning, versions = body.Insert.Table, body.Insert.Returning, insertVersions(body.Insert)
		tablePos = body.Insert.TablePos
		alias = body.Insert.Alias
		dm.insert = body.Insert
	case body.Update != nil:
		tableName, returning, versions = body.Update.Table, body.Update.Returning, updateVersions
		tablePos = body.Update.TablePos
		alias = body.Update.Alias
		dm.update = body.Update
	default:
		tableName, returning, versions = body.Delete.Table, body.Delete.Returning, deleteVersions
		tablePos = body.Delete.TablePos
		alias = body.Delete.Alias
		dm.delete = body.Delete
	}
	// A write through an updatable view targets its base table, and its RETURNING projects the
	// view's columns (views.md §15); a view that is not updatable is 55000. The CTE keeps the written
	// statement, which its execution retargets again.
	// The rewrite clears the database qualifier of a view target (views live in main); a base target
	// keeps its own, so a qualified attachment table resolves in its database.
	var vw *viewWrite
	var targetDB *string
	var err error
	switch {
	case body.Insert != nil:
		var ins *insert
		ins, vw, err = db.rewriteInsertTarget(body.Insert)
		if err == nil {
			targetDB = ins.DB
		}
	case body.Update != nil:
		var upd *update
		upd, vw, err = db.rewriteUpdateTarget(body.Update)
		if err == nil {
			targetDB = upd.DB
		}
	default:
		var del *deleteStmt
		del, vw, err = db.rewriteDeleteTarget(body.Delete)
		if err == nil {
			targetDB = del.DB
		}
	}
	if err != nil {
		return nil, nil, err
	}
	target := tableName
	if vw != nil {
		target = vw.table
	}
	if err := db.checkTableQualifier(targetDB, target); err != nil {
		return nil, nil, atTarget(err, tablePos)
	}
	tdef, ok := db.lkpTableScoped(targetDB, target) // a bare name is temp-first (temp-tables.md §3)
	if !ok {
		return nil, nil, newError(UndefinedTable, "table does not exist: "+tableName).withPosition(int32(tablePos))
	}
	if returning == nil {
		dm.noReturning = true
		table, err := cteSyntheticTableCols(lname, nil, nil, nil, nil, rename)
		if err != nil {
			return nil, nil, err
		}
		return table, dm, nil
	}
	s, err := returningScope(db, tdef, versions, returning, vw, alias)
	if err != nil {
		return nil, nil, err
	}
	s.ctes = bindings
	_, names, types, derivs, typmods, err := resolveProjections(s, returning.Items, &aggCtx{collecting: false}, ptypes)
	if err != nil {
		return nil, nil, err
	}
	table, err := cteSyntheticTableCols(lname, names, types, derivs, typmods, rename)
	if err != nil {
		return nil, nil, err
	}
	return table, dm, nil
}

// runWith runs a pure-query WITH (spec/design/cte.md) — the path for a WITH with no data-modifying
// part (a data-modifying WITH goes through executeWithDml). (1) PLAN every CTE binding against the
// prefix; (2) plan the main body with all bindings visible; (3) decide each CTE's mode from its
// reference count + [NOT] MATERIALIZED hint; (4) MATERIALIZE each referenced materialized CTE once,
// in list order (a later body sees the earlier buffers); (5) fold + EXECUTE the main body with the
// CTE context. Cost composes like set operations — a sum of the parts.
func (db *engine) runWith(wq *withQuery, params []Value) (selectResult, error) {
	return db.runWithDeferred(wq, params, nil)
}

// The sole expanded input accounts for every persistent relation in this WITH.
// Keep the plan immutable. Per-run buffers and charges live on the cursor.
type cachedWith struct {
	withPlan
	core     *sharedCore
	inputs   []estimatorInputSignature
	producer *selectPlan
}

// planTopWith constructs a fresh plan without executing any part of it.
// A deferred cursor can also use this plan for the output metadata.
func (db *engine) planTopWith(wq *withQuery, ptypes *paramTypes) (*withPlan, error) {
	bodyQ := wq.Body.AsQuery()
	primary := ctePrimary{body: &wq.Body}
	// A single direct reference plans this producer at the reference. Its
	// definition needs only output metadata, so don't run join search twice.
	direct := false
	if len(wq.Ctes) == 1 && !wq.Recursive && bodyQ.Select != nil && (wq.Ctes[0].Materialized == nil || !*wq.Ctes[0].Materialized) {
		t := bodyQ.Select.From
		direct = t != nil && !t.IsFunc && t.DB == nil && t.Name == wq.Ctes[0].Name &&
			cteInlineCandidates(wq.Ctes, []int{0}, primary)[0]
	}
	ptypes.metadataOnly = direct
	bindings, err := db.planCteBindings(wq.Ctes, wq.Recursive, nil, nil, ptypes, primary)
	ptypes.metadataOnly = false
	if err != nil {
		return nil, err
	}
	plan, err := db.planQuery(*bodyQ, nil, bindings, ptypes)
	if err != nil {
		return nil, err
	}
	return &withPlan{bindings: bindings, body: plan}, nil
}

func (db *engine) runWithDeferred(wq *withQuery, params []Value, capture *[]PlanNode) (selectResult, error) {
	planning := db.beginPlanning()
	defer planning.end()
	ptypes := &paramTypes{}
	wp, err := db.planTopWith(wq, ptypes)
	if err != nil {
		return selectResult{}, err
	}
	ptys, err := ptypes.finalize()
	if err != nil {
		return selectResult{}, err
	}
	bound, err := bindParams(params, ptys, db.inputZone())
	if err != nil {
		return selectResult{}, err
	}
	if planning.bind(bound) {
		if wp, err = db.planTopWith(wq, &paramTypes{}); err != nil {
			return selectResult{}, err
		}
	}
	return db.execTopWith(wp, bound, capture)
}

// execTopWith consumes a private plan. Unlike a prepared cache hit, the
// bindings and the main body may still need execution-local folds.
func (db *engine) execTopWith(wp *withPlan, bound []Value, capture *[]PlanNode) (selectResult, error) {
	bindings := wp.bindings
	if err := db.foldUncorrelatedInBindings(bindings, bound); err != nil {
		return selectResult{}, err
	}
	wp.modes = cteModes(bindings)
	if capture != nil {
		*capture = db.capturePlan(queryPlan{with: wp})
	}
	buffers, totalCost, err := db.materializeCtes(bindings, wp.modes, bound, cteCtx{}, nil)
	if err != nil {
		return selectResult{}, err
	}

	// (5) Fold + execute the main body against the full CTE context.
	ctx := topLevelCteCtx(wp.modes, bindings, buffers)
	var subqueryCost int64
	if err := db.foldUncorrelatedInPlan(&wp.body, bound, ctx, &subqueryCost); err != nil {
		return selectResult{}, err
	}
	r, err := db.execQueryPlan(&wp.body, nil, bound, ctx)
	if err != nil {
		return selectResult{}, err
	}
	releaseCteBuffers(db.session.queryAccount(), buffers)
	r.cost += subqueryCost + totalCost
	if err := db.guardWithCost(r.cost); err != nil {
		return selectResult{}, err
	}
	db.explainActual.recordParent("WITH", r.cost)
	return r, nil
}

// Only the sole expanded base-table producer is eligible for reuse by
// another cursor. Publish after the first successful execution.
func (db *engine) cacheWith(wp *withPlan, fill *stmtCache, core *sharedCore) {
	if len(wp.bindings) != 1 || !wp.bindings[0].expanded || wp.body.sel == nil || len(wp.body.sel.rels) != 1 {
		return
	}
	rel := wp.body.sel.rels[0]
	if rel.cte == nil || *rel.cte != 0 || rel.derived == nil || rel.derived.sel == nil || !db.planCacheable(rel.derived.sel) {
		return
	}
	if inputs, ok := db.estimatorInputs(rel.derived.sel); ok {
		fill.with.Store(&cachedWith{withPlan: *wp, core: core, producer: rel.derived.sel, inputs: inputs})
	}
}

// Check combined WITH costs without charging the session a second time.
func (db *engine) guardWithCost(total int64) error {
	maxCost := db.session.maxCost
	if maxCost > 0 && total >= maxCost {
		return newError(CostLimitExceeded, fmt.Sprintf(
			"query exceeded the cost limit of %d (accrued %d)", maxCost, maxCost,
		))
	}
	return nil
}

// materializeCtes materializes each CTE once, in list order (spec/design/cte.md §3) — the shared loop
// for the pure-query and writable-CTE paths' query/recursive CTEs. A data-modifying CTE is NOT run
// here (the orchestrator runs it for its effect — executeWithDml); its buffer slot is left empty for
// the orchestrator to fill. Returns the filled buffers + the accrued materialization cost (a later
// body sees the earlier buffers). outer is the declaring WITH node's outer-row environment (nil at
// top level), the frame every body runs in (cte.md §7).
func (db *engine) materializeCtes(bindings []*cteBinding, modes []cteMode, bound []Value, inherited cteCtx, outer []storedRow) ([]relationBuffer, int64, error) {
	var totalCost int64
	buffers := make([]relationBuffer, 0, len(bindings))
	for i := range bindings {
		before := totalCost
		bodyVisible := bindings[i].refs > 0 || bindings[i].recursive != nil || bindings[i].isDml() || modes[i] == cteMaterialize
		var bodyMarker int64
		if bodyVisible {
			bodyMarker = 1
		}
		db.explainActual.record("@cte-body "+bindings[i].name, bodyMarker)
		var buf relationBuffer
		switch {
		case bindings[i].recursive != nil:
			b, err := db.materializeRecursive(i, bindings[i].recursive, modes, bindings, buffers, bound, inherited, outer, &totalCost)
			if err != nil {
				return nil, 0, err
			}
			buf.rows = b
		case bindings[i].isDml():
			// A data-modifying CTE's buffer is filled by the orchestrator, not here.
		case modes[i] == cteMaterialize:
			ctx := inherited.extend(outer, modes[:i], bindings[:i], buffers)
			cplan := bindings[i].plan
			r, cost, err := db.execRelation(&cplan, outer, bound, ctx, true)
			if err != nil {
				return nil, 0, err
			}
			totalCost += cost
			buf = r
		}
		if err := db.guardWithCost(totalCost); err != nil {
			return nil, 0, err
		}
		buffers = append(buffers, buf)
		if p := db.explainActual; p != nil {
			node := "CTE " + bindings[i].name
			p.recordParent(node, totalCost-before)
			if modes[i] == cteMaterialize {
				p.output(node, int64(buffers[i].count()))
			}
		}
	}
	return buffers, totalCost, nil
}

// materializeRecursive materializes a RECURSIVE CTE by iterating to a fixpoint — the PostgreSQL
// working-table method (spec/design/recursive-cte.md §4). rt is the recursive term (which references
// this CTE, index ci); the anchor is bindings[ci].plan. priorBuffers are the earlier CTEs'
// materialized rows (visible to both terms). totalCost accrues every term evaluation's cost and gates
// the per-statement ceiling between iterations, so a non-terminating recursion of cheap iterations
// still aborts 54P01 at the identical accrued cost in every core (recursive-cte.md §5). outer is the
// declaring WITH node's outer-row environment (nil at top level), the frame both terms run in (cte.md
// §7).
func (db *engine) materializeRecursive(ci int, rt *recursiveTerm,
	modes []cteMode, bindings []*cteBinding, priorBuffers []relationBuffer, params []Value, inherited cteCtx, outer []storedRow, totalCost *int64,
) ([]storedRow, error) {
	anchorPlan := &bindings[ci].plan
	anchorTypes := anchorPlan.columnTypes()
	rhsTypes := rt.plan.columnTypes()

	// Evaluate the anchor: its rows seed both the result and the first working table.
	ctx0 := inherited.extend(outer, modes[:ci], bindings[:ci], priorBuffers)
	ar, err := db.execQueryPlan(anchorPlan, outer, params, ctx0)
	if err != nil {
		return nil, err
	}
	*totalCost += ar.cost
	if err := db.guardWithCost(*totalCost); err != nil {
		return nil, err
	}
	anchorRows := ar.rows
	// SEARCH / CYCLE: each anchor row gets its added columns (recursive-cte.md §9).
	if sc := rt.searchCycle; sc != nil {
		rows, cost, err := db.searchCycleRows(sc, sc.anchor, nil, anchorRows, params, outer)
		if err != nil {
			return nil, err
		}
		*totalCost += cost
		if err := db.guardWithCost(*totalCost); err != nil {
			return nil, err
		}
		anchorRows = rows
	}

	// For UNION (distinct) a seen set drops rows duplicating any already-emitted row, keyed by the
	// NULL-safe distinctRowKey the set operators use.
	seen := newKeyMap[struct{}]()
	// chargeKeys charges a UNION row's columns as hash_key before its duplicate check (cost.md §3
	// "sort_key / hash_key"); UNION ALL builds no table. The charge lands on its own meter, which
	// feeds the session's lifetime total, and in totalCost, which the statement ceiling guards.
	keyMeter := db.session.newMeter()
	chargeKeys := func(row storedRow) error {
		if rt.unionAll {
			return nil
		}
		var units int64
		for _, v := range row {
			units += costs.HashKey * hashWork(memPayloadBytes(v))
		}
		if units == 0 {
			return nil
		}
		keyMeter.Charge(units)
		*totalCost += units
		if err := db.guardWithCost(*totalCost); err != nil {
			return err
		}
		return keyMeter.Guard()
	}
	keep := func(row storedRow) bool {
		if rt.unionAll {
			return true
		}
		return seen.add(makeRowKey(row), struct{}{})
	}
	// Query-memory row accounting (memory.md §5): each term's result is charged by its own execution;
	// a kept row's result copy is admitted, a duplicate is released, and a consumed working table is
	// released when the next iteration replaces it.
	acct := db.session.queryAccount()
	// The UNION dedup set is operator state (memory.md §6.2): an entry per kept row, reserved before
	// its result copy, returned when the recursive CTE completes.
	seenCharge := newStateCharge(acct)
	defer seenCharge.releaseAll()
	var result, working []storedRow
	for _, row := range anchorRows {
		if err := chargeKeys(row); err != nil {
			return nil, err
		}
		if keep(row) {
			if !rt.unionAll && seenCharge.active() {
				if err := seenCharge.reserveDirect(memEntryBytes(row)); err != nil {
					return nil, err
				}
			}
			if err := acct.admitRow(row); err != nil {
				return nil, err
			}
			result = append(result, row)
			working = append(working, row)
		} else {
			acct.releaseRow(row)
		}
	}

	// The recursive term scans the WORKING table through the CTE's own buffer slot (ci); the earlier
	// CTEs keep their full buffers. Build the buffer vec once and swap slot ci per iteration. The copy
	// of the earlier buffers is itself a row buffer.
	rhsBuffers := make([]relationBuffer, ci+1)
	copy(rhsBuffers, priorBuffers)
	for _, buf := range priorBuffers {
		if err := acct.reserve(buf.bytes(acct)); err != nil {
			return nil, err
		}
	}

	cancelMeter := db.session.newMeter()
	for len(working) > 0 {
		if err := cancelMeter.PollStep(); err != nil {
			return nil, err
		}
		acct.release(rhsBuffers[ci].bytes(acct))
		rhsBuffers[ci].rows = working
		working = nil
		ctx := inherited.extend(outer, modes[:ci+1], bindings[:ci+1], rhsBuffers)
		cplan := rt.plan
		rr, err := db.execQueryPlan(&cplan, outer, params, ctx)
		if err != nil {
			return nil, err
		}
		*totalCost += rr.cost
		if err := db.guardWithCost(*totalCost); err != nil {
			return nil, err
		}
		before := measureRows(acct, rr.rows)
		// The recursive term's conversions to the anchor's types, as a set-operation arm's: a host
		// cast charges on a meter that starts from the statement's accrued cost, so its guard sees
		// the whole statement.
		if rt.convert != nil {
			var reg *hostRegistry
			if db.session.env != nil {
				reg = db.hostRegistry()
			}
			env := &evalEnv{exec: db, params: params, outer: outer, rng: db.session.statementRng(), ctes: ctx}
			meter := db.session.newMeter()
			meter.Accrued = *totalCost
			if err := applySetopConverts(reg, rt.convert, rr.rows, env, meter); err != nil {
				return nil, err
			}
			*totalCost = meter.Accrued
		}
		if err := coerceSetopRows(rr.rows, rhsTypes, anchorTypes); err != nil {
			return nil, err
		}
		if err := acct.reserve(measureRows(acct, rr.rows) - before); err != nil {
			return nil, err
		}
		// SEARCH / CYCLE: drop a row whose parent closed a cycle, then replace the carried parent
		// columns with the row's own (recursive-cte.md §9).
		if sc := rt.searchCycle; sc != nil {
			rows, cost, err := db.searchCycleRows(sc, sc.recursive, sc.filter, rr.rows, params, outer)
			if err != nil {
				return nil, err
			}
			*totalCost += cost
			if err := db.guardWithCost(*totalCost); err != nil {
				return nil, err
			}
			rr.rows = rows
		}
		for _, vrow := range rr.rows {
			row := storedRow(vrow)
			if err := chargeKeys(row); err != nil {
				return nil, err
			}
			if keep(row) {
				if !rt.unionAll && seenCharge.active() {
					if err := seenCharge.reserveDirect(memEntryBytes(row)); err != nil {
						return nil, err
					}
				}
				if err := acct.admitRow(row); err != nil {
					return nil, err
				}
				result = append(result, row)
				working = append(working, row)
			} else {
				acct.releaseRow(row)
			}
		}
	}
	for _, buf := range rhsBuffers {
		acct.release(buf.bytes(acct))
	}
	seenCharge.releaseAll()
	return result, nil
}

// releaseCteBuffers releases a WITH's CTE buffers, which die with the statement part that
// materialized them (memory.md §5.3) — essential for a nested WITH re-run per outer row.
func releaseCteBuffers(acct queryAccount, buffers []relationBuffer) {
	if acct.active() {
		for _, buf := range buffers {
			acct.release(buf.bytes(acct))
		}
	}
	// Later buffers may share earlier columns. Finish accounting for
	// every reference before returning any producer's private arrays.
	for _, buf := range buffers {
		if r := buf.native; r != nil && r.storage != nil {
			r.storage.release()
			r.storage = nil
		}
	}
}

// executeWithDml runs a data-modifying WITH statement (spec/design/writable-cte.md): a WITH
// containing a data-modifying CTE and/or a data-modifying primary. It PINS the pre-statement snapshot
// for every sub-statement's reads (§2 — so the parts cannot see each other's table writes; data
// crosses only via a CTE's RETURNING buffer), runs the parts in lexical order, and returns the
// primary's result. The whole statement is one all-or-nothing transaction — the autocommit (or block)
// wrapper publishes the accumulated working only if this returns nil error (§6).
func (db *engine) executeWithDml(wq *withQuery, params []Value) (outcome, error) {
	// Pin the pre-statement snapshot of every database domain (main, temp, each attachment). A write
	// statement runs with a transaction open (autocommit opened one), and nothing is written yet, so
	// each pin equals that domain's working state. Cleared on every exit path so the next statement
	// reads normally.
	db.session.readPin = db.captureReadPin()
	// Every foreign-key check waits for the end of the whole statement (§7), then runs against the
	// working state every sub-statement produced, in the order the checks were queued.
	db.session.fkStatementDefer = true
	out, err := db.runWithDml(wq, params)
	db.session.readPin = nil
	db.session.fkStatementDefer = false
	db.session.fkDeferredChecks = nil
	return out, err
}

// runWithDml is the body of executeWithDml, run under the read pin. Plans every CTE binding + the
// query primary, runs the data-modifying CTEs / materialized query CTEs in list order, then the
// primary — every read against the pin, every write into the transaction's working.
func (db *engine) runWithDml(wq *withQuery, params []Value) (outcome, error) {
	// Every part is planned before the values are bound; a probe that read one restarts the
	// statement with the values visible (estimator.md §6.1).
	planning := db.beginPlanning()
	defer planning.end()
	ptypes := &paramTypes{}
	// (1) Plan every CTE binding (query plans + data-modifying RETURNING schemas).
	bindings, err := db.planCteBindings(wq.Ctes, wq.Recursive, nil, nil, ptypes, ctePrimary{body: &wq.Body})
	if err != nil {
		return outcome{}, err
	}
	// (2) Plan a query primary now (to bump refs + surface resolution errors, incl. a 0A000 FROM
	//     reference to a no-RETURNING data-modifying CTE). A data-modifying primary is resolved and
	//     run later (it sees the bindings via the threaded context); its references are static-counted
	//     in (2b).
	var primaryPlan *queryPlan
	if q := wq.Body.AsQuery(); q != nil {
		p, perr := db.planQuery(*q, nil, bindings, ptypes)
		if perr != nil {
			return outcome{}, perr
		}
		primaryPlan = &p
	}
	// (2b) Add the references each NON-planned data-modifying part (a data-modifying CTE body, or a
	//      data-modifying primary) contributes to each binding, so the inline-vs-materialize decision
	//      is correct for a query CTE referenced only by a data-modifying part (§3). Query bodies / a
	//      query primary were already plan-counted in (1)/(2).
	byName := cteBindingsByName(bindings)
	for i := range wq.Ctes {
		if wq.Ctes[i].Body.IsDataModifying() {
			addDmlCteRefs(byName, &wq.Ctes[i].Body)
		}
	}
	if wq.Body.IsDataModifying() {
		addDmlCteRefs(byName, &wq.Body)
	}
	modes := cteModes(bindings)
	// (2c) Type the parameters of every data-modifying part into the statement's collection: each part
	//      resolves as it will run and stops at its bind point (stmtParams), so a $N is typed, and
	//      unifies, statement-wide (api.md §5) before anything executes.
	if err := db.typeDmlParts(&wq.Body, modes, bindings, ptypes); err != nil {
		return outcome{}, err
	}
	ptys, err := ptypes.finalize()
	if err != nil {
		return outcome{}, err
	}
	bound, err := bindParams(params, ptys, db.inputZone())
	if err != nil {
		return outcome{}, err
	}
	if planning.bind(bound) {
		var out outcome
		err := db.restartPlanning(bound, func() (err error) {
			out, err = db.runWithDml(wq, params)
			return err
		})
		return out, err
	}
	// Every data-modifying part takes the statement's bound values.
	prevParams := db.stmtParams
	db.stmtParams = &stmtParams{bound: bound}
	defer func() { db.stmtParams = prevParams }()
	if err := db.foldUncorrelatedInBindings(bindings, bound); err != nil {
		return outcome{}, err
	}

	// (3) Run each CTE in list order, filling its buffer. A data-modifying CTE executes for its effect
	//     + RETURNING buffer; the query/recursive CTEs use the shared materialize loop's logic.
	var totalCost int64
	buffers := make([]relationBuffer, 0, len(bindings))
	for i := range bindings {
		before := totalCost
		bodyVisible := bindings[i].refs > 0 || bindings[i].recursive != nil || bindings[i].isDml() || modes[i] == cteMaterialize
		var bodyMarker int64
		if bodyVisible {
			bodyMarker = 1
		}
		db.explainActual.record("@cte-body "+bindings[i].name, bodyMarker)
		var buf []storedRow
		switch {
		case bindings[i].recursive != nil:
			b, rerr := db.materializeRecursive(i, bindings[i].recursive, modes, bindings, buffers, bound, cteCtx{}, nil, &totalCost)
			if rerr != nil {
				return outcome{}, rerr
			}
			buf = b
		case bindings[i].isDml():
			ctx := topLevelCteCtx(modes[:i], bindings[:i], buffers)
			rows, cost, derr := db.execDmCte(i, bindings, bound, ctx)
			if derr != nil {
				return outcome{}, derr
			}
			totalCost += cost
			buf = rows
		case modes[i] == cteMaterialize:
			ctx := topLevelCteCtx(modes[:i], bindings[:i], buffers)
			cplan := bindings[i].plan
			r, rerr := db.execQueryPlan(&cplan, nil, bound, ctx)
			if rerr != nil {
				return outcome{}, rerr
			}
			totalCost += r.cost
			buf = rowsFromValues(r.rows)
		}
		if err := db.guardWithCost(totalCost); err != nil {
			return outcome{}, err
		}
		buffers = append(buffers, relationBuffer{rows: buf})
		if p := db.explainActual; p != nil {
			node := "CTE " + bindings[i].name
			p.recordParent(node, totalCost-before)
			if modes[i] == cteMaterialize {
				p.output(node, int64(buffers[i].count()))
			}
		}
	}

	// (4) Execute the primary against the full CTE context, adding the materialization cost.
	ctx := topLevelCteCtx(modes, bindings, buffers)
	var out outcome
	var mergeNode string
	switch {
	case wq.Body.AsQuery() != nil:
		var subqueryCost int64
		if err := db.foldUncorrelatedInPlan(primaryPlan, bound, ctx, &subqueryCost); err != nil {
			return outcome{}, err
		}
		r, rerr := db.execQueryPlan(primaryPlan, nil, bound, ctx)
		if rerr != nil {
			return outcome{}, rerr
		}
		out = outcome{
			Kind:        outcomeQuery,
			ColumnNames: r.columnNames,
			ColumnTypes: typeNames(r.columnTypes),
			Rows:        r.rows,
			Cost:        r.cost + subqueryCost,
		}
	case wq.Body.Insert != nil:
		out, err = db.executeInsert(wq.Body.Insert, params, ctx)
	case wq.Body.Update != nil:
		out, err = db.executeUpdate(wq.Body.Update, params, ctx)
	case wq.Body.Merge != nil:
		mergeNode = db.mergeNode(wq.Body.Merge)
		out, err = db.executeMerge(wq.Body.Merge, params, ctx)
	default:
		out, err = db.executeDelete(wq.Body.Delete, params, ctx)
	}
	if err != nil {
		return outcome{}, err
	}
	switch {
	case wq.Body.Insert != nil:
		db.explainActual.record("Insert "+wq.Body.Insert.Table, out.Cost)
	case wq.Body.Update != nil:
		db.explainActual.record("Update "+wq.Body.Update.Table, out.Cost)
	case wq.Body.Delete != nil:
		db.explainActual.record("Delete "+wq.Body.Delete.Table, out.Cost)
	case wq.Body.Merge != nil:
		db.explainActual.record(mergeNode, out.Cost)
	}
	// (5) Settle every foreign-key check the parts queued, against the end state of the whole
	//     statement (§7). A parent-side reverse match is metered (constraints.md §6.11).
	if err := db.guardWithCost(totalCost + out.Cost); err != nil {
		return outcome{}, err
	}
	fkMeter := db.session.newMeter()
	if err := db.flushFkDeferredChecks(fkMeter); err != nil {
		return outcome{}, err
	}
	releaseCteBuffers(db.session.queryAccount(), buffers)
	out = addOutcomeCost(out, totalCost+fkMeter.Accrued)
	if err := db.guardWithCost(out.Cost); err != nil {
		return outcome{}, err
	}
	db.explainActual.recordParent("WITH", out.Cost)
	return out, nil
}

// typeDmlParts types each data-modifying CTE, then the primary write (also a standalone DML
// statement for EXPLAIN). Each resolves against the bindings before it, merges its parameter
// types into ptypes and stops before executing.
func (db *engine) typeDmlParts(body *cteBody, modes []cteMode, bindings []*cteBinding, ptypes *paramTypes) error {
	// Typing discards the write plans. Reserve any inline expansion for the real plan.
	expansionOff := db.cteExpansionOff
	db.cteExpansionOff = true
	defer func() { db.cteExpansionOff = expansionOff }()
	prev := db.stmtParams
	db.stmtParams = &stmtParams{typing: ptypes}
	defer func() { db.stmtParams = prev }()
	buffers := make([]relationBuffer, len(bindings))
	// Every part stops at its bind point; one that returned without reaching it would have run.
	typed := func(err error) error {
		if err == nil {
			panic("a data-modifying part ran during parameter typing")
		}
		if errors.Is(err, errParamsTyped) {
			return nil
		}
		return err
	}
	for i := range bindings {
		if !bindings[i].isDml() {
			continue
		}
		dm := bindings[i].dm
		ctx := topLevelCteCtx(modes[:i], bindings[:i], buffers[:i])
		var err error
		switch {
		case dm.insert != nil:
			_, err = db.executeInsert(dm.insert, nil, ctx)
		case dm.update != nil:
			_, err = db.executeUpdate(dm.update, nil, ctx)
		case dm.merge != nil:
			_, err = db.executeMerge(dm.merge, nil, ctx)
		default:
			_, err = db.executeDelete(dm.delete, nil, ctx)
		}
		if err := typed(err); err != nil {
			return err
		}
	}
	if !body.IsDataModifying() {
		return nil // a query primary was planned into ptypes already
	}
	ctx := topLevelCteCtx(modes, bindings, buffers)
	var err error
	switch {
	case body.Insert != nil:
		_, err = db.executeInsert(body.Insert, nil, ctx)
	case body.Update != nil:
		_, err = db.executeUpdate(body.Update, nil, ctx)
	case body.Merge != nil:
		_, err = db.executeMerge(body.Merge, nil, ctx)
	case body.Delete != nil:
		_, err = db.executeDelete(body.Delete, nil, ctx)
	}
	return typed(err)
}

// execDmCte executes a data-modifying CTE (spec/design/writable-cte.md §3): run the INSERT/UPDATE/
// DELETE at binding i for its effect, with the earlier bindings/buffers in scope (so its inner
// queries may reference an earlier CTE), and return its RETURNING rows (the buffer the later parts
// scan) + its cost. A body with no RETURNING runs for its effect and buffers no rows.
func (db *engine) execDmCte(i int, bindings []*cteBinding, params []Value, ctx cteCtx) ([]storedRow, int64, error) {
	dm := bindings[i].dm
	var out outcome
	var err error
	var mergeNode string
	switch {
	case dm.insert != nil:
		out, err = db.executeInsert(dm.insert, params, ctx)
	case dm.update != nil:
		out, err = db.executeUpdate(dm.update, params, ctx)
	case dm.merge != nil:
		mergeNode = db.mergeNode(dm.merge)
		out, err = db.executeMerge(dm.merge, params, ctx)
	default:
		out, err = db.executeDelete(dm.delete, params, ctx)
	}
	if err != nil {
		return nil, 0, err
	}
	switch {
	case dm.insert != nil:
		db.explainActual.record("Insert "+dm.insert.Table, out.Cost)
	case dm.update != nil:
		db.explainActual.record("Update "+dm.update.Table, out.Cost)
	case dm.merge != nil:
		db.explainActual.record(mergeNode, out.Cost)
	default:
		db.explainActual.record("Delete "+dm.delete.Table, out.Cost)
	}
	if out.Kind == outcomeQuery {
		return rowsFromValues(out.Rows), out.Cost, nil
	}
	return nil, out.Cost, nil
}

// === WITH RECURSIVE analysis (spec/design/recursive-cte.md) ==========================
//
// A WITH RECURSIVE CTE is recursive iff its body references its own name (anywhere, deep). A
// recursive CTE must take the well-formed shape `non_recursive_term UNION [ALL] recursive_term`
// with the self-reference appearing exactly once in the recursive term, in a position the
// context-carrying recursionWalk admits. These structural checks mirror PostgreSQL's
// checkWellFormedRecursion, run on the parsed AST before planning; the error surface is
// recursive-cte.md §6.

// analyzeRecursiveCte classifies a CTE body for WITH RECURSIVE (recursive-cte.md §6). It returns
// (false, _, nil) when the body does not reference name (an ordinary CTE, even under RECURSIVE);
// otherwise it validates the recursive shape and returns (true, unionAll, nil), or an error (42P19
// for a malformed recursion, 0A000 for a deferred shape).
func analyzeRecursiveCte(name string, body queryExpr, searchCycle bool, hosts *hostRegistry) (bool, bool, error) {
	if countSelfRefsQuery(body, name) == 0 {
		return false, false, nil
	}
	so := body.SetOp
	if so == nil || so.Op != setOpUnion {
		return false, false, newError(InvalidRecursion, fmt.Sprintf(
			"recursive query \"%s\" does not have the form non-recursive-term UNION [ALL] recursive-term", name,
		))
	}
	if len(so.OrderBy) > 0 {
		return false, false, newError(FeatureNotSupported, "ORDER BY in a recursive query is not implemented")
	}
	if so.Limit != nil || so.Offset != nil {
		return false, false, newError(FeatureNotSupported, "LIMIT in a recursive query is not implemented")
	}
	// The non-recursive (anchor) term — the UNION's left — must not reference the CTE; the
	// recursive term must reference it exactly once, in a valid position (PostgreSQL's
	// checkWellFormedRecursion, one context-carrying walk per term — recursive-cte.md §6).
	anchorWalk := &recursionWalk{name: name, hosts: hosts}
	if err := anchorWalk.query(so.Lhs, recursionNonRecursiveTerm, nil); err != nil {
		return false, false, err
	}
	// SEARCH / CYCLE need each side of the UNION to be one SELECT (PostgreSQL's messages and codes).
	if searchCycle {
		if so.Lhs.SetOp != nil {
			return false, false, newError(FeatureNotSupported,
				"with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT")
		}
		if so.Rhs.SetOp != nil {
			return false, false, newError(SyntaxError,
				"with a SEARCH or CYCLE clause, the right side of the UNION must be a SELECT")
		}
	}
	walk := &recursionWalk{name: name, hosts: hosts}
	if err := walk.query(so.Rhs, recursionOk, nil); err != nil {
		return false, false, err
	}
	// An aggregate in the query level that reads the self-reference directly is rejected after the
	// structural walk (PostgreSQL's parse-analysis check, which follows it).
	if walk.aggregateLevel {
		return false, false, newError(InvalidRecursion,
			"aggregate functions are not allowed in a recursive query's recursive term")
	}
	// SEARCH / CYCLE carry their columns through the self-reference, which must therefore be a
	// relation of the right-hand SELECT's own FROM (PostgreSQL's rewriter check, after analysis).
	if searchCycle && searchCycleSelect(so.Rhs, name) == nil {
		return false, false, newError(FeatureNotSupported, fmt.Sprintf(
			"with a SEARCH or CYCLE clause, the recursive reference to WITH query \"%s\" must be at the top level of its right-hand SELECT", name))
	}
	return true, so.All, nil
}

// searchCycleSelect returns the SELECT whose own FROM / JOIN list holds the self-reference to name in
// a SEARCH / CYCLE recursive term (recursive-cte.md §9): the term itself, or the body of a WITH
// wrapping it whose list does not shadow name. nil when the reference sits anywhere deeper.
func searchCycleSelect(term queryExpr, name string) *selectStmt {
	switch {
	case term.Select != nil:
		for _, t := range fromRelations(term.Select) {
			if isPlainRelation(t) && t.Name == name {
				return term.Select
			}
		}
	case term.With != nil:
		for _, c := range term.With.Ctes {
			if c.Name == name {
				return nil
			}
		}
		return searchCycleSelect(*term.With.Body, name)
	}
	return nil
}

// recursionContext is where a recursive self-reference sits during a recursionWalk — PostgreSQL's
// RecursionContext. Only recursionOk admits it; each other context is its own 42P19 message.
type recursionContext int

const (
	recursionOk recursionContext = iota
	recursionNonRecursiveTerm
	recursionSublink
	recursionOuterJoin
	recursionIntersect
	recursionExcept
)

// recursionWalk is one walk of a recursive CTE's term for self-references (PostgreSQL's
// checkWellFormedRecursionWalker, recursive-cte.md §6). A reference in a disallowed context is that
// context's 42P19; a second reference in an allowed one is "must not appear more than once". The
// walk visits a SELECT's parts in PostgreSQL's order — the select list, then the FROM items (each
// join's right operand followed by its ON), then WHERE, GROUP BY, HAVING — so the first offending
// reference is the one PostgreSQL reports.
type recursionWalk struct {
	name string
	// hosts is the environment's host registry, so a host aggregate counts as an aggregate.
	hosts *hostRegistry
	refs  int
	// aggregateLevel is whether the SELECT that reads the self-reference directly has an aggregate.
	aggregateLevel bool
}

func (w *recursionWalk) referenceError(ctx recursionContext) error {
	name := w.name
	var msg string
	switch ctx {
	case recursionNonRecursiveTerm:
		msg = fmt.Sprintf("recursive reference to query \"%s\" must not appear within its non-recursive term", name)
	case recursionSublink:
		msg = fmt.Sprintf("recursive reference to query \"%s\" must not appear within a subquery", name)
	case recursionOuterJoin:
		msg = fmt.Sprintf("recursive reference to query \"%s\" must not appear within an outer join", name)
	case recursionIntersect:
		msg = fmt.Sprintf("recursive reference to query \"%s\" must not appear within INTERSECT", name)
	case recursionExcept:
		msg = fmt.Sprintf("recursive reference to query \"%s\" must not appear within EXCEPT", name)
	default:
		msg = fmt.Sprintf("recursive reference to query \"%s\" must not appear more than once", name)
	}
	return newError(InvalidRecursion, msg)
}

// visitor is the single-name visitor for the sublink walks, masked when an inner WITH shadows the
// CTE's name.
func (w *recursionWalk) visitor(shadowed []string) cteRefVisitor {
	visit := matchCteName(w.name)
	if slices.Contains(shadowed, w.name) {
		visit = visit.shadow(w.name)
	}
	return visit
}

func (w *recursionWalk) query(qe queryExpr, ctx recursionContext, shadowed []string) error {
	switch {
	case qe.Select != nil:
		return w.selectStmt(qe.Select, ctx, shadowed)
	case qe.SetOp != nil:
		so := qe.SetOp
		// Under a disallowed context the operands inherit it; in an allowed one, INTERSECT ALL and
		// EXCEPT ALL disallow both operands, and EXCEPT always disallows its right.
		lhs, rhs := ctx, ctx
		if ctx == recursionOk {
			switch {
			case so.Op == setOpIntersect && so.All:
				lhs, rhs = recursionIntersect, recursionIntersect
			case so.Op == setOpExcept && so.All:
				lhs, rhs = recursionExcept, recursionExcept
			case so.Op == setOpExcept:
				lhs, rhs = recursionOk, recursionExcept
			}
		}
		if err := w.query(so.Lhs, lhs, shadowed); err != nil {
			return err
		}
		return w.query(so.Rhs, rhs, shadowed)
	default:
		we := qe.With
		// An inner WITH's names shadow the CTE: a RECURSIVE list's for every body, a plain list's
		// for the bodies after each and the main query (cte.md §7).
		inner := append([]string{}, shadowed...)
		if we.Recursive {
			for i := range we.Ctes {
				inner = append(inner, we.Ctes[i].Name)
			}
		}
		for i := range we.Ctes {
			c := &we.Ctes[i]
			if q := c.Body.AsQuery(); q != nil {
				if err := w.query(*q, ctx, inner); err != nil {
					return err
				}
			} else if cteRefsDml(&c.Body, w.visitor(inner)) > 0 {
				return w.referenceError(recursionSublink)
			}
			if !we.Recursive {
				inner = append(inner, c.Name)
			}
		}
		return w.query(*we.Body, ctx, inner)
	}
}

func (w *recursionWalk) selectStmt(s *selectStmt, ctx recursionContext, shadowed []string) error {
	visit := w.visitor(shadowed)
	if cteRefsOrderKeys(s.DistinctOn, visit) > 0 {
		return w.referenceError(recursionSublink)
	}
	if !s.Items.All {
		for i := range s.Items.Items {
			if err := w.expr(s.Items.Items[i].Expr, shadowed); err != nil {
				return err
			}
		}
	}
	// A LEFT join makes its right operand nullable, a RIGHT join everything to its left, a FULL join
	// both — the left-deep chain's outer-join contexts.
	rels := fromRelations(s)
	nullable := make([]bool, len(rels))
	for j := range s.Joins {
		right := j + 1
		switch s.Joins[j].Kind {
		case joinLeft:
			nullable[right] = true
		case joinRight:
			for i := 0; i < right; i++ {
				nullable[i] = true
			}
		case joinFull:
			for i := 0; i <= right; i++ {
				nullable[i] = true
			}
		}
	}
	for i, tref := range rels {
		relCtx := ctx
		if ctx == recursionOk && nullable[i] {
			relCtx = recursionOuterJoin
		}
		if err := w.tableRef(tref, relCtx, shadowed, s); err != nil {
			return err
		}
		if i > 0 && s.Joins[i-1].On != nil {
			if err := w.expr(*s.Joins[i-1].On, shadowed); err != nil {
				return err
			}
		}
	}
	if s.Filter != nil {
		if err := w.expr(*s.Filter, shadowed); err != nil {
			return err
		}
	}
	for i := range s.GroupBy {
		var exprs []exprNode
		s.GroupBy[i].forEachExpr(func(e *exprNode) {
			exprs = append(exprs, *e)
		})
		for _, e := range exprs {
			if err := w.expr(e, shadowed); err != nil {
				return err
			}
		}
	}
	if s.Having != nil {
		if err := w.expr(*s.Having, shadowed); err != nil {
			return err
		}
	}
	for i := range s.Windows {
		if cteRefsWindow(&s.Windows[i].Def, visit) > 0 {
			return w.referenceError(recursionSublink)
		}
	}
	if cteRefsOrderKeys(s.OrderBy, visit) > 0 {
		return w.referenceError(recursionSublink)
	}
	return nil
}

func (w *recursionWalk) tableRef(tref *tableRef, ctx recursionContext, shadowed []string, owner *selectStmt) error {
	if isPlainRelation(tref) {
		if tref.Name != w.name || slices.Contains(shadowed, tref.Name) {
			return nil
		}
		if ctx != recursionOk {
			return w.referenceError(ctx)
		}
		w.refs++
		if w.refs > 1 {
			return w.referenceError(recursionOk)
		}
		w.aggregateLevel = itemsHaveAggregate(owner.Items, w.hosts) || (owner.Having != nil && exprHasAggregate(*owner.Having, w.hosts))
		return nil
	}
	// A derived table shares the item's context. Every other source reaches the CTE
	// only through a sublink in an input expression.
	if tref.Subquery != nil {
		return w.query(*tref.Subquery, ctx, shadowed)
	}
	if cteRefsTableref(tref, w.visitor(shadowed)) > 0 {
		return w.referenceError(recursionSublink)
	}
	return nil
}

// expr checks an expression, which reaches the CTE only through a sublink, whose query is
// independent: any reference there is "within a subquery", whatever the enclosing context.
func (w *recursionWalk) expr(e exprNode, shadowed []string) error {
	if cteRefsExpr(e, w.visitor(shadowed)) > 0 {
		return w.referenceError(recursionSublink)
	}
	return nil
}

// recursiveCteOrder is the order a WITH RECURSIVE list is planned in (recursive-cte.md §3):
// PostgreSQL's topological sort, so a CTE may read one declared after it. Each CTE depends on every
// other CTE of the list its body names (a self-reference is recursion, not a dependency). Position by
// position, the first remaining CTE with no unplanned dependency is swapped into place; when none is
// left, the list has a cycle — mutual recursion, 0A000 as in PostgreSQL. A list without forward
// references keeps its order.
func recursiveCteOrder(ctes []cte) ([]int, error) {
	deps := make([]map[int]struct{}, len(ctes))
	for i := range ctes {
		set := map[int]struct{}{}
		cteRefsDml(&ctes[i].Body, func(ref string) int {
			for j := range ctes {
				if ctes[j].Name == ref {
					if j != i {
						set[j] = struct{}{}
					}
					break
				}
			}
			return 0
		})
		deps[i] = set
	}
	order := make([]int, len(ctes))
	for i := range order {
		order[i] = i
	}
	for i := range order {
		j := -1
		for k := i; k < len(order); k++ {
			if len(deps[order[k]]) == 0 {
				j = k
				break
			}
		}
		if j < 0 {
			return nil, newError(FeatureNotSupported, "mutual recursion between WITH items is not implemented")
		}
		order[i], order[j] = order[j], order[i]
		done := order[i]
		for _, k := range order[i+1:] {
			delete(deps[k], done)
		}
	}
	return order, nil
}

// cteRefVisitor is what the cteRefs* walkers do at each plain relation reference they reach: it
// receives the referenced name and returns that reference's contribution to the walk's count. Two
// visitors exist — matchCteName counts one name (the countSelfRefs* / countCteRefsDml wrappers), and
// cteRefCounts tallies every name in one pass (the tally the WITH planner uses so a list of n
// CTEs is counted in O(total size), not O(n × size) — one walk per body, not one per (body, name)).
type cteRefVisitor func(name string) int

// matchCteName is the single-name visitor: +1 per reference to name.
func matchCteName(name string) cteRefVisitor {
	return func(ref string) int {
		if ref == name {
			return 1
		}
		return 0
	}
}

// shadow masks name for the rest of a walk: a nested WITH that declares an inner CTE of that name
// shadows the outer binding for its later bodies and its main query (cte.md §7), so a reference to
// the name there is not a reference to the outer CTE.
func (v cteRefVisitor) shadow(name string) cteRefVisitor {
	return func(ref string) int {
		if ref == name {
			return 0
		}
		return v(ref)
	}
}

// cteRefCounts tallies every plain relation reference a walk reaches, by name (the multi-name
// visitor behind cteInlineCandidates).
type cteRefCounts map[string]int

func (c cteRefCounts) visit(name string) int {
	c[name]++
	return 0
}

// countSelfRefsQuery counts self-references to name anywhere in a query expression (deep — FROM
// relations at every nesting level plus expression sublinks).
func countSelfRefsQuery(qe queryExpr, name string) int {
	return cteRefsQuery(qe, matchCteName(name))
}

// countCteRefsDml counts references to CTE name reachable through a cte_body's inner queries (the
// writable-CTE analogue of countSelfRefsQuery, spec/design/writable-cte.md §3).
func countCteRefsDml(body *cteBody, name string) int {
	return cteRefsDml(body, matchCteName(name))
}

// A MATERIALIZED producer may run at its sole reader, behind a pushdown
// fence. Restrict this to a top-level, single-pass base scan (cte.md §3).
func singleReaderLimit(primary ctePrimary, name string, p *selectPlan) bool {
	if primary.body == nil || p == nil || p.isAgg || len(p.phys.relBounds) != 1 || !pipelineBlock(p) || !pipelineBase(p) {
		return false
	}
	q := primary.body.AsQuery()
	if q == nil || q.Select == nil {
		return false
	}
	s := q.Select
	return s.From != nil && s.From.Name == name && isPlainRelation(s.From) && !s.From.Lateral &&
		s.Limit != nil && !s.Distinct && len(s.OrderBy) == 0 && len(s.Joins) == 0 &&
		len(s.GroupBy) == 0 && s.Having == nil && countSelfRefsQuery(*q, name) == 1
}

// cteInlineCandidates counts the primary, then walks the bindings in reverse planning order
// (dependency order for WITH RECURSIVE, including forward references). Before counting a body,
// the tally holds exactly the references in the primary and later bodies (planner.md §3.4).
// One walk per part keeps this linear even for a long WITH list.
func cteInlineCandidates(ctes []cte, order []int, primary ctePrimary) []bool {
	counts := cteRefCounts{}
	if primary.body != nil {
		cteRefsDml(primary.body, counts.visit)
	} else {
		cteRefsQuery(*primary.query, counts.visit)
	}
	candidates := make([]bool, len(ctes))
	for pos := len(order) - 1; pos >= 0; pos-- {
		i := order[pos]
		c := &ctes[i]
		candidates[i] = counts[c.Name] == 1 && (c.Materialized == nil || !*c.Materialized)
		cteRefsDml(&c.Body, counts.visit)
	}
	return candidates
}

// addDmlCteRefs adds the references one NON-planned data-modifying part (a data-modifying CTE body,
// or a data-modifying primary) contributes to each binding it names (writable-cte.md §3), in one walk
// of the part: byName indexes the bindings (the WITH planner rejects a duplicate name).
func addDmlCteRefs(byName map[string]*cteBinding, body *cteBody) {
	counts := cteRefCounts{}
	cteRefsDml(body, counts.visit)
	for name, n := range counts {
		if b := byName[name]; b != nil {
			b.refs += n
		}
	}
}

// cteBindingsByName indexes bindings by name for addDmlCteRefs.
func cteBindingsByName(bindings []*cteBinding) map[string]*cteBinding {
	byName := make(map[string]*cteBinding, len(bindings))
	for _, b := range bindings {
		byName[b.name] = b
	}
	return byName
}

// cteRefsQuery walks the self-references anywhere in a query expression (deep — FROM relations at
// every nesting level plus expression sublinks), summing what visit returns for each.
func cteRefsQuery(qe queryExpr, visit cteRefVisitor) int {
	if qe.Select != nil {
		return cteRefsSelect(qe.Select, visit)
	}
	if qe.SetOp != nil {
		return cteRefsQuery(qe.SetOp.Lhs, visit) + cteRefsQuery(qe.SetOp.Rhs, visit)
	}
	// A nested WITH shadows inherited names for later bodies and its main query.
	// A RECURSIVE list shadows them throughout, including forward references.
	n := 0
	inner := visit
	if qe.With.Recursive {
		for i := range qe.With.Ctes {
			inner = inner.shadow(qe.With.Ctes[i].Name)
		}
	}
	for i := range qe.With.Ctes {
		n += cteRefsDml(&qe.With.Ctes[i].Body, inner)
		if !qe.With.Recursive {
			inner = inner.shadow(qe.With.Ctes[i].Name)
		}
	}
	n += cteRefsQuery(*qe.With.Body, inner)
	return n
}

// cteRefsSelect walks the self-references in a SELECT: its FROM relations (deep) plus all of its
// expressions' sublinks.
func cteRefsSelect(s *selectStmt, visit cteRefVisitor) int {
	n := 0
	if s.From != nil {
		n += cteRefsTableref(s.From, visit)
	}
	for i := range s.Joins {
		n += cteRefsTableref(&s.Joins[i].Table, visit)
	}
	// Walk in place. Even the common column-only case used to copy
	// every syntax node into a temporary slice for each reference count.
	for i := range s.Items.Items {
		n += cteRefsExpr(s.Items.Items[i].Expr, visit)
	}
	if s.Filter != nil {
		n += cteRefsExpr(*s.Filter, visit)
	}
	for i := range s.GroupBy {
		s.GroupBy[i].forEachExpr(func(e *exprNode) {
			n += cteRefsExpr(*e, visit)
		})
	}
	if s.Having != nil {
		n += cteRefsExpr(*s.Having, visit)
	}
	for i := range s.Joins {
		if on := s.Joins[i].On; on != nil {
			n += cteRefsExpr(*on, visit)
		}
	}
	n += cteRefsOrderKeys(s.DistinctOn, visit) + cteRefsOrderKeys(s.OrderBy, visit)
	for i := range s.Windows {
		n += cteRefsWindow(&s.Windows[i].Def, visit)
	}
	return n
}

func cteRefsOrderKeys(keys []orderKey, visit cteRefVisitor) int {
	n := 0
	for _, k := range keys {
		if k.Expr != nil {
			n += cteRefsExpr(*k.Expr, visit)
		}
	}
	return n
}

func cteRefsWindow(w *windowDef, visit cteRefVisitor) int {
	n := 0
	for _, e := range w.Partition {
		n += cteRefsExpr(e, visit)
	}
	for _, k := range w.Order {
		n += cteRefsExpr(k.Expr, visit)
	}
	if f := w.Frame; f != nil {
		for _, b := range []*frameBound{&f.Start, &f.End} {
			if b.Kind == framePreceding || b.Kind == frameFollowing {
				n += cteRefsExpr(b.Offset, visit)
			}
		}
	}
	return n
}

// cteRefsTableref walks the self-references reachable through one FROM relation: a plain table
// reference (visited by name), a derived-table subquery (recurse), or a table-function's / VALUES'
// argument exprs.
func cteRefsTableref(tref *tableRef, visit cteRefVisitor) int {
	if isPlainRelation(tref) {
		return visit(tref.Name)
	}
	n := 0
	if tref.Subquery != nil {
		n += cteRefsQuery(*tref.Subquery, visit)
	}
	if jt := tref.JsonTable; jt != nil {
		n += cteRefsExpr(*jt.Ctx, visit) + cteRefsExpr(*jt.Path, visit)
		for _, p := range jt.Passing {
			n += cteRefsExpr(p.Expr, visit)
		}
	}
	for _, a := range tref.Args {
		n += cteRefsExpr(*a, visit)
	}
	for _, row := range tref.Values {
		for _, e := range row {
			n += cteRefsExpr(*e, visit)
		}
	}
	return n
}

// cteRefsExpr walks the self-references inside an expression — only reachable through a sublink (a
// subquery is an independent query whose own FROM may reference the CTE). The walk is exhaustive
// (like exprHasAggregate).
func cteRefsExpr(e exprNode, visit cteRefVisitor) int {
	switch e.Kind {
	case exprScalarSubquery, exprArraySubquery, exprExists:
		return cteRefsQuery(*e.Subquery, visit)
	case exprInSubquery:
		return cteRefsExpr(e.InSubquery.Lhs, visit) + cteRefsQuery(e.InSubquery.Query, visit)
	case exprQuantifiedSubquery:
		return cteRefsExpr(e.QuantifiedSubquery.Lhs, visit) + cteRefsQuery(e.QuantifiedSubquery.Query, visit)
	case exprCast:
		return cteRefsExpr(e.Cast.Inner, visit)
	case exprExtract:
		return cteRefsExpr(e.Extract.Source, visit)
	case exprCollate:
		return cteRefsExpr(e.Collate.Inner, visit)
	case exprUnary:
		return cteRefsExpr(e.Unary.Operand, visit)
	case exprIsNull:
		return cteRefsExpr(e.IsNullOf.Operand, visit)
	case exprIsJson:
		return cteRefsExpr(e.IsJsonOf.Operand, visit)
	case exprIsBool:
		return cteRefsExpr(e.IsBoolOf.Operand, visit)
	case exprJsonCtor:
		return cteRefsExpr(e.JsonCtorOf.Operand, visit)
	case exprJsonExists:
		n := cteRefsExpr(e.JsonExists.Ctx, visit) + cteRefsExpr(e.JsonExists.Path, visit)
		for _, p := range e.JsonExists.Passing {
			n += cteRefsExpr(p.Expr, visit)
		}
		return n
	case exprJsonValue:
		n := cteRefsExpr(e.JSONValue.Ctx, visit) + cteRefsExpr(e.JSONValue.Path, visit)
		for _, p := range e.JSONValue.Passing {
			n += cteRefsExpr(p.Expr, visit)
		}
		return n
	case exprJsonQuery:
		n := cteRefsExpr(e.JsonQuery.Ctx, visit) + cteRefsExpr(e.JsonQuery.Path, visit)
		for _, p := range e.JsonQuery.Passing {
			n += cteRefsExpr(p.Expr, visit)
		}
		return n
	case exprBinary:
		return cteRefsExpr(e.Binary.Lhs, visit) + cteRefsExpr(e.Binary.Rhs, visit)
	case exprIsDistinct:
		return cteRefsExpr(e.IsDistinct.Lhs, visit) + cteRefsExpr(e.IsDistinct.Rhs, visit)
	case exprIn:
		n := cteRefsExpr(e.In.Lhs, visit)
		for _, x := range e.In.List {
			n += cteRefsExpr(x, visit)
		}
		return n
	case exprBetween:
		return cteRefsExpr(e.Between.Lhs, visit) + cteRefsExpr(e.Between.Lo, visit) + cteRefsExpr(e.Between.Hi, visit)
	case exprLike:
		return cteRefsExpr(e.Like.Lhs, visit) + cteRefsExpr(e.Like.Rhs, visit)
	case exprRegex:
		return cteRefsExpr(e.Regex.Lhs, visit) + cteRefsExpr(e.Regex.Rhs, visit)
	case exprCase:
		n := 0
		if e.Case.Operand != nil {
			n += cteRefsExpr(*e.Case.Operand, visit)
		}
		for _, w := range e.Case.Whens {
			n += cteRefsExpr(w.Cond, visit) + cteRefsExpr(w.Result, visit)
		}
		if e.Case.Els != nil {
			n += cteRefsExpr(*e.Case.Els, visit)
		}
		return n
	case exprCoalesce:
		n := 0
		for _, a := range e.Coalesce {
			n += cteRefsExpr(a, visit)
		}
		return n
	case exprGreatestLeast:
		n := 0
		for _, a := range e.GreatestLeast {
			n += cteRefsExpr(a, visit)
		}
		return n
	case exprNullIf:
		n := 0
		for _, a := range e.NullIf {
			n += cteRefsExpr(a, visit)
		}
		return n
	case exprFuncCall:
		n := 0
		for _, a := range e.FuncCall.Args {
			n += cteRefsExpr(*a, visit)
		}
		if e.FuncCall.Filter != nil {
			n += cteRefsExpr(*e.FuncCall.Filter, visit)
		}
		n += cteRefsOrderKeys(e.FuncCall.WithinGroup, visit) + cteRefsOrderKeys(e.FuncCall.AggOrder, visit)
		if e.FuncCall.Over != nil {
			n += cteRefsWindow(e.FuncCall.Over, visit)
		}
		return n
	case exprFieldAccess, exprFieldStar:
		return cteRefsExpr(*e.Base, visit)
	case exprQualifiedStar, exprStar:
		return 0 // a leaf relation reference — no sublink to recurse into

	case exprSubscript:
		n := cteRefsExpr(*e.Base, visit)
		for _, sp := range e.Subscripts {
			for _, x := range subscriptSpecExprs(sp) {
				n += cteRefsExpr(*x, visit)
			}
		}
		return n
	case exprRow, exprArray:
		n := 0
		for _, it := range e.RowItems {
			n += cteRefsExpr(it, visit)
		}
		return n
	case exprQuantified:
		return cteRefsExpr(e.Quantified.Lhs, visit) + cteRefsExpr(e.Quantified.Array, visit)
	default:
		return 0
	}
}

// withHasDml reports whether a WITH statement contains any data-modifying part — a data-modifying
// CTE body or a data-modifying primary (spec/design/writable-cte.md). Such a statement runs through
// the writable-CTE orchestrator (the read pin + lexical-order, all-or-nothing execution); a
// pure-query WITH keeps the runWith path.
func withHasDml(wq *withQuery) bool {
	if wq.Body.IsDataModifying() {
		return true
	}
	for i := range wq.Ctes {
		if wq.Ctes[i].Body.IsDataModifying() {
			return true
		}
	}
	return false
}

// cteModes returns each CTE binding's evaluation mode (spec/design/cte.md §3, writable-cte.md §3): a
// RECURSIVE or data-modifying CTE is ALWAYS materialized; otherwise a MATERIALIZED hint or ≥2
// references → Materialize, else Inline.
func cteModes(bindings []*cteBinding) []cteMode {
	modes := make([]cteMode, len(bindings))
	for i, b := range bindings {
		switch {
		case b.recursive != nil || b.isDml():
			modes[i] = cteMaterialize
		case b.expanded:
			// A body planned at its reference is inlined there (planner.md §3.4), even if the
			// static count missed a reference the planner then resolved.
			modes[i] = cteInline
		case b.hint != nil && *b.hint:
			modes[i] = cteMaterialize
		case b.hint != nil && !*b.hint:
			modes[i] = cteInline
		case b.refs >= 2:
			modes[i] = cteMaterialize
		default:
			modes[i] = cteInline
		}
		// A write planned after this decision must keep the filter on the buffer scan.
		if modes[i] == cteMaterialize {
			b.atReference = false
		}
	}
	return modes
}

// addOutcomeCost adds extra cost to an outcome (the writable-CTE orchestrator folds the
// materialization cost of the data-modifying / query CTEs into the primary's result —
// spec/design/writable-cte.md §8).
func addOutcomeCost(outcome outcome, extra int64) outcome {
	outcome.Cost += extra
	return outcome
}

// cteRefsDml walks the references reachable through a cte_body's inner queries — the writable-CTE
// analogue of cteRefsQuery (spec/design/writable-cte.md §3). A query body
// delegates to the query walker; a data-modifying body walks the references in its source query /
// WHERE / SET RHSs / ON CONFLICT / RETURNING sublinks. Used by the orchestrator to count the
// references a NON-planned data-modifying part contributes to the inline-vs-materialize decision.
func cteRefsDml(body *cteBody, visit cteRefVisitor) int {
	switch {
	case body.Query != nil:
		return cteRefsQuery(*body.Query, visit)
	case body.Insert != nil:
		ins := body.Insert
		n := 0
		if ins.Query != nil {
			n += cteRefsQuery(*ins.Query, visit)
		}
		// A VALUES expression slot may hold a sublink (grammar.md §16).
		for _, values := range ins.Rows {
			for _, v := range values {
				if v.IsExpr {
					n += cteRefsExpr(*v.Expr, visit)
				}
			}
		}
		if ins.OnConflict != nil && ins.OnConflict.DoUpdate {
			for i := range ins.OnConflict.Assignments {
				n += cteRefsExpr(ins.OnConflict.Assignments[i].Value, visit)
			}
			if ins.OnConflict.Filter != nil {
				n += cteRefsExpr(*ins.OnConflict.Filter, visit)
			}
		}
		return n + cteRefsReturning(ins.Returning, visit)
	case body.Update != nil:
		upd := body.Update
		n := 0
		for i := range upd.Assignments {
			n += cteRefsExpr(upd.Assignments[i].Value, visit)
		}
		if upd.Filter != nil {
			n += cteRefsExpr(*upd.Filter, visit)
		}
		return n + cteRefsReturning(upd.Returning, visit)
	case body.Merge != nil:
		m := body.Merge
		n := cteRefsQuery(m.Source, visit) + cteRefsExpr(m.On, visit)
		for ci := range m.Clauses {
			c := &m.Clauses[ci]
			if c.Condition != nil {
				n += cteRefsExpr(*c.Condition, visit)
			}
			for i := range c.Assignments {
				n += cteRefsExpr(c.Assignments[i].Value, visit)
			}
			for i := range c.Values {
				if !c.Values[i].IsDefault {
					n += cteRefsExpr(c.Values[i].Expr, visit)
				}
			}
		}
		return n + cteRefsReturning(m.Returning, visit)
	default:
		del := body.Delete
		n := 0
		if del.Filter != nil {
			n += cteRefsExpr(*del.Filter, visit)
		}
		return n + cteRefsReturning(del.Returning, visit)
	}
}

// cteRefsReturning walks the references in a RETURNING item list's sublinks (the star form
// RETURNING * has no expressions, so it contributes none).
func cteRefsReturning(returning *returningClause, visit cteRefVisitor) int {
	if returning == nil || returning.Items.All {
		return 0
	}
	n := 0
	for i := range returning.Items.Items {
		n += cteRefsExpr(returning.Items.Items[i].Expr, visit)
	}
	return n
}

// Only an unqualified table name can resolve to a CTE.
func isPlainRelation(tref *tableRef) bool {
	return tref.DB == nil && !tref.IsFunc && tref.Subquery == nil && tref.Values == nil && tref.JsonTable == nil
}

// fromRelations returns the FROM relations of a SELECT in left-deep order: From (if present) then
// each join's table.
func fromRelations(s *selectStmt) []*tableRef {
	rels := make([]*tableRef, 0, 1+len(s.Joins))
	if s.From != nil {
		rels = append(rels, s.From)
	}
	for i := range s.Joins {
		rels = append(rels, &s.Joins[i].Table)
	}
	return rels
}

// checkRecursiveColumnTypes checks a recursive CTE's column types (recursive-cte.md §2): the output
// types are FIXED by the non-recursive (anchor) term, and the recursive term's columns must be
// assignable to them — a literal adapts, an equal type passes, a WIDER type is 42804 (matching
// PostgreSQL). Mechanically each column of the two terms (anchorAST and recursiveAST) unifies
// exactly as a UNION of them would (unifySetopArms, so a bare string literal of the recursive term
// adapts as at any common-type site, types.md §5, and a host type unifies by host-types.md §5.3), and
// the result must EQUAL the anchor type; any widening of the anchor is the error. It returns the
// recursive term's per-column conversion to the anchor type (nil when no column converts), applied
// to each iteration's rows. An arity mismatch is 42601, like a plain UNION.
func (db *engine) checkRecursiveColumnTypes(anchorAST, recursiveAST queryExpr, anchor, recursive *queryPlan, name string, unionAll bool, carried int, parent *scope, ptypes *paramTypes) ([]setopConvert, error) {
	a := anchor.columnTypes()
	all := recursive.columnTypes()
	r := all[:len(all)-carried]
	if len(a) != len(r) {
		return nil, newError(SyntaxError, "each UNION query must have the same number of columns")
	}
	anchorAST, recursiveAST = withOutputItems(anchorAST, anchor), withOutputItems(recursiveAST, recursive)
	var convert []setopConvert
	for i := range a {
		// PostgreSQL reports a column the recursive term changes at the non-recursive term's column.
		atCol := int32(outputColumnLocation(anchorAST, i))
		unified, _, rc, err := db.unifySetopArms(setOpUnion, anchorAST, recursiveAST, i, a[i], r[i], parent, ptypes)
		if err != nil {
			return nil, err
		}
		// An anchor column converted to the common type (a bare literal beside a typed recursive
		// column) changed its type, so it is the error below.
		if rtName(unified) != rtName(a[i]) {
			return nil, newError(DatatypeMismatch, fmt.Sprintf(
				"recursive query \"%s\" column %d has type %s in non-recursive term but type %s overall",
				name, i+1, rtName(a[i]), rtName(unified),
			)).hinted(hintRecursiveTermType).withPosition(atCol)
		}
		if rc != (setopConvert{}) {
			if convert == nil {
				convert = make([]setopConvert, len(all))
			}
			convert[i] = rc
		}
		// The non-recursive term also fixed the column's typmod, so the overall common typmod must
		// equal it (PostgreSQL compares type and typmod — create-table-as.md §2).
		atMod := anchor.columnDecls()[i].typmod
		overallMod := commonTypmod([]typmod{atMod, recursive.columnDecls()[i].typmod})
		if !overallMod.equal(atMod) {
			return nil, newError(DatatypeMismatch, fmt.Sprintf(
				"recursive query \"%s\" column %d has type %s in non-recursive term but type %s overall",
				name, i+1, typmodTypeName(a[i], atMod), typmodTypeName(a[i], overallMod),
			)).hinted(hintRecursiveTermType).withPosition(atCol)
		}
		if !unionAll {
			if err := requireSetopEquality(a[i]); err != nil {
				return nil, err
			}
		}
		// The non-recursive term fixed the relation's collation, so the UNION's overall common
		// collation must equal it (PostgreSQL's recursive-CTE check, spec/design/collation.md §1): a
		// recursive term cannot re-collate a column. Mismatch is 42P21.
		if a[i].collatable() {
			ad := anchor.columnDerivs()[i]
			overall, err := commonCollation([]deriv{ad, recursive.columnDerivs()[i]}, unionAll)
			if err != nil {
				return nil, err
			}
			nonRec, all := collationIdentity(ad), collationIdentity(overall)
			if nonRec != all {
				return nil, newError(CollationMismatch, fmt.Sprintf(
					"recursive query \"%s\" column %d has collation \"%s\" in non-recursive term but collation \"%s\" overall",
					name, i+1, nonRec, all,
				)).hinted(hintRecursiveTermCollation).withPosition(atCol)
			}
		}
	}
	return convert, nil
}

// typmodTypeName is a resolved type's name with its typmod applied (decimal(10,2), varchar(5)), as a
// column of it would be declared.
func typmodTypeName(ty resolvedType, tm typmod) string {
	if ty.kind == rtArray && ty.elem != nil {
		return typmodTypeName(*ty.elem, tm) + "[]"
	}
	switch {
	case ty.kind == rtDecimal && tm.Decimal != nil:
		return fmt.Sprintf("decimal(%d,%d)", tm.Decimal.Precision, tm.Decimal.Scale)
	case ty.kind == rtText && tm.VarcharLen != nil:
		return fmt.Sprintf("varchar(%d)", *tm.VarcharLen)
	case ty.kind == rtBpchar && tm.VarcharLen != nil:
		return fmt.Sprintf("bpchar(%d)", *tm.VarcharLen)
	case ty.kind == rtHost && tm.Host != nil:
		return hostTypmodName(ty.host, tm.Host)
	default:
		return rtName(ty)
	}
}

// collationIdentity is the collation a derivation settles to, named as PostgreSQL reports it (the
// recursive-CTE check, spec/design/collation.md §1): a collation's name, default for no collation
// (PG's default collation — a literal's), (null) for a conflicted / indeterminate one (PG's
// InvalidOid).
func collationIdentity(d deriv) string {
	switch d.kind {
	case derivImplicit, derivExplicit:
		return d.name
	case derivIndeterminate, derivConflicted:
		return "(null)"
	default:
		return "default"
	}
}

// cteSyntheticTable builds the synthetic relation a CTE reference resolves against
// (spec/design/cte.md §2): one column per body output, named by the rename list (a count mismatch is
// 42P10) or the body's own output names, typed from the planned body. The relation has no primary
// key / constraints — it is read-only and its rows come from the CTE context, never a store. Each
// column carries its body output's collation derivation (spec/design/collation.md §1 "Derived
// relations").
func cteSyntheticTable(name string, plan *queryPlan, rename []string) (*catTable, error) {
	return cteSyntheticTableCols(name, plan.columnNames(), plan.columnTypes(), plan.columnDerivs(), plan.columnDecls(), rename)
}

// cteSyntheticTableCols is the shared core of cteSyntheticTable, over explicit body column names +
// types + collation derivations + typmods (nil = none for every column) — so a data-modifying CTE
// (whose "body output" is its RETURNING projection, not a queryPlan) builds its synthetic relation the
// same way (spec/design/writable-cte.md §1). Each column records its body output's typmod, so a
// reference to it keeps the typmod (spec/design/create-table-as.md §2).
func cteSyntheticTableCols(name string, bodyNames []string, bodyTypes []resolvedType, bodyDerivs []deriv, bodyTypmods []outputDecl, rename []string) (*catTable, error) {
	var colNames []string
	if rename != nil {
		// PostgreSQL allows FEWER aliases than the body has columns — the first len(rename) columns
		// take the aliases, the rest keep their body output names (a partial rename). Only MORE
		// aliases than columns is an error (42P10).
		if len(rename) > len(bodyTypes) {
			return nil, newError(InvalidColumnReference, fmt.Sprintf(
				"WITH query \"%s\" has %d columns available but %d columns specified",
				name, len(bodyTypes), len(rename),
			))
		}
		colNames = make([]string, len(bodyTypes))
		for i := range bodyTypes {
			if i < len(rename) {
				colNames[i] = rename[i]
			} else {
				colNames[i] = bodyNames[i]
			}
		}
	} else {
		colNames = append([]string(nil), bodyNames...)
	}
	columns := make([]catColumn, len(colNames))
	for i, n := range colNames {
		ty, err := typeFromResolved(bodyTypes[i])
		if err != nil {
			return nil, err
		}
		columns[i] = catColumn{Name: n, Type: ty}
		var d deriv
		if bodyDerivs != nil {
			d = bodyDerivs[i]
		}
		setSyntheticCollation(&columns[i], d)
		if bodyTypmods != nil {
			columns[i].Domain = bodyTypmods[i].domain
			columns[i].Decimal = bodyTypmods[i].Decimal
			columns[i].VarcharLen = bodyTypmods[i].VarcharLen
			columns[i].Temporal = bodyTypmods[i].Temporal
			columns[i].Type = withHostTypmod(columns[i].Type, bodyTypmods[i].Host)
		}
	}
	return &catTable{Name: name, Columns: columns}, nil
}

// setSyntheticCollation records a body output's collation derivation on its synthetic column
// (spec/design/collation.md §1 "Derived relations", PostgreSQL's rule): an implicit OR explicit body
// collation becomes the column's IMPLICIT collation (an outer reference is a plain column reference);
// any other body output has no collation and takes a neighbour's (PG's default). An indeterminate or
// conflicted body output has none either (PG's InvalidOid) — it still yields to a neighbour, but
// consuming it alone is 42P22.
func setSyntheticCollation(col *catColumn, d deriv) {
	switch d.kind {
	case derivImplicit, derivExplicit:
		if d.name != "C" {
			col.Collation = d.name
		}
	case derivIndeterminate, derivConflicted:
		col.CollationConflict = true
	default:
		col.NoCollation = true
	}
}

// typeFromResolved is the catalog Type for a resolved expression type — used to give a CTE's
// synthetic columns a Type (spec/design/cte.md). An untyped NULL column maps to text (PostgreSQL's
// unknown -> text rule). A decimal's per-column typmod is irrelevant for a read-only CTE column
// (values flow through unchanged), so it is dropped. An anonymous ROW(...) composite becomes a record
// Type carrying its field list (spec/design/composite.md §1).
func typeFromResolved(rt resolvedType) (dataType, error) {
	switch rt.kind {
	case rtInt:
		return scalarT(rt.intTy), nil
	case rtFloat32:
		return scalarT(scalarFloat32), nil
	case rtFloat64:
		return scalarT(scalarFloat64), nil
	case rtBool:
		return scalarT(scalarBool), nil
	case rtText, rtNull:
		return scalarT(scalarText), nil
	case rtBpchar:
		return scalarT(scalarBpchar), nil
	case rtDecimal:
		return scalarT(scalarDecimal), nil
	case rtComposite:
		if rt.comp != nil && rt.comp.named {
			return compositeT(rt.comp.name), nil
		}
		fields := make([]recordField, len(rt.comp.fields))
		for i, f := range rt.comp.fields {
			ft, err := typeFromResolved(f.ty)
			if err != nil {
				return dataType{}, err
			}
			fields[i] = recordField{Name: f.name, Type: ft}
		}
		return recordT(fields), nil
	case rtArray:
		elem, err := typeFromResolved(*rt.elem)
		if err != nil {
			return dataType{}, err
		}
		return arrayT(elem), nil
	case rtRange:
		elem, err := typeFromResolved(*rt.elem)
		if err != nil {
			return dataType{}, err
		}
		return rangeT(elem), nil
	case rtEnum:
		return enumT(rt.enum.Name), nil
	case rtHost:
		return hostT(rt.host), nil
	default:
		return dataType{}, newError(FeatureNotSupported, "unsupported CTE column type")
	}
}

// runQueryExpr runs a query expression to a selectResult — a lone SELECT via runSelect, or a set
// operation via runSetOp (recursively, so a chain `a UNION b INTERSECT c` evaluates as the parsed
// precedence tree).
// runQueryExpr is the top-level orchestrator (spec/design/grammar.md §26): PLAN the whole
// expression tree once against an empty scope chain (threading one paramTypes so $N inference is
// statement-wide), bind the parameters, then the foldUncorrelated pass executes each
// globally-uncorrelated subquery once and folds it to a constant (preserving the once-only cost),
// and finally EXECUTE against an empty outer-row environment. Correlated subqueries that survive
// the fold are re-executed per outer row by the evaluator.
func (db *engine) runQueryExpr(qe queryExpr, params []Value, capture *[]PlanNode) (selectResult, error) {
	planning := db.beginPlanning()
	defer planning.end()
	ptypes := &paramTypes{}
	plan, err := db.planQuery(qe, nil, nil, ptypes)
	if err != nil {
		return selectResult{}, err
	}
	ptys, err := ptypes.finalize()
	if err != nil {
		return selectResult{}, err
	}
	bound, err := bindParams(params, ptys, db.inputZone())
	if err != nil {
		return selectResult{}, err
	}
	// A plan that read a parameter's value is planned again with the bound values: the custom plan
	// (estimator.md §6.1).
	if planning.bind(bound) {
		if plan, err = db.planQuery(qe, nil, nil, &paramTypes{}); err != nil {
			return selectResult{}, err
		}
	}
	if capture != nil {
		*capture = db.capturePlan(plan)
	}
	var subqueryCost int64
	if err := db.foldUncorrelatedInPlan(&plan, bound, cteCtx{}, &subqueryCost); err != nil {
		return selectResult{}, err
	}
	r, err := db.execQueryPlan(&plan, nil, bound, cteCtx{})
	if err != nil {
		return selectResult{}, err
	}
	r.cost += subqueryCost
	return r, nil
}

// runSelect runs a lone SELECT — the entry point executeSelect and INSERT ... SELECT use.
func (db *engine) runSelect(sel *selectStmt, params []Value) (selectResult, error) {
	return db.runQueryExpr(queryExpr{Select: sel}, params, nil)
}

// runSetOp runs a set operation as a top-level statement.
func (db *engine) runSetOp(so *setOp, params []Value) (selectResult, error) {
	return db.runQueryExpr(queryExpr{SetOp: so}, params, nil)
}

// planQuery resolves a query expression into an owned queryPlan against the scope chain (parent
// = the enclosing query's scope, nil at top level). ctes are the statement's CTE bindings visible
// here (spec/design/cte.md §2), empty for a non-WITH statement. A subquery is planned here, once
// (§26).
func (db *engine) planQuery(qe queryExpr, parent *scope, ctes []*cteBinding, ptypes *paramTypes) (queryPlan, error) {
	if qe.Select != nil {
		sp, err := db.planSelect(qe.Select, parent, ctes, ptypes)
		if err != nil {
			return queryPlan{}, err
		}
		return queryPlan{sel: sp}, nil
	}
	if qe.With != nil {
		wp, err := db.planWithExpr(qe.With, parent, ctes, ptypes)
		if err != nil {
			return queryPlan{}, err
		}
		return queryPlan{with: wp}, nil
	}
	sop, err := db.planSetOp(qe.SetOp, parent, ctes, ptypes)
	if err != nil {
		return queryPlan{}, err
	}
	return queryPlan{setop: sop}, nil
}

// planWithExpr plans a nested `WITH … query_expr` (spec/design/cte.md §7) into a withPlan. Its CTEs
// inherit the enclosing bindings and shadow same-named bindings from their declaration onward. The
// inner main query and the CTE bodies are both planned against the enclosing parent (so a LATERAL
// derived-table body still correlates to its left siblings, and a CTE body may read an enclosing
// query level — PostgreSQL; it never sees the owning query's FROM). A data-modifying CTE here is rejected 0A000 — PostgreSQL restricts a DML-WITH to the top level.
func (db *engine) planWithExpr(we *withExpr, parent *scope, ctes []*cteBinding, ptypes *paramTypes) (*withPlan, error) {
	for i := range we.Ctes {
		if we.Ctes[i].Body.IsDataModifying() {
			return nil, newError(FeatureNotSupported,
				fmt.Sprintf("WITH clause containing a data-modifying statement (%s) is only supported at the top level", we.Ctes[i].Name))
		}
	}
	bindings, err := db.planCteBindings(we.Ctes, we.Recursive, ctes, parent, ptypes, ctePrimary{query: we.Body})
	if err != nil {
		return nil, err
	}
	visible := append(append([]*cteBinding{}, ctes...), bindings...)
	body, err := db.planQuery(*we.Body, parent, visible, ptypes)
	if err != nil {
		return nil, err
	}
	return &withPlan{bindings: bindings, modes: cteModes(bindings), body: body, inheritedLen: len(ctes)}, nil
}

// execQueryPlan executes a resolved plan against an outer-row environment (outer = the enclosing
// rows, innermost last; nil at top level) and the bound parameters. ctes is the per-statement CTE
// execution context (spec/design/cte.md §5), the zero cteCtx for a non-WITH statement.
func (db *engine) execQueryPlan(plan *queryPlan, outer []storedRow, params []Value, ctes cteCtx) (selectResult, error) {
	db.explainActual.beginFrame()
	defer db.explainActual.endFrame()
	if plan.sel != nil {
		return db.execSelectPlan(plan.sel, outer, params, ctes)
	}
	if plan.values != nil {
		return db.execValuesPlan(plan.values, outer, params, ctes)
	}
	if plan.with != nil {
		return db.execWithPlan(plan.with, outer, params, ctes)
	}
	if plan.setop.hasSetWindow() {
		if types := db.relationSchema(plan, &ctes); types != nil {
			return db.typedUnionResult(plan.setop, types, outer, params, ctes)
		}
	}
	return db.execSetOpPlan(plan.setop, outer, params, ctes)
}

// execHiddenQueryPlan executes an expression subquery whose operators are not rendered as separate
// EXPLAIN rows. Its returned cost still accrues into the containing visible operator checkpoint.
func (db *engine) execHiddenQueryPlan(plan *queryPlan, outer []storedRow, params []Value, ctes cteCtx) (relationBuffer, int64, error) {
	db.explainActual.beginFrame()
	defer db.explainActual.discardFrame()
	return db.execRelation(plan, outer, params, ctes, false)
}

// execWithPlan executes a nested WITH plan (spec/design/cte.md §7): retain the exact inherited
// prefix visible at plan time, materialize the local bindings once, layer them over that prefix, and
// run the inner body. The body still sees the outer row environment (so a
// LATERAL nested-WITH derived-table body correlates to its left siblings). The materialization cost
// folds into the body's cost — the same shape as the top-level runWith (cte.md §3).
func (db *engine) execWithPlan(wp *withPlan, outer []storedRow, params []Value, ctes cteCtx) (selectResult, error) {
	inherited := ctes.prefix(wp.inheritedLen)
	buffers, totalCost, err := db.materializeCtes(wp.bindings, wp.modes, params, inherited, outer)
	if err != nil {
		return selectResult{}, err
	}
	ctx := inherited.extend(outer, wp.modes, wp.bindings, buffers)
	r, err := db.execQueryPlan(&wp.body, outer, params, ctx)
	if err != nil {
		return selectResult{}, err
	}
	releaseCteBuffers(db.session.queryAccount(), buffers)
	r.cost += totalCost
	if err := db.guardWithCost(r.cost); err != nil {
		return selectResult{}, err
	}
	db.explainActual.recordParent("WITH", r.cost)
	return r, nil
}

// planSetOp plans a set operation (spec/design/grammar.md §25): plan both operands with the same
// parent scope, check arity + unify column types up front (so the 42601/42804 fire even over
// empty operands), and resolve the trailing ORDER BY by output column name.
func (db *engine) planSetOp(so *setOp, parent *scope, ctes []*cteBinding, ptypes *paramTypes) (*setOpPlan, error) {
	lhs, err := db.planQuery(so.Lhs, parent, ctes, ptypes)
	if err != nil {
		return nil, err
	}
	rhs, err := db.planQuery(so.Rhs, parent, ctes, ptypes)
	if err != nil {
		return nil, err
	}

	if len(lhs.columnTypes()) != len(rhs.columnTypes()) {
		return nil, newError(SyntaxError, fmt.Sprintf(
			"each %s query must have the same number of columns", setopName(so.Op),
		))
	}
	columnTypes := make([]resolvedType, len(lhs.columnTypes()))
	var lhsConvert, rhsConvert []setopConvert
	lhsAST, rhsAST := withOutputItems(so.Lhs, &lhs), withOutputItems(so.Rhs, &rhs)
	for i := range columnTypes {
		t, lc, rc, err := db.unifySetopArms(so.Op, lhsAST, rhsAST, i, lhs.columnTypes()[i], rhs.columnTypes()[i], parent, ptypes)
		if err != nil {
			return nil, err
		}
		columnTypes[i] = t
		if lc != (setopConvert{}) || rc != (setopConvert{}) {
			if lhsConvert == nil {
				lhsConvert, rhsConvert = make([]setopConvert, len(columnTypes)), make([]setopConvert, len(columnTypes))
			}
			lhsConvert[i], rhsConvert[i] = lc, rc
		}
	}
	// Every form but UNION ALL matches rows, so each column needs an equality operator (42883 for
	// json / jsonpath, as PostgreSQL).
	if so.Op != setOpUnion || !so.All {
		// PostgreSQL reports a missing equality operator at the left operand's column.
		for i, t := range columnTypes {
			if err := requireSetopEquality(t); err != nil {
				return nil, positionError(err, outputColumnLocation(lhsAST, i))
			}
		}
	}
	columnNames := lhs.columnNames()
	// Each text column's common collation (spec/design/collation.md §1 "Set operations",
	// PostgreSQL): an implicit conflict is 42P21 except under UNION ALL, whose column then has none
	// (42P22 only when consumed).
	noneOK := so.Op == setOpUnion && so.All
	columnDerivs := make([]deriv, len(columnTypes))
	for i, t := range columnTypes {
		if !t.collatable() {
			continue
		}
		d, err := commonCollation([]deriv{lhs.columnDerivs()[i], rhs.columnDerivs()[i]}, noneOK)
		if err != nil {
			return nil, err
		}
		columnDerivs[i] = d
	}
	// Each column keeps the operands' typmod when they agree (PostgreSQL's select_common_typmod,
	// create-table-as.md §2).
	columnDecls := make([]outputDecl, len(columnTypes))
	for i := range columnTypes {
		columnDecls[i] = commonOutputDecl([]outputDecl{lhs.columnDecls()[i], rhs.columnDecls()[i]})
	}

	order := make([]orderSlot, 0, len(so.OrderBy))
	for i := range so.OrderBy {
		key := &so.OrderBy[i]
		idx, err := resolveSetopOrderKey(key, columnNames)
		if err != nil {
			return nil, err
		}
		// An explicit COLLATE on a set-operation ORDER BY key (spec/design/collation.md §1): the
		// output column must be text (42804); the name resolves ("C", else loaded or 42704). Absent
		// one, a text key sorts by the column's common collation.
		var coll *compiledCollation
		if key.Collation == "" && columnTypes[idx].collatable() {
			if coll, err = resolveDeriv(db, columnDerivs[idx]); err != nil {
				return nil, err
			}
		} else if key.Collation != "" {
			if !columnTypes[idx].collatable() {
				return nil, typeError("collations are not supported by this column's type")
			}
			if coll, err = resolveCollationName(db, key.Collation); err != nil {
				return nil, err
			}
		}
		order = append(order, orderSlot{idx: idx, descending: key.Descending, nullsFirst: key.NullsFirst, collation: coll})
	}

	limit, offset, err := db.resolveRowCounts(so.Limit, so.Offset, ptypes)
	if err != nil {
		return nil, err
	}
	return &setOpPlan{
		op: so.Op, all: so.All, lhs: lhs, rhs: rhs,
		columnNames: columnNames, columnTypes: columnTypes, columnDerivs: columnDerivs, columnDecls: columnDecls,
		order: order, limit: limit, offset: offset, lhsConvert: lhsConvert, rhsConvert: rhsConvert,
	}, nil
}

// unifySetopArms unifies output column i of a set operation's arms — lhs and rhs, planned to the
// column types l and r — into the column's type, with each arm's conversion to it (zero for none):
// host-types.md §5.3 when a host-registered type or a bare string literal column takes part
// (unifyHostSetopColumn), else the built-in rule (grammar.md §25), a mismatch located at the right
// arm's column (PostgreSQL's select_common_type). A recursive CTE unifies its two terms by it too
// (recursive-cte.md §2).
func (db *engine) unifySetopArms(op setOpKind, lhs, rhs queryExpr, i int, l, r resolvedType, parent *scope, ptypes *paramTypes) (resolvedType, setopConvert, setopConvert, error) {
	// A host-registered type among the two columns unifies by select_common_type, each arm's
	// values converted to it at execution (host-types.md §5.3).
	if t, lc, rc, done, err := db.unifyHostSetopColumn(op, lhs, rhs, i, l, r, parent, ptypes); err != nil || done {
		return t, lc, rc, err
	}
	// A string-literal column facing a bpchar one adapts to bpchar (an unknown literal is skipped by
	// select_common_type — bpchar.md §5).
	if l.kind == rtText && r.kind == rtBpchar && outputColumnIsStringLiteral(lhs, i) {
		return r, setopConvert{}, setopConvert{}, nil
	}
	t, err := unifySetopColumn(l, r, op)
	if err != nil {
		return resolvedType{}, setopConvert{}, setopConvert{}, positionError(err, outputColumnLocation(rhs, i))
	}
	return t, setopConvert{}, setopConvert{}, nil
}

// unifyHostSetopColumn is host-types.md §5.3 for output column i of a set operation whose arms'
// column types are l and r: done=false when it does not apply (no host-registered type among them,
// and no bare string literal column read as the other arm's built-in type). Otherwise it returns
// the common type and each arm's conversion to it. A bare string literal column is unknown-typed
// and read by the common type's input; a failure is located at the arm's column.
func (db *engine) unifyHostSetopColumn(op setOpKind, lhs, rhs queryExpr, i int, l, r resolvedType, parent *scope, ptypes *paramTypes) (resolvedType, setopConvert, setopConvert, bool, error) {
	types := []resolvedType{l, r}
	literal := []bool{
		l.kind == rtText && outputColumnIsStringLiteral(lhs, i),
		r.kind == rtText && outputColumnIsStringLiteral(rhs, i),
	}
	arms := []queryExpr{lhs, rhs}
	if !selectCommonApplies(types, literal) {
		// With no host-registered type, a literal column beside a string-native, enum, array or
		// range column is read as that type (types.md §5): resolved here, its error located at the
		// literal, and the value replacing each of the arm's rows' text when they arrive.
		common, ok := builtinLiteralCommon(types, literal, commonType)
		if !ok {
			return resolvedType{}, setopConvert{}, setopConvert{}, false, nil
		}
		var conv [2]setopConvert
		for k := range types {
			if !literal[k] {
				continue
			}
			s := &scope{parent: parent, catalog: db, allowSubquery: true}
			item := outputColumnUnknownItem(arms[k], i)
			node, _, err := adaptLiteralToCommon(s, item.Expr, common, &aggCtx{}, ptypes)
			if err != nil {
				return resolvedType{}, setopConvert{}, setopConvert{}, true, positionError(err, exprLocation(item.Expr))
			}
			conv[k] = setopConvert{literal: node}
		}
		return common, conv[0], conv[1], true, nil
	}
	var reg *hostRegistry
	if db.session.env != nil {
		reg = db.hostRegistry()
	}
	common, fail := selectHostCommonType(reg, types, literal, withArrayRule(commonType))
	if fail != nil {
		mismatch := func(a, b resolvedType) error {
			return newError(DatatypeMismatch, fmt.Sprintf("%s types %s and %s cannot be matched", setopName(op), rtName(a), rtName(b)))
		}
		return resolvedType{}, setopConvert{}, setopConvert{}, true, positionError(fail.err(setopName(op), mismatch), outputColumnLocation(arms[fail.at], i))
	}
	var conv [2]setopConvert
	for k, t := range types {
		switch {
		case literal[k] && common.kind == rtArray:
			// A literal column beside an array of a host type is read by the array's input, as
			// beside a built-in array (types.md §5).
			s := &scope{parent: parent, catalog: db, allowSubquery: true}
			item := outputColumnUnknownItem(arms[k], i)
			node, _, err := adaptLiteralToCommon(s, item.Expr, common, &aggCtx{}, ptypes)
			if err != nil {
				return resolvedType{}, setopConvert{}, setopConvert{}, true, positionError(err, exprLocation(item.Expr))
			}
			conv[k] = setopConvert{literal: node}
		case literal[k] && common.kind == rtHost:
			// The literal is read at execution; a malformed one is reported here, at the literal.
			if item := outputColumnUnknownItem(arms[k], i); item != nil {
				if _, err := hostLiteralConst(&scope{parent: parent, catalog: db}, common.host, item.Expr, ptypes); err != nil {
					return resolvedType{}, setopConvert{}, setopConvert{}, true, err
				}
			}
			conv[k] = setopConvert{input: common.host}
		case literal[k] || resolvedTypeEqual(t, common) || t.kind == rtNull:
		case isHostArray(t) || isHostArray(common):
			// An array converts element-wise through the cast (§5.3 "Arrays of host types").
			if c, _ := hostArrayElemCast(reg, t, common); c != nil {
				conv[k] = setopConvert{cast: true, array: true, fn: c.fn}
				noteHostCall(ptypes, reg, c.fn)
			}
		case isHostRegistered(t) || isHostRegistered(common):
			if c := hostImplicitCast(reg, t, common); c != nil {
				conv[k] = setopConvert{cast: true, fn: c.fn}
				noteHostCall(ptypes, reg, c.fn)
			}
		}
	}
	return common, conv[0], conv[1], true, nil
}

// setopConvert is one arm column's conversion to a set operation's common type (host-types.md
// §5.3): a registered implicit cast's function (cast; array, applied to each element of an array
// value), a bare string literal column read by a host type's input (input), or one read as a
// built-in type at resolve (literal, the resolved literal, types.md §5). The zero value converts
// nothing.
type setopConvert struct {
	cast    bool
	array   bool
	fn      int
	input   *hostTypeEntry
	literal *rExpr
}

// applySetopConverts converts an arm's rows in place by its columns' conversions, in row order:
// each non-NULL value of a cast column is charged the cast function's declared cost before its call,
// as an element of an array cast is (host-types.md §5.3), and of an array column each non-NULL
// element of each array; a literal column's text is read by the host type's input, or replaced by
// the literal resolved as the built-in type, evaluated for each row as the arm's item would be had
// it been written of that type (free for a constant). Every cast column's run prefetches in chunks
// (extensibility.md §4.2.1).
func applySetopConverts(reg *hostRegistry, conv []setopConvert, rows [][]Value, env *evalEnv, m *costMeter) error {
	for pos, c := range conv {
		switch {
		case c.literal != nil:
			for _, row := range rows {
				if row[pos].kind != ValText {
					continue
				}
				v, err := c.literal.eval(nil, env, m)
				if err != nil {
					return err
				}
				row[pos] = v
			}
		case c.cast && c.array:
			// Each element of each array value, as the element-wise array cast converts it (§5.2):
			// every non-NULL element is charged before its call; dimensions and bounds are kept.
			hf := reg.function(c.fn)
			for _, row := range rows {
				if row[pos].kind == ValNull {
					continue
				}
				out, err := hostCallElements(env.exec, hf, row[pos], m)
				if err != nil {
					return err
				}
				row[pos] = out
			}
		case c.cast:
			hf := reg.function(c.fn)
			run := newHostValueRun(hf, env.exec)
			at := func(k int) Value { return rows[k][pos] }
			for k, row := range rows {
				if row[pos].kind == ValNull {
					continue
				}
				m.Charge(hf.cost)
				if err := m.Checkpoint(); err != nil {
					return err
				}
				if err := hf.chargeSize(m, row[pos:pos+1]); err != nil {
					return err
				}
				out, err := run.call(k, len(rows), at, m, true)
				if err != nil {
					return err
				}
				row[pos] = out
			}
		case c.input != nil:
			for _, row := range rows {
				if row[pos].kind != ValText {
					continue
				}
				v, err := parseHostIn(c.input, row[pos].str(), env.exec.inputZone())
				if err != nil {
					return err
				}
				row[pos] = v
			}
		}
	}
	return nil
}

// execSetOpPlan executes a resolved set operation: run both operands against the outer
// environment, coerce to the unified types, combine, then sort + window. Cost is lhs.cost +
// rhs.cost plus the combine's and the sort's per-row keys (cost.md §3 "sort_key / hash_key"); the
// combine's probes, the sort's comparisons, and the window are unmetered.
func (db *engine) execSetOpPlan(plan *setOpPlan, outer []storedRow, params []Value, ctes cteCtx) (selectResult, error) {
	left, err := db.execQueryPlan(&plan.lhs, outer, params, ctes)
	if err != nil {
		return selectResult{}, err
	}
	right, err := db.execQueryPlan(&plan.rhs, outer, params, ctes)
	if err != nil {
		return selectResult{}, err
	}

	// Both arms arrive charged (memory.md §5.2). Coercion growth is reserved; rows the combine or the
	// LIMIT/OFFSET window drops are released (§5.3).
	acct := db.session.queryAccount()
	before := measureRows(acct, left.rows) + measureRows(acct, right.rows)
	// The combine and the sort charge their per-row keys on a meter that starts from both arms' cost,
	// so its guard sees the whole statement: every left row, then every right row, unless UNION ALL.
	// A host conversion to the common type charges its casts first, left arm then right.
	meter := db.session.newMeter()
	meter.Accrued = left.cost + right.cost
	if plan.lhsConvert != nil {
		var reg *hostRegistry
		if db.session.env != nil {
			reg = db.hostRegistry()
		}
		env := &evalEnv{exec: db, params: params, outer: outer, rng: db.session.statementRng(), ctes: ctes}
		if err := applySetopConverts(reg, plan.lhsConvert, left.rows, env, meter); err != nil {
			return selectResult{}, err
		}
		if err := applySetopConverts(reg, plan.rhsConvert, right.rows, env, meter); err != nil {
			return selectResult{}, err
		}
	}
	if err := coerceSetopRows(left.rows, left.columnTypes, plan.columnTypes); err != nil {
		return selectResult{}, err
	}
	if err := coerceSetopRows(right.rows, right.columnTypes, plan.columnTypes); err != nil {
		return selectResult{}, err
	}
	coerced := measureRows(acct, left.rows) + measureRows(acct, right.rows)
	if err := acct.reserve(coerced - before); err != nil {
		return selectResult{}, err
	}

	if !(plan.op == setOpUnion && plan.all) {
		for _, arm := range [][][]Value{left.rows, right.rows} {
			for _, row := range arm {
				if err := chargeHashKeys(meter, row); err != nil {
					return selectResult{}, err
				}
			}
		}
	}
	rows, err := combineSetop(plan.op, plan.all, left.rows, right.rows, acct)
	if err != nil {
		return selectResult{}, err
	}
	acct.release(coerced - measureRows(acct, rows))
	cost := meter.Accrued
	db.explainActual.output(setOpNodeName(plan.op), int64(len(rows)))
	rootNode := setOpNodeName(plan.op)
	if plan.limit != nil || plan.offset != nil {
		rootNode = "Limit"
	} else if len(plan.order) > 0 {
		rootNode = "Sort"
	}
	if rootNode != setOpNodeName(plan.op) {
		db.explainActual.recordParent(setOpNodeName(plan.op), cost)
	}

	if len(plan.order) > 0 {
		db.explainActual.output("Sort", int64(len(rows)))
		if err := sortRows(rows, plan.order, acct, meter); err != nil {
			return selectResult{}, err
		}
		cost = meter.Accrued
		if rootNode != "Sort" {
			db.explainActual.recordParent("Sort", cost)
		}
	}

	start, end := windowBounds(int64(len(rows)), plan.limit, plan.offset)
	acct.release(measureRows(acct, rows[:start]) + measureRows(acct, rows[end:]))
	rows = rows[start:end]
	if rootNode == "Limit" {
		db.explainActual.output("Limit", int64(len(rows)))
	}
	db.explainActual.recordParent(rootNode, cost)

	return selectResult{columnNames: plan.columnNames, columnTypes: plan.columnTypes, rows: rows, cost: cost}, nil
}

// planValues resolves a VALUES-body relation into a *valuesPlan (spec/design/grammar.md §42) — the
// body of a FROM (VALUES …) derived table. Each value resolves against an EMPTY scope whose parent is
// the enclosing query's scope: a non-LATERAL body sees no FROM sibling (42703/42P01) but correlates to
// an enclosing query level, and an aggregate is 42803; it still sees the statement's CTE bindings (an
// uncorrelated subquery inside a value resolves like anywhere). Every row must have the same arity (42601); the columns' types
// unify across rows like a set operation (42804 on a mismatch). A bind parameter is then noted at
// its column's unified type (so VALUES (1),($1) types $1 as int); a column with no concrete type —
// all NULL/param — leaves its $N untyped, surfacing 42P18 at finalize (jed's no-cross-context
// inference posture, §26).
func (db *engine) planValues(rows [][]*exprNode, parent *scope, ctes []*cteBinding, ptypes *paramTypes) (*valuesPlan, error) {
	arity := len(rows[0]) // the parser guarantees at least one row, each with at least one value
	// No local relations. A column reference correlates through parent — the enclosing query's scope
	// (§42), or for a LATERAL VALUES body (§44) the earlier FROM relations first — else is unresolved. CTE bindings stay visible and
	// subqueries are allowed (an uncorrelated one folds before the rows run).
	s := &scope{parent: parent, catalog: db, allowSubquery: true, ctes: ctes}
	resolvedRows := make([][]*rExpr, len(rows))
	colTypes := make([]resolvedType, arity)
	// Per column: the 0-based bind-parameter slots appearing in it, typed in a second pass from the
	// unified column type (a $N takes its column's type, like a set-operation operand).
	colParams := make([][]int, arity)
	// Per column: each row's collation derivation, combined after the loop (collation.md §1).
	colDerivs := make([][]deriv, arity)
	// Per column: each row's typmod, combined after the loop (create-table-as.md §2).
	colTypmods := make([][]outputDecl, arity)
	// Every value resolves first, then each column's types unify in row order (PostgreSQL's
	// transformValuesClause).
	cellTypes := make([][]resolvedType, len(rows))
	for ri, row := range rows {
		if len(row) != arity {
			return nil, newError(SyntaxError, "VALUES lists must all be the same length")
		}
		resolvedRow := make([]*rExpr, arity)
		cellTypes[ri] = make([]resolvedType, arity)
		for ci, val := range row {
			node, ty, err := resolve(s, *val, nil, &aggCtx{}, ptypes) // forbidden: an aggregate is 42803
			if err != nil {
				return nil, err
			}
			if node.kind == reParam {
				colParams[ci] = append(colParams[ci], node.index)
			}
			d, err := deriveCollation(s, *val)
			if err != nil {
				return nil, err
			}
			colDerivs[ci] = append(colDerivs[ci], d)
			colTypmods[ci] = append(colTypmods[ci], deriveOutputDecl(s, *val))
			resolvedRow[ci] = node
			cellTypes[ri][ci] = ty
		}
		resolvedRows[ri] = resolvedRow
	}
	for ci := 0; ci < arity; ci++ {
		// A host-registered type among the column's values unifies by select_common_type, each other
		// value converted to it (host-types.md §5.3).
		exprs := make([]exprNode, len(rows))
		nodes := make([]**rExpr, len(rows))
		types := make([]resolvedType, len(rows))
		for ri := range rows {
			exprs[ri], nodes[ri], types[ri] = *rows[ri][ci], &resolvedRows[ri][ci], cellTypes[ri][ci]
		}
		valuesMismatch := func(a, b resolvedType) error {
			return newError(DatatypeMismatch, fmt.Sprintf("VALUES types %s and %s cannot be matched", rtName(a), rtName(b)))
		}
		u, done, err := unifyHostInputs(s, exprs, nodes, types, commonType, "VALUES", valuesMismatch, &aggCtx{}, ptypes)
		if err != nil {
			return nil, err
		}
		if done {
			colTypes[ci] = u
			continue
		}
		// A bare string literal read as the column's string-native, enum, array or range type
		// (types.md §5) was converted in place.
		for ri := range rows {
			cellTypes[ri][ci] = types[ri]
		}
		for ri, row := range rows {
			val, node, ty := row[ci], resolvedRows[ri][ci], cellTypes[ri][ci]
			if ri == 0 {
				colTypes[ci] = ty
			} else if ty.kind == rtBpchar && colTypes[ci].kind == rtText && allStringLiterals(rows[:ri], ci) {
				// Bare string literals before the first bpchar row are unknown-typed, so the column is
				// bpchar (select_common_type skips them — bpchar.md §5).
				colTypes[ci] = ty
			} else {
				u, err := unifyValuesColumn(colTypes[ci], ty)
				if err != nil {
					return nil, positionError(err, exprLocation(*val))
				}
				colTypes[ci] = u
			}
			resolvedRows[ri][ci] = node
		}
	}
	// Second pass: note each column's bind parameters at the unified column type. A column with no
	// scalar type (all NULL/param) passes nil — the parameter stays untyped (42P18).
	for ci := range colParams {
		hint := valuesParamType(colTypes[ci])
		for _, idx0 := range colParams[ci] {
			if err := ptypes.noteCol(idx0, hint); err != nil {
				return nil, err
			}
		}
	}
	// PostgreSQL names a VALUES relation's columns column1, column2, … ; the derived table's optional
	// column-rename list overrides them at the synthetic relation (cteSyntheticTable).
	colNames := make([]string, arity)
	for i := range colNames {
		colNames[i] = fmt.Sprintf("column%d", i+1)
	}
	// Each text column's common collation across the rows — PostgreSQL treats a VALUES column like a
	// UNION ALL one (an implicit conflict leaves it with none, never an error).
	colDerivsOut := make([]deriv, arity)
	for ci, t := range colTypes {
		if !t.collatable() {
			continue
		}
		d, err := commonCollation(colDerivs[ci], true)
		if err != nil {
			return nil, err
		}
		colDerivsOut[ci] = d
	}
	colTypmodsOut := make([]outputDecl, arity)
	for ci := range colTypmodsOut {
		colTypmodsOut[ci] = commonOutputDecl(colTypmods[ci])
	}
	return &valuesPlan{rows: resolvedRows, columnTypes: colTypes, columnNames: colNames, columnDerivs: colDerivsOut, columnDecls: colTypmodsOut}, nil
}

// execValuesPlan executes a resolved VALUES-body relation (spec/design/grammar.md §42): evaluate
// each row's values as constants over an EMPTY environment (no local row, no outer row —
// non-LATERAL), coerce each to the unified column type (the only runtime changes are int ->
// decimal and f32 -> f64, the set-operation rule), and emit the rows. Charges row_produced per row plus each value's
// operator_eval (the evaluator) — the derived table's intrinsic cost (cost.md §3), folded into the
// caller's meter via execQueryPlan.
func (db *engine) execValuesPlan(plan *valuesPlan, outer []storedRow, params []Value, ctes cteCtx) (selectResult, error) {
	env := &evalEnv{exec: db, params: params, outer: outer, rng: db.session.statementRng(), ctes: ctes}
	meter := db.session.newMeter()
	rows := make([][]Value, 0, len(plan.rows))
	for _, row := range plan.rows {
		if err := meter.Step(); err != nil { // enforce the cost ceiling per produced row (CLAUDE.md §13)
			return selectResult{}, err
		}
		meter.Charge(costs.RowProduced)
		out := make([]Value, len(plan.columnTypes))
		for ci, e := range row {
			v, err := e.eval(nil, env, meter)
			if err != nil {
				return selectResult{}, err
			}
			// Widen to the column's unified type (the set-operation rule): int → decimal, f32 →
			// f64, int or decimal → float; every other unified type is a value no-op.
			if out[ci], err = widenToUnified(v, plan.columnTypes[ci]); err != nil {
				return selectResult{}, err
			}
		}
		if err := meter.admitRow(out); err != nil { // a materialized relation row (memory.md §5.1)
			return selectResult{}, err
		}
		rows = append(rows, out)
	}
	db.explainActual.output("Values", int64(len(rows)))
	db.explainActual.recordParent("Values", meter.Accrued)
	return selectResult{columnNames: plan.columnNames, columnTypes: plan.columnTypes, rows: rows, cost: meter.Accrued}, nil
}

// setopName is the operator's name for an error message (PostgreSQL phrasing).
func setopName(op setOpKind) string {
	switch op {
	case setOpUnion:
		return "UNION"
	case setOpIntersect:
		return "INTERSECT"
	default:
		return "EXCEPT"
	}
}

// unifySetopColumn unifies one output column's type across the two operands of a set operation
// (spec/design/grammar.md §25, commonType); a pair with no common type is 42804. An all-NULL column
// stays rtNull (PostgreSQL would call a top-level one text, but the type is never observed in
// output).
// outputColumnLocation is the location of a query's output column i — a set-operation operand, an
// INSERT … SELECT source (spec/design/error-fields.md §10.2): the select-list expression of a plain
// SELECT; unknown (0) for a `*` list or any other operand.
// outputColumnIsStringLiteral reports whether output column i of an INSERT ... SELECT source is a
// bare string literal that PostgreSQL leaves `unknown` for the target column to type (see
// outputColumnUnknownItem; spec/design/grammar.md §24).
func outputColumnIsStringLiteral(q queryExpr, i int) bool {
	item := outputColumnUnknownItem(q, i)
	return item != nil && item.Expr.Kind == exprLiteral && item.Expr.Literal.Kind == literalText
}

// outputColumnParam returns the bare parameter of output column i of an INSERT ... SELECT source
// that the target column types (spec/design/api.md §5), or nil — the same positions where a string
// literal adapts (outputColumnUnknownItem).
func outputColumnParam(q queryExpr, i int) *exprNode {
	item := outputColumnUnknownItem(q, i)
	if item == nil || item.Expr.Kind != exprParam {
		return nil
	}
	return &item.Expr
}

// outputColumnUnknownItem returns the select item of output column i of an INSERT ... SELECT source
// where PostgreSQL leaves an untyped item (a string literal or a bare parameter) `unknown` for the
// target column to type: an item of a plain SELECT's list (also under a nested WITH) that no ORDER
// BY or GROUP BY key names by ordinal or alias. A set operation, a VALUES query, SELECT DISTINCT, or a
// sort/grouping key on the item resolves it to text first (spec/design/grammar.md §24). nil
// otherwise.
func outputColumnUnknownItem(q queryExpr, i int) *selectItem {
	if q.With != nil {
		return outputColumnUnknownItem(*q.With.Body, i)
	}
	s := q.Select
	if s == nil || s.Distinct || s.Items.All || i >= len(s.Items.Items) {
		return nil
	}
	item := &s.Items.Items[i]
	ordinal := int64(i + 1)
	isAlias := func(name string) bool { return item.Alias != nil && *item.Alias == name }
	for _, k := range s.OrderBy {
		if (k.Ordinal != nil && *k.Ordinal == ordinal) ||
			(k.Ordinal == nil && k.Expr == nil && k.Qualifier == "" && isAlias(k.Column)) {
			return nil
		}
	}
	grouped := false
	for gi := range s.GroupBy {
		s.GroupBy[gi].forEachExpr(func(e *exprNode) {
			switch {
			case e.Kind == exprLiteral && e.Literal.Kind == literalInt && e.Literal.Int == ordinal:
				grouped = true
			case e.Kind == exprColumn && isAlias(e.Column):
				grouped = true
			}
		})
	}
	if grouped {
		return nil
	}
	return item
}

func outputColumnLocation(q queryExpr, i int) srcPos {
	if q.Select == nil || q.Select.Items.All || i >= len(q.Select.Items.Items) {
		return 0
	}
	return exprLocation(q.Select.Items.Items[i].Expr)
}

func unifySetopColumn(a, b resolvedType, op setOpKind) (resolvedType, error) {
	if t, ok := commonType(a, b); ok {
		return t, nil
	}
	return resolvedType{}, newError(DatatypeMismatch, fmt.Sprintf(
		"%s types %s and %s cannot be matched", setopName(op), rtName(a), rtName(b),
	))
}

// unifyValuesColumn unifies two row value types for the SAME VALUES-body column
// (spec/design/grammar.md §42) by the set-operation rule (§25, commonType); a pair with no common
// type is 42804.
func unifyValuesColumn(a, b resolvedType) (resolvedType, error) {
	if t, ok := commonType(a, b); ok {
		return t, nil
	}
	return resolvedType{}, newError(DatatypeMismatch, fmt.Sprintf(
		"VALUES types %s and %s cannot be matched", rtName(a), rtName(b),
	))
}

// requireSetopEquality: a set operation that MATCHES rows (every form but UNION ALL, and a UNION
// recursive CTE) needs an equality operator on each output column (spec/design/grammar.md §25). json
// and jsonpath ship none — nor does an array or composite containing one — so such a column is
// 42883, exactly PostgreSQL's "could not identify an equality operator". The comparability matrix
// decides it.
func requireSetopEquality(t resolvedType) error {
	if classifyComparable(t, t) != nil {
		return newError(UndefinedFunction, "could not identify an equality operator for type "+rtName(t)).noHint()
	}
	return nil
}

// allStringLiterals reports whether column ci of every row is a bare string literal or NULL.
func allStringLiterals(rows [][]*exprNode, ci int) bool {
	for _, r := range rows {
		v := r[ci]
		if v.Kind != exprLiteral || v.Literal == nil ||
			(v.Literal.Kind != literalText && v.Literal.Kind != literalNull) {
			return false
		}
	}
	return true
}

// widenToUnified widens one value to a unified column type — the value side of commonType: an
// integer becomes a decimal (scale 0), an f32 becomes the exact f64, and an integer or decimal takes
// its implicit cast to a float (22003 where a decimal overflows or underflows it, float.md §6);
// every other unification is a value no-op (integer-width promotion is free — all integers are i64).
func widenToUnified(v Value, to resolvedType) (Value, error) {
	switch {
	case to.kind == rtDecimal && v.kind == ValInt:
		return DecimalValue(decimalFromInt64(v.num)), nil
	case to.kind == rtFloat64 && v.kind == ValFloat32:
		return Float64Value(float64(v.f32())), nil
	case (to.kind == rtFloat64 || to.kind == rtFloat32) && (v.kind == ValInt || v.kind == ValDecimal):
		st, _ := floatCommonType(to)
		return evalCast(v, st, nil, nil)
	// bpchar ↔ text (bpchar.md §5): text keeps its string as bpchar; bpchar strips to text.
	case to.kind == rtBpchar && v.kind == ValText:
		return bpcharValue(v.str()), nil
	case to.kind == rtText && v.kind == ValBpchar:
		return TextValue(bpcharTrim(v.str())), nil
	}
	return v, nil
}

// scalarForParamHint is the scalar type to note a bind parameter at, given its VALUES column's
// unified type (spec/design/grammar.md §42). A scalar type flows through; a NULL / composite / array
// column has no scalar parameter type, so nil is returned and the parameter stays untyped (42P18 at
// finalize).
func scalarForParamHint(rt resolvedType) *scalarType {
	switch rt.kind {
	case rtInt:
		t := rt.intTy // rtInt carries its width in intTy
		return &t
	case rtFloat32:
		t := scalarFloat32
		return &t
	case rtFloat64:
		t := scalarFloat64
		return &t
	case rtBool:
		t := scalarBool
		return &t
	case rtText:
		t := scalarText
		return &t
	case rtBpchar:
		t := scalarBpchar
		return &t
	case rtDecimal:
		t := scalarDecimal
		return &t
	case rtHost:
		// A preloaded type's family scalar (host-types.md §2.2); a host-registered type has none.
		t, ok := rt.host.familyScalar()
		if !ok {
			return nil
		}
		return &t
	default:
		return nil
	}
}

// valuesParamType is the type a VALUES column's bind parameters take: the column's scalar type, or a
// built-in's entry when it has no scalar member (uuid, bytea, json, jsonb: builtin-registration.md
// §3.6 item 5), as its scalar was. A host-registered type gives none, as before its retirements.
func valuesParamType(rt resolvedType) *colType {
	if rt.kind == rtHost && rt.host.isPreloaded && !rt.host.scalarMember() {
		ct := hostColType(rt.host)
		return &ct
	}
	if h := scalarForParamHint(rt); h != nil {
		ct := scalarColType(*h)
		return &ct
	}
	return nil
}

// coerceSetopRows converts each row's values in place to the unified set-operation column types
// (widenToUnified — integer → decimal, f32 → f64, bpchar and text; a NULL stays NULL), an array
// column's each element so (types.md §4; a NULL array or element stays NULL, dimensions and bounds
// kept). Only columns whose type actually changed are touched; like the scalar conversions, the
// element-wise one charges nothing (cost.md §3).
func coerceSetopRows(rows [][]Value, from, to []resolvedType) error {
	for i := range to {
		if from[i].kind == rtArray && to[i].kind == rtArray {
			if !unifyWidens(*from[i].elem, *to[i].elem) {
				continue
			}
			for r := range rows {
				v, err := widenArrayToUnified(rows[r][i], *to[i].elem)
				if err != nil {
					return err
				}
				rows[r][i] = v
			}
			continue
		}
		if !unifyWidens(from[i], to[i]) {
			continue
		}
		for r := range rows {
			v, err := widenToUnified(rows[r][i], to[i])
			if err != nil {
				return err
			}
			rows[r][i] = v
		}
	}
	return nil
}

// widenArrayToUnified converts each element of the array v to the common element type elem by
// widenToUnified; a NULL array is returned as is.
func widenArrayToUnified(v Value, elem resolvedType) (Value, error) {
	if v.kind != ValArray {
		return v, nil
	}
	src := v.arrayVal()
	out := make([]Value, len(src.Elements))
	for k, el := range src.Elements {
		w, err := widenToUnified(el, elem)
		if err != nil {
			return Value{}, err
		}
		out[k] = w
	}
	return arrayValueOf(&ArrayVal{Dims: src.Dims, Lbounds: src.Lbounds, Elements: out}), nil
}

// combineSetop combines the operands' rows per the set operator + ALL flag (spec/design/grammar.md
// §25). Rows match by the NULL-safe, value-canonical distinctRowKey (two NULLs match, 1.5 == 1.50,
// and a converted int matches the decimal). The emitted representative for a matched / deduplicated
// key is its FIRST occurrence scanning the LEFT operand then the right, and emitted rows keep that
// left-then-right scan order — deterministic and identical across cores. (A later ORDER BY
// re-sorts; without one, output order is unspecified and the corpus compares rowsort.)
func combineSetop(op setOpKind, all bool, left, right [][]Value, acct queryAccount) ([][]Value, error) {
	// The dedup / count tables are operator state (memory.md §6.2): one entry_bytes per distinct
	// right-arm row of INTERSECT/EXCEPT (built first), then per row a distinct UNION/INTERSECT/EXCEPT
	// keeps — all returned when the combine completes.
	charge := newStateCharge(acct)
	defer charge.releaseAll()
	entry := func(row []Value) error {
		if charge.active() {
			return charge.reserveDirect(memEntryBytes(row))
		}
		return nil
	}
	switch {
	case op == setOpUnion && all:
		out := make([][]Value, 0, len(left)+len(right))
		out = append(out, left...)
		out = append(out, right...)
		return out, nil
	case op == setOpUnion:
		seen := newKeyMap[struct{}]()
		out := make([][]Value, 0)
		for _, row := range left {
			if seen.add(makeRowKey(row), struct{}{}) {
				if err := entry(row); err != nil {
					return nil, err
				}
				out = append(out, row)
			}
		}
		for _, row := range right {
			if seen.add(makeRowKey(row), struct{}{}) {
				if err := entry(row); err != nil {
					return nil, err
				}
				out = append(out, row)
			}
		}
		return out, nil
	case op == setOpIntersect && all:
		counts := newKeyMap[int]()
		for _, row := range right {
			k := makeRowKey(row)
			if !counts.has(k) {
				if err := entry(row); err != nil {
					return nil, err
				}
			}
			n, _ := counts.get(k)
			counts.set(k, n+1)
		}
		out := make([][]Value, 0)
		for _, row := range left {
			k := makeRowKey(row)
			if n, _ := counts.get(k); n > 0 {
				counts.set(k, n-1)
				out = append(out, row)
			}
		}
		return out, nil
	case op == setOpIntersect:
		rightSet := newKeyMap[struct{}]()
		for _, row := range right {
			k := makeRowKey(row)
			if !rightSet.has(k) {
				if err := entry(row); err != nil {
					return nil, err
				}
				rightSet.set(k, struct{}{})
			}
		}
		emitted := newKeyMap[struct{}]()
		out := make([][]Value, 0)
		for _, row := range left {
			k := makeRowKey(row)
			if rightSet.has(k) && emitted.add(k, struct{}{}) {
				if err := entry(row); err != nil {
					return nil, err
				}
				out = append(out, row)
			}
		}
		return out, nil
	case op == setOpExcept && all:
		counts := newKeyMap[int]()
		for _, row := range right {
			k := makeRowKey(row)
			if !counts.has(k) {
				if err := entry(row); err != nil {
					return nil, err
				}
			}
			n, _ := counts.get(k)
			counts.set(k, n+1)
		}
		out := make([][]Value, 0)
		for _, row := range left {
			k := makeRowKey(row)
			if n, _ := counts.get(k); n > 0 {
				counts.set(k, n-1)
			} else {
				out = append(out, row)
			}
		}
		return out, nil
	default: // EXCEPT, distinct
		rightSet := newKeyMap[struct{}]()
		for _, row := range right {
			k := makeRowKey(row)
			if !rightSet.has(k) {
				if err := entry(row); err != nil {
					return nil, err
				}
				rightSet.set(k, struct{}{})
			}
		}
		emitted := newKeyMap[struct{}]()
		out := make([][]Value, 0)
		for _, row := range left {
			k := makeRowKey(row)
			if !rightSet.has(k) && emitted.add(k, struct{}{}) {
				if err := entry(row); err != nil {
					return nil, err
				}
				out = append(out, row)
			}
		}
		return out, nil
	}
}

// resolveSetopOrderKey resolves a trailing ORDER BY key for a set operation against the OUTPUT
// column names (the left operand's). A qualified key is 42P01 (no relation scope after a set
// operation); an unknown name is 42703. Returns the output column index.
func resolveSetopOrderKey(key *orderKey, names []string) (int, error) {
	// A set-operation ORDER BY accepts only an output column name or ordinal — a general expression key
	// (after the inputs are unified) is 0A000, matching PostgreSQL's "invalid UNION/INTERSECT/EXCEPT
	// ORDER BY clause" (grammar.md §10).
	if key.Expr != nil {
		return 0, newError(FeatureNotSupported, "invalid UNION/INTERSECT/EXCEPT ORDER BY clause")
	}
	// An output-column ordinal (`... ORDER BY 1`) resolves by position into the output columns; out
	// of [1, ncols] is 42P10 (grammar.md §10). It precedes the name path (an ordinal has no column).
	if key.Ordinal != nil {
		ord := *key.Ordinal
		if ord < 1 || ord > int64(len(names)) {
			return 0, newError(InvalidColumnReference,
				fmt.Sprintf("ORDER BY position %d is not in select list", ord))
		}
		return int(ord - 1), nil
	}
	if key.Qualifier != "" {
		return 0, newError(UndefinedTable, "missing FROM-clause entry for table "+key.Qualifier).
			withPosition(int32(key.Pos))
	}
	for i, n := range names {
		if n == key.Column {
			return i, nil
		}
	}
	return 0, newError(UndefinedColumn, "column "+key.Column+" does not exist").withPosition(int32(key.Pos))
}
