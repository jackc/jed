package jed

import (
	"fmt"
)

// Per-statement admission checks: privilege enforcement, budgets, and lane gating (session.md,
// cost.md). This file classifies a statement (stmtIsWrite, the sequence-mutator detection walk), then
// gates it before execution: privilege collection + enforcement (collect*Privs/checkPrivileges → 42501),
// lifetime-cost admission (checkLifetimeAdmission → 54P02), temp-buffer budget (checkTempBudget →
// 54P03), and the streaming read-lane gate + block poisoning (gateReadLanes/poisonOnLaneErr). Named
// privilege_check.go — the host-facing PrivilegeSet type already owns privileges.go.

// stmtIsWrite reports whether a statement mutates the database (so autocommit must capture +
// durably persist it, and a READ ONLY transaction must reject it — transactions.md §4.1/§4.3).
// Reads (SELECT, set operations) and transaction control run with no data mutation.
func stmtIsWrite(stmt statement) bool {
	// EXPLAIN is a read: plain EXPLAIN plans without executing (even of a DML inner — it never
	// mutates). Only EXPLAIN ANALYZE runs the inner statement, so it is a write iff the inner is
	// (spec/design/explain.md §3).
	if stmt.Explain != nil {
		return stmt.Explain.Analyze && stmtIsWrite(*stmt.Explain.Inner)
	}
	if stmt.Analyze != nil || stmt.CreateTable != nil || stmt.DropTable != nil || stmt.AlterTable != nil ||
		stmt.CreateIndex != nil || stmt.DropIndex != nil || stmt.Reindex != nil ||
		stmt.CreateType != nil || stmt.DropType != nil || stmt.AlterType != nil ||
		stmt.CreateDomain != nil || stmt.AlterDomain != nil || stmt.DropDomain != nil ||
		stmt.CreateFunction != nil || stmt.DropFunction != nil || stmt.AlterFunction != nil ||
		stmt.CreateOperator != nil || stmt.DropOperator != nil || stmt.CreateAggregate != nil ||
		stmt.DropAggregate != nil || stmt.CreateCast != nil || stmt.DropCast != nil ||
		stmt.CreateSequence != nil || stmt.AlterSequence != nil || stmt.DropSequence != nil ||
		stmt.CreateView != nil || stmt.DropView != nil || stmt.AlterView != nil || stmt.RefreshMatView != nil ||
		stmt.Insert != nil || stmt.Update != nil || stmt.Delete != nil || stmt.Merge != nil || stmt.Truncate != nil {
		return true
	}
	// A WITH statement with any data-modifying part is a write (it stages INSERT/UPDATE/DELETE effects
	// — writable-cte.md): it must take the write gate, accumulate into working, and commit.
	if stmt.With != nil && withHasDml(stmt.With) {
		return true
	}
	// A read-shaped statement that calls a sequence-mutating function (nextval/setval) IS a write
	// (spec/design/sequences.md §4): it must take the write gate, stage the advance, and commit
	// (autocommit) — and is 25006 in a READ ONLY transaction, exactly like any other write.
	return stmtCallsSeqMutator(stmt)
}

// stmtCallsSeqMutator reports whether stmt's expression trees contain a sequence-MUTATING function
// call (nextval; in S2, setval) anywhere — which makes an otherwise read-shaped statement a write
// (sequences.md §4). Only the read-shaped statements need checking: INSERT/UPDATE/DELETE/DDL are
// already writes (stmtIsWrite short-circuits before this), and an INSERT VALUES slot is
// literal-only (no function call). currval is a pure read and is NOT counted. The Expr walk is
// exhaustive, so no expression position is missed.
func stmtCallsSeqMutator(stmt statement) bool {
	switch {
	case stmt.Select != nil:
		return selectCallsSeqMutator(stmt.Select)
	case stmt.SetOp != nil:
		return setopCallsSeqMutator(stmt.SetOp)
	case stmt.With != nil:
		for i := range stmt.With.Ctes {
			if cteBodyCallsSeqMutator(&stmt.With.Ctes[i].Body) {
				return true
			}
		}
		return cteBodyCallsSeqMutator(&stmt.With.Body)
	default:
		return false
	}
}

// cteBodyCallsSeqMutator reports whether a cte_body calls a sequence-mutating function. A query body
// delegates to the query walk; a data-modifying body already makes the WITH a write (via withHasDml),
// so this is not reached for it via stmtCallsSeqMutator — it is treated as a write regardless
// (writable-cte.md).
func cteBodyCallsSeqMutator(body *cteBody) bool {
	if body.Query != nil {
		return queryCallsSeqMutator(body.Query)
	}
	return true
}

func queryCallsSeqMutator(qe *queryExpr) bool {
	if qe.Select != nil {
		return selectCallsSeqMutator(qe.Select)
	}
	if qe.SetOp != nil {
		return setopCallsSeqMutator(qe.SetOp)
	}
	if qe.With != nil {
		// A nested WITH's CTE bodies and main body may call a sequence mutator (cte.md §7).
		for i := range qe.With.Ctes {
			if cteBodyCallsSeqMutator(&qe.With.Ctes[i].Body) {
				return true
			}
		}
		return queryCallsSeqMutator(qe.With.Body)
	}
	return false
}

func setopCallsSeqMutator(so *setOp) bool {
	return queryCallsSeqMutator(&so.Lhs) || queryCallsSeqMutator(&so.Rhs) || orderKeysCallSeqMutator(so.OrderBy)
}

func selectCallsSeqMutator(s *selectStmt) bool {
	for i := range s.Items.Items {
		if exprCallsSeqMutator(&s.Items.Items[i].Expr) {
			return true
		}
	}
	if s.From != nil && tableRefCallsSeqMutator(s.From) {
		return true
	}
	for i := range s.Joins {
		if tableRefCallsSeqMutator(&s.Joins[i].Table) {
			return true
		}
		if s.Joins[i].On != nil && exprCallsSeqMutator(s.Joins[i].On) {
			return true
		}
	}
	if s.Filter != nil && exprCallsSeqMutator(s.Filter) {
		return true
	}
	for i := range s.GroupBy {
		found := false
		s.GroupBy[i].forEachExpr(func(e *exprNode) {
			if exprCallsSeqMutator(e) {
				found = true
			}
		})
		if found {
			return true
		}
	}
	if s.Having != nil && exprCallsSeqMutator(s.Having) {
		return true
	}
	for i := range s.Windows {
		if windowDefCallsSeqMutator(&s.Windows[i].Def) {
			return true
		}
	}
	return orderKeysCallSeqMutator(s.OrderBy)
}

// orderKeysCallSeqMutator reports whether an ORDER BY / WITHIN GROUP / in-aggregate ORDER BY key
// list calls a sequence-mutating function.
func orderKeysCallSeqMutator(keys []orderKey) bool {
	for i := range keys {
		if k := keys[i].Expr; k != nil && exprCallsSeqMutator(k) {
			return true
		}
	}
	return false
}

// windowDefCallsSeqMutator reports whether a window definition's PARTITION BY, ORDER BY, or frame
// offsets call a sequence-mutating function.
func windowDefCallsSeqMutator(w *windowDef) bool {
	for i := range w.Partition {
		if exprCallsSeqMutator(&w.Partition[i]) {
			return true
		}
	}
	for i := range w.Order {
		if exprCallsSeqMutator(&w.Order[i].Expr) {
			return true
		}
	}
	if f := w.Frame; f != nil {
		for _, b := range []*frameBound{&f.Start, &f.End} {
			if (b.Kind == framePreceding || b.Kind == frameFollowing) && exprCallsSeqMutator(&b.Offset) {
				return true
			}
		}
	}
	return false
}

func tableRefCallsSeqMutator(t *tableRef) bool {
	for _, a := range t.Args {
		if exprCallsSeqMutator(a) {
			return true
		}
	}
	if t.Subquery != nil && queryCallsSeqMutator(t.Subquery) {
		return true
	}
	if jt := t.JsonTable; jt != nil && (exprCallsSeqMutator(jt.Ctx) || exprCallsSeqMutator(jt.Path) ||
		passingAny(jt.Passing, exprCallsSeqMutator)) {
		return true
	}
	for _, row := range t.Values {
		for _, e := range row {
			if exprCallsSeqMutator(e) {
				return true
			}
		}
	}
	return false
}

// exprCallsSeqMutator is exhaustive over Expr: true iff the tree contains a nextval call.
func exprCallsSeqMutator(e *exprNode) bool {
	switch e.Kind {
	case exprFuncCall:
		if e.FuncCall.Name == "nextval" || e.FuncCall.Name == "setval" {
			return true
		}
		for _, a := range e.FuncCall.Args {
			if exprCallsSeqMutator(a) {
				return true
			}
		}
		if e.FuncCall.Filter != nil && exprCallsSeqMutator(e.FuncCall.Filter) {
			return true
		}
		if e.FuncCall.Over != nil && windowDefCallsSeqMutator(e.FuncCall.Over) {
			return true
		}
		return orderKeysCallSeqMutator(e.FuncCall.WithinGroup) || orderKeysCallSeqMutator(e.FuncCall.AggOrder)
	case exprColumn, exprQualifiedColumn, exprLiteral, exprTypedLiteral, exprParam:
		return false
	case exprRow, exprArray:
		for i := range e.RowItems {
			if exprCallsSeqMutator(&e.RowItems[i]) {
				return true
			}
		}
		return false
	case exprFieldAccess, exprFieldStar:
		return exprCallsSeqMutator(e.Base)
	case exprQualifiedStar, exprStar:
		return false // `t.*` is a leaf relation reference — no sub-expression

	case exprSubscript:
		if exprCallsSeqMutator(e.Base) {
			return true
		}
		for i := range e.Subscripts {
			sub := &e.Subscripts[i]
			if sub.Index != nil && exprCallsSeqMutator(sub.Index) {
				return true
			}
			if sub.Lower != nil && exprCallsSeqMutator(sub.Lower) {
				return true
			}
			if sub.Upper != nil && exprCallsSeqMutator(sub.Upper) {
				return true
			}
		}
		return false
	case exprCast:
		return exprCallsSeqMutator(&e.Cast.Inner)
	case exprExtract:
		return exprCallsSeqMutator(&e.Extract.Source)
	case exprCollate:
		return exprCallsSeqMutator(&e.Collate.Inner)
	case exprUnary:
		return exprCallsSeqMutator(&e.Unary.Operand)
	case exprIsNull:
		return exprCallsSeqMutator(&e.IsNullOf.Operand)
	case exprIsJson:
		return exprCallsSeqMutator(&e.IsJsonOf.Operand)
	case exprIsBool:
		return exprCallsSeqMutator(&e.IsBoolOf.Operand)
	case exprJsonCtor:
		return exprCallsSeqMutator(&e.JsonCtorOf.Operand)
	case exprJsonExists:
		return exprCallsSeqMutator(&e.JsonExists.Ctx) || exprCallsSeqMutator(&e.JsonExists.Path) ||
			passingAny(e.JsonExists.Passing, exprCallsSeqMutator)
	case exprJsonValue:
		return exprCallsSeqMutator(&e.JSONValue.Ctx) || exprCallsSeqMutator(&e.JSONValue.Path) ||
			passingAny(e.JSONValue.Passing, exprCallsSeqMutator)
	case exprJsonQuery:
		return exprCallsSeqMutator(&e.JsonQuery.Ctx) || exprCallsSeqMutator(&e.JsonQuery.Path) ||
			passingAny(e.JsonQuery.Passing, exprCallsSeqMutator)
	case exprBinary:
		return exprCallsSeqMutator(&e.Binary.Lhs) || exprCallsSeqMutator(&e.Binary.Rhs)
	case exprIsDistinct:
		return exprCallsSeqMutator(&e.IsDistinct.Lhs) || exprCallsSeqMutator(&e.IsDistinct.Rhs)
	case exprLike:
		return exprCallsSeqMutator(&e.Like.Lhs) || exprCallsSeqMutator(&e.Like.Rhs)
	case exprRegex:
		return exprCallsSeqMutator(&e.Regex.Lhs) || exprCallsSeqMutator(&e.Regex.Rhs)
	case exprIn:
		if exprCallsSeqMutator(&e.In.Lhs) {
			return true
		}
		for i := range e.In.List {
			if exprCallsSeqMutator(&e.In.List[i]) {
				return true
			}
		}
		return false
	case exprBetween:
		return exprCallsSeqMutator(&e.Between.Lhs) ||
			exprCallsSeqMutator(&e.Between.Lo) ||
			exprCallsSeqMutator(&e.Between.Hi)
	case exprCase:
		if e.Case.Operand != nil && exprCallsSeqMutator(e.Case.Operand) {
			return true
		}
		for i := range e.Case.Whens {
			if exprCallsSeqMutator(&e.Case.Whens[i].Cond) || exprCallsSeqMutator(&e.Case.Whens[i].Result) {
				return true
			}
		}
		if e.Case.Els != nil && exprCallsSeqMutator(e.Case.Els) {
			return true
		}
		return false
	case exprCoalesce:
		for i := range e.Coalesce {
			if exprCallsSeqMutator(&e.Coalesce[i]) {
				return true
			}
		}
		return false
	case exprGreatestLeast:
		for i := range e.GreatestLeast {
			if exprCallsSeqMutator(&e.GreatestLeast[i]) {
				return true
			}
		}
		return false
	case exprNullIf:
		for i := range e.NullIf {
			if exprCallsSeqMutator(&e.NullIf[i]) {
				return true
			}
		}
		return false
	case exprScalarSubquery, exprArraySubquery, exprExists:
		return queryCallsSeqMutator(e.Subquery)
	case exprInSubquery:
		return exprCallsSeqMutator(&e.InSubquery.Lhs) || queryCallsSeqMutator(&e.InSubquery.Query)
	case exprQuantifiedSubquery:
		return exprCallsSeqMutator(&e.QuantifiedSubquery.Lhs) || queryCallsSeqMutator(&e.QuantifiedSubquery.Query)
	case exprQuantified:
		return exprCallsSeqMutator(&e.Quantified.Lhs) || exprCallsSeqMutator(&e.Quantified.Array)
	default:
		return false
	}
}

// privTableReq is one (table, required privilege) pair collected from a statement.
type privTableReq struct {
	name string
	priv Privilege
}

// relationRef is a FROM relation reference: its database qualifier (nil = bare) and name.
type relationRef struct {
	db   *string
	name string
}

// privReq is the privilege requirements collected from one statement (spec/design/session.md §5.3):
// the per-table privileges, the named functions (each needs EXECUTE), and whether the statement is
// DDL (gated by allowDDL). Collected by an exhaustive AST walk (mirroring exprCallsSeqMutator).
type privReq struct {
	tables []privTableReq
	// relations is every FROM relation reference that is not a CTE, in source-walk order — what a view
	// reference may resolve to (views.md §4).
	relations []relationRef
	functions []string
	isDDL     bool
	// isTempDDL is whether the DDL targets a SESSION-LOCAL temporary table (CREATE TEMP TABLE) — gated
	// by allowTempDDL instead of allowDDL (spec/design/temp-tables.md §5). Set only for a CREATE TEMP;
	// a DROP is classified by resolving the name.
	isTempDDL bool
}

func (r *privReq) needTable(name string, p Privilege) {
	r.tables = append(r.tables, privTableReq{name: name, priv: p})
}
func (r *privReq) needFunction(name string) { r.functions = append(r.functions, name) }

// checkPrivileges enforces the session's authorization envelope for stmt (spec/design/session.md
// §5.3). A fully-permissive session (the default) needs no check. Otherwise DDL is gated by allowDDL,
// and DML requires a per-table privilege for each table it reads (SELECT) or writes
// (INSERT/UPDATE/DELETE) and EXECUTE for each named function it calls. Enforcement is at name
// resolution: a table privilege is required only for a name that resolves to an existing catalog
// table (a missing table stays 42P01; a CTE / derived-table label is statement-local, not a catalog
// object). Missing privilege → 42501.
// checkLifetimeAdmission rejects a statement at admission when the session's lifetime cost budget is
// already spent (spec/design/session.md §5.4): if a budget is set and the session's cumulative cost
// has reached it, no further statement may run (it "cannot accrue") — 54P02. A no-op when the budget
// is unlimited (the default), so the common path pays one comparison.
func (db *engine) checkLifetimeAdmission() error {
	limit := db.session.lifetimeMaxCost
	total := *db.session.lifetimeTotal
	if limit > 0 && total >= limit {
		return newError(SessionCostLimitExceeded, fmt.Sprintf(
			"session exceeded the lifetime cost limit of %d (accrued %d)", limit, total,
		))
	}
	return nil
}

// checkStatementBudgets runs the budgets checked after each successful statement, before an autocommit
// write commits: the temp-storage budget (54P03, temp-tables.md §7), then the pending writes against
// the query-memory budget (54P05, memory.md §7).
func (db *engine) checkStatementBudgets(cost int64) error {
	if err := db.checkTempBudget(); err != nil {
		return err
	}
	return db.checkPendingWrites(cost)
}

// syncPendingWrites is the within-statement pending-write check (spec/design/memory.md §7.3), run
// after each write phase: the statement's account brings the pending writes it holds to the
// transaction's current pending bytes, so they must fit beside the statement's live reservations
// (54P05, cost first). Inert, and free, without a finite budget.
func (db *engine) syncPendingWrites(meter *costMeter) error {
	if !meter.queryMemoryActive() {
		return nil
	}
	return meter.syncPending(db.session.pendingWriteBytes())
}

// checkPendingWrites enforces the query-memory budget on the open transaction's pending writes after a
// statement (spec/design/memory.md §7): the stored bytes its working snapshots have staged must fit
// maxQueryMemoryBytes, or the statement fails 54P05 — after a reached cost ceiling, which wins
// (memory.md §2). The balance counts toward the statement's peak either way.
func (db *engine) checkPendingWrites(cost int64) error {
	limit := db.session.maxQueryMemoryBytes
	if limit <= 0 {
		return nil
	}
	pending := db.session.pendingWriteBytes()
	if pending > queryMemoryPeak.Load() {
		queryMemoryPeak.Store(pending)
	}
	if pending <= limit {
		return nil
	}
	m := db.session.newMeter()
	m.Accrued = cost
	if err := m.Guard(); err != nil {
		return err
	}
	return newError(QueryMemoryLimitExceeded, fmt.Sprintf("query memory exceeded the limit of %d bytes", limit))
}

// checkTempBudget enforces the per-session temp-table storage ceiling (maxTempStorageBytes,
// spec/design/temp-tables.md §7) — the §13 gate on RETAINED temp bytes. Checked after each
// temp-writing statement: if the session's temp footprint EXCEEDS the ceiling, abort 54P03. The
// over-ceiling write is in tempWorking, so the abort discards it (autocommit) or fails the block
// (rolled back at ROLLBACK) — nothing commits. 0 ⇒ unlimited; a transaction that did not touch temp
// cannot have grown it, so the check self-gates on tempDirty and is a no-op for ordinary (persistent)
// statements. The WITHIN-statement bound is maxCost. Resident and spilled pages count alike (§6):
// residency never moves the abort point.
func (db *engine) checkTempBudget() error {
	limit := db.session.maxTempStorageBytes
	if limit == 0 {
		return nil
	}
	if db.session.tx == nil || !db.session.tx.tempDirty {
		return nil
	}
	// Page-based footprint of the session-local temp domain (temp-tables.md §7, Design decision 3): the
	// committed MemoryBlockStore high-water × page size — the honest resident-RAM measure now that temp
	// rides a pager (a record-byte walk would skip demoted OnDisk leaves and undercount a multi-leaf temp
	// table, defeating the §13 bound). Deterministic and cross-core-identical: pageCount is a pure
	// function of operations via the B+tree + within-session compaction. It reflects the state one commit
	// behind (the pending write commits at statement end), so a domain already over budget aborts the NEXT
	// temp write and rolls it back — the "already over budget ⇒ further writes abort" contract (§7).
	var used uint64
	if db.tempStorage != nil {
		used = uint64(db.tempStorage.pageCount) * uint64(db.pageSize)
	}
	if used > uint64(limit) {
		return newError(TempStorageLimitExceeded, fmt.Sprintf(
			"temporary table storage exceeded the limit of %d bytes", limit,
		))
	}
	return nil
}

func (db *engine) checkPrivileges(stmt statement) error {
	// Fast path: a session that allows ALL DDL (persistent + temp) and grants every privilege pays
	// nothing. Both gates must be on, since temp DDL now has its own gate (§5).
	if db.session.allowDDL && db.session.allowTempDDL && db.session.privileges.IsPermissive() {
		return nil
	}
	var req privReq
	collectStmtPrivs(stmt, &req)
	if stmt.Truncate != nil {
		db.collectTruncatePrivs(stmt.Truncate, &req)
	}
	// The functions a read view's body calls need the reader's EXECUTE (views.md §9).
	db.collectViewFunctionPrivs(&req)
	// The functions a read or written table's virtual generated columns call need the statement's
	// EXECUTE, as for a view body (generated-columns.md §5.6).
	db.collectVirtualFunctionPrivs(&req)
	// The catalog expressions a write evaluates — applied column defaults and the target's CHECK
	// constraints — carry no expression tree in the statement. Preflight walks them explicitly,
	// before execution resolves/evaluates them, so a revoked function cannot be invoked through them
	// (session.md §5.3).
	db.collectCatalogExprPrivs(stmt, &req)
	// REFRESH runs the stored body: EXECUTE on the functions it calls, and on those of the views it
	// reads (materialized-views.md §8). Its relations are read with the creator's authority and are
	// not checked.
	if rm := stmt.RefreshMatView; rm != nil && (rm.DB == nil || *rm.DB == "main") {
		if v := db.matview(rm.Name); v != nil && !v.Unparsed {
			var inner privReq
			collectQueryPrivs(v.Body, &inner, map[string]bool{})
			functions := inner.functions
			through := privReq{relations: inner.relations}
			db.collectViewFunctionPrivs(&through)
			functions = append(functions, through.functions...)
			req.functions = append(req.functions, functions...)
		}
	}
	// REINDEX INDEX reads its owning table's rows: SELECT on that table (indexes.md §10).
	if rx := stmt.Reindex; rx != nil && rx.Kind == reindexIndex && rx.HasName {
		var tableKey string
		var found bool
		if rx.DB != nil {
			if snap := db.snapForScope(*rx.DB); snap != nil {
				tableKey, _, found = snap.findIndex(rx.Name)
			}
		} else {
			tableKey, _, found = db.tempSnap().findIndex(rx.Name)
			if !found {
				tableKey, _, found = db.findIndex(rx.Name)
			}
		}
		if found {
			req.needTable(tableKey, PrivSelect)
		}
	}
	if req.isDDL {
		// DDL is gated by the kind of relation it targets (temp-tables.md §5): a session-local temp
		// object by allowTempDDL, everything else (persistent) by allowDDL.
		temp, persistent := db.ddlTargets(stmt, &req)
		allowed := (!persistent || db.session.allowDDL) && (!temp || db.session.allowTempDDL)
		if !allowed {
			return newError(InsufficientPrivilege, "permission denied: DDL is not permitted in this session")
		}
	}
	snap := db.readSnap()
	for _, t := range req.tables {
		key := t.name
		// Only a name that resolves to an existing catalog table is privilege-checked; a missing one is
		// left to raise 42P01 in execution (existence before authorization). A built-in catalog relation
		// (jed_tables / jed_columns) is gated exactly like a user table — per-table SELECT on its own
		// name under the session envelope, no special case (introspection.md §5) — so an explicit-grant
		// session sees the schema only if the host granted it.
		exists := isCatalogRelName(key)
		if !exists {
			_, exists = snap.table(key)
		}
		exists = exists || snap.view(key) != nil
		if exists && !db.session.privileges.AllowsTable(key, t.priv) {
			return newError(InsufficientPrivilege, "permission denied for table "+key)
		}
	}
	for _, fn := range req.functions {
		key := fn
		if !db.session.privileges.AllowsFunction(key) {
			return newError(InsufficientPrivilege, "permission denied for function "+key)
		}
	}
	return nil
}

// collectCatalogExprPrivs adds the named functions of the catalog expressions a write evaluates
// (session.md §5.3): the column defaults an INSERT fills (an omitted column, a DEFAULT slot) or an
// UPDATE / ON CONFLICT DO UPDATE assigns with SET c = DEFAULT, and the target table's CHECK
// constraints. These carry no expression in the statement itself, so preflight walks the selected
// catalog expressions before execution resolves or evaluates them. A write through an updatable view
// is retargeted first, as execution does (views.md §15.2), so the base table's defaults and CHECKs
// apply. Covers top-level, writable-CTE, and EXPLAIN-contained statements. An unresolved target or
// column is left to execution, so its error precedence is unchanged.
func (db *engine) collectCatalogExprPrivs(stmt statement, req *privReq) {
	if stmt.Update != nil {
		db.collectUpdateCatalogPrivs(stmt.Update, req)
	}
	if stmt.Insert != nil {
		db.collectInsertCatalogPrivs(stmt.Insert, req)
	}
	if stmt.Merge != nil {
		db.collectMergeCatalogPrivs(stmt.Merge, req)
	}
	if stmt.With != nil {
		for i := range stmt.With.Ctes {
			db.collectCteCatalogPrivs(&stmt.With.Ctes[i].Body, req)
		}
		db.collectCteCatalogPrivs(&stmt.With.Body, req)
	}
	if stmt.Explain != nil {
		db.collectCatalogExprPrivs(*stmt.Explain.Inner, req)
	}
	// A CREATE TABLE … AS whose own WITH writes (create-table-as.md §1) runs those writes, unless
	// WITH NO DATA never runs the query.
	if ct := stmt.CreateTable; ct != nil && ct.AsQuery != nil && ct.AsQuery.WithData && ct.AsQuery.Query.With != nil {
		for i := range ct.AsQuery.Query.With.Ctes {
			db.collectCteCatalogPrivs(&ct.AsQuery.Query.With.Ctes[i].Body, req)
		}
	}
}

func (db *engine) collectCteCatalogPrivs(body *cteBody, req *privReq) {
	if body.Update != nil {
		db.collectUpdateCatalogPrivs(body.Update, req)
	}
	if body.Insert != nil {
		db.collectInsertCatalogPrivs(body.Insert, req)
	}
	if body.Merge != nil {
		db.collectMergeCatalogPrivs(body.Merge, req)
	}
}

// collectMergeCatalogPrivs adds the catalog expressions a MERGE evaluates (spec/design/merge.md §10):
// the defaults of each INSERT action's omitted columns and DEFAULT slots, each UPDATE action's
// SET c = DEFAULT, and the target's CHECK constraints when any action writes.
func (db *engine) collectMergeCatalogPrivs(m *mergeStmt, req *privReq) {
	// A MERGE into a view is retargeted first, as execution does (views.md §15.8): SET c = DEFAULT
	// then assigns the view column default, and an INSERT applies the view column defaults in place
	// of the table's.
	original := m
	m, mv, err := db.rewriteMergeTarget(m)
	if err != nil {
		return
	}
	base, ok := db.lkpTableScoped(m.DB, m.Table)
	if !ok {
		return
	}
	locals := map[string]bool{}
	writes := false
	for ci := range m.Clauses {
		c := &m.Clauses[ci]
		table := base
		if mv != nil {
			if cvw := mv.clauses[ci]; cvw != nil && len(cvw.defaultOverrides) > 0 {
				var overriding *overridingKind
				if c.Action == mergeInsert {
					overriding = c.Overriding
				}
				if table, err = db.tableWithViewDefaults(base, cvw, overriding); err != nil {
					return
				}
			}
		}
		switch c.Action {
		case mergeUpdate:
			writes = true
			for i := range c.Assignments {
				if original.Clauses[ci].Assignments[i].IsDefault && !c.Assignments[i].IsDefault {
					collectExprPrivs(&c.Assignments[i].Value, req, locals)
				}
			}
			db.collectAssignmentDefaultPrivs(table, c.Assignments, req)
		case mergeInsert:
			writes = true
			n := len(table.Columns)
			targets := make([]int, 0, n)
			if c.Columns == nil {
				for i := 0; i < n; i++ {
					targets = append(targets, i)
				}
			} else {
				for _, name := range c.Columns {
					targets = append(targets, table.ColumnIndex(name))
				}
			}
			defaulted := make([]bool, n)
			for i := range defaulted {
				defaulted[i] = true
			}
			for p, v := range c.Values {
				if v.IsDefault || p >= len(targets) || targets[p] < 0 {
					continue
				}
				i := targets[p]
				identityUser := table.Columns[i].Identity != nil && c.Overriding != nil && *c.Overriding == overridingUser
				if !identityUser {
					defaulted[i] = false
				}
			}
			for i, need := range defaulted {
				if col := &table.Columns[i]; need && col.DefaultExpr != nil && !col.DefaultExpr.Unparsed {
					collectExprPrivs(&col.DefaultExpr.Expr, req, locals)
				}
			}
		}
	}
	if writes {
		collectCheckPrivs(base, req)
	}
}

func (db *engine) collectUpdateCatalogPrivs(upd *update, req *privReq) {
	original := upd
	upd, vw, err := db.rewriteUpdateTarget(upd)
	if err != nil {
		return
	}
	// A SET c = DEFAULT through a view assigns the view column default (views.md §16.1).
	if vw != nil {
		locals := map[string]bool{}
		for i := range upd.Assignments {
			if original.Assignments[i].IsDefault {
				collectExprPrivs(&upd.Assignments[i].Value, req, locals)
			}
		}
	}
	table, ok := db.lkpTableScoped(upd.DB, upd.Table)
	if !ok {
		return
	}
	db.collectAssignmentDefaultPrivs(table, upd.Assignments, req)
	collectCheckPrivs(table, req)
}

func (db *engine) collectInsertCatalogPrivs(ins *insert, req *privReq) {
	original := ins
	ins, vw, err := db.rewriteInsertTarget(ins)
	if err != nil {
		return
	}
	table, ok := db.lkpTableScoped(ins.DB, ins.Table)
	if !ok {
		return
	}
	// The view column defaults the INSERT applies replace the table's (views.md §16.1).
	if vw != nil && len(vw.defaultOverrides) > 0 {
		if table, err = db.tableWithViewDefaults(table, vw, ins.Overriding); err != nil {
			return
		}
	}
	if vw != nil && ins.OnConflict != nil && ins.OnConflict.DoUpdate {
		locals := map[string]bool{}
		for i := range ins.OnConflict.Assignments {
			if original.OnConflict.Assignments[i].IsDefault {
				collectExprPrivs(&ins.OnConflict.Assignments[i].Value, req, locals)
			}
		}
	}
	// The columns this INSERT defaults, exactly as execution selects them (dml.go): every column the
	// list omits (all of them for DEFAULT VALUES), every OVERRIDING USER VALUE identity column, and
	// every column a VALUES row fills with DEFAULT. An unknown or repeated list column is skipped —
	// execution reports it.
	n := len(table.Columns)
	provided := make([]int, n)
	for i := range provided {
		provided[i] = i
	}
	if ins.Columns != nil {
		for i := range provided {
			provided[i] = -1
		}
		for p, name := range ins.Columns {
			if idx := table.ColumnIndex(name); idx >= 0 && provided[idx] < 0 {
				provided[idx] = p
			}
		}
	}
	if ins.Overriding != nil && *ins.Overriding == overridingUser {
		for i := range table.Columns {
			if table.Columns[i].Identity != nil {
				provided[i] = -1
			}
		}
	}
	locals := map[string]bool{}
	for i, need := range insertDefaultNeeds(provided, ins.Rows) {
		if col := &table.Columns[i]; need && col.DefaultExpr != nil && !col.DefaultExpr.Unparsed {
			collectExprPrivs(&col.DefaultExpr.Expr, req, locals)
		}
	}
	if ins.OnConflict != nil && ins.OnConflict.DoUpdate {
		db.collectAssignmentDefaultPrivs(table, ins.OnConflict.Assignments, req)
	}
	collectCheckPrivs(table, req)
}

// collectCheckPrivs adds the named functions of a write target's CHECK constraints, which the write
// evaluates on each new row.
func collectCheckPrivs(table *catTable, req *privReq) {
	locals := map[string]bool{}
	for i := range table.Checks {
		// An unparsed check calls nothing this binary can name; the write itself fails XX003.
		if !table.Checks[i].Unparsed {
			collectExprPrivs(&table.Checks[i].Expr, req, locals)
		}
	}
	// Stored generation expressions (spec/design/generated-columns.md), which the write may
	// evaluate on each new row; an unparsed one fails the write XX003 itself.
	for i := range table.Columns {
		if g := table.Columns[i].Generated; g != nil && !g.Unparsed {
			collectExprPrivs(&g.Expr, req, locals)
		}
	}
}

func (db *engine) collectAssignmentDefaultPrivs(table *catTable, assignments []assignment, req *privReq) {
	locals := map[string]bool{}
	for i := range assignments {
		a := &assignments[i]
		if !a.IsDefault {
			continue
		}
		for ci := range table.Columns {
			col := &table.Columns[ci]
			if col.Name == a.Column && col.DefaultExpr != nil && !col.DefaultExpr.Unparsed {
				collectExprPrivs(&col.DefaultExpr.Expr, req, locals)
				break
			}
		}
	}
}

// alterTableTargetsTemp classifies ALTER TABLE for the split DDL capability gate. An explicit
// qualifier is authoritative: temp.t is temp DDL, while main.t and attachment.t are persistent DDL
// even when a same-named temp table exists. A bare name follows the normal temp-first resolution.
func (db *engine) alterTableTargetsTemp(at *alterTable) bool {
	if at.DB != nil {
		return *at.DB == "temp"
	}
	return db.isTempTable(at.Name) || db.isTempView(at.Name)
}

// viewNameTargetsTemp classifies a view name for the split DDL gate (views.md §10): temp.v is temp
// DDL, another qualifier is not, and a bare name is when it names one of the session's temporary
// views.
func (db *engine) viewNameTargetsTemp(q *string, name string) bool {
	if q != nil {
		return *q == "temp"
	}
	return db.isTempView(name)
}

// ddlTargets reports whether a DDL statement creates, drops or alters a temporary object and whether a
// persistent one (temp-tables.md §5). A CREATE TABLE is classified statically; the rest by resolving
// the name — a CREATE INDEX by its target table, a DROP INDEX by the index. An explicit database takes
// precedence, and a missing unqualified name is persistent. Only a DROP list may target both kinds.
func (db *engine) ddlTargets(stmt statement, req *privReq) (temp, persistent bool) {
	add := func(isTemp bool) {
		temp = temp || isTemp
		persistent = persistent || !isTemp
	}
	switch {
	case stmt.DropTable != nil:
		for _, name := range stmt.DropTable.Names {
			add(db.isTempTable(name))
		}
	case stmt.DropSequence != nil:
		for _, name := range stmt.DropSequence.Names {
			add(db.isTempSequence(name))
		}
	case stmt.DropView != nil:
		for _, qn := range stmt.DropView.Names {
			add(db.viewNameTargetsTemp(qn.DB, qn.Name))
		}
	case stmt.DropIndex != nil:
		for _, qn := range stmt.DropIndex.Names {
			if qn.DB != nil {
				add(*qn.DB == "temp")
			} else {
				add(db.isTempIndex(qn.Name))
			}
		}
	case stmt.CreateIndex != nil:
		add(db.isTempTableScoped(stmt.CreateIndex.DB, stmt.CreateIndex.Table))
	case stmt.AlterTable != nil:
		add(db.alterTableTargetsTemp(stmt.AlterTable))
	case stmt.CreateView != nil:
		// A temporary view's DDL is temp DDL too (views.md §10): spelled TEMP or temp., or naming one
		// of the session's temporary views.
		add(stmt.CreateView.Temporary || (stmt.CreateView.DB != nil && *stmt.CreateView.DB == "temp"))
	case stmt.AlterView != nil:
		add(db.viewNameTargetsTemp(stmt.AlterView.DB, stmt.AlterView.Name))
	case stmt.AlterSequence != nil:
		add(db.isTempSequence(stmt.AlterSequence.Name))
	default:
		add(req.isTempDDL)
	}
	return temp, persistent
}

// gateReadLanes runs the admission gates that the lazy read lanes (tryScanQuery / tryDeferredQuery)
// would otherwise skip. Those gates live on the materialized dispatchStmt / ExecuteStmtParams path, but
// a SELECT served by a streaming/deferred cursor never reaches it — so before Exec/Query became the one
// total seam, a read through the ergonomic Query path bypassed authorization entirely (a §13 hole).
// Enforcing them here makes Query a total AND safe seam: a read inside a failed block is 25P02, a
// lifetime-exhausted session is 54P02, and a restricted read is 42501 — whichever lane ends up serving
// it. The caller applies this only to reads (transaction control must still work in a failed block, and
// a write keeps its existing gating inside dispatch); the three checks are pure, so a read that falls
// through to the materialized path re-running them is harmless (identical result).
func (db *engine) gateReadLanes(stmt statement) error {
	db.session.resetStatementMemory()
	if db.session.tx != nil && db.session.tx.failed {
		return newError(InFailedSQLTransaction,
			"current transaction is aborted, commands ignored until end of transaction block")
	}
	if err := db.checkLifetimeAdmission(); err != nil {
		return err
	}
	if err := db.checkPrivileges(stmt); err != nil {
		return err
	}
	return db.checkMatviewsPopulated(stmt)
}

// failOpenBlock puts an open, failable transaction block into the aborted state (tx.failed). A no-op
// outside a block, and idempotent. This is the block-abort that a lazy read lane bypasses: the
// materialized ExecuteStmtParams poisons in its block branch, but a SELECT served by a streaming /
// deferred cursor never reaches it (transactions.md §6). PostgreSQL aborts a block on ANY statement
// error, so a failing read has to poison here — otherwise the next statement wrongly succeeds instead
// of 25P02. Only reads reach these paths (transaction control and writes go to dispatch, which
// self-poisons with the right nuance — a nested BEGIN's 25001 must NOT abort).
func (db *engine) failOpenBlock() {
	if db.session.tx != nil {
		db.session.tx.failed = true
	}
}

// poisonOnLaneErr aborts an open block when a lazy read lane returns an error at open time (a missing
// table, a denied read, a plan-time trap) — the counterpart to gateReadLanes: gateReadLanes enforces
// the admission gates the lanes skip, poisonOnLaneErr the block-abort they skip. Wraps a lane error
// return; the returned err is unchanged.
func (db *engine) poisonOnLaneErr(err error) error {
	if err != nil {
		db.failOpenBlock()
	}
	return err
}

// attachBlockPoison hooks a lazy-lane cursor so a DRAIN-time read error inside an open block aborts it
// too. A streaming (S3) / deferred (S7) cursor's error surfaces during the caller's Next(), after
// queryStmt has returned, so the open-time poisonOnLaneErr can't see it — the cursor's onErr hook does
// (executor's blocking buffered read already surfaces its error at open, poisoned above). A no-op when
// no block is open; the hook re-checks the block at error time (a read may outlive the block it began
// in — poisoning an already-ended block is harmless).
func (db *engine) attachBlockPoison(rows *Rows) *Rows {
	if db.session.tx != nil {
		rows.attachErrHook(func(error) { db.failOpenBlock() })
	}
	return rows
}

// collectStmtPrivs collects the privilege requirements of stmt (spec/design/session.md §5.3).
// Transaction control carries none (handled before dispatch); DDL just sets isDDL.
func collectStmtPrivs(stmt statement, req *privReq) {
	locals := map[string]bool{}
	switch {
	case stmt.Analyze != nil:
		req.isDDL = true
		req.needTable(stmt.Analyze.Name, PrivSelect)
	case stmt.Reindex != nil:
		// REINDEX is maintenance like ANALYZE (session.md §5.3): allowDDL, plus SELECT on the target
		// table — an INDEX target's owning table is added by checkPrivileges, which can resolve the
		// index. DATABASE / SYSTEM need only allowDDL (PostgreSQL's database-owner check). The temp
		// split (allowTempDDL) does not apply: it governs schema creation and removal, not
		// maintenance (spec/design/indexes.md §10).
		req.isDDL = true
		if stmt.Reindex.Kind == reindexTable && stmt.Reindex.HasName {
			req.needTable(stmt.Reindex.Name, PrivSelect)
		}
	case stmt.CreateTable != nil:
		req.isDDL = true
		// A temp table's DDL is gated by the temp-scoped split of allowDDL (temp-tables.md §5):
		// allowTempDDL for a session-local temp table.
		req.isTempDDL = stmt.CreateTable.Temp
		// `CREATE TABLE … AS` reads what its query reads, as PostgreSQL checks it when the query runs;
		// `WITH NO DATA` never runs the query, so it needs nothing on what the query names
		// (spec/design/create-table-as.md §4).
		if cta := stmt.CreateTable.AsQuery; cta != nil && cta.WithData {
			collectQueryPrivs(&cta.Query, req, locals)
		}
	case stmt.DropTable != nil, stmt.AlterTable != nil, stmt.CreateIndex != nil, stmt.DropIndex != nil,
		stmt.CreateType != nil, stmt.DropType != nil, stmt.AlterType != nil, stmt.CreateSequence != nil, stmt.DropSequence != nil,
		stmt.CreateDomain != nil, stmt.AlterDomain != nil, stmt.DropDomain != nil,
		stmt.CreateFunction != nil, stmt.DropFunction != nil, stmt.AlterFunction != nil,
		stmt.CreateOperator != nil, stmt.DropOperator != nil, stmt.CreateAggregate != nil,
		stmt.DropAggregate != nil, stmt.CreateCast != nil, stmt.DropCast != nil,
		stmt.AlterSequence != nil, stmt.DropView != nil, stmt.AlterView != nil:
		req.isDDL = true
	case stmt.CreateView != nil:
		req.isDDL = true
		// A materialized view's body is read with the creator's authority at every refresh, so CREATE
		// checks SELECT and EXECUTE on what it names — under WITH NO DATA too (materialized-views.md
		// §8). A plain view checks its owner privileges after planning.
		if stmt.CreateView.Materialized {
			if body, _, err := parseViewDefinition(stmt.CreateView.Body); err == nil {
				collectQueryPrivs(body, req, locals)
			}
		}
	case stmt.RefreshMatView != nil:
		// REFRESH is maintenance (allowDDL); the EXECUTE on its stored body's functions is added by
		// checkPrivileges, which can read the catalog (materialized-views.md §8).
		req.isDDL = true
	case stmt.Insert != nil:
		collectInsertPrivs(stmt.Insert, req, locals)
	case stmt.Select != nil:
		collectSelectPrivs(stmt.Select, req, locals)
	case stmt.SetOp != nil:
		collectSetopPrivs(stmt.SetOp, req, locals)
	case stmt.With != nil:
		collectWithPrivs(stmt.With, req, locals)
	case stmt.Update != nil:
		collectUpdatePrivs(stmt.Update, req, locals)
	case stmt.Delete != nil:
		collectDeletePrivs(stmt.Delete, req, locals)
	case stmt.Merge != nil:
		collectMergePrivs(stmt.Merge, req, locals)
	case stmt.Explain != nil:
		// EXPLAIN requires the inner statement's privileges (EXPLAIN INSERT needs INSERT, matching
		// PG). Plain EXPLAIN never executes, but authorization is checked on the inner regardless.
		collectStmtPrivs(*stmt.Explain.Inner, req)
	}
}

func collectInsertPrivs(ins *insert, req *privReq, locals map[string]bool) {
	// The write target needs INSERT. A VALUES expression slot needs what its sublinks read and the
	// functions it calls (grammar.md §16); an INSERT … SELECT source needs SELECT on its tables.
	req.needTable(ins.Table, PrivInsert)
	// PostgreSQL's ON CONFLICT and RETURNING rules (session.md §5.3): a conflict target reads the
	// arbiter columns (SELECT), DO UPDATE also updates (UPDATE), and a RETURNING that reads a column
	// reads the target (SELECT). A target-less DO NOTHING and a column-free RETURNING read nothing.
	if ins.OnConflict != nil {
		if ins.OnConflict.Target != nil {
			req.needTable(ins.Table, PrivSelect)
		}
		if ins.OnConflict.DoUpdate {
			req.needTable(ins.Table, PrivUpdate)
		}
	}
	if returningReadsColumns(ins.Returning) {
		req.needTable(ins.Table, PrivSelect)
	}
	if ins.Query != nil {
		collectQueryPrivs(ins.Query, req, locals)
	}
	for _, values := range ins.Rows {
		for _, v := range values {
			if v.IsExpr {
				collectExprPrivs(v.Expr, req, locals)
			}
		}
	}
	if ins.OnConflict != nil && ins.OnConflict.DoUpdate {
		for i := range ins.OnConflict.Assignments {
			collectExprPrivs(&ins.OnConflict.Assignments[i].Value, req, locals)
		}
		if ins.OnConflict.Filter != nil {
			collectExprPrivs(ins.OnConflict.Filter, req, locals)
		}
	}
	collectReturningPrivs(ins.Returning, req, locals)
}

func collectUpdatePrivs(upd *update, req *privReq, locals map[string]bool) {
	req.needTable(upd.Table, PrivUpdate)
	// SELECT on the target if it reads any column (session.md §5.3, PostgreSQL's rule at table
	// granularity): a column/subquery-referencing WHERE, RETURNING, or assignment RHS. A constant-only
	// `SET a = 1`, `WHERE true`, or `RETURNING 1` reads nothing, so UPDATE alone suffices.
	reads := (upd.Filter != nil && exprReadsColumns(upd.Filter)) || returningReadsColumns(upd.Returning)
	for i := range upd.Assignments {
		if exprReadsColumns(&upd.Assignments[i].Value) {
			reads = true
		}
	}
	if reads {
		req.needTable(upd.Table, PrivSelect)
	}
	for i := range upd.Assignments {
		collectExprPrivs(&upd.Assignments[i].Value, req, locals)
	}
	if upd.Filter != nil {
		collectExprPrivs(upd.Filter, req, locals)
	}
	collectReturningPrivs(upd.Returning, req, locals)
}

func collectDeletePrivs(del *deleteStmt, req *privReq, locals map[string]bool) {
	req.needTable(del.Table, PrivDelete)
	// DELETE reads the target's columns through a column/subquery-referencing WHERE or RETURNING
	// (session.md §5.3); `WHERE true` / `RETURNING 1` read nothing, so DELETE alone suffices.
	if (del.Filter != nil && exprReadsColumns(del.Filter)) || returningReadsColumns(del.Returning) {
		req.needTable(del.Table, PrivSelect)
	}
	if del.Filter != nil {
		collectExprPrivs(del.Filter, req, locals)
	}
	collectReturningPrivs(del.Returning, req, locals)
}

// collectMergePrivs collects a MERGE's privileges (spec/design/merge.md §10): SELECT on the target
// (its join condition reads it), the write privilege of each action kind a clause names, SELECT on
// what the source reads, and what every expression's sublinks and functions need.
func collectMergePrivs(m *mergeStmt, req *privReq, locals map[string]bool) {
	req.needTable(m.Table, PrivSelect)
	for _, c := range m.Clauses {
		switch c.Action {
		case mergeUpdate:
			req.needTable(m.Table, PrivUpdate)
		case mergeDelete:
			req.needTable(m.Table, PrivDelete)
		case mergeInsert:
			req.needTable(m.Table, PrivInsert)
		}
	}
	collectQueryPrivs(&m.Source, req, locals)
	collectExprPrivs(&m.On, req, locals)
	for ci := range m.Clauses {
		c := &m.Clauses[ci]
		if c.Condition != nil {
			collectExprPrivs(c.Condition, req, locals)
		}
		for i := range c.Assignments {
			collectExprPrivs(&c.Assignments[i].Value, req, locals)
		}
		for i := range c.Values {
			if !c.Values[i].IsDefault {
				collectExprPrivs(&c.Values[i].Expr, req, locals)
			}
		}
	}
	collectReturningPrivs(m.Returning, req, locals)
}

func collectQueryPrivs(qe *queryExpr, req *privReq, locals map[string]bool) {
	if qe.Select != nil {
		collectSelectPrivs(qe.Select, req, locals)
	} else if qe.SetOp != nil {
		collectSetopPrivs(qe.SetOp, req, locals)
	} else if qe.With != nil {
		// A nested WITH inherits the enclosing CTE names, then adds its own forward-visible names
		// (under RECURSIVE, each name is also visible inside its own body).
		scope := map[string]bool{}
		for name := range locals {
			scope[name] = true
		}
		for i := range qe.With.Ctes {
			if qe.With.Recursive {
				scope[qe.With.Ctes[i].Name] = true
			}
			collectCteBodyPrivs(&qe.With.Ctes[i].Body, req, scope)
			scope[qe.With.Ctes[i].Name] = true
		}
		collectQueryPrivs(qe.With.Body, req, scope)
	}
}

func collectSetopPrivs(so *setOp, req *privReq, locals map[string]bool) {
	collectQueryPrivs(&so.Lhs, req, locals)
	collectQueryPrivs(&so.Rhs, req, locals)
	collectOrderKeyPrivs(so.OrderBy, req, locals)
}

func collectWithPrivs(wq *withQuery, req *privReq, locals map[string]bool) {
	// A CTE name shadows a base table inside the WITH (a FROM <cte> is not a catalog object), so it is
	// added to the local scope and never privilege-checked. Forward-only visibility: each CTE body
	// sees the CTE names declared before it, and under RECURSIVE also its own name (recursive-cte.md
	// §3). A data-modifying body / primary needs the write privilege on its target table
	// (writable-cte.md).
	scope := map[string]bool{}
	for k := range locals {
		scope[k] = true
	}
	for i := range wq.Ctes {
		if wq.Recursive {
			scope[wq.Ctes[i].Name] = true
		}
		collectCteBodyPrivs(&wq.Ctes[i].Body, req, scope)
		scope[wq.Ctes[i].Name] = true
	}
	collectCteBodyPrivs(&wq.Body, req, scope)
}

// collectCteBodyPrivs collects the privilege requirements of a cte_body — a query, or a
// data-modifying statement (spec/design/writable-cte.md) which needs the write privilege on its
// target.
func collectCteBodyPrivs(body *cteBody, req *privReq, locals map[string]bool) {
	switch {
	case body.Query != nil:
		collectQueryPrivs(body.Query, req, locals)
	case body.Insert != nil:
		collectInsertPrivs(body.Insert, req, locals)
	case body.Update != nil:
		collectUpdatePrivs(body.Update, req, locals)
	case body.Merge != nil:
		collectMergePrivs(body.Merge, req, locals)
	default:
		collectDeletePrivs(body.Delete, req, locals)
	}
}

func collectSelectPrivs(s *selectStmt, req *privReq, locals map[string]bool) {
	if s.From != nil {
		collectTableRefPrivs(s.From, req, locals)
	}
	for i := range s.Joins {
		collectTableRefPrivs(&s.Joins[i].Table, req, locals)
		if s.Joins[i].On != nil {
			collectExprPrivs(s.Joins[i].On, req, locals)
		}
	}
	for i := range s.Items.Items {
		collectExprPrivs(&s.Items.Items[i].Expr, req, locals)
	}
	if s.Filter != nil {
		collectExprPrivs(s.Filter, req, locals)
	}
	for i := range s.GroupBy {
		s.GroupBy[i].forEachExpr(func(e *exprNode) {
			collectExprPrivs(e, req, locals)
		})
	}
	if s.Having != nil {
		collectExprPrivs(s.Having, req, locals)
	}
	for i := range s.Windows {
		collectWindowDefPrivs(&s.Windows[i].Def, req, locals)
	}
	collectOrderKeyPrivs(s.OrderBy, req, locals)
}

// collectOrderKeyPrivs walks an ORDER BY / WITHIN GROUP / in-aggregate ORDER BY key list (a bare
// column or ordinal key has no expression).
func collectOrderKeyPrivs(keys []orderKey, req *privReq, locals map[string]bool) {
	for i := range keys {
		if k := keys[i].Expr; k != nil {
			collectExprPrivs(k, req, locals)
		}
	}
}

// collectWindowDefPrivs walks a window definition's PARTITION BY and ORDER BY expressions and its
// frame offsets (window.md).
func collectWindowDefPrivs(w *windowDef, req *privReq, locals map[string]bool) {
	for i := range w.Partition {
		collectExprPrivs(&w.Partition[i], req, locals)
	}
	for i := range w.Order {
		collectExprPrivs(&w.Order[i].Expr, req, locals)
	}
	if f := w.Frame; f != nil {
		for _, b := range []*frameBound{&f.Start, &f.End} {
			if b.Kind == framePreceding || b.Kind == frameFollowing {
				collectExprPrivs(&b.Offset, req, locals)
			}
		}
	}
}

func collectTableRefPrivs(t *tableRef, req *privReq, locals map[string]bool) {
	switch {
	case t.IsFunc:
		// A set-returning function used as a row source — EXECUTE on the function; its args are exprs.
		req.needFunction(t.Name)
		for _, a := range t.Args {
			collectExprPrivs(a, req, locals)
		}
	case t.Subquery != nil:
		collectQueryPrivs(t.Subquery, req, locals)
	case t.Values != nil:
		for _, row := range t.Values {
			for _, e := range row {
				collectExprPrivs(e, req, locals)
			}
		}
	case t.JsonTable != nil:
		// JSON_TABLE is syntax, not a named function or a table: its name is only the row source's
		// label. The context item and path are expressions (json-table.md).
		collectExprPrivs(t.JsonTable.Ctx, req, locals)
		collectExprPrivs(t.JsonTable.Path, req, locals)
		for i := range t.JsonTable.Passing {
			collectExprPrivs(&t.JsonTable.Passing[i].Expr, req, locals)
		}
	default:
		// A base-table reference (not a CTE / derived-table label) — needs SELECT. A qualified name
		// never resolves to a CTE (attached-databases.md §3), so a CTE cannot shadow it.
		if t.DB != nil || !locals[t.Name] {
			req.needTable(t.Name, PrivSelect)
			req.relations = append(req.relations, relationRef{db: t.DB, name: t.Name})
		}
	}
}

// returningReadsColumns reports whether a RETURNING list reads the target's columns: `*` does, and
// so does any item that references a column or holds a subquery.
func returningReadsColumns(returning *returningClause) bool {
	if returning == nil {
		return false
	}
	if returning.Items.All {
		return true
	}
	for i := range returning.Items.Items {
		if exprReadsColumns(&returning.Items.Items[i].Expr) {
			return true
		}
	}
	return false
}

func collectReturningPrivs(returning *returningClause, req *privReq, locals map[string]bool) {
	if returning == nil {
		return
	}
	for i := range returning.Items.Items {
		collectExprPrivs(&returning.Items.Items[i].Expr, req, locals)
	}
}

// collectExprPrivs is exhaustive over Expr (mirroring exprCallsSeqMutator): collect every named
// function call (EXECUTE) and walk every subquery (its tables need SELECT).
func collectExprPrivs(e *exprNode, req *privReq, locals map[string]bool) {
	switch e.Kind {
	case exprFuncCall:
		req.needFunction(e.FuncCall.Name)
		for _, a := range e.FuncCall.Args {
			collectExprPrivs(a, req, locals)
		}
		// The positions outside the argument list run expressions too: the FILTER condition, the
		// WITHIN GROUP and in-aggregate ORDER BY keys (aggregates.md §11/§13/§22), and an inline
		// OVER definition (a named one is walked with its WINDOW clause).
		if e.FuncCall.Filter != nil {
			collectExprPrivs(e.FuncCall.Filter, req, locals)
		}
		collectOrderKeyPrivs(e.FuncCall.WithinGroup, req, locals)
		collectOrderKeyPrivs(e.FuncCall.AggOrder, req, locals)
		if e.FuncCall.Over != nil {
			collectWindowDefPrivs(e.FuncCall.Over, req, locals)
		}
	case exprColumn, exprQualifiedColumn, exprLiteral, exprTypedLiteral, exprParam:
		// leaf — nothing to collect
	case exprRow, exprArray:
		for i := range e.RowItems {
			collectExprPrivs(&e.RowItems[i], req, locals)
		}
	case exprFieldAccess, exprFieldStar:
		collectExprPrivs(e.Base, req, locals)
	case exprQualifiedStar, exprStar:
		// `t.*` names a relation already in FROM — its SELECT privilege is required by the FROM
		// clause itself, so the star adds no new function/table privilege here.
	case exprSubscript:
		collectExprPrivs(e.Base, req, locals)
		for i := range e.Subscripts {
			sub := &e.Subscripts[i]
			if sub.Index != nil {
				collectExprPrivs(sub.Index, req, locals)
			}
			if sub.Lower != nil {
				collectExprPrivs(sub.Lower, req, locals)
			}
			if sub.Upper != nil {
				collectExprPrivs(sub.Upper, req, locals)
			}
		}
	case exprCast:
		collectExprPrivs(&e.Cast.Inner, req, locals)
	case exprExtract:
		collectExprPrivs(&e.Extract.Source, req, locals)
	case exprCollate:
		collectExprPrivs(&e.Collate.Inner, req, locals)
	case exprUnary:
		collectExprPrivs(&e.Unary.Operand, req, locals)
	case exprIsNull:
		collectExprPrivs(&e.IsNullOf.Operand, req, locals)
	case exprIsJson:
		collectExprPrivs(&e.IsJsonOf.Operand, req, locals)
	case exprJsonCtor:
		collectExprPrivs(&e.JsonCtorOf.Operand, req, locals)
	case exprJsonExists:
		collectExprPrivs(&e.JsonExists.Ctx, req, locals)
		collectExprPrivs(&e.JsonExists.Path, req, locals)
		for i := range e.JsonExists.Passing {
			collectExprPrivs(&e.JsonExists.Passing[i].Expr, req, locals)
		}
	case exprJsonValue:
		collectExprPrivs(&e.JSONValue.Ctx, req, locals)
		collectExprPrivs(&e.JSONValue.Path, req, locals)
		for i := range e.JSONValue.Passing {
			collectExprPrivs(&e.JSONValue.Passing[i].Expr, req, locals)
		}
	case exprJsonQuery:
		collectExprPrivs(&e.JsonQuery.Ctx, req, locals)
		collectExprPrivs(&e.JsonQuery.Path, req, locals)
		for i := range e.JsonQuery.Passing {
			collectExprPrivs(&e.JsonQuery.Passing[i].Expr, req, locals)
		}
	case exprBinary:
		collectExprPrivs(&e.Binary.Lhs, req, locals)
		collectExprPrivs(&e.Binary.Rhs, req, locals)
	case exprIsDistinct:
		collectExprPrivs(&e.IsDistinct.Lhs, req, locals)
		collectExprPrivs(&e.IsDistinct.Rhs, req, locals)
	case exprLike:
		collectExprPrivs(&e.Like.Lhs, req, locals)
		collectExprPrivs(&e.Like.Rhs, req, locals)
	case exprRegex:
		collectExprPrivs(&e.Regex.Lhs, req, locals)
		collectExprPrivs(&e.Regex.Rhs, req, locals)
	case exprIn:
		collectExprPrivs(&e.In.Lhs, req, locals)
		for i := range e.In.List {
			collectExprPrivs(&e.In.List[i], req, locals)
		}
	case exprBetween:
		collectExprPrivs(&e.Between.Lhs, req, locals)
		collectExprPrivs(&e.Between.Lo, req, locals)
		collectExprPrivs(&e.Between.Hi, req, locals)
	case exprCase:
		if e.Case.Operand != nil {
			collectExprPrivs(e.Case.Operand, req, locals)
		}
		for i := range e.Case.Whens {
			collectExprPrivs(&e.Case.Whens[i].Cond, req, locals)
			collectExprPrivs(&e.Case.Whens[i].Result, req, locals)
		}
		if e.Case.Els != nil {
			collectExprPrivs(e.Case.Els, req, locals)
		}
	case exprCoalesce:
		for i := range e.Coalesce {
			collectExprPrivs(&e.Coalesce[i], req, locals)
		}
	case exprGreatestLeast:
		for i := range e.GreatestLeast {
			collectExprPrivs(&e.GreatestLeast[i], req, locals)
		}
	case exprNullIf:
		for i := range e.NullIf {
			collectExprPrivs(&e.NullIf[i], req, locals)
		}
	case exprScalarSubquery, exprArraySubquery, exprExists:
		collectQueryPrivs(e.Subquery, req, locals)
	case exprInSubquery:
		collectExprPrivs(&e.InSubquery.Lhs, req, locals)
		collectQueryPrivs(&e.InSubquery.Query, req, locals)
	case exprQuantifiedSubquery:
		collectExprPrivs(&e.QuantifiedSubquery.Lhs, req, locals)
		collectQueryPrivs(&e.QuantifiedSubquery.Query, req, locals)
	case exprQuantified:
		collectExprPrivs(&e.Quantified.Lhs, req, locals)
		collectExprPrivs(&e.Quantified.Array, req, locals)
	}
}

// exprReadsColumns reports whether e reads a stored column or a subquery's rows — the trigger for an
// UPDATE's SELECT requirement on its target (spec/design/session.md §5.3). A column reference or any
// subquery counts; a pure constant / parameter expression does not. Exhaustive over Expr.
func exprReadsColumns(e *exprNode) bool {
	switch e.Kind {
	case exprColumn, exprQualifiedColumn:
		return true
	case exprScalarSubquery, exprArraySubquery, exprExists, exprInSubquery, exprQuantifiedSubquery:
		return true
	case exprLiteral, exprTypedLiteral, exprParam:
		return false
	case exprRow, exprArray:
		for i := range e.RowItems {
			if exprReadsColumns(&e.RowItems[i]) {
				return true
			}
		}
		return false
	case exprFieldAccess, exprFieldStar:
		return exprReadsColumns(e.Base)
	case exprQualifiedStar, exprStar:
		return true // `t.*` reads the relation's columns (e.g. `RETURNING t.*`)

	case exprSubscript:
		if exprReadsColumns(e.Base) {
			return true
		}
		for i := range e.Subscripts {
			sub := &e.Subscripts[i]
			if sub.Index != nil && exprReadsColumns(sub.Index) {
				return true
			}
			if sub.Lower != nil && exprReadsColumns(sub.Lower) {
				return true
			}
			if sub.Upper != nil && exprReadsColumns(sub.Upper) {
				return true
			}
		}
		return false
	case exprCast:
		return exprReadsColumns(&e.Cast.Inner)
	case exprExtract:
		return exprReadsColumns(&e.Extract.Source)
	case exprCollate:
		return exprReadsColumns(&e.Collate.Inner)
	case exprUnary:
		return exprReadsColumns(&e.Unary.Operand)
	case exprIsNull:
		return exprReadsColumns(&e.IsNullOf.Operand)
	case exprIsJson:
		return exprReadsColumns(&e.IsJsonOf.Operand)
	case exprIsBool:
		return exprReadsColumns(&e.IsBoolOf.Operand)
	case exprJsonCtor:
		return exprReadsColumns(&e.JsonCtorOf.Operand)
	case exprJsonExists:
		return exprReadsColumns(&e.JsonExists.Ctx) || exprReadsColumns(&e.JsonExists.Path) ||
			passingAny(e.JsonExists.Passing, exprReadsColumns)
	case exprJsonValue:
		return exprReadsColumns(&e.JSONValue.Ctx) || exprReadsColumns(&e.JSONValue.Path) ||
			passingAny(e.JSONValue.Passing, exprReadsColumns)
	case exprJsonQuery:
		return exprReadsColumns(&e.JsonQuery.Ctx) || exprReadsColumns(&e.JsonQuery.Path) ||
			passingAny(e.JsonQuery.Passing, exprReadsColumns)
	case exprFuncCall:
		for _, a := range e.FuncCall.Args {
			if exprReadsColumns(a) {
				return true
			}
		}
		return false
	case exprBinary:
		return exprReadsColumns(&e.Binary.Lhs) || exprReadsColumns(&e.Binary.Rhs)
	case exprIsDistinct:
		return exprReadsColumns(&e.IsDistinct.Lhs) || exprReadsColumns(&e.IsDistinct.Rhs)
	case exprLike:
		return exprReadsColumns(&e.Like.Lhs) || exprReadsColumns(&e.Like.Rhs)
	case exprRegex:
		return exprReadsColumns(&e.Regex.Lhs) || exprReadsColumns(&e.Regex.Rhs)
	case exprIn:
		if exprReadsColumns(&e.In.Lhs) {
			return true
		}
		for i := range e.In.List {
			if exprReadsColumns(&e.In.List[i]) {
				return true
			}
		}
		return false
	case exprBetween:
		return exprReadsColumns(&e.Between.Lhs) || exprReadsColumns(&e.Between.Lo) || exprReadsColumns(&e.Between.Hi)
	case exprCase:
		if e.Case.Operand != nil && exprReadsColumns(e.Case.Operand) {
			return true
		}
		for i := range e.Case.Whens {
			if exprReadsColumns(&e.Case.Whens[i].Cond) || exprReadsColumns(&e.Case.Whens[i].Result) {
				return true
			}
		}
		if e.Case.Els != nil && exprReadsColumns(e.Case.Els) {
			return true
		}
		return false
	case exprCoalesce:
		for i := range e.Coalesce {
			if exprReadsColumns(&e.Coalesce[i]) {
				return true
			}
		}
		return false
	case exprGreatestLeast:
		for i := range e.GreatestLeast {
			if exprReadsColumns(&e.GreatestLeast[i]) {
				return true
			}
		}
		return false
	case exprNullIf:
		for i := range e.NullIf {
			if exprReadsColumns(&e.NullIf[i]) {
				return true
			}
		}
		return false
	case exprQuantified:
		return exprReadsColumns(&e.Quantified.Lhs) || exprReadsColumns(&e.Quantified.Array)
	default:
		return false
	}
}
