package jed

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// Statement dispatch and DDL execution. This file holds the post-privilege statement traffic cop
// (stmtKind/dispatchStmt/dispatchStmtBody that route a parsed statement to its executor) and the DDL
// executors themselves: CREATE/DROP TABLE (executeCreateTable with CHECK/DEFAULT/serial resolution,
// executeDropTable), CREATE/DROP INDEX, CREATE/DROP TYPE, and CREATE/DROP/ALTER SEQUENCE, plus the
// sequence-definition builders (buildSequenceDef/applySeqAlter/chooseSerialSeqName).

// rexprChildren returns the direct resolved-expression children of node in a deterministic
// evaluation-tree order — the Go counterpart of Rust's estimator_expression_children: every
// subexpression the evaluator would recurse into. Used to walk an index key/predicate expression for
// host-function dependencies (spec/design/extensibility.md §8.1). A leaf returns none.
func rexprChildren(node *rExpr) []*rExpr {
	var out []*rExpr
	add := func(c *rExpr) {
		if c != nil {
			out = append(out, c)
		}
	}
	add(node.operand)
	add(node.lhs)
	add(node.rhs)
	for _, arm := range node.caseArms {
		add(arm.cond)
		add(arm.result)
	}
	add(node.caseEls)
	for _, a := range node.sargs {
		add(a)
	}
	return append(out, subscriptBounds(node)...)
}

// subscriptBounds returns the bound expressions of a reSubscript's specs, in order (an index, or a
// slice's present lower and upper bounds); none for any other node. The walkers that list a node's
// children themselves read these too.
func subscriptBounds(node *rExpr) []*rExpr {
	var out []*rExpr
	for _, s := range node.subs {
		for _, b := range []*rExpr{s.index, s.lower, s.upper} {
			if b != nil {
				out = append(out, b)
			}
		}
	}
	return out
}

// walkIndexExprHostFuncs invokes visit on every call of a host function reachable in a resolved
// index key/predicate expression, in evaluation-tree order — the shared traversal
// collectIndexHostDeps + verifyIndexHostDeps both drive (spec/design/extensibility.md §8.1, step 4).
// A call is a host-function node (reHostFunc: a call, a host operator or a registered scalar cast),
// fn its function, or an element-wise array cast through a registered cast's function
// (reArrayCast with hostElemCall), fn that function: the cast calls it on every element, so every
// rule that reads calls reads it (host-types.md §5.2). A host function naming an engine kernel is
// its built-in node with kreg set (engine_kernel.go), fn the function: it is a registration the
// expression depends on, though it runs as the built-in does.
func walkIndexExprHostFuncs(node *rExpr, visit func(n *rExpr, fn int) error) error {
	return walkScalarCalls(node, false, visit)
}

// Persisted bindings include calls through SQL definitions. Other users
// of the host traversal only need calls into the embedding application.
func walkScalarCalls(node *rExpr, includeSQL bool, visit func(n *rExpr, fn int) error) error {
	if node == nil {
		return nil
	}
	switch {
	case !includeSQL && node.fileDefCall():
	case node.kind == reHostFunc:
		if err := visit(node, node.index); err != nil {
			return err
		}
	case node.kreg != nil:
		if err := visit(node, node.kreg.fn); err != nil {
			return err
		}
	case node.kind == reArrayCast && node.hostElemMode == hostElemCall:
		if err := visit(node, node.hostElemFn); err != nil {
			return err
		}
	}
	for _, child := range rexprChildren(node) {
		if err := walkScalarCalls(child, includeSQL, visit); err != nil {
			return err
		}
	}
	return nil
}

// hostCallText names a host call walkIndexExprHostFuncs visited, for a message: the call's text (a
// function's name, an operator's symbol), or the cast function's name for an element-wise cast.
func hostCallText(n *rExpr, hf *hostFuncEntry) string {
	if n.kind == reHostFunc {
		return n.cText
	}
	if n.kreg != nil {
		return n.kreg.label
	}
	return hf.name
}

// collectIndexHostDeps walks a resolved index key/predicate expression and collects the HOST-FUNCTION
// dependencies it references (spec/design/extensibility.md §8.1, delivery step 4), enforcing the two
// admission rules a host function must meet to back a PERSISTED index:
//   - IMMUTABLE — PostgreSQL requires index-expression functions to be immutable; jed adds it because
//     a volatile/stable function would make the stored keys meaningless (42P17).
//   - a component identity — without a stable identity + version the file cannot record a dependency it
//     can re-check on reopen (42P17, §7). (This also closes the latent leak where any host function —
//     even a volatile one — silently passed the syntactic immutability walk.)
//
// Deduplicated by (name, arg types); the caller sorts for a stable on-disk order.
func collectIndexHostDeps(node *rExpr, reg *hostRegistry, out *[]hostFuncDep) error {
	return collectHostDeps(node, reg, true, "an index expression", out)
}

// collectCheckHostDeps collects a resolved CHECK expression's host-function dependencies
// (spec/design/extensibility.md §7.1.2), sorted for the on-disk order. Unlike an index, a check
// has no volatility gate — the built-in rule admits CHECK (ts < now()), and nothing relies on a
// check being immutable — but each host function must declare a component identity (42P17) so a
// swapped implementation is detectable. nil for a check that calls no host function.
func collectCheckHostDeps(node *rExpr, reg *hostRegistry) ([]hostFuncDep, error) {
	var deps []hostFuncDep
	if err := collectHostDeps(node, reg, false, "a check constraint", &deps); err != nil {
		return nil, err
	}
	sortHostDeps(deps)
	return deps, nil
}

// sortHostDeps fixes a stable on-disk / cross-core order (CLAUDE.md §8): by name, then by the
// argument types' names compared one by one (a list before every list it is a prefix of), so neither
// registration order nor a file's type directory numbering leaks into the order (format.md *Version
// scope*, v31 and v74).
func sortHostDeps(deps []hostFuncDep) {
	slices.SortFunc(deps, func(a, b hostFuncDep) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		for i := 0; i < len(a.ArgTypes) && i < len(b.ArgTypes); i++ {
			if c := strings.Compare(a.depArgName(i), b.depArgName(i)); c != 0 {
				return c
			}
		}
		if len(a.ArgTypes) == len(b.ArgTypes) && a.File != b.File {
			if a.File {
				return 1
			}
			return -1
		}
		return len(a.ArgTypes) - len(b.ArgTypes)
	})
}

// collectHostDeps is the shared walk behind collectIndexHostDeps / collectCheckHostDeps: it admits
// each host call (requireImmutable only for an index) and appends one dependency per distinct
// (name, arg types) signature to out.
func collectHostDeps(node *rExpr, reg *hostRegistry, requireImmutable bool, site string, out *[]hostFuncDep) error {
	return walkScalarCalls(node, true, func(n *rExpr, fn int) error {
		hf := reg.function(fn)
		if requireImmutable && hf.volatility != VolatilityImmutable {
			return newError(InvalidObjectDefinition,
				"host function "+hostCallText(n, hf)+" in "+site+" must be IMMUTABLE")
		}
		if hf.castKernel {
			// A cast computed directly by a kernel: the kernel is public API (kernels.toml), so the
			// expression records no dependency on it.
			return nil
		}
		if hf.def == nil && hf.componentID == nil {
			return newError(InvalidObjectDefinition,
				"host function "+hostCallText(n, hf)+" used in "+site+" must declare a component identity")
		}
		recordBinding(out, hf, callRole(n))
		return nil
	})
}

// verifyIndexHostDeps verifies a resolved index key/predicate expression's host-function references
// still match the dependencies persisted with the index (spec/design/extensibility.md §8.1/§11,
// delivery step 4) — the reopen soundness check. Called on every per-statement re-resolution: if the
// current registry supplies a DIFFERENT component_id or a BUMPED semantic_version for a signature the
// index depends on, the stored keys are stale, so this returns XX002, which the READ path swallows
// (resolveIndex's error → the planner skips the index, a correct heap scan) and a WRITE propagates
// (the table is read-only until a rebuild). A MISSING function is caught earlier by resolution itself
// (42883). A no-op for an index that records no host dependency.
func verifyIndexHostDeps(node *rExpr, reg *hostRegistry, deps []hostFuncDep) error {
	return walkScalarCalls(node, true, func(n *rExpr, fn int) error {
		hf := reg.function(fn)
		if hostDepMatches(hf, deps) {
			return nil
		}
		return newError(CollationVersionMismatch,
			"index depends on host function "+hostCallText(n, hf)+" whose registered component/version no longer "+
				"matches the file; the index is unusable until it is rebuilt")
	})
}

// verifyCheckHostDeps is verifyIndexHostDeps for a CHECK (spec/design/extensibility.md §7.1.2): every
// host call the resolved check makes must match a dependency persisted with it, else XX002. Unlike an
// index there is no read-side fallback to take — only a statement that evaluates the check resolves it.
// A check that persisted no dependency but now resolves to a host function fails the same way.
func verifyCheckHostDeps(name string, node *rExpr, reg *hostRegistry, deps []hostFuncDep) error {
	if call := staleHostCall(node, reg, deps); call != "" {
		return newError(CollationVersionMismatch, "check constraint "+name+" depends on host function "+call+
			" whose registered component/version no longer matches the file; the constraint must be re-added")
	}
	return nil
}

// staleHostCall is the shared walk of verifyCheckHostDeps and its kin: the text of the first host call
// of node that no dependency of deps matches, "" when every one does (each caller's XX002 names it).
func staleHostCall(node *rExpr, reg *hostRegistry, deps []hostFuncDep) string {
	var call string
	_ = walkScalarCalls(node, true, func(n *rExpr, fn int) error {
		hf := reg.function(fn)
		if hostDepMatches(hf, deps) {
			return nil
		}
		call = hostCallText(n, hf)
		return errStopWalk
	})
	return call
}

// errStopWalk ends a walk early; staleHostCall discards it.
var errStopWalk = errors.New("stop")

// staleHostDep names a changed function or one that uses a changed concrete type
// ("" when all are current). Check before re-recording dependencies for stored
// values that were not recomputed (builtin-registration.md §7 step 7a).
// A missing or changed function takes priority over a type-only mismatch
// in an index's integrity report (integrity-check.md §3.5).
func staleHostDep(reg *hostRegistry, deps []hostFuncDep) (name string, typeOnly bool) {
	for _, dep := range deps {
		id, ok := reg.resolveDep(dep)
		if !ok || !hostDepMatches(reg.function(id), []hostFuncDep{dep}) {
			return dep.Name, false
		}
		if name == "" && dep.hasChangedType(reg.function(id)) {
			name = dep.Name
		}
	}
	return name, name != ""
}

// hostDepMatches reports whether a resolved host function's current registration matches one of deps
// by signature, component identity, and semantic version.
func hostDepMatches(hf *hostFuncEntry, deps []hostFuncDep) bool {
	if hf.castKernel {
		return true // a kernel cast records no dependency (collectHostDeps)
	}
	for _, d := range deps {
		if d.matchesImplementation(hf) {
			return true
		}
	}
	return false
}

// stmtKind is a short label for a statement kind, for the 25006 read-only-violation message (the
// message text is informational — never matched; spec/design/conformance.md §2).
func stmtKind(stmt statement) string {
	switch {
	case stmt.Analyze != nil:
		return "ANALYZE"
	case stmt.CreateTable != nil:
		return "CREATE TABLE"
	case stmt.DropTable != nil:
		return "DROP TABLE"
	case stmt.AlterTable != nil:
		return "ALTER TABLE"
	case stmt.CreateIndex != nil:
		return "CREATE INDEX"
	case stmt.DropIndex != nil:
		return "DROP INDEX"
	case stmt.Reindex != nil:
		return "REINDEX"
	case stmt.CreateType != nil:
		return "CREATE TYPE"
	case stmt.DropType != nil:
		return "DROP TYPE"
	case stmt.AlterType != nil:
		return "ALTER TYPE"
	case stmt.CreateFunction != nil:
		return "CREATE FUNCTION"
	case stmt.DropFunction != nil:
		return "DROP FUNCTION"
	case stmt.AlterFunction != nil:
		return "ALTER FUNCTION"
	case stmt.CreateOperator != nil:
		return "CREATE OPERATOR"
	case stmt.DropOperator != nil:
		return "DROP OPERATOR"
	case stmt.CreateAggregate != nil:
		return "CREATE AGGREGATE"
	case stmt.DropAggregate != nil:
		return "DROP AGGREGATE"
	case stmt.CreateCast != nil:
		return "CREATE CAST"
	case stmt.DropCast != nil:
		return "DROP CAST"
	case stmt.CreateDomain != nil:
		return "CREATE DOMAIN"
	case stmt.AlterDomain != nil:
		return "ALTER DOMAIN"
	case stmt.DropDomain != nil:
		return "DROP DOMAIN"
	case stmt.CreateSequence != nil:
		return "CREATE SEQUENCE"
	case stmt.AlterSequence != nil:
		return "ALTER SEQUENCE"
	case stmt.DropSequence != nil:
		return "DROP SEQUENCE"
	case stmt.CreateView != nil && stmt.CreateView.Materialized:
		return "CREATE MATERIALIZED VIEW"
	case stmt.CreateView != nil:
		return "CREATE VIEW"
	case stmt.DropView != nil && stmt.DropView.Materialized:
		return "DROP MATERIALIZED VIEW"
	case stmt.DropView != nil:
		return "DROP VIEW"
	case stmt.AlterView != nil && stmt.AlterView.Materialized:
		return "ALTER MATERIALIZED VIEW"
	case stmt.AlterView != nil:
		return "ALTER VIEW"
	case stmt.RefreshMatView != nil:
		return "REFRESH MATERIALIZED VIEW"
	case stmt.Insert != nil:
		return "INSERT"
	case stmt.Update != nil:
		return "UPDATE"
	case stmt.Delete != nil:
		return "DELETE"
	case stmt.Merge != nil:
		return stmt.Merge.Origin.tag()
	case stmt.Truncate != nil:
		return "TRUNCATE TABLE"
	case stmt.Explain != nil:
		return "EXPLAIN"
	default:
		return "statement"
	}
}

// dispatchStmt routes one parsed statement to its executor. The autocommit transaction handling
// (capture / durable commit / rollback-on-error) lives in ExecuteStmtParams.
func (db *engine) dispatchStmt(stmt statement, params []Value) (outcome, error) {
	db.domainPlans.clear()
	return db.dispatchStmtCached(stmt, params, nil, false)
}

// dispatchStmtCached is dispatchStmt with the private prepared-INSERT slot. Admission remains ahead
// of cache lookup, so a hit cannot bypass lifetime or privilege gates (api.md §2.4).
func (db *engine) dispatchStmtCached(stmt statement, params []Value, ic *insertStmtCache, allowInsertFill bool) (outcome, error) {
	// Lifetime budget admission (spec/design/session.md §5.4): once the session's cumulative cost has
	// reached lifetime_max_cost, every further statement is rejected 54P02 BEFORE it can accrue —
	// checked ahead of privileges/existence, so an exhausted session runs nothing. A no-op when the
	// budget is unlimited (the default). Transaction control (BEGIN/COMMIT/ROLLBACK) never reaches
	// dispatch (handled earlier), so an exhausted session can still close out an open block.
	if err := db.checkLifetimeAdmission(); err != nil {
		return outcome{}, err
	}
	// Authorization (spec/design/session.md §5.3): enforce the session's privilege envelope before the
	// statement runs — DDL gated by allowDDL, DML by per-table/per-function privileges, all 42501.
	// Skipped on a fully-permissive session (the default), so the common path pays nothing. The
	// physical access-mode gate (25006) is checked earlier in ExecuteStmtParams, so it wins when both
	// apply.
	if err := db.checkPrivileges(stmt); err != nil {
		return outcome{}, err
	}
	// A statement that reads an unpopulated materialized view is 55000 before it runs
	// (materialized-views.md §4).
	if err := db.checkMatviewsPopulated(stmt); err != nil {
		return outcome{}, err
	}
	out, err := db.dispatchStmtBodyCached(stmt, params, ic, allowInsertFill)
	// Publish the writer's edited GiST roots for the next statement and
	// run the initial bulk build of any new indexes (gist.md §4.1).
	if err == nil {
		if herr := db.refreshGistTreesIfDirty(); herr != nil {
			return outcome{}, herr
		}
	}
	return out, err
}

// Refresh only the domains the transaction has changed. An attached file
// may already contain GiST indexes even though creating them there is gated.
func (db *engine) refreshGistTreesIfDirty() error {
	tx := db.session.tx
	if tx == nil {
		return nil
	}
	if tx.mainDirty {
		if err := tx.working.refreshGistTrees(); err != nil {
			return err
		}
	}
	if tx.tempDirty {
		if err := tx.tempWorking.refreshGistTrees(); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(tx.attachDirty)) {
		if snap := tx.attachWorking[name]; snap != nil {
			if err := snap.refreshGistTrees(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (db *engine) dispatchStmtBody(stmt statement, params []Value) (outcome, error) {
	return db.dispatchStmtBodyCached(stmt, params, nil, false)
}

func (db *engine) dispatchStmtBodyCached(stmt statement, params []Value, ic *insertStmtCache, allowInsertFill bool) (outcome, error) {
	// The database a table-naming error concerns (spec/design/error-fields.md §12): the statement's
	// target qualifier, else the implicit scope. UPDATE and DELETE stamp their own (they also run as
	// writable-CTE children).
	var targetDB *string
	switch {
	case stmt.CreateTable != nil && stmt.CreateTable.Temp:
		temp := "temp"
		targetDB = &temp
	case stmt.CreateTable != nil:
		targetDB = stmt.CreateTable.DB
	case stmt.AlterTable != nil:
		targetDB = stmt.AlterTable.DB
	case stmt.CreateIndex != nil:
		targetDB = stmt.CreateIndex.DB
	case stmt.Insert != nil:
		targetDB = stmt.Insert.DB
	}
	out, err := db.dispatchStmtTarget(stmt, params, ic, allowInsertFill)
	if err != nil {
		return out, db.stampDatabase(targetDB, err)
	}
	return out, nil
}

func (db *engine) dispatchStmtTarget(stmt statement, params []Value, ic *insertStmtCache, allowInsertFill bool) (outcome, error) {
	switch {
	case stmt.Analyze != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeAnalyze(stmt.Analyze)
	case stmt.CreateTable != nil && stmt.CreateTable.AsQuery != nil:
		// `CREATE TABLE … AS` runs a query, so its `$N` parameters bind like the query's
		// (spec/design/create-table-as.md §1); the column-definition form takes none.
		return db.executeCreateTableAs(stmt.CreateTable, params)
	case stmt.CreateTable != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeCreateTable(stmt.CreateTable)
	case stmt.DropTable != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeDropTable(stmt.DropTable)
	case stmt.AlterTable != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeAlterTable(stmt.AlterTable)
	case stmt.CreateIndex != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeCreateIndex(stmt.CreateIndex)
	case stmt.DropIndex != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeDropIndex(stmt.DropIndex)
	case stmt.Reindex != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeReindex(stmt.Reindex)
	case stmt.CreateType != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeCreateType(stmt.CreateType)
	case stmt.DropType != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeDropType(stmt.DropType)
	case stmt.AlterType != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeAlterType(stmt.AlterType)
	case stmt.CreateFunction != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeCreateFunction(stmt.CreateFunction)
	case stmt.DropFunction != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeDropFunction(stmt.DropFunction)
	case stmt.AlterFunction != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeAlterFunction(stmt.AlterFunction)
	case stmt.CreateOperator != nil, stmt.DropOperator != nil, stmt.CreateAggregate != nil,
		stmt.DropAggregate != nil, stmt.CreateCast != nil, stmt.DropCast != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeDefinitionStmt(stmt)
	case stmt.CreateDomain != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeCreateDomain(stmt.CreateDomain)
	case stmt.AlterDomain != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeAlterDomain(stmt.AlterDomain)
	case stmt.DropDomain != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeDropDomain(stmt.DropDomain)
	case stmt.CreateSequence != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeCreateSequence(stmt.CreateSequence)
	case stmt.AlterSequence != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeAlterSequence(stmt.AlterSequence)
	case stmt.DropSequence != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeDropSequence(stmt.DropSequence)
	case stmt.CreateView != nil && stmt.CreateView.Materialized:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeCreateMatView(stmt.CreateView)
	case stmt.CreateView != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeCreateView(stmt.CreateView)
	case stmt.RefreshMatView != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeRefreshMatView(stmt.RefreshMatView)
	case stmt.DropView != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeDropView(stmt.DropView)
	case stmt.AlterView != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeAlterView(stmt.AlterView)
	case stmt.Insert != nil:
		return db.executeInsertCached(stmt.Insert, params, cteCtx{}, ic, allowInsertFill)
	case stmt.Select != nil:
		return db.executeSelect(stmt.Select, params)
	case stmt.SetOp != nil:
		return db.executeSetOp(stmt.SetOp, params)
	case stmt.With != nil:
		return db.executeWith(stmt.With, params)
	case stmt.Update != nil:
		return db.executeUpdate(stmt.Update, params, cteCtx{})
	case stmt.Delete != nil:
		return db.executeDelete(stmt.Delete, params, cteCtx{})
	case stmt.Merge != nil:
		return db.executeMerge(stmt.Merge, params, cteCtx{})
	case stmt.Truncate != nil:
		if err := rejectParamsForDDL(params); err != nil {
			return outcome{}, err
		}
		return db.executeTruncate(stmt.Truncate)
	case stmt.Explain != nil:
		return db.executeExplain(stmt.Explain, params)
	default:
		return outcome{}, newError(SyntaxError, "empty statement")
	}
}

// rejectParamsForDDL errors (42601) if bind parameters are supplied to a CREATE/DROP TABLE
// (which has no expressions to bind — spec/design/api.md §5).
func rejectParamsForDDL(params []Value) error {
	if len(params) > 0 {
		return newError(SyntaxError, "bind parameters are not allowed in a DDL statement")
	}
	return nil
}

// resolveIndexPredicate validates a partial index's `WHERE predicate` (spec/design/indexes.md §9) —
// shared by `CREATE INDEX … WHERE` and the partial `EXCLUDE … WHERE (predicate)` (gist.md §7.1) so
// the two cannot drift: a subquery is 0A000 and a bind parameter 42P02 (structural pre-walk); an
// aggregate 42803, a window 42P20, a non-boolean 42804 (the Forbidden-context boolean resolve); a
// non-immutable dependency 42P17 (index-dependencies.md). Host-function and time-zone dependencies
// accumulate into hostDeps / timezoneDeps. Returns the stored form (the canonical text + the
// unresolved AST, re-resolved per statement).
func (db *engine) resolveIndexPredicate(table *catTable, pred *indexPredicate, hostDeps *[]hostFuncDep, timezoneDeps *timeZoneDeps) (*indexKeyExpr, error) {
	if _, err := db.admitIndexExpr(table, pred.Expr, true, indexBtree, hostDeps, timezoneDeps); err != nil {
		return nil, err
	}
	return &indexKeyExpr{ExprText: pred.Text, Expr: pred.Expr}, nil
}

// resolveExclusionPredicate resolves an EXCLUDE definition's optional partial predicate (gist.md
// §7.1), validated as a partial index's, into the backing index's predicate + dependency lists; the
// host list also records the functions of its host operators (builtin-registration.md §7 step 7d).
func (db *engine) resolveExclusionPredicate(table *catTable, pred *indexPredicate, elements []exclusionElement) (*indexKeyExpr, []hostFuncDep, timeZoneDeps, error) {
	var hostDeps []hostFuncDep
	var timezoneDeps timeZoneDeps
	var predicate *indexKeyExpr
	if pred != nil {
		p, err := db.resolveIndexPredicate(table, pred, &hostDeps, &timezoneDeps)
		if err != nil {
			return nil, nil, timeZoneDeps{}, err
		}
		predicate = p
	}
	if err := db.exclusionHostDeps(table, elements, &hostDeps); err != nil {
		return nil, nil, timeZoneDeps{}, err
	}
	sortHostDeps(hostDeps)
	if err := timezoneDeps.validate(); err != nil {
		return nil, nil, timeZoneDeps{}, err
	}
	return predicate, hostDeps, timezoneDeps, nil
}

// exclusionMethod resolves the access method of an EXCLUDE definition (spec/design/gist.md
// §7/§7.2): no USING or USING btree is the ordered B-tree (PostgreSQL's default access method),
// USING gist the GiST index. gin exists but cannot enforce an exclusion (0A000, PostgreSQL's "does
// not support exclusion constraints"); any other method name does not exist (42704, as for CREATE
// INDEX).
func exclusionMethod(using string) (indexKind, error) {
	switch using {
	case "", "btree":
		return indexBtree, nil
	case "gist":
		return indexGist, nil
	case "gin":
		return 0, newError(FeatureNotSupported, "access method gin does not support exclusion constraints")
	default:
		return 0, newError(UndefinedObject, "access method does not exist: "+using)
	}
}

// resolveExclusionDefinition resolves the parts of an EXCLUDE definition that are independent of
// naming: the access method, the element columns, and their operators. CREATE TABLE and ALTER
// TABLE share this path so their operator/opclass and duplicate-column gates cannot drift
// (spec/design/gist.md §7). Under btree (§7.2) every column needs a key-encodable type (the CREATE
// INDEX gate) and every operator must be = — the only commutative btree operator (42809 otherwise,
// as in PostgreSQL). Under gist the operators are && (range) and = (fixed-width scalar).
func (db *engine) resolveExclusionDefinition(table *catTable, using string, elements []excludeElementDef) (indexKind, []int, []exclusionElement, error) {
	method, err := exclusionMethod(using)
	if err != nil {
		return 0, nil, nil, err
	}
	cols := make([]int, 0, len(elements))
	resolved := make([]exclusionElement, 0, len(elements))
	for _, el := range elements {
		ci := table.ColumnIndex(el.Column)
		if ci < 0 {
			return 0, nil, nil, newError(UndefinedColumn, "column "+el.Column+" named in key does not exist")
		}
		// A repeated column is harmless to a btree exclusion (its backing ordered index admits a
		// repeated key column, as CREATE INDEX does — PostgreSQL accepts it); the GiST tuple bound
		// keeps the GX3 narrowing (42701).
		if method == indexGist && slices.Contains(cols, ci) {
			return 0, nil, nil, newError(DuplicateColumn, "column "+el.Column+" appears twice in exclusion constraint")
		}
		ty := table.Columns[ci].Type
		// PostgreSQL resolves the opclass before the operator.
		if el.Opclass != "" && !hasIndexOpclass(method, table.Columns, ci, el.Opclass) {
			return 0, nil, nil, newError(UndefinedObject, fmt.Sprintf("operator class \"%s\" does not exist for access method \"%s\"", el.Opclass, indexMethodName(method)))
		}
		var op exclusionOp
		if method == indexBtree {
			// The opclass first (PostgreSQL's ComputeIndexAttrs order), then the operator.
			if err := db.indexColumnTypeGate(indexBtree, ty); err != nil {
				return 0, nil, nil, err
			}
			if el.Op != "=" {
				return 0, nil, nil, newError(WrongObjectType,
					"operator "+el.Op+" is not a commutative member of the btree operator family of "+ty.CanonicalName())
			}
			op = exclEqual
		} else if ty.hostPath() && ty.Host.Gist {
			// A type with a GiST opclass of its own: any operator the opclass lists that is its own
			// commutator (builtin-registration.md §7 step 7d).
			hel, err := db.hostExclusionElement(ty, el.Op, el.Opclass)
			if err != nil {
				return 0, nil, nil, err
			}
			hel.Column = ci
			cols = append(cols, ci)
			resolved = append(resolved, hel)
			continue
		} else {
			o, err := gistExclusionOp(ty, el.Op)
			if err != nil {
				return 0, nil, nil, err
			}
			op = o
		}
		cols = append(cols, ci)
		resolved = append(resolved, exclusionElement{Column: ci, Op: op})
	}
	return method, cols, resolved, nil
}

// The backing index owns the class selection, just as for CREATE INDEX.
func exclusionKeys(cols []int, elements []excludeElementDef) []indexKey {
	keys := columnKeys(cols)
	for i := range keys {
		keys[i].GistName = elements[i].Opclass
	}
	return keys
}

// Rebuilding must never discard a missing class, even on an empty index or
// when the same type occurs elsewhere in the dependency list.
func (def *indexDef) requireGistClasses(columns []catColumn) error {
	if def.Kind == indexGist {
		for _, k := range def.Keys {
			if k.GistName != "" && !hasGistOpclass(k.gistType(columns), k.GistName) {
				return newError(UndefinedObject, fmt.Sprintf("operator class \"%s\" for type %s does not exist for access method gist",
					k.GistName, k.gistType(columns).CanonicalName()))
			}
		}
	}
	return nil
}

// retypeGistDefinitions re-resolves, after ALTER COLUMN … TYPE, each GiST exclusion element over a
// retyped column (its operator under the new type: a host opclass's own, or a built-in strategy)
// and the host-operator dependencies its backing index records, and re-records the host opclasses
// of every GiST index keying a retyped column.
func (db *engine) retypeGistDefinitions(table, original *catTable, sources []alterColumnSource) error {
	retyped := func(ci int) bool { return ci >= 0 && ci < len(sources) && sources[ci].typeChanged }
	for i := range table.Indexes {
		def := &table.Indexes[i]
		if (def.Kind != indexGist && def.Kind != indexGin) || !slices.ContainsFunc(def.Keys, func(k indexKey) bool { return k.Expr == nil && retyped(k.Col) }) {
			continue
		}
		if def.Kind == indexGist {
			// Reopen restores the selected name even for a default. Only a
			// nondefault selection must carry over by name to the new type.
			for j := range def.Keys {
				k := &def.Keys[j]
				if k.Expr != nil {
					continue
				}
				src := sources[k.Col]
				if !src.typeChanged || src.added != nil || k.GistName == "" {
					continue
				}
				old := original.Columns[src.original].Type.Host
				if old != nil && old.entry != nil && old.entry.gist != nil && old.entry.gist.name == k.GistName {
					k.GistName = ""
				}
			}
			if err := def.requireGistClasses(table.Columns); err != nil {
				return err
			}
		}
		def.OpclassDeps = gistOpclassDeps(table.Columns, def)
	}
	for xi := range table.Exclusions {
		ex := &table.Exclusions[xi]
		pos := slices.IndexFunc(table.Indexes, func(ix indexDef) bool { return ix.Name == ex.Index })
		if pos < 0 || table.Indexes[pos].Kind != indexGist {
			continue
		}
		if !slices.ContainsFunc(ex.Elements, func(el exclusionElement) bool { return retyped(el.Column) }) {
			continue
		}
		// Rebuilding one key refreshes every dependency. Recheck the other
		// host classes too in case a replacement dropped its WITH operator.
		for j, el := range ex.Elements {
			if !retyped(el.Column) && el.Op != exclHost {
				continue
			}
			ty := table.Columns[el.Column].Type
			var nel exclusionElement
			if ty.hostPath() && ty.Host.Gist {
				h, err := db.hostExclusionElement(ty, el.symbol(), table.Indexes[pos].Keys[j].GistName)
				if err != nil {
					return err
				}
				nel = h
			} else {
				op, err := gistExclusionOp(ty, el.symbol())
				if err != nil {
					return err
				}
				nel = exclusionElement{Op: op}
			}
			nel.Column = el.Column
			ex.Elements[j] = nel
		}
		def := &table.Indexes[pos]
		var hostDeps []hostFuncDep
		var timezoneDeps timeZoneDeps
		// An exclusion's keys are plain columns, so its predicate's functions and its operators'
		// are the whole list.
		if def.Predicate != nil {
			if def.Predicate.Unparsed {
				return unparsableIndexError(table.Name, def.Name)
			}
			if _, err := db.admitIndexExpr(table, def.Predicate.Expr, true, indexBtree, &hostDeps, &timezoneDeps); err != nil {
				return err
			}
		}
		if err := db.exclusionHostDeps(table, ex.Elements, &hostDeps); err != nil {
			return err
		}
		sortHostDeps(hostDeps)
		def.HostDeps = hostDeps
	}
	return nil
}

// hostExclusionElement resolves the WITH operator of an EXCLUDE element over a column whose host
// type has a GiST opclass of its own (builtin-registration.md §7 step 7d), in PostgreSQL's
// ComputeIndexAttrs order: the operator over (type, type) — a registered host operator, or the
// type's own `=` (D8) — else 42883; it must be its own commutator, else 42809; and the opclass must
// list it, else 42809.
func (db *engine) hostExclusionElement(ty dataType, operator, className string) (exclusionElement, error) {
	e := ty.Host.entry
	if e == nil {
		return exclusionElement{}, newError(UndefinedObject, "type "+ty.CanonicalName()+" does not exist")
	}
	if e.unavailable != "" {
		return exclusionElement{}, e.unavailableErr()
	}
	sig := hostSig(e)
	name := ty.CanonicalName()
	notFound := newError(UndefinedFunction, "operator does not exist: "+name+" "+operator+" "+name)
	if operator == "=" {
		if !e.comparable() {
			return exclusionElement{}, notFound
		}
	} else {
		o := db.hostExclusionOperator(e, operator)
		if o == nil {
			return exclusionElement{}, notFound
		}
		if o.commutator != operator {
			return exclusionElement{}, newError(WrongObjectType, "operator "+operator+"("+name+","+name+") is not commutative").
				withDetail("Only commutative operators can be used in exclusion constraints.")
		}
	}
	g := e.gistNamed(className)
	if !g.accelerates(operator, hostSlot{sig: sig}) {
		family := ""
		if g != nil {
			family = g.name
		}
		return exclusionElement{}, newError(WrongObjectType, "operator "+operator+"("+name+","+name+") is not a member of operator family \""+family+"\"").
			withDetail("The exclusion operator must be related to the index operator class for the constraint.")
	}
	return exclusionElement{Op: exclHost, Symbol: operator, Right: sig}, nil
}

// hostExclusionOperator is the registered binary host operator symbol over (e, e), nil when none.
func (db *engine) hostExclusionOperator(e *hostTypeEntry, symbol string) *hostOperatorEntry {
	sig := hostSlot{sig: hostSig(e)}
	for _, o := range db.hostRegistry().operatorsFor(symbol) {
		if o.left.equal(sig) && o.right.equal(sig) {
			return o
		}
	}
	return nil
}

// exclusionHostDeps collects the host-function dependencies of an exclusion's host operators
// (builtin-registration.md §7 step 7d), which its backing index records beside its predicate's (the
// v31 list): one per distinct function, under the CHECK rule — a component identity (42P17), no
// volatility gate. The type's own `=` records nothing.
func (db *engine) exclusionHostDeps(table *catTable, elements []exclusionElement, out *[]hostFuncDep) error {
	reg := db.hostRegistry()
	for _, el := range elements {
		if el.Op != exclHost || el.Symbol == "=" {
			continue
		}
		e := table.Columns[el.Column].Type.Host.entry
		o := db.hostExclusionOperator(e, el.Symbol)
		if o == nil {
			name := table.Columns[el.Column].Type.CanonicalName()
			return newError(UndefinedFunction, "operator does not exist: "+name+" "+el.Symbol+" "+name)
		}
		hf := reg.function(o.fn)
		if hf.def == nil && hf.componentID == nil {
			return newError(InvalidObjectDefinition,
				"host function "+hf.name+" used in an exclusion constraint must declare a component identity")
		}
		recordBinding(out, hf, el.Symbol)
	}
	return nil
}

// gistExclusionOp is the GiST WITH operator of one EXCLUDE element over a column of type ty
// (gist.md §7): && needs a range column (range_ops), = a fixed-width keyable scalar (the in-core
// btree_gist).
func gistExclusionOp(ty dataType, operator string) (exclusionOp, error) {
	if ty.hostPath() && operator != "&&" && operator != "=" {
		// A type with its own GiST opclass takes hostExclusionElement. Without one, = takes the
		// scalar = opclass of the class and && is a non-range's 42704, as over the built-in type of
		// the class (layout-classes.md §13.1); another operator is not supported.
		return 0, newError(FeatureNotSupported, "an exclusion constraint over "+ty.CanonicalName()+" is not supported yet")
	}
	switch operator {
	case "&&":
		if !ty.IsRange() {
			return 0, newError(UndefinedObject,
				"data type "+ty.CanonicalName()+" has no default operator class for access method gist that accepts operator &&")
		}
		return exclOverlaps, nil
	case "=":
		switch {
		case isGistScalarType(ty):
			return exclEqual, nil
		case isGistDeferredScalarType(ty):
			return 0, newError(FeatureNotSupported,
				"an exclusion constraint with = over "+ty.CanonicalName()+" is not supported yet")
		default:
			return 0, newError(UndefinedObject,
				"data type "+ty.CanonicalName()+" has no default operator class for access method gist")
		}
	default:
		return 0, newError(FeatureNotSupported, "exclusion constraint operator "+operator+" is not supported yet")
	}
}

// executeCreateTable analyzes and runs a CREATE TABLE: resolve each column's type
// name, enforce a single primary key across both forms (column-level and the
// table-level PRIMARY KEY (a, b, ...) constraint — which is implicitly NOT NULL per
// member), reject duplicate table and column names, then register the table.
// Constraint checks mirror PostgreSQL's order (oracle-probed, constraints.md §3):
// a second primary key traps 42P16 before its members resolve; members resolve
// left to right (unknown 42703, repeated 42701); then the jed narrowings — the
// declaration-order rule and the per-member key-type gate — trap 0A000.
// indexColumnTypeGate is the CREATE INDEX per-kind column-type check (spec/design/gin.md §3,
// gist.md §5/§6, indexes.md §1), shared with ALTER COLUMN … TYPE, which re-applies it to every
// surviving index keying a retyped column (alter.md §3.3):
//   - an ordered B-tree needs a key-encodable type (0A000);
//   - GIN needs an operator class: a jsonb column takes jsonb_ops (gin.md §2.1); any other non-array
//     type has none (42704); an array takes array_ops only over an admitted element
//     (ginElementAdmitted — every key scalar, an enum, a keyable composite, jsonb; else 0A000; the
//     GIN term IS that element's key encoding, gin.md §4), and a json[] has no element comparison
//     (42883);
//   - GiST: range_ops over a range column, or the in-core btree_gist-equivalent scalar `=` opclass
//     over a FIXED-WIDTH keyable scalar (integers / boolean / uuid / date / timestamp / timestamptz);
//     a keyable-but-deferred scalar (text / bytea / decimal / interval) is 0A000, any other type
//     (float / json / array / composite / jsonpath) has no GiST opclass — 42704 (PG's wording).
func (db *engine) indexColumnTypeGate(kind indexKind, ty dataType) error {
	switch kind {
	case indexBtree:
		if !db.typeIsKeyable(ty) {
			return newError(FeatureNotSupported, "a "+ty.CanonicalName()+" index column is not supported yet")
		}
	case indexGin:
		if ty.IsJsonb() {
			return nil
		}
		if ty.Host != nil && ty.Array == nil && ty.Host.entry.carriesClass() && ty.Host.entry.class() == layoutJsonb {
			// A jsonb-class host type: jsonb_ops is jsonb's, bound to jsonb's operators, which no
			// host type shares (builtin-registration.md §7 step 6c item 6d) — not yet a GIN column.
			return newError(FeatureNotSupported, "a gin index on "+ty.CanonicalName()+" is not supported yet")
		}
		if ty.Array == nil {
			// A host type's own GIN opclass (builtin-registration.md §7 step 7e).
			if ty.hostPath() && ty.Host.entry != nil {
				if e := ty.Host.entry; e.unavailable != "" {
					return e.unavailableErr()
				} else if e.gin != nil {
					return nil
				}
			}
			return newError(UndefinedObject,
				"data type "+ty.CanonicalName()+" has no default operator class for access method gin")
		}
		if !ty.Array.equatable() {
			return newError(UndefinedFunction,
				"could not identify a comparison function for type "+ty.Array.CanonicalName())
		}
		snap := db.readSnap()
		if !ginElementAdmitted(resolveColType(*ty.Array, snap.types, snap.enums)) {
			return newError(FeatureNotSupported, "a gin index on "+ty.CanonicalName()+" is not supported yet")
		}
	case indexGist:
		if isGistDeferredScalarType(ty) {
			return newError(FeatureNotSupported, "a gist index on "+ty.CanonicalName()+" is not supported yet")
		}
		if ty.hostPath() {
			// A host type is indexable when it registers a GiST opclass (host-types.md §7).
			if e := ty.Host.entry; e != nil && e.unavailable != "" {
				return e.unavailableErr()
			} else if e != nil && e.gist != nil {
				return nil
			}
			// Without one, a type whose class has a constant key width takes the scalar `=` opclass
			// (host-types.md §4, gist.md §6).
			if isGistScalarType(ty) {
				return nil
			}
			return newError(UndefinedObject,
				"data type "+ty.CanonicalName()+" has no default operator class for access method gist")
		}
		if ty.IsRange() || isGistScalarType(ty) {
			return nil
		}
		if isGistDeferredScalarType(ty) {
			return newError(FeatureNotSupported, "a gist index on "+ty.CanonicalName()+" is not supported yet")
		}
		return newError(UndefinedObject,
			"data type "+ty.CanonicalName()+" has no default operator class for access method gist")
	}
	return nil
}

// typeIsKeyable reports whether a resolved column dataType is key-encodable — usable as a PRIMARY KEY
// / ordered secondary index / UNIQUE member (spec/design/encoding.md §2). The keyable scalars, the
// range container, a scalar-element array (isArrayKeyable), or a composite whose fields are ALL
// keyable (recursive, §2.15 — resolved against the current snapshot's type catalog; an
// array-of-composite field makes it unkeyable). The single gate every PK / UNIQUE / CREATE INDEX site
// calls.
func (db *engine) typeIsKeyable(ty dataType) bool {
	switch {
	case ty.Enum != nil:
		return true
	case ty.hostPath():
		// A host type keys as its body's bytea key (host-types.md §1) or its custom key; a
		// non-comparable one has none (§2.3), nor yet does the jsonb class.
		return hostRefKeyable(ty.Host)
	case ty.Comp != nil:
		return resolveColType(ty, db.readSnap().types, db.readSnap().enums).keyable()
	case ty.Array != nil:
		return isArrayKeyable(ty)
	case ty.Range != nil:
		return true
	default:
		return ty.Scalar.IsKeyable()
	}
}

// createTableNameTaken reports whether CREATE TABLE's target name is already taken. The relation
// namespace is shared between tables and indexes (indexes.md §2), so a collision with either kind is
// the same 42P07 — PG's "relation" word. For a bare/main/temp target (attachName == "") relationExists
// is temp-aware (a temp name collides with temp + persistent alike — temp-tables.md §3); an attachment
// target checks its OWN snapshot's namespace (each attached database is independent,
// attached-databases.md §3).
func (db *engine) createTableNameTaken(name, attachName string) bool {
	if attachName == "" {
		return db.relationExists(name)
	}
	as := db.attachReadSnap(attachName)
	if _, ok := as.table(name); ok || as.view(name) != nil {
		return true
	}
	_, _, ok := as.findIndex(name)
	return ok
}

func (db *engine) executeCreateTable(ct *createTable) (outcome, error) {
	return db.createTableWithColumns(ct, nil)
}

// createTableTarget resolves the database a CREATE TABLE writes into (attached-databases.md §3,
// Slice 1b): whether the new table is session-local temp, and the attachment it is created in ("" for
// main / temp). `main`/`temp` fold into the implicit scope (main = bare persistent, temp = TEMP); a
// host-attached name routes the new table INTO that attachment's working snapshot (§6). TEMP with an
// explicit database is contradictory unless the database IS `temp` (42601); an unknown database is
// 42P01 and a read-only attachment 25006.
func (db *engine) createTableTarget(ct *createTable) (bool, string, error) {
	targetTemp := ct.Temp
	attachName := ""
	if ct.DB != nil {
		switch *ct.DB {
		case "main":
			if ct.Temp {
				return false, "", newError(SyntaxError, `cannot create a TEMP table in database "main"`)
			}
		case "temp":
			targetTemp = true
		default:
			if ct.Temp {
				return false, "", newError(SyntaxError, "cannot create a TEMP table in an attached database")
			}
			attachName = *ct.DB
			if db.attachReadSnap(attachName) == nil {
				return false, "", newError(UndefinedTable, `database "`+*ct.DB+`" is not attached`)
			}
			// A DDL write to a READ-ONLY attachment is 25006 before any work (attached-databases.md §4).
			if err := db.checkAttachmentWritable(ct.DB); err != nil {
				return false, "", err
			}
		}
	}
	return targetTemp, attachName, nil
}

// createTableWithColumns runs a CREATE TABLE over either column definitions (prebuilt is nil) or the
// columns a `CREATE TABLE … AS` derived from its query (spec/design/create-table-as.md §3), which then
// skip the column-definition walk; everything after it — the target checks, the temp and attachment
// narrowings, and the registration — is shared.
func (db *engine) createTableWithColumns(ct *createTable, prebuilt []catColumn) (outcome, error) {
	// A session-local temporary table (spec/design/temp-tables.md) is built exactly like a persistent
	// one but registered into the session temp snapshot at the end (§2), so it makes zero file writes.
	// The other temp narrowings (composite/collated columns, serial/IDENTITY) are checked just before
	// registration, once the columns are built.
	//
	// Resolve the optional database qualifier (attached-databases.md §3, Slice 1b).
	targetTemp, attachName, err := db.createTableTarget(ct)
	if err != nil {
		return outcome{}, err
	}
	// The reservation is not a collision, so IF NOT EXISTS does not suppress it
	// (spec/design/introspection.md §4).
	if err := checkReservedName("table", ct.Name); err != nil {
		return outcome{}, err
	}
	// IF NOT EXISTS (grammar.md §13): a taken name is a no-op success, decided before any column or
	// constraint work (PostgreSQL's order) — so nothing in the definition is validated and nothing is
	// created (no owned serial sequence), and the working snapshot stays untouched. The bare form keeps
	// its 42P07 below, after the narrowings.
	if ct.IfNotExists && db.createTableNameTaken(ct.Name, attachName) {
		return outcome{Kind: outcomeStatement, Cost: 0}, nil
	}
	// ON COMMIT belongs to temporary tables only — any clause, PRESERVE ROWS included, on a persistent
	// or attached table is 42P16, checked after the IF NOT EXISTS skip and before any column work
	// (PostgreSQL's DefineRelation order; temp-tables.md §5.1).
	if ct.OnCommit != nil && !targetTemp {
		return outcome{}, newError(InvalidTableDefinition, "ON COMMIT can only be used on temporary tables")
	}
	// Deferred narrowings on an attached-database table this slice (attached-databases.md §8), each a
	// clean 0A000 before any column work: FOREIGN KEY and EXCLUDE (their probe/backing structures would
	// need cross-scope catalog access this slice does not thread). Serial/IDENTITY and composite/collated
	// columns are checked just before registration, once the columns are built (as for temp).
	if attachName != "" {
		if len(ct.ForeignKeys) > 0 {
			return outcome{}, newError(FeatureNotSupported, "FOREIGN KEY on an attached-database table is not supported yet")
		}
		if len(ct.Excludes) > 0 {
			return outcome{}, newError(FeatureNotSupported, "an EXCLUDE constraint on an attached-database table is not supported yet")
		}
	}
	if db.createTableNameTaken(ct.Name, attachName) {
		return outcome{}, newError(DuplicateTable, "relation already exists: "+ct.Name)
	}

	columns := prebuilt
	if columns == nil {
		columns = make([]catColumn, 0, len(ct.Columns))
	}
	// pk is the primary-key member ordinals in KEY order (constraints.md §3): the
	// column-level form is the one-member case; the table-level list below records its
	// own order.
	var pk []int
	pkSeen := false
	// The OWNED sequences a serial column desugars to (spec/design/sequences.md §12), collected
	// during the column walk and staged into the working snapshot only after the whole CREATE TABLE
	// validates — so a later failure (e.g. a bad CHECK) discards them with the statement.
	var pendingSerials []*sequenceDef
	for _, def := range ct.Columns {
		for _, c := range columns {
			if c.Name == def.Name {
				return outcome{}, newError(DuplicateColumn, "duplicate column name: "+def.Name)
			}
		}
		// Resolve the column type: a built-in scalar, or a user-defined composite referenced by name
		// (spec/design/composite.md §3). An unknown name is 42704. A composite column carries no
		// typmod (the composite's fields carry their own); a type modifier written on a composite
		// column is rejected (0A000). A composite column is storable (S3) but never keyable — the PK
		// gate below rejects it 0A000 (§6).
		// A serial / bigserial / smallserial pseudo-type (spec/design/sequences.md §12): CREATE TABLE
		// sugar for an integer column that is NOT NULL with a DEFAULT nextval(...) backed by a
		// newly-created OWNED sequence. Here we only resolve the underlying integer type; the
		// desugaring (the owned sequence + default + NOT NULL force) happens below. serial[] is NOT a
		// serial column (it falls to the array branch as an unknown element type — §12.1).
		// A domain-typed column is its erased base plus the domain use (domain.md §2).
		erased, err := db.readSnap().eraseDecl(def.TypeName, def.TypeMod)
		if err != nil {
			return outcome{}, err
		}
		if erased != nil {
			def.TypeName, def.TypeMod = erased.TypeName, erased.TypeMod
		}
		serialKind, isSerial := serialPseudoType(def.TypeName)
		var colType dataType
		var decimal *decimalTypmod
		var varcharLen *uint32
		var temporal *temporalTypmod
		isComposite := false
		isArray := false
		isRange := false
		if isSerial {
			// A serial column takes no typmod (serial(5) is 42601) and no [] (the array branch).
			if def.TypeMod != nil {
				return outcome{}, newError(SyntaxError,
					"type modifier is not allowed for type "+def.TypeName)
			}
			colType = scalarT(serialKind)
		} else if base, ok := strings.CutSuffix(def.TypeName, "[]"); ok {
			// An array column (spec/design/array.md §3). The element type is a scalar or a
			// previously-defined composite (array-of-composite, §12 AC1 — element_type_code 14 +
			// name); a nested-array element stays deferred (0A000). The declaration's typmod is the
			// element's (numeric(p,s)[], array.md §13).
			var elem dataType
			if bt, ok := builtinTypeNamed(base); ok {
				elem = bt
			} else if ut, ok := db.readSnap().userType(base); ok {
				// A composite or enum element (composite.md §12, enum.md §1).
				elem = ut
			} else {
				return outcome{}, newError(UndefinedObject, "type does not exist: "+base).withPosition(int32(def.TypePos))
			}
			elem, tm, err := declArrayElem(elem, def.TypeMod)
			if err != nil {
				return outcome{}, err
			}
			colType, decimal, varcharLen, temporal = arrayT(elem), tm.Decimal, tm.VarcharLen, tm.Temporal
			isArray = true
		} else if rdesc, ok := rangeByName(def.TypeName); ok {
			// A range column (spec/design/ranges.md §3): structural like array, the element carried
			// inline. A range takes no typmod (numrange(10,2) is not a thing — the element is the
			// unconstrained subtype), so a type modifier is rejected.
			if def.TypeMod != nil {
				return outcome{}, newError(FeatureNotSupported,
					"a type modifier on a range type is not supported")
			}
			colType = rangeT(rangeElemOf(rdesc).dataType())
			isRange = true
		} else if _, ok := builtinTypeNamed(def.TypeName); ok {
			ty, tm, err := resolveBuiltinDecl(def.TypeName, def.TypeMod)
			if err != nil {
				return outcome{}, err
			}
			colType = ty
			decimal = tm.Decimal
			varcharLen = tm.VarcharLen
			temporal = tm.Temporal
			// A preloaded type (uuid) is a host type: its DEFAULT takes the host column's rules
			// (host-types.md §2.2).
			isComposite = colType.IsHost()
		} else if ut, ok := db.readSnap().userType(def.TypeName); ok {
			// A composite or enum column (composite.md §3, enum.md §1); no typmod. A host type's
			// typmod is its typmod_in's (host-types.md §2.5).
			if ht, ok, err := hostDeclType(ut, def.TypeMod); ok {
				if err != nil {
					return outcome{}, err
				}
				ut = ht
			} else if def.TypeMod != nil {
				return outcome{}, userTypeTypmodErr(ut, def.TypeName)
			}
			colType = ut
			isComposite = true
		} else {
			return outcome{}, newError(UndefinedObject, "type does not exist: "+def.TypeName).withPosition(int32(def.TypePos))
		}
		if def.PrimaryKey {
			// The key-encodable scalars may be a PRIMARY KEY. The fixed-width ones — integers,
			// boolean (bool-byte §2.9), uuid (uuid-raw16 §2.7), timestamp/timestamptz (i64
			// int-be-signflip, timestamp.md §6), date (i32, date.md §5), interval (interval-span-i128,
			// the 16-byte span key §2.10) — plus the variable-width text/bytea (…-terminated-escape
			// §2.4/§2.6) and decimal (decimal-order-preserving §2.5), all self-delimiting so they
			// compose in composite keys / index suffixes — plus the range container (range-bounds
			// §2.11, the first container key) and the array container (array-elements-terminated
			// §2.14, the second container key — keyable when its element is a key-encodable scalar,
			// isArrayKeyable, INCLUDING a float element since the §2.8 lift) — plus float itself
			// (float-order-preserving §2.8) — plus the composite container of all-keyable fields
			// (composite-field-slots §2.15, typeIsKeyable recursing). Still 0A000: an array whose
			// element is a composite, and a composite transitively containing one.
			if !db.typeIsKeyable(colType) {
				return outcome{}, newError(FeatureNotSupported,
					"a "+colType.CanonicalName()+" primary key is not supported yet")
			}
			if pkSeen {
				return outcome{}, newError(InvalidTableDefinition,
					"multiple primary keys for table "+ct.Name+" are not allowed")
			}
			pkSeen = true
			pk = append(pk, len(columns)) // this column's ordinal (appended below)
		}
		// Classify the DEFAULT by syntactic form (constraints.md §2). A bad default fails at
		// CREATE TABLE either way; NOT NULL is NOT enforced here (notNull=false), so a DEFAULT
		// NULL on a NOT NULL column is accepted and traps 23502 only when applied.
		//   - a bare literal is pre-evaluated + type-coerced to a constant value (the fast-path:
		//     out of range 22003, cross-family 42804, decimal rounded to typmod);
		//   - any other expression is validated (structural pre-walk, then resolved against an
		//     EMPTY scope — a default may not reference a column — then its result type is
		//     checked assignable to the column, 42804) and stored as text for per-row eval.
		var defaultVal *Value
		var defaultExpr *defaultExprDef
		var identityKind *identityKind
		// A generated column (generated-columns.md §1) never has a synthesized serial default (42601,
		// like an explicit DEFAULT); a virtual one's type is checked here (§2.1). Its expression is
		// admitted once every column exists (below), so a later column is in scope.
		if def.Generated != nil {
			if isSerial {
				return outcome{}, newError(SyntaxError, fmt.Sprintf(
					"both default and generation expression specified for column %s of table %s", def.Name, ct.Name,
				))
			}
			if def.Generated.Kind == generatedVirtual {
				var du *domainUse
				if erased != nil {
					d := erased.Domain
					du = &d
				}
				if err := db.checkVirtualColumnType(def.Name, colType, du); err != nil {
					return outcome{}, err
				}
			}
		}
		// A serial pseudo-type OR a GENERATED … AS IDENTITY constraint both desugar to an
		// auto-numbered column: an OWNED sequence + a synthesized DEFAULT nextval(...) + NOT NULL
		// (sequences.md §12/§13). Identity additionally records ALWAYS/BY DEFAULT and gates the
		// column type to i16/i32/i64.
		if isSerial || def.Identity != nil {
			// IDENTITY type gate: the declared column type must be smallint/integer/bigint
			// (sequences.md §13.1). serial's type is the pseudo-type (always integer), so this only
			// bites an identity column written on a non-integer type.
			if def.Identity != nil && (!colType.IsInteger() || erased != nil) {
				return outcome{}, newError(InvalidParameterValue,
					"identity column type must be smallint, integer, or bigint")
			}
			// Conflicts (42601, sequences.md §13.2). An explicit DEFAULT — or a serial type, itself a
			// synthesized default — alongside IDENTITY is "both default and identity"; a serial column
			// with its own explicit DEFAULT is "multiple default values" (the S3 message, unchanged).
			if def.Identity != nil && (def.Default != nil || isSerial) {
				return outcome{}, newError(SyntaxError, fmt.Sprintf(
					"both default and identity specified for column %s of table %s", def.Name, ct.Name,
				))
			}
			if isSerial && def.Default != nil {
				return outcome{}, newError(SyntaxError, fmt.Sprintf(
					"multiple default values specified for column %s of table %s", def.Name, ct.Name,
				))
			}
			// Create the OWNED sequence — a default ascending i64 for serial, or the IDENTITY column's
			// `( seq_options )` (defaulting the same way) — and synthesize the DEFAULT nextval(...)
			// expression default (format_version 8 mechanism).
			// `SEQUENCE NAME` in the identity options names the sequence (sequences.md §13.1);
			// otherwise PostgreSQL's ChooseRelationName auto-name.
			var opts seqOptions
			if def.Identity != nil {
				opts = def.Identity.Options
			}
			seqName := opts.SequenceName
			if seqName != "" {
				if err := db.checkIdentitySequenceName(ct.Name, seqName, pendingSerials, nil); err != nil {
					return outcome{}, err
				}
			} else {
				seqName = db.chooseSerialSeqName(ct.Name, def.Name, pendingSerials, nil)
			}
			opts.SequenceName = ""
			owner := &seqOwner{Table: ct.Name, Column: uint16(len(columns))} // this column's ordinal
			// The owned sequence's data type follows the column (§14): serial → the pseudo-type,
			// identity → the column type. An explicit `AS` inside the identity `( … )` options
			// conflicts with that — 42601 (PG: "conflicting or redundant options"). serial carries no
			// parsed options, so this only fires for identity.
			if opts.DataType != "" {
				return outcome{}, newError(SyntaxError, "conflicting or redundant options")
			}
			seqScalar := serialKind
			if !isSerial {
				seqScalar = colType.ScalarTy()
			}
			seqDtype, ok := seqDataTypeForScalar(seqScalar)
			if !ok {
				// Unreachable: a serial / identity column is i16/i32/i64 (gated above).
				return outcome{}, newError(InvalidParameterValue,
					"serial / identity column is i16/i32/i64")
			}
			opts.DataType = seqDtype.PgName()
			seqDef, err := buildSequenceDef(seqName, opts, owner)
			if err != nil {
				return outcome{}, err
			}
			pendingSerials = append(pendingSerials, seqDef)
			// Render the synthetic default exactly as the parser would the equivalent
			// DEFAULT nextval('<seqName>') (space-joined tokens — the canonical expression-text form),
			// so the in-memory expr matches what reload re-parses. The seqName is an exact
			// identifier-derived name, so the quoting is always safe.
			exprText := nextvalDefaultText(seqName)
			expr, err := parseExpression(exprText)
			if err != nil {
				return outcome{}, err
			}
			defaultExpr = &defaultExprDef{ExprText: exprText, Expr: expr}
			if def.Identity != nil {
				k := identityByDefault
				if def.Identity.Always {
					k = identityAlways
				}
				identityKind = &k
			}
		} else if erased != nil {
			// A domain column's DEFAULT is always an expression default (domain.md §7): applied and
			// checked per row, never pre-coerced at CREATE TABLE.
			if def.Default != nil {
				de, err := db.buildDomainDefault(colType, def.Name, def.Default)
				if err != nil {
					return outcome{}, err
				}
				defaultExpr = de
			}
		} else if isComposite {
			// An enum column's DEFAULT is likewise always an expression default (enum.md §4).
			// A composite column's DEFAULT is always an EXPRESSION default (composite.md §12) — a
			// ROW(…), a record_in string, a same-typed expression — validated against the column's
			// type now and evaluated per applied row. A bare DEFAULT NULL is the same as no default
			// (PostgreSQL stores none for it), so it records nothing.
			if dv, ok, err := db.hostConstDefault(colType, typmod{Temporal: temporal}, def.Name, def.Default); ok || err != nil {
				if err != nil {
					return outcome{}, err
				}
				defaultVal = dv
			} else if def.Default != nil && !isBareNullDefault(def.Default) {
				de, err := db.buildContainerDefault(colType, def.Name, def.Default)
				if err != nil {
					return outcome{}, err
				}
				defaultExpr = de
			}
		} else if isArray || isRange {
			// An array or range column's DEFAULT is always an expression default too (constraints.md
			// §2), and a bare DEFAULT NULL records nothing.
			if def.Default != nil && !isBareNullDefault(def.Default) {
				de, err := db.buildContainerDefault(colType, def.Name, def.Default)
				if err != nil {
					return outcome{}, err
				}
				defaultExpr = de
			}
		} else if def.Default != nil {
			ty := colType.Scalar
			if def.Default.Expr.Kind == exprLiteral {
				dv, err := storeValue(literalToValue(*def.Default.Expr.Literal), ty, typmod{Decimal: decimal, VarcharLen: varcharLen, Temporal: temporal}, false, def.Name, db.inputZone())
				if err != nil {
					return outcome{}, assignmentHint(err)
				}
				defaultVal = &dv
			} else {
				if err := rejectDefaultStructure(def.Default.Expr, db.hostRegistry()); err != nil {
					return outcome{}, err
				}
				ds := emptyScope(db)
				dn, rt, err := resolve(ds, def.Default.Expr, &ty, &aggCtx{collecting: false}, &paramTypes{})
				if err != nil {
					return outcome{}, err
				}
				// A host value stores through a registered assignment or implicit cast
				// (host-types.md §5.2).
				_, rt, _ = hostAssignToScalar(ds, dn, rt, ty, nil)
				if !assignableTo(rt, ty) {
					return outcome{}, assignmentError(fmt.Sprintf(
						"column %s is of type %s but default expression is of type %s",
						def.Name, ty.CanonicalName(), rtName(rt),
					))
				}
				defaultExpr = &defaultExprDef{ExprText: def.Default.Text, Expr: def.Default.Expr}
			}
		}
		// The column's effective collation, frozen now (spec/design/collation.md §1). An explicit
		// COLLATE "name" is text / text[] only (42804) and must name a loaded collation or C (42704); a
		// collatable column without a clause inherits the per-database default. A C effective
		// collation stores as "" (the fast path).
		collation := ""
		if def.Collation != "" {
			if !colType.IsCollatable() {
				return outcome{}, typeError(fmt.Sprintf(
					"collations are not supported by type %s", colType.CanonicalName(),
				))
			}
			if _, err := resolveCollationName(db, def.Collation); err != nil {
				return outcome{}, err
			}
			if def.Collation != "C" {
				collation = def.Collation
			}
		} else if erased != nil && erased.HasColl {
			if erased.Collation != "C" {
				collation = erased.Collation
			}
		} else if colType.IsCollatable() {
			collation = db.readSnap().defaultCollation
		}
		var cdomain *domainUse
		if erased != nil {
			du := erased.Domain
			cdomain = &du
		}
		columns = append(columns, catColumn{
			Domain:     cdomain,
			Name:       def.Name,
			Type:       colType,
			Decimal:    decimal,
			VarcharLen: varcharLen,
			Temporal:   temporal,
			PrimaryKey: def.PrimaryKey,
			// PRIMARY KEY ⇒ NOT NULL; a serial or IDENTITY column is NOT NULL too (sequences.md §12/§13).
			NotNull:     def.PrimaryKey || def.NotNull || isSerial || def.Identity != nil,
			Default:     defaultVal,
			DefaultExpr: defaultExpr,
			Identity:    identityKind,
			Generated:   generatedExprOf(def.Generated),
			Collation:   collation,

			GeneratedVirtual: def.Generated != nil && def.Generated.Kind == generatedVirtual,
		})
	}

	// Table-level PRIMARY KEY (a, b, ...) constraints (constraints.md §3). Check order
	// mirrors PostgreSQL (oracle-probed): a second primary key is 42P16 before its
	// members resolve; members resolve left to right (42703 unknown, 42701 repeated).
	// The LIST order is the KEY order — it may differ from declaration order (the v5
	// catalog persists the ordinal list; the old 0A000 narrowing is lifted). The
	// per-member key-type gate (0A000) remains.
	for _, pkList := range ct.TablePKs {
		if pkSeen {
			return outcome{}, newError(InvalidTableDefinition,
				"multiple primary keys for table "+ct.Name+" are not allowed")
		}
		pkSeen = true
		indices := make([]int, 0, len(pkList))
		for _, name := range pkList {
			idx := -1
			for i := range columns {
				if columns[i].Name == name {
					idx = i
					break
				}
			}
			if idx < 0 {
				return outcome{}, newError(UndefinedColumn,
					"column "+name+" named in key does not exist")
			}
			if slices.Contains(indices, idx) {
				return outcome{}, newError(DuplicateColumn,
					"column "+name+" appears twice in primary key constraint")
			}
			indices = append(indices, idx)
		}
		for _, i := range indices {
			ty := columns[i].Type
			if !db.typeIsKeyable(ty) {
				return outcome{}, newError(FeatureNotSupported,
					"a "+ty.CanonicalName()+" primary key is not supported yet")
			}
			columns[i].PrimaryKey = true
			columns[i].NotNull = true // PRIMARY KEY ⇒ NOT NULL, per member
		}
		pk = indices
	}

	// UNIQUE constraints (constraints.md §5.1): resolve members in textual definition
	// order, AFTER the PRIMARY KEY constraints and BEFORE any CHECK validates (PG's
	// order, oracle-probed — transformIndexConstraint runs first). Each member must exist
	// (42703, PG's "named in key" wording), appear once (42701), and be of a key-encodable
	// type (0A000 — the same narrowing as a PK member / index key column; unlike a PK
	// member it stays nullable). Folding + naming happen LAST (after check naming),
	// mirroring PG's index_create-at-execution timing.
	type resolvedUnique struct {
		name string
		cols []int
	}
	runiques := make([]resolvedUnique, 0, len(ct.Uniques))
	for _, u := range ct.Uniques {
		indices := make([]int, 0, len(u.Columns))
		for _, cname := range u.Columns {
			idx := -1
			for i := range columns {
				if columns[i].Name == cname {
					idx = i
					break
				}
			}
			if idx < 0 {
				return outcome{}, newError(UndefinedColumn,
					"column "+cname+" named in key does not exist")
			}
			if slices.Contains(indices, idx) {
				return outcome{}, newError(DuplicateColumn,
					"column "+cname+" appears twice in unique constraint")
			}
			indices = append(indices, idx)
		}
		for _, i := range indices {
			ty := columns[i].Type
			if !db.typeIsKeyable(ty) {
				return outcome{}, newError(FeatureNotSupported,
					"a "+ty.CanonicalName()+" unique constraint member is not supported yet")
			}
		}
		runiques = append(runiques, resolvedUnique{name: u.Name, cols: indices})
	}

	// CHECK constraints (constraints.md §4). All validation runs first, in textual
	// definition order, AFTER the PRIMARY KEY constraints resolved (PG's order,
	// oracle-probed); naming follows in a second pass, so a 42703 in a later check fires
	// before a 42710 between earlier ones. Resolution needs a catalog *Table, so build it
	// now (checks attach below, before putTable).
	table := &catTable{Name: ct.Name, Columns: columns, PK: pk}
	if ct.OnCommit != nil {
		table.OnCommit = *ct.OnCommit // a temp table (42P16 above otherwise) — temp-tables.md §5.1
	}
	// Generation expressions (generated-columns.md §2), in column order: after the key constraints
	// resolve and before any CHECK validates — PostgreSQL cooks column defaults and generation
	// expressions before the table's CHECK constraints.
	for ci := range table.Columns {
		if table.Columns[ci].Generated != nil {
			if err := db.admitGeneratedExpr(table, ci); err != nil {
				return outcome{}, err
			}
		}
	}
	checkDeps := make([][]hostFuncDep, len(ct.Checks))
	for i := range ct.Checks {
		def := &ct.Checks[i]
		// Structural rejections first (a single pre-walk — a documented micro-order
		// divergence from PG, which interleaves them with name/type resolution): subquery
		// 0A000, aggregate 42803, bind parameter 42P02 (constraints.md §4.1).
		if err := rejectCheckStructure(def.Expr, db.hostRegistry()); err != nil {
			return outcome{}, err
		}
		s := singleScope(db, table)
		node, ty, err := resolve(s, def.Expr, nil, &aggCtx{collecting: false}, &paramTypes{})
		if err != nil {
			return outcome{}, err
		}
		if ty.kind != rtBool && ty.kind != rtNull {
			return outcome{}, positionError(typeError("argument of CHECK must be boolean"), exprLocation(def.Expr))
		}
		// Host functions the check calls (spec/design/extensibility.md §7.1.2): each needs a component
		// identity (42P17), and the resolved dependencies persist with the check.
		if checkDeps[i], err = collectCheckHostDeps(node, db.hostRegistry()); err != nil {
			return outcome{}, err
		}
	}
	// Naming (constraints.md §4.3): a single pass in textual order. An explicit name is
	// used as written; a derived name is built from the LOWERCASED table/column names —
	// `<table>_<col>_check` when the expression references exactly one distinct column,
	// else `<table>_check` — suffixed with the smallest positive integer that frees it. A
	// collision (byte-exact names) is 42710; derived names never yield to a later
	// explicit one (oracle-probed).
	checks := make([]checkConstraint, 0, len(ct.Checks))
	nameTaken := func(name string) bool {
		for _, c := range checks {
			if c.Name == name {
				return true
			}
		}
		return false
	}
	// A derived name also walks past every constraint name of the table's database domain — its
	// schema (constraints.md §6.7, PostgreSQL's ChooseConstraintName); an explicit one is checked
	// against this table alone.
	domain := db.readSnap()
	if targetTemp {
		domain = db.tempSnap()
	} else if attachName != "" {
		domain = db.attachReadSnap(attachName)
	}
	schemaTaken := func(name string) bool { return schemaConstraintNameTaken(domain, "", name) }
	for i := range ct.Checks {
		def := &ct.Checks[i]
		name := def.Name
		if name != "" {
			if nameTaken(name) {
				return outcome{}, newError(DuplicateObject,
					"constraint "+name+" for relation "+table.Name+" already exists")
			}
		} else {
			cols := checkReferencedColumns(def.Expr, columns)
			derivedTaken := func(n string) bool { return nameTaken(n) || schemaTaken(n) }
			if len(cols) == 1 {
				name = chooseObjectName(table.Name, columns[cols[0]].Name, true, "check", derivedTaken)
			} else {
				name = chooseObjectName(table.Name, "", false, "check", derivedTaken)
			}
		}
		checks = append(checks, checkConstraint{Name: name, ExprText: def.Text, Expr: def.Expr, HostDeps: checkDeps[i]})
	}
	// Evaluation (and on-disk) order: ascending byte order of the exact name
	// (constraints.md §4.4 — PG evaluates checks sorted by name, oracle-probed).
	sort.SliceStable(checks, func(i, j int) bool {
		return checks[i].Name < checks[j].Name
	})
	table.Checks = checks

	// Keys on a virtual generated column (generated-columns.md §2.2): after the generation
	// expressions and CHECKs, as PostgreSQL builds a table's indexes after them.
	if anyVirtual(table.Columns, table.PK) {
		return outcome{}, virtualUseError("primary keys")
	}
	for _, ru := range runiques {
		if anyVirtual(table.Columns, ru.cols) {
			return outcome{}, virtualUseError("unique constraints")
		}
	}

	// UNIQUE fold + naming (constraints.md §5.2/§5.3, PG-probed). Fold first: a
	// constraint whose member list equals the primary key's (same order) creates nothing;
	// identical lists fold into the first occurrence, the surviving name being the first
	// explicitly-named one's. Then each survivor names its backing index in textual order:
	// an explicit name checks the relation namespace (42P07 — existing relations, the
	// table being created, and the statement's earlier indexes) before the table's
	// constraint names (42710); a derived `<table>_<cols>_key` suffix-walks past BOTH
	// namespaces.
	var survivors []resolvedUnique
	for _, ru := range runiques {
		if slices.Equal(ru.cols, table.PK) {
			continue
		}
		folded := false
		for i := range survivors {
			if slices.Equal(survivors[i].cols, ru.cols) {
				if survivors[i].name == "" {
					survivors[i].name = ru.name
				}
				folded = true
				break
			}
		}
		if !folded {
			survivors = append(survivors, ru)
		}
	}
	relationTaken := func(n string) bool {
		if db.relationExists(n) || table.Name == n {
			return true
		}
		for _, ix := range table.Indexes {
			if ix.Name == n {
				return true
			}
		}
		return false
	}
	checkNameTaken := func(n string) bool {
		for _, c := range table.Checks {
			if c.Name == n {
				return true
			}
		}
		return false
	}
	for _, ru := range survivors {
		name := ru.name
		if name != "" {
			// A named UNIQUE constraint IS its backing index (constraints.md §5), so the
			// user-written name enters the relation namespace — reserved-prefix checked like
			// any relation name (introspection.md §4).
			if err := checkReservedName("constraint", name); err != nil {
				return outcome{}, err
			}
			if relationTaken(name) {
				return outcome{}, newError(DuplicateTable, "relation already exists: "+name)
			}
			if checkNameTaken(name) {
				return outcome{}, newError(DuplicateObject,
					"constraint "+name+" for relation "+table.Name+" already exists")
			}
		} else {
			addition := nameAddition(columnNames(table.Columns, ru.cols))
			name = chooseObjectName(table.Name, addition, true, "key", func(n string) bool {
				return relationTaken(n) || checkNameTaken(n) || schemaTaken(n)
			})
		}
		// Insert in catalog (ascending name byte) order — indexes.md §6.
		def := indexDef{Name: name, Keys: columnKeys(ru.cols), Unique: true, Constraint: true, Kind: indexBtree}
		nameKey := name
		pos := len(table.Indexes)
		for i, ix := range table.Indexes {
			if ix.Name > nameKey {
				pos = i
				break
			}
		}
		table.Indexes = slices.Insert(table.Indexes, pos, def)
	}

	// FOREIGN KEY constraints (constraints.md §6). Resolved AFTER the PK / UNIQUE / CHECK
	// constraints (PG's order), each in textual definition order: resolve the local columns
	// (42703/42701) against this table; look up the parent (42P01, or the table itself for a
	// self-reference); resolve the referenced columns (default to the parent PK, 42704 if it
	// has none); check the arity (42830); name the constraint (explicit collision 42710, else
	// derive `<table>_<cols>_fkey` with a suffix walk through the constraint namespace); resolve
	// the selected actions; require the referenced columns to be the parent PK
	// or a UNIQUE set (42830); and require same-type pairing (42804, stricter than PG). An FK
	// owns no B-tree — enforcement probes the parent at every write (§6.4/§6.5).
	resolvedFks := make([]foreignKey, 0, len(ct.ForeignKeys))
	for _, fk := range ct.ForeignKeys {
		// 1. Local (referencing) columns into this table.
		local := make([]int, 0, len(fk.Columns))
		for _, cname := range fk.Columns {
			idx := -1
			for i := range table.Columns {
				if table.Columns[i].Name == cname {
					idx = i
					break
				}
			}
			if idx < 0 {
				return outcome{}, newError(UndefinedColumn,
					"column "+cname+" named in key does not exist")
			}
			if slices.Contains(local, idx) {
				return outcome{}, newError(DuplicateColumn,
					"column "+cname+" appears twice in foreign key constraint")
			}
			local = append(local, idx)
		}
		// 2. Parent table — a self-reference resolves against the in-progress definition; any other
		// name takes the temp-first resolution walk, and the parent must be of the child's own kind
		// (42P16, PostgreSQL's ATAddForeignKeyConstraint): an FK never crosses from the session-local
		// temp domain to the main database or back (temp-tables.md §8).
		selfRef := fk.RefTable == table.Name && fkQualifierInScope(fk.RefDB, targetTemp)
		var parent *catTable
		if selfRef {
			parent = table
		} else {
			p, parentTemp, err := db.lkpFkParent(fk.RefDB, fk.RefTable)
			if err != nil {
				return outcome{}, err
			}
			if err := checkFkPersistence(targetTemp, parentTemp); err != nil {
				return outcome{}, err
			}
			parent = p
		}
		// 3. Referenced columns into the parent (default to the parent's primary key).
		var refs []int
		if fk.RefColumns == nil {
			if len(parent.PK) == 0 {
				// Omitting the referenced list defaults to the parent's PRIMARY KEY; a parent
				// without one is 42704 (PG's code here — undefined_object — even when the parent
				// has a UNIQUE), distinct from the explicit-no-match 42830.
				return outcome{}, newError(UndefinedObject,
					"there is no primary key for referenced table "+parent.Name)
			}
			refs = append([]int(nil), parent.PK...)
		} else {
			refs = make([]int, 0, len(fk.RefColumns))
			for _, cname := range fk.RefColumns {
				idx := -1
				for i := range parent.Columns {
					if parent.Columns[i].Name == cname {
						idx = i
						break
					}
				}
				if idx < 0 {
					return outcome{}, newError(UndefinedColumn,
						"column "+cname+" named in key does not exist")
				}
				if slices.Contains(refs, idx) {
					return outcome{}, newError(DuplicateColumn,
						"column "+cname+" appears twice in foreign key constraint")
				}
				refs = append(refs, idx)
			}
		}
		// 4. Referencing/referenced count must agree.
		if len(local) != len(refs) {
			return outcome{}, newError(InvalidForeignKey,
				"number of referencing and referenced columns for foreign key disagree")
		}
		// 5. Name — the per-table constraint namespace: the CHECK and UNIQUE constraints already
		// defined (PostgreSQL creates the indexes before the FKs) and the earlier FKs (§6.2/§6.7). A
		// derived name also walks past the domain's other tables' constraint names.
		fkLocalTaken := func(candidate string) bool {
			for _, c := range table.Checks {
				if c.Name == candidate {
					return true
				}
			}
			for _, ix := range table.Indexes {
				if ix.isUniqueConstraint() && ix.Name == candidate {
					return true
				}
			}
			for _, f := range resolvedFks {
				if f.Name == candidate {
					return true
				}
			}
			return false
		}
		var name string
		if fk.Name != "" {
			if fkLocalTaken(fk.Name) {
				return outcome{}, newError(DuplicateObject,
					"constraint "+fk.Name+" for relation "+table.Name+" already exists")
			}
			name = fk.Name
		} else {
			addition := nameAddition(columnNames(table.Columns, local))
			name = chooseObjectName(table.Name, addition, true, "fkey", func(n string) bool {
				return fkLocalTaken(n) || schemaTaken(n)
			})
		}
		// 6. Resolve and store the selected referential actions (§6.6).
		onDelete, err := newFkAction(fk.OnDelete, "DELETE")
		if err != nil {
			return outcome{}, err
		}
		onUpdate, err := newFkAction(fk.OnUpdate, "UPDATE")
		if err != nil {
			return outcome{}, err
		}
		if err := checkFkGeneratedActions(table, local, onDelete, onUpdate); err != nil {
			return outcome{}, err
		}
		if anyVirtual(table.Columns, local) {
			return outcome{}, virtualUseError("foreign key constraints")
		}
		// 7. The referenced columns must be the parent's PK or a UNIQUE set (§6.2).
		refSet := sortedUnique(refs)
		matchesUnique := len(parent.PK) > 0 && slices.Equal(sortedUnique(parent.PK), refSet)
		if !matchesUnique {
			for _, ix := range parent.Indexes {
				if cols := ix.columnOrdinals(); ix.Unique && cols != nil && slices.Equal(sortedUnique(cols), refSet) {
					matchesUnique = true
					break
				}
			}
		}
		if !matchesUnique {
			return outcome{}, newError(InvalidForeignKey,
				"there is no unique constraint matching given keys for referenced table "+parent.Name)
		}
		// 8. Comparable-type pairing (§6.2 step 5). The referenced columns are a PK/UNIQUE key,
		// so they are key-encodable; every admitted local type (the same type, another integer,
		// the other float width) is key-encodable too — no separate 0A000 type gate is needed.
		for i := range local {
			lt := table.Columns[local[i]].Type
			rt := parent.Columns[refs[i]].Type
			if !fkTypesComparable(lt, rt) {
				return outcome{}, newError(DatatypeMismatch, fmt.Sprintf(
					"foreign key constraint %s cannot be implemented: key columns %s and %s are of incompatible types: %s and %s",
					name,
					table.Columns[local[i]].Name,
					parent.Columns[refs[i]].Name,
					lt.CanonicalName(),
					rt.CanonicalName(),
				))
			}
		}
		resolvedFks = append(resolvedFks, foreignKey{
			Name:       name,
			Columns:    local,
			RefTable:   parent.Name,
			RefColumns: refs,
			MatchFull:  fk.MatchFull,
			OnDelete:   onDelete,
			OnUpdate:   onUpdate,
		})
	}
	// Held in ascending name byte order (the catalog's on-disk + evaluation order, §6.9).
	sort.SliceStable(resolvedFks, func(i, j int) bool {
		return resolvedFks[i].Name < resolvedFks[j].Name
	})
	table.ForeignKeys = resolvedFks

	// EXCLUDE constraints (spec/design/gist.md §7). Resolved AFTER the PK / UNIQUE / CHECK / FK
	// constraints, each in textual order: resolve the element columns (42703/42701) and the WITH
	// operators against the column types (42704 no-opclass / 0A000 deferred-or-unsupported), name the
	// constraint + its backing GiST index (the constraint IS its index — they share a name;
	// 42P07/42710 across the relation + constraint namespaces), and build the MULTI-COLUMN GiST index
	// that enforces it. The probe + 23P01 live in INSERT/UPDATE.
	for _, exc := range ct.Excludes {
		method, indices, elements, err := db.resolveExclusionDefinition(table, exc.Using, exc.Elements)
		if err != nil {
			return outcome{}, err
		}
		if anyVirtual(table.Columns, indices) || (exc.Predicate != nil && readsVirtual(exc.Predicate.Expr, table.Columns)) {
			return outcome{}, virtualUseError("unique constraints")
		}
		// The partial form's predicate (gist.md §7.1), validated as a partial index's.
		predicate, hostDeps, timezoneDeps, err := db.resolveExclusionPredicate(table, exc.Predicate, elements)
		if err != nil {
			return outcome{}, err
		}
		// Name the constraint (= its backing index name). An explicit name checks the relation
		// namespace (42P07) then the table's constraint names (42710); a derived `<table>_<cols>_excl`
		// suffix-walks both.
		relTaken := func(n string) bool {
			if db.relationExists(n) || table.Name == n {
				return true
			}
			for _, ix := range table.Indexes {
				if ix.Name == n {
					return true
				}
			}
			return false
		}
		conTaken := func(n string) bool {
			for _, c := range table.Checks {
				if c.Name == n {
					return true
				}
			}
			for _, f := range table.ForeignKeys {
				if f.Name == n {
					return true
				}
			}
			for _, e := range table.Exclusions {
				if e.Name == n {
					return true
				}
			}
			return false
		}
		var name string
		if exc.Name != "" {
			// The named EXCLUDE constraint's backing GiST index carries the user-written name
			// into the relation namespace (introspection.md §4).
			if err := checkReservedName("constraint", exc.Name); err != nil {
				return outcome{}, err
			}
			if relTaken(exc.Name) {
				return outcome{}, newError(DuplicateTable, "relation already exists: "+exc.Name)
			}
			if conTaken(exc.Name) {
				return outcome{}, newError(DuplicateObject, "constraint "+exc.Name+" for relation "+table.Name+" already exists")
			}
			name = exc.Name
		} else {
			addition := nameAddition(columnNames(table.Columns, indices))
			name = chooseObjectName(table.Name, addition, true, "excl", func(n string) bool {
				return relTaken(n) || conTaken(n) || schemaTaken(n)
			})
		}
		// Insert the backing index in catalog (ascending name byte) order. A btree exclusion's index
		// is NOT unique (PostgreSQL's indisunique = false): the constraint, not the index, enforces it
		// (23P01, gist.md §7.2), so it is no FOREIGN KEY target and no ON CONFLICT column-list
		// arbiter. Plain-column keys; only a partial predicate can carry a dependency.
		def := indexDef{Name: name, Keys: exclusionKeys(indices, exc.Elements), Unique: false, Kind: method, Predicate: predicate, HostDeps: hostDeps, TimezoneDeps: timezoneDeps}
		def.OpclassDeps = gistOpclassDeps(table.Columns, &def)
		nameKey := name
		pos := len(table.Indexes)
		for i, ix := range table.Indexes {
			if ix.Name > nameKey {
				pos = i
				break
			}
		}
		table.Indexes = slices.Insert(table.Indexes, pos, def)
		table.Exclusions = append(table.Exclusions, exclusionConstraint{Name: name, Index: name, Elements: elements})
	}
	// Held in ascending name byte order (the catalog's on-disk order — gist.md §8).
	sort.SliceStable(table.Exclusions, func(i, j int) bool {
		return table.Exclusions[i].Name < table.Exclusions[j].Name
	})

	if attachName != "" {
		// Deferred narrowings on an attached-database table this slice (attached-databases.md §8), each a
		// clean 0A000: a COMPOSITE-typed column (its type lives in the MAIN catalog — no cross-scope type
		// reference this slice), a serial/IDENTITY column (its OWNED sequence would be a cross-scope
		// sequence), and a collated column (the attachment snapshot carries no collation catalog). Plain
		// scalar / array / range / decimal columns with PK / NOT NULL / DEFAULT / CHECK / UNIQUE and
		// secondary btree indexes are fully supported.
		for _, c := range table.Columns {
			// An enum type lives in the main catalog too (enum.md §1), as does a domain (domain.md §1).
			if c.Type.IsComposite() || c.Type.EnumRefOf() != nil || c.Domain != nil {
				return outcome{}, newError(FeatureNotSupported, "a composite-typed column on an attached-database table is not supported yet")
			}
			if c.Collation != "" {
				return outcome{}, newError(FeatureNotSupported, "COLLATE on an attached-database-table column "+c.Name+" is not yet supported")
			}
		}
		if len(pendingSerials) > 0 {
			return outcome{}, newError(FeatureNotSupported, "a serial / IDENTITY column on an attached-database table is not supported yet")
		}
		// Register into the attachment's working snapshot (attached-databases.md §6) — never the main
		// image; published into roots.attached at commit (N-root commit, §5). attachWriteSnap clones the
		// attachment's committed root on first write and marks it dirty. Its NEW stores bind to the
		// attachment's own paging (the storePaging seam — the same one temp/in-memory main use).
		ws := db.attachWriteSnap(attachName)
		ws.storePaging = db.core.attachment(attachName).storage.paging
		mainTypes, mainEnums := db.readSnap().types, db.readSnap().enums
		colTypes := make([]colType, len(table.Columns))
		for i := range table.Columns {
			colTypes[i] = storeColType(&table.Columns[i], mainTypes, mainEnums)
		}
		// Build the attachment's new stores at ITS OWN page size (§2) — a file attachment may serialize at
		// a different page size than main, and its records must split to match its physical pages.
		aps := db.attachPageSize(attachName)
		ws.putTableResolved(table, colTypes, aps)
		for _, ix := range table.Indexes {
			ws.putIndexStore(ix.Name, newTableStore(ws.capFor(aps), nil))
		}
		return outcome{Kind: outcomeStatement, Cost: 0}, nil
	}

	if targetTemp {
		// Deferred narrowing on a temp table this slice (spec/design/temp-tables.md §8), a clean 0A000:
		// a collated column (needs the temp snapshot to carry the collation catalog). Plain
		// scalar/array/range/decimal columns with PK / NOT NULL / DEFAULT / CHECK / UNIQUE,
		// serial/IDENTITY columns (the OWNED sequence is staged into the same temp snapshot below), and
		// COMPOSITE-typed columns (resolved against the MAIN type catalog just below) are fully supported.
		for _, c := range table.Columns {
			if c.Collation != "" {
				return outcome{}, newError(FeatureNotSupported, "COLLATE on temporary-table column "+c.Name+" is not yet supported")
			}
		}
		// Resolve each column's ColType against the MAIN snapshot's composite-type catalog
		// (spec/design/temp-tables.md §8): composites are always persistent (CREATE TYPE is persistent
		// DDL), so the temp snapshot's own types map is empty — resolving there would miss a composite
		// reference. The resulting ColType tree is self-contained, so the temp store needs nothing from
		// the catalog after this (composite.md §4).
		mainTypes, mainEnums := db.readSnap().types, db.readSnap().enums
		colTypes := make([]colType, len(table.Columns))
		for i := range table.Columns {
			colTypes[i] = storeColType(&table.Columns[i], mainTypes, mainEnums)
		}
		// Register into the session-local temp snapshot — never the main image, so the table makes zero
		// file writes (§2). Flag tempDirty so the commit can skip persisting the main image.
		db.session.tx.tempDirty = true
		ts := db.session.tx.tempWorking
		// The session-local temp snapshot rides a per-domain MemoryBlockStore pager (temp-tables.md §6):
		// lazily create the domain storage on first use and stamp its paging onto this working snapshot, so
		// putTableResolved / putIndexStore attach it to every temp store.
		ts.storePaging = db.tempDomainPaging()
		ts.putTableResolved(table, colTypes, db.pageSize)
		for _, ix := range table.Indexes {
			ts.putIndexStore(ix.Name, newTableStore(ts.capFor(db.pageSize), nil))
		}
		// Stage each serial/IDENTITY column's OWNED sequence into the SAME temp snapshot
		// (spec/design/sequences.md §12, temp-tables.md §8) — never the main image, so the sequence
		// (like the table) makes zero file writes and is dropped with the table. The names were resolved
		// collision-free during the column walk (relationExists is temp-aware); nextval resolves and
		// advances them via the scope-aware sequence funnel.
		for _, s := range pendingSerials {
			ts.putSequence(s)
		}
		return outcome{Kind: outcomeStatement, Cost: 0}, nil
	}

	db.putTable(table)
	// The table is brand new (no rows), so each backing index store starts empty.
	for _, ix := range table.Indexes {
		db.working().putIndexStore(ix.Name, newTableStore(db.working().capFor(db.pageSize), nil))
	}
	// Stage each serial column's OWNED sequence now that the table validated
	// (spec/design/sequences.md §12). The names were resolved (collision-free) during the column
	// walk; the table is in the catalog, so a DROP TABLE will auto-drop these.
	for _, s := range pendingSerials {
		db.working().putSequence(s)
	}
	// DDL touches no rows and evaluates no expressions: zero cost.
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// resolveChecks resolves a table's CHECK constraints for a write statement: each stored
// expression against a one-relation scope, in the catalog's (evaluation/name) order.
// Cannot fail for a catalog produced by CREATE TABLE or a well-formed file (both
// validated); a hand-corrupted expression surfaces its natural resolve error.
func (db *engine) resolveChecks(table *catTable) ([]namedCheck, error) {
	return db.resolveChecksWithParams(table, &paramTypes{})
}

func (db *engine) resolveChecksWithParams(table *catTable, ptypes *paramTypes) ([]namedCheck, error) {
	if len(table.Checks) == 0 {
		return nil, nil
	}
	s := singleScope(db, table)
	out := make([]namedCheck, 0, len(table.Checks))
	for i := range table.Checks {
		if table.Checks[i].Unparsed {
			return nil, unparsableCheckError(table.Name, table.Checks[i].Name)
		}
		if err := s.bindStored(table.Checks[i].HostDeps); err != nil {
			return nil, err
		}
		node, _, err := resolve(s, table.Checks[i].Expr, nil, &aggCtx{collecting: false}, ptypes)
		if err != nil {
			return nil, err
		}
		// Reopen soundness (spec/design/extensibility.md §7.1.2): every host call must still match the
		// dependency persisted with the check, else XX002 before any mutation. Verified before folding,
		// so a folded immutable host call is checked too (planner.md §3.7).
		if err := verifyCheckHostDeps(table.Checks[i].Name, node, db.hostRegistry(), table.Checks[i].HostDeps); err != nil {
			return nil, err
		}
		// A CHECK folds like any other expression (planner.md §3.7).
		foldConstants(s, node)
		out = append(out, namedCheck{name: table.Checks[i].Name, node: node})
	}
	return out, nil
}

// resolveDefaultExprs resolves each column's EXPRESSION default (constraints.md §2) to an
// rExpr, once per INSERT statement — insertRows (and the VALUES DEFAULT-keyword
// materialization) evaluate it per omitted/DEFAULT slot. Returns a slot per column (parallel to
// table.Columns): a non-nil node for an expression default, nil for a column with a constant
// default or no default. The default resolves against an EMPTY scope (no columns; a column
// reference was rejected 0A000 at CREATE TABLE) with the column's type as the operand hint.
func (db *engine) resolveDefaultExprs(table *catTable) ([]*rExpr, error) {
	return db.resolveDefaultExprsWithParams(table, &paramTypes{})
}

func (db *engine) resolveDefaultExprsWithParams(table *catTable, ptypes *paramTypes) ([]*rExpr, error) {
	return db.resolveDefaultExprsFor(table, nil, ptypes)
}

// resolveDefaultExprsFor is resolveDefaultExprsWithParams restricted to the columns need marks (nil =
// every column): a statement resolves only the defaults it can apply, so a host function behind a
// default it never applies need not be registered (spec/design/extensibility.md §7.1.1). An unneeded
// column's slot stays nil.
func (db *engine) resolveDefaultExprsFor(table *catTable, need []bool, ptypes *paramTypes) ([]*rExpr, error) {
	// A stored generated column's slot carries its resolved generation expression instead
	// (generated-columns.md §3.1): the INSERT row build computes it over the base row, and
	// evalDefault never evaluates it as a default.
	hasGenerated := slices.ContainsFunc(table.Columns, func(c catColumn) bool { return c.Generated != nil })
	var out []*rExpr
	if hasGenerated {
		g, err := db.resolveGeneratedExprs(table, need, ptypes)
		if err != nil {
			return nil, err
		}
		out = g
	} else {
		out = make([]*rExpr, len(table.Columns))
	}
	for i := range table.Columns {
		if table.Columns[i].Generated != nil {
			continue
		}
		de := table.Columns[i].DefaultExpr
		// A column with no default of its own takes its domain's (domain.md §4).
		if de == nil && table.Columns[i].Default == nil {
			de = db.columnDomainDefault(&table.Columns[i])
		}
		if de == nil || (need != nil && !need[i]) {
			continue
		}
		if de.Unparsed {
			return nil, unparsableDefaultError(table.Name, table.Columns[i].Name)
		}
		col := table.Columns[i]
		if !col.Type.isScalar() {
			// A container column's default resolves by the container assignment rule it was
			// validated with (a ROW(…) coerces field-by-field).
			node, err := resolveContainerAssignTy(emptyScope(db), col.Type, col.Name, de.Expr, &aggCtx{collecting: false}, ptypes)
			if err != nil {
				return nil, err
			}
			// A DEFAULT folds like any other expression (planner.md §3.7).
			out[i] = foldConstants(emptyScope(db), node)
			continue
		}
		colScalar := col.Type.ScalarTy()
		ds := emptyScope(db)
		node, rt, err := resolve(ds, de.Expr, &colScalar, &aggCtx{collecting: false}, ptypes)
		if err != nil {
			return nil, err
		}
		// A host value stores through a registered assignment or implicit cast (host-types.md §5.2).
		node, _, _ = hostAssignToScalar(ds, node, rt, colScalar, ptypes)
		// A DEFAULT folds like any other expression (planner.md §3.7).
		out[i] = foldConstants(emptyScope(db), node)
	}
	return out, nil
}

// ALTER may change an expression's result type. Apply the CREATE INDEX gate on re-resolution too.
func indexExprKeyType(rt resolvedType, kind indexKind) (dataType, error) {
	// A host GiST class can encode bounds for a type without a B-tree key.
	if kind == indexGist && rt.kind == rtHost && rt.host.ownGist() {
		return hostT(rt.host), nil
	}
	ty, ok := resolvedToKeyType(rt)
	if !ok {
		return dataType{}, newError(FeatureNotSupported, "an index on an expression of this result type is not supported yet")
	}
	return ty, nil
}

func (key *indexKeyExpr) checkGistType(ty dataType, index string) error {
	if key.GistType == nil {
		return nil
	}
	if stored := key.GistType; stored.hostPath() && stored.Host.entry.unavailable != "" {
		return stored.Host.entry.unavailableErr()
	}
	if !typesEqual(*key.GistType, ty) {
		return newError(FeatureNotSupported, "the result type of GiST index "+index+" has changed, recreate the index")
	}
	return nil
}

// resolveIndex resolves an index's key elements for one statement's maintenance
// (spec/design/indexes.md §4), modeled on resolveChecks: a column key keeps its ordinal; an
// expression key resolves against the table's columns to an rExpr + its encoding Type + collation.
func (db *engine) resolveIndex(table *catTable, def indexDef) (resolvedIndex, error) {
	return db.resolveIndexWithParams(table, def, &paramTypes{})
}

func (db *engine) resolveIndexWithParams(table *catTable, def indexDef, ptypes *paramTypes) (resolvedIndex, error) {
	// An index whose stored expression did not parse can neither be maintained nor used: the read path
	// swallows this error and skips the index, a write propagates it (unparsable-definitions.md §3.4).
	if def.unparsed() {
		return resolvedIndex{}, unparsableIndexError(table.Name, def.Name)
	}
	ptypes.uncacheable = ptypes.uncacheable || def.TimezoneDeps.Dynamic
	if err := verifyIndexTimezoneDeps(def.TimezoneDeps, db.session.env); err != nil {
		return resolvedIndex{}, err
	}
	// A GiST index's host opclasses must still be the ones that built its bounds (§7 step 7c).
	if err := verifyOpclassDeps(table, &def); err != nil {
		return resolvedIndex{}, err
	}
	var bindings *hostRegistry
	if len(def.HostDeps) > 0 || def.Predicate != nil || slices.ContainsFunc(def.Keys, func(k indexKey) bool { return k.Expr != nil }) {
		var err error
		bindings, err = db.hostRegistry().storedBindings(def.HostDeps, false)
		if err != nil {
			return resolvedIndex{}, err
		}
	}
	keys := make([]resolvedKey, 0, len(def.Keys))
	for _, k := range def.Keys {
		if k.Expr == nil {
			keys = append(keys, resolvedKey{Col: k.Col})
			continue
		}
		s := indexScope(db, table)
		s.bindings = bindings
		node, rtype, err := resolve(s, k.Expr.Expr, nil, &aggCtx{collecting: false}, ptypes)
		if err != nil {
			return resolvedIndex{}, err
		}
		ty, err := indexExprKeyType(rtype, def.Kind)
		if err != nil {
			return resolvedIndex{}, err
		}
		if def.Kind == indexGist {
			if err := k.Expr.checkGistType(ty, def.Name); err != nil {
				return resolvedIndex{}, err
			}
			keys = append(keys, resolvedKey{Expr: node, Ty: ty})
			continue
		}
		d, err := deriveCollation(s, k.Expr.Expr)
		if err != nil {
			return resolvedIndex{}, err
		}
		coll, err := resolveDeriv(db, d)
		if err != nil {
			return resolvedIndex{}, err
		}
		keys = append(keys, resolvedKey{Expr: node, Ty: ty, Coll: coll})
	}
	// Re-resolve a partial index's predicate against the table's current columns (indexes.md §9).
	var predicate *rExpr
	if def.Predicate != nil {
		s := indexScope(db, table)
		s.bindings = bindings
		node, err := resolveBooleanFilterUnfolded(s, &def.Predicate.Expr, ptypes)
		if err != nil {
			return resolvedIndex{}, err
		}
		predicate = node
	}
	// Reopen soundness (spec/design/extensibility.md §8.1/§11, step 4): if this index depends on host
	// functions, verify each still matches the dependency persisted with the index. A mismatch is XX002,
	// which the read path swallows (resolveIndex's error → the planner skips it and heap-scans) and a
	// write propagates (the table is read-only until a rebuild). A no-op for the common index that
	// records no host dependency.
	if def.Predicate != nil || !def.allColumns() {
		reg := db.hostRegistry()
		for i := range keys {
			if keys[i].Expr != nil {
				if err := verifyIndexHostDeps(keys[i].Expr, reg, def.HostDeps); err != nil {
					return resolvedIndex{}, err
				}
			}
		}
		if predicate != nil {
			if err := verifyIndexHostDeps(predicate, reg, def.HostDeps); err != nil {
				return resolvedIndex{}, err
			}
		}
	}
	// Each key and the predicate fold like any other expression (planner.md §3.7), after the
	// verification above has seen every host call they make.
	s := indexScope(db, table)
	for i := range keys {
		if keys[i].Expr != nil {
			foldConstants(s, keys[i].Expr)
		}
	}
	if predicate != nil {
		foldConstants(s, predicate)
	}
	return resolvedIndex{Name: def.Name, Unique: def.Unique, Kind: def.Kind, Keys: keys, GistOps: def.gistOps(table.Columns), Orders: def.keyOrders(), Predicate: predicate}, nil
}

// resolveTableIndexes resolves every index of a table once per statement (the maintenance driver —
// INSERT / UPDATE / DELETE build their resolvedIndex list up front, parallel to table.Indexes).
func (db *engine) resolveTableIndexes(table *catTable) ([]resolvedIndex, error) {
	return db.resolveTableIndexesWithParams(table, &paramTypes{})
}

func (db *engine) resolveTableIndexesWithParams(table *catTable, ptypes *paramTypes) ([]resolvedIndex, error) {
	out := make([]resolvedIndex, 0, len(table.Indexes))
	for _, def := range table.Indexes {
		ri, err := db.resolveIndexWithParams(table, def, ptypes)
		if err != nil {
			return nil, err
		}
		out = append(out, ri)
	}
	return out, nil
}

// indexMaintEnv builds the unmetered eval env for phase-1 index-expression evaluation: params/CTEs
// are empty (an index expression cannot reference them) and the statement's rng is never read
// (an index expression is immutable). Used by the index-entries / index-prefix / arbiter helpers.
func (db *engine) indexMaintEnv() *evalEnv {
	return &evalEnv{exec: db, rng: db.session.statementRng()}
}

// indexEntries computes a row's secondary-index entry keys for maintenance (spec/design/indexes.md
// §4), building the unmetered eval env internally. Returns owned bytes, so callers compute all
// entries through this &engine call BEFORE the store-mutating writes. colTypes is the table's
// resolved per-column types — the store's cached colTypes (store.colTypes), NOT a re-resolution
// against readSnap().types: a composite column keys through its field codec (encoding.md §2.15), and
// the store's colTypes were resolved against the OWNING database's type catalog, so an attached-DB
// table whose composite type lives in the attached file keys correctly (a main-catalog re-resolution
// would miss it).
func (db *engine) indexEntries(columns []catColumn, colTypes []colType, colls []*compiledCollation, rindex *resolvedIndex, storageKey []byte, row storedRow) ([][]byte, error) {
	return indexEntryKeys(columns, colTypes, colls, rindex, storageKey, row, db.indexMaintEnv())
}

// indexPrefix computes a row's uniqueness-probe prefix for one index (spec/design/indexes.md §8),
// building the unmetered eval env internally (as indexEntries). colTypes is the store's cached
// per-column types (see indexEntries).
func (db *engine) indexPrefix(colTypes []colType, colls []*compiledCollation, rindex *resolvedIndex, row storedRow) ([]byte, bool, error) {
	return indexPrefixKey(colTypes, colls, rindex, row, db.indexMaintEnv())
}

// arbiterProbeKey computes a candidate row's arbiter key for ON CONFLICT (spec/design/upsert.md §3),
// building the unmetered eval env internally (an expression-index arbiter evaluates its keys — as
// indexPrefix). colTypes is the store's cached per-column types (see indexEntries).
func (db *engine) arbiterProbeKey(arb *arbiter, colTypes []colType, pk []int, colls []*compiledCollation, rindexes []resolvedIndex, row storedRow) ([]byte, bool, error) {
	return arbiterKey(arb, colTypes, pk, colls, rindexes, row, db.indexMaintEnv())
}

// evalDefault is the value an omitted column or a DEFAULT value slot takes (constraints.md §2):
// the column's pre-evaluated constant (col.Default, or NULL when it has none), OR — for an
// expression default — the resolved rExpr evaluated against an empty row through the
// per-statement seam/clock (rng) and metered (operator_eval per node). Reused by the VALUES
// materialization (a DEFAULT keyword) and insertRows (an omitted column), sharing ONE StmtRng
// so a multi-row DEFAULT uuidv7() stays monotonic. defaultRExpr is nil for a constant/no default.
func (db *engine) evalDefault(col catColumn, defaultRExpr *rExpr, rng *stmtRng, meter *costMeter) (Value, error) {
	// A stored generated column has no default: its slot is computed after the base row
	// (generated-columns.md §3.1), so a DEFAULT keyword materializes a placeholder.
	if col.Generated != nil {
		return NullValue(), nil
	}
	if defaultRExpr == nil {
		return defaultOrNull(col), nil
	}
	if err := meter.Checkpoint(); err != nil {
		return Value{}, err
	}
	env := &evalEnv{exec: db, rng: rng}
	return defaultRExpr.eval(nil, env, meter)
}

// namedCheck is one statement-resolved CHECK constraint: its name (for the 23514
// message) and the resolved expression evaluated per candidate row.
type namedCheck struct {
	name string
	node *rExpr
}

// evalChecks evaluates a row's CHECK constraints in name order (constraints.md §4.4):
// TRUE and NULL pass; the first FALSE aborts with 23514 and PG's message. Shared by the
// INSERT and UPDATE write paths.
func evalChecks(checks []namedCheck, relation string, row storedRow, env *evalEnv, meter *costMeter) error {
	for _, c := range checks {
		v, err := c.node.eval(row, env, meter)
		if err != nil {
			return err
		}
		if v.kind == ValBool && !v.boolVal() {
			e := newCheckViolation(relation, c.name)
			if env.exec != nil {
				e.withDetail(env.exec.failingRowDetail(relation, row))
			}
			return e
		}
	}
	return nil
}

// dropScope is the scope a resolved DROP TABLE target lives in (temp-tables.md §3) — it governs
// which working snapshot the removal routes to.
type dropScope int

const (
	dropTemp dropScope = iota
	dropPersistent
)

type dropTarget struct {
	key   string // exact catalog key
	scope dropScope
}

// executeDropTable runs a DROP TABLE [IF EXISTS] a [, …] [CASCADE | RESTRICT]: remove each named
// table's definition and row store from the catalog (keyed by exact name). Two-phase /
// all-or-nothing (spec/design/grammar.md §13): every name is resolved and validated first — a
// missing table is 42P01 (unless IF EXISTS skips just that name), a non-table relation is 42809,
// and an external FK dependent is 2BP01 under RESTRICT — and only if the whole list checks out is
// anything removed. A repeated name is deduplicated; a FK between two tables both in the drop set
// never blocks; CASCADE drops the surviving tables' now-dangling FK constraints. Like CREATE TABLE
// it touches no rows and evaluates no expression tree, so it accrues zero cost.
func (db *engine) executeDropTable(dt *dropTable) (outcome, error) {
	// ---- Phase 1: resolve & classify every name into the drop set. Nothing is removed yet. A
	// repeated name is deduplicated (PG collects the targets into a set, so `DROP TABLE a, a` drops
	// `a` once and succeeds); seen is the set of exact keys actually being dropped.
	var targets []dropTarget
	seen := map[string]bool{}
	for _, name := range dt.Names {
		key := name
		if seen[key] {
			continue // already resolved this exact target (deduplicated)
		}
		// A built-in catalog relation resolves BEFORE the user catalog (introspection.md §5), and a
		// system relation cannot be dropped: 42809. IF EXISTS does not suppress this (the relation
		// exists — this is a kind rejection, not a missing name).
		if isCatalogRelName(key) {
			return outcome{}, newError(WrongObjectType, `cannot drop system relation "`+key+`"`)
		}
		// Resolution walk: session-local temp → persistent. Preclude-overlaps keeps a name in at most one
		// scope, so this is just "where it lives" (temp-tables.md §3).
		var scope dropScope
		switch {
		case db.isTempTable(name):
			scope = dropTemp
		case db.readSnap().matview(name) != nil:
			return outcome{}, newError(WrongObjectType, fmt.Sprintf("\"%s\" is not a table", name)).hinted(hintDropMatviewInstead)
		default:
			if _, ok := db.readSnap().table(name); ok {
				scope = dropPersistent
			} else {
				// Not a table in any scope. An index's name is the wrong object kind (42809 —
				// indexes.md §2); IF EXISTS does NOT suppress this. Otherwise a missing table is
				// 42P01, unless IF EXISTS makes it a no-op for just this name.
				if _, _, ok := db.findIndex(name); ok || db.isView(name) {
					return outcome{}, newError(WrongObjectType, name+" is not a table")
				}
				if dt.IfExists {
					continue
				}
				return outcome{}, newError(UndefinedTable, "table does not exist: "+name)
			}
		}
		seen[key] = true
		targets = append(targets, dropTarget{key: key, scope: scope})
	}
	// ---- Phase 2: FK dependency check (RESTRICT) / removal collection (CASCADE). An FK never crosses
	// domains (temp-tables.md §8), so each domain's drop set is scanned in its own snapshot — the main
	// database first, then the session-local temp domain; a dependent whose referencing table is itself
	// in the drop set does not count (so `DROP TABLE parent, child` succeeds even under RESTRICT).
	// A view depending on a table being dropped blocks the statement under RESTRICT; CASCADE drops
	// it, with every view depending on it (views.md §6).
	var persistent []string
	persistentSeen := make(map[string]bool)
	tempSeen := make(map[string]bool)
	for _, tgt := range targets {
		if tgt.scope == dropPersistent {
			persistent = append(persistent, tgt.key)
			persistentSeen[tgt.key] = true
		} else {
			tempSeen[tgt.key] = true
		}
	}
	allTargets := make([]string, len(targets))
	for i, tgt := range targets {
		allTargets[i] = tgt.key
	}
	cascadeViews, err := db.dropTableViews(allTargets, dt.Cascade)
	if err != nil {
		return outcome{}, withDependentsDetail(err, func() string { return db.dropTablesDetail(allTargets) })
	}
	// A function definition naming a dropped table's row type (builtin-registration.md D12 item 3):
	// 2BP01, or dropped under CASCADE, as PostgreSQL's dependency on the table's type.
	if err := db.dropTableFunctions(persistent, dt.Cascade); err != nil {
		return outcome{}, err
	}
	mainDeps := db.readSnap().foreignKeyDependentsExcluding(persistentSeen)
	tempDeps := db.tempSnap().foreignKeyDependentsExcluding(tempSeen)
	var cascadeRemovals, tempCascadeRemovals []fkDependent
	deps := append(append([]fkDependent(nil), mainDeps...), tempDeps...)
	if dt.Cascade {
		cascadeRemovals = mainDeps
		tempCascadeRemovals = tempDeps
	} else if len(deps) > 0 {
		// RESTRICT (the default, and the bare form's behavior): an external FK dependent blocks the
		// drop with 2BP01 — the same message the single-table check produced.
		d := deps[0]
		return outcome{}, newError(DependentObjectsStillExist,
			"cannot drop table "+d.droppedName+" because other objects depend on it: constraint "+
				d.fkName+" on table "+d.refTableName).withDetail(db.dropTablesDetail(allTargets)).hinted(hintDropCascade)
	}
	// ---- Phase 3: apply. CASCADE first drops the dependent views and each surviving table's
	// now-dangling FK constraint (in place, preserving its rows), each in its own domain: views live
	// only in the main database, and an FK in its tables' domain.
	for _, name := range cascadeViews {
		db.removeViewScoped(name)
	}
	for _, d := range cascadeRemovals {
		db.working().removeForeignKey(d.refTableKey, d.fkName)
	}
	if len(tempCascadeRemovals) > 0 {
		db.session.tx.tempDirty = true
		for _, d := range tempCascadeRemovals {
			db.tempSnap().removeForeignKey(d.refTableKey, d.fkName)
		}
	}
	// Then remove every target from its own scope, auto-dropping the sequences it owns — a
	// serial/IDENTITY column's owned sequence (spec/design/sequences.md §12; an owned sequence is
	// never an FK dependent, so the phase-2 check never blocked on it). A temp drop touches only its
	// temp snapshot, never the main image, so it makes zero file writes.
	for _, tgt := range targets {
		switch tgt.scope {
		case dropTemp:
			db.session.tx.tempDirty = true
			ts := db.tempSnap()
			for _, sk := range ts.sequencesOwnedBy(tgt.key) {
				ts.removeSequence(sk)
			}
			ts.removeTable(tgt.key)
		case dropPersistent:
			ownedSeqs := db.readSnap().sequencesOwnedBy(tgt.key)
			w := db.working()
			for _, sk := range ownedSeqs {
				w.removeSequence(sk)
			}
			w.removeTable(tgt.key)
		}
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// executeAlterTable implements ALTER TABLE slices 1-5 (alter.md §1-§3.4).
// It edits one private table copy, validates the final state, and publishes one catalog mutation.
// alterTableViewEdits maps an ALTER TABLE action list on a view to the view edits it means (views.md
// §16.1): every action must be ALTER COLUMN … SET DEFAULT / DROP DEFAULT, else nil.
func alterTableViewEdits(actions []alterTableEdit) []viewEdit {
	if len(actions) == 0 {
		return nil
	}
	edits := make([]viewEdit, 0, len(actions))
	for _, a := range actions {
		switch {
		case a.Column != nil && a.Column.Kind == alterSetDefault && a.Column.Default != nil:
			edits = append(edits, viewEdit{Kind: viewEditSetDefault, Column: a.Column.Column, Default: *a.Column.Default})
		case a.Column != nil && a.Column.Kind == alterDropDefault:
			edits = append(edits, viewEdit{Kind: viewEditDropDefault, Column: a.Column.Column})
		default:
			return nil
		}
	}
	return edits
}

func (db *engine) executeAlterTable(at *alterTable) (outcome, error) {
	// A table whose row type a function definition names (builtin-registration.md D12 item 1): its
	// signature names the table, so a rename is refused, and a change that breaks the shape a
	// kernel declares is 2BP01 (funcdef_ddl.go).
	rowTyped := at.DB == nil || *at.DB == "main"
	rowTyped = rowTyped && !db.isTempTable(at.Name) && !db.matviewFill
	if rowTyped && len(db.readSnap().tableRowTypeFunctions(at.Name)) > 0 && at.RenameTable != "" {
		return outcome{}, newError(FeatureNotSupported, "renaming table "+at.Name+" is not supported while function "+
			db.readSnap().tableRowTypeFunctions(at.Name)[0].display()+" names its row type")
	}
	if set := db.readSnap().tableRowTypeDefinitions(at.Name); rowTyped && !set.empty() && at.RenameTable != "" {
		return outcome{}, newError(FeatureNotSupported, "renaming table "+at.Name+" is not supported while "+
			set.firstDesc()+" names its row type")
	}
	out, err := db.executeAlterTableBody(at)
	if err != nil || !rowTyped {
		return out, err
	}
	if err := db.checkTableShapeUse(at.Name); err != nil {
		return outcome{}, err
	}
	return out, nil
}

func (db *engine) executeAlterTableBody(at *alterTable) (outcome, error) {
	if err := checkCatalogRelWrite(at.Name); err != nil {
		return outcome{}, err
	}
	if err := db.checkAttachmentWritable(at.DB); err != nil {
		return outcome{}, err
	}
	// Resolve the database separately from the relation so IF EXISTS suppresses a missing table but
	// never an unknown attachment/database qualifier.
	var snap *snapshot
	tempScope := false
	if at.DB == nil {
		_, _, tempIndex := db.tempSnap().findIndex(at.Name)
		if db.isTempTable(at.Name) || tempIndex || db.tempSnap().sequence(at.Name) != nil {
			snap = db.tempSnap()
			tempScope = true
		} else {
			snap = db.readSnap()
		}
	} else {
		switch *at.DB {
		case "temp":
			snap = db.tempSnap()
			tempScope = true
		case "main":
			snap = db.readSnap()
		default:
			snap = db.attachReadSnap(*at.DB)
			if snap == nil {
				return outcome{}, newError(UndefinedTable, `database "`+*at.DB+`" is not attached`)
			}
		}
	}
	// A materialized view (materialized-views.md §6, §9): its renames are ALTER MATERIALIZED VIEW's,
	// which rename the table half through this function with matviewFill set; every other action is
	// the wrong object kind.
	if !db.matviewFill && !tempScope && (at.DB == nil || *at.DB == "main") && snap.matview(at.Name) != nil {
		if at.RenameConstraint == nil && (at.RenameTable != "" || at.RenameColumn != nil) {
			return db.executeAlterView(&alterView{
				Name: at.Name, DB: at.DB, IfExists: at.IfExists,
				RenameTo: at.RenameTable, RenameColumn: at.RenameColumn, Materialized: true,
			})
		}
		return outcome{}, newError(WrongObjectType, fmt.Sprintf(
			"ALTER action cannot be performed on relation \"%s\"", at.Name)).
			withDetail("This operation is not supported for materialized views.")
	}
	original, ok := snap.table(at.Name)
	if !ok {
		// A view: its renames are the view renames (views.md §7.1); every other action is the wrong
		// object kind (42809, views.md §2).
		tempView := (at.DB == nil || *at.DB == "temp") && db.isTempView(at.Name)
		if snap.view(at.Name) != nil || tempView {
			if at.RenameTable != "" || at.RenameColumn != nil {
				return db.executeAlterView(&alterView{
					Name: at.Name, DB: at.DB, IfExists: at.IfExists,
					RenameTo: at.RenameTable, RenameColumn: at.RenameColumn,
				})
			}
			// ALTER COLUMN … SET / DROP DEFAULT on a view is the view's own column default (views.md
			// §16.1), as in PostgreSQL.
			if edits := alterTableViewEdits(at.Actions); edits != nil {
				return db.executeAlterView(&alterView{Name: at.Name, DB: at.DB, IfExists: at.IfExists, Edits: edits})
			}
			return outcome{}, newError(WrongObjectType, at.Name+" is not a table")
		}
		if _, _, found := snap.findIndex(at.Name); found || snap.sequence(at.Name) != nil {
			return outcome{}, newError(WrongObjectType, at.Name+" is not a table")
		}
		if at.IfExists {
			return outcome{Kind: outcomeStatement}, nil
		}
		return outcome{}, newError(UndefinedTable, "table does not exist: "+at.Name)
	}
	if err := db.readSnap().alterHostGate(original, at); err != nil {
		return outcome{}, err
	}
	oldKey := original.Name
	table := *original
	table.Columns = append([]catColumn(nil), original.Columns...)
	table.PK = append([]int(nil), original.PK...)
	table.Checks = append([]checkConstraint(nil), original.Checks...)
	table.Indexes = append([]indexDef(nil), original.Indexes...)
	for i := range table.Indexes {
		table.Indexes[i].Keys = append([]indexKey(nil), original.Indexes[i].Keys...)
	}
	table.ForeignKeys = append([]foreignKey(nil), original.ForeignKeys...)
	for i := range table.ForeignKeys {
		table.ForeignKeys[i].Columns = append([]int(nil), original.ForeignKeys[i].Columns...)
		table.ForeignKeys[i].RefColumns = append([]int(nil), original.ForeignKeys[i].RefColumns...)
	}
	table.Exclusions = append([]exclusionConstraint(nil), original.Exclusions...)
	for i := range table.Exclusions {
		table.Exclusions[i].Elements = append([]exclusionElement(nil), original.Exclusions[i].Elements...)
	}
	constraintState := newAlterConstraintState()
	columnSources := make([]alterColumnSource, len(original.Columns))
	for i := range columnSources {
		columnSources[i].original = i
	}
	type alterRowStep struct {
		kind        int
		column      int
		added       catColumn
		addedType   colType
		defaultExpr *rExpr
		value       *rExpr
	}
	const (
		alterRowAdd = iota
		alterRowDrop
		alterRowType
		// alterRowRecompute is a stored generated column's new expression over the row (SET
		// EXPRESSION, generated-columns.md §6.3), coerced like a computed value (§3.1 step 2): column,
		// added (the column) and addedType carry the target.
		alterRowRecompute
	)
	var rowSteps []alterRowStep
	// The end-state ordinals of virtual generated columns whose NOT NULL this statement must verify by
	// evaluating them over every row (generated-columns.md §4.1): added, given a new expression or
	// type, or newly NOT NULL. Ordinals are fixed up as columns drop.
	var virtualNNChecks []int
	typeChanged := false
	prepCost := int64(0)
	var pendingSerials []*sequenceDef
	indexOld, indexNew := "", ""
	renameTable := ""
	relationTaken := func(name string) bool {
		if isAttachmentScope(at.DB) {
			_, _, found := snap.findIndex(name)
			_, tableFound := snap.table(name)
			return tableFound || found || snap.sequence(name) != nil || snap.view(name) != nil
		}
		return db.relationExists(name)
	}
	// ADD/DROP actions apply left-to-right. Only relations outside this table remain fixed in the
	// snapshot: an owned index removed from `table` has released its name, while an earlier ADD has
	// already occupied its new name.
	workingRelationTaken := func(name string) bool {
		for _, seq := range pendingSerials {
			if seq.Name == name {
				return true
			}
		}
		for _, ix := range table.Indexes {
			if ix.Name == name {
				return true
			}
		}
		for _, ix := range original.Indexes {
			if ix.Name == name {
				return false
			}
		}
		return relationTaken(name)
	}

	// Views that depend on the table (spec/design/views.md §6–§8). A main-database table's dependents
	// are captured now — traced against the pre-statement catalog when the action edits their text —
	// and rewritten + re-validated after the change. A table of an attached database with dependent
	// views refuses every ALTER TABLE: re-validating views there is a follow-on (views.md §10).
	var viewPlan *viewAlterPlan
	if isAttachmentScope(at.DB) {
		if deps := snap.viewsDependingOn(viewDepTable, original.Name); len(deps) > 0 {
			return outcome{}, newError(FeatureNotSupported, fmt.Sprintf(
				"cannot alter table %s because view %s depends on it", original.Name, deps[0].Name))
		}
	} else {
		rewrites := at.RenameTable != "" || at.RenameColumn != nil
		for _, a := range at.Actions {
			rewrites = rewrites || a.DropColumn != nil
		}
		vp, err := db.prepareViewAlter(original, rewrites)
		if err != nil {
			return outcome{}, err
		}
		viewPlan = vp
	}
	viewChange := viewAlterChange{kind: viewAlterOther}
	// The views a DROP COLUMN … CASCADE drops (views.md §6), and the pre-statement ordinals of the
	// columns whose type changes — checked against the surviving views after every action, as
	// PostgreSQL runs type changes after the drops.
	var cascadeDroppedViews []string
	var viewTypeChecks []int

	if at.RenameTable != "" {
		if err := checkReservedName("table", at.RenameTable); err != nil {
			return outcome{}, err
		}
		if relationTaken(at.RenameTable) {
			return outcome{}, newError(DuplicateTable, "relation already exists: "+at.RenameTable)
		}
		renameTable = at.RenameTable
		if err := rewriteAlterTableExpressions(&table, table.Name, renameTable, true); err != nil {
			return outcome{}, err
		}
		viewChange = viewAlterChange{kind: viewAlterRenameRelation, newName: renameTable}
		table.Name = renameTable
	} else if at.RenameColumn != nil {
		old, next := at.RenameColumn.Old, at.RenameColumn.New
		ci := -1
		for i := range table.Columns {
			if table.Columns[i].Name == old {
				ci = i
			}
		}
		if ci < 0 {
			return outcome{}, newError(UndefinedColumn, "column does not exist: "+old)
		}
		for i := range table.Columns {
			if table.Columns[i].Name == next {
				return outcome{}, newError(DuplicateColumn, "column already exists: "+next)
			}
		}
		if err := rewriteAlterTableExpressions(&table, old, next, false); err != nil {
			return outcome{}, err
		}
		viewChange = viewAlterChange{kind: viewAlterRenameColumn, ordinal: ci, newName: next}
		table.Columns[ci].Name = next
	} else if at.RenameConstraint != nil {
		old, next := at.RenameConstraint.Old, at.RenameConstraint.New
		constraintExists := func(name string) bool {
			for _, c := range table.Checks {
				if c.Name == name {
					return true
				}
			}
			for _, i := range table.Indexes {
				if i.isUniqueConstraint() && i.Name == name {
					return true
				}
			}
			for _, f := range table.ForeignKeys {
				if f.Name == name {
					return true
				}
			}
			for _, e := range table.Exclusions {
				if e.Name == name {
					return true
				}
			}
			return false
		}
		if !constraintExists(old) {
			return outcome{}, newError(UndefinedObject, "constraint does not exist: "+old)
		}
		if constraintExists(next) {
			return outcome{}, newError(DuplicateObject, "constraint already exists: "+next)
		}
		for i := range table.Checks {
			if table.Checks[i].Name == old {
				table.Checks[i].Name = next
			}
		}
		for i := range table.ForeignKeys {
			if table.ForeignKeys[i].Name == old {
				table.ForeignKeys[i].Name = next
			}
		}
		for i := range table.Exclusions {
			if table.Exclusions[i].Name == old {
				table.Exclusions[i].Name, table.Exclusions[i].Index = next, next
				indexOld, indexNew = old, next
			}
		}
		for i := range table.Indexes {
			if (table.Indexes[i].isUniqueConstraint() || indexOld != "") && table.Indexes[i].Name == old {
				table.Indexes[i].Name = next
				indexOld, indexNew = old, next
			}
		}
		if indexOld != "" {
			if err := checkReservedName("constraint", next); err != nil {
				return outcome{}, err
			}
			if relationTaken(next) {
				return outcome{}, newError(DuplicateTable, "relation already exists: "+next)
			}
		}
		sort.Slice(table.Checks, func(i, j int) bool {
			return table.Checks[i].Name < table.Checks[j].Name
		})
		sort.Slice(table.Indexes, func(i, j int) bool {
			return table.Indexes[i].Name < table.Indexes[j].Name
		})
		sort.Slice(table.ForeignKeys, func(i, j int) bool {
			return table.ForeignKeys[i].Name < table.ForeignKeys[j].Name
		})
		sort.Slice(table.Exclusions, func(i, j int) bool {
			return table.Exclusions[i].Name < table.Exclusions[j].Name
		})
	} else {
		actions := append([]alterTableEdit(nil), at.Actions...)
		for len(actions) > 0 {
			a := actions[0]
			actions = actions[1:]
			if a.AddColumn != nil {
				add := a.AddColumn
				if table.ColumnIndex(add.Column.Name) >= 0 {
					if add.IfNotExists {
						continue
					}
					return outcome{}, newError(DuplicateColumn, "column already exists: "+add.Column.Name)
				}
				if len(add.ForeignKeys) > 0 && isAttachmentScope(at.DB) {
					return outcome{}, newError(FeatureNotSupported, "this constraint is not supported in this table scope")
				}
				// Earlier index actions already live in table; named inline UNIQUE constraints are
				// queued only after this column resolves. Both reserve their relation names while an
				// owned serial/identity sequence chooses its name.
				reservedRelationNames := make([]string, 0, len(table.Indexes)+len(add.Uniques))
				for _, ix := range table.Indexes {
					reservedRelationNames = append(reservedRelationNames, ix.Name)
				}
				if !add.Column.PrimaryKey {
					for _, u := range add.Uniques {
						if u.Name != "" {
							reservedRelationNames = append(reservedRelationNames, u.Name)
						}
					}
				}
				col, err := db.buildAlterAddedColumn(&table, &add.Column, &pendingSerials, reservedRelationNames, snap == db.tempSnap(), isAttachmentScope(at.DB))
				if err != nil {
					return outcome{}, err
				}
				if col.Name == table.Name {
					if err := unwrapRowFields(&table); err != nil {
						return outcome{}, err
					}
				}
				table.Columns = append(table.Columns, col)
				// generated-columns.md §2.2.
				if col.PrimaryKey && isVirtual(&col) {
					return outcome{}, virtualUseError("primary keys")
				}
				if col.PrimaryKey {
					table.PK = []int{len(table.Columns) - 1}
				}
				captured := col
				columnSources = append(columnSources, alterColumnSource{original: -1, added: &captured})
				var addedDefault *rExpr
				if captured.Generated != nil {
					// A generated ADD COLUMN backfills each row from its expression over the row as
					// the earlier actions left it — an earlier ADD COLUMN's value included
					// (generated-columns.md §6.1). A virtual column's slot is NULL.
					ci := len(table.Columns) - 1
					if err := db.admitGeneratedExpr(&table, ci); err != nil {
						return outcome{}, err
					}
					if isVirtual(&captured) {
						virtualNNChecks = append(virtualNNChecks, ci)
					} else {
						need := make([]bool, len(table.Columns))
						need[ci] = true
						g, err := db.resolveGeneratedExprs(&table, need, &paramTypes{})
						if err != nil {
							return outcome{}, err
						}
						addedDefault = g[ci]
					}
				} else {
					defaults, err := db.resolveDefaultExprs(&catTable{Name: table.Name, Columns: []catColumn{captured}})
					if err != nil {
						return outcome{}, err
					}
					addedDefault = defaults[0]
				}
				rowSteps = append(rowSteps, alterRowStep{
					kind:        alterRowAdd,
					added:       captured,
					addedType:   resolveColType(captured.Type, snap.types, snap.enums),
					defaultExpr: addedDefault,
				})
				var inline []alterTableEdit
				for i := range add.Checks {
					d := add.Checks[i]
					inline = append(inline, alterTableEdit{Add: &alterConstraintDef{Check: &d}})
				}
				for i := range add.Uniques {
					if col.PrimaryKey {
						continue
					}
					d := add.Uniques[i]
					inline = append(inline, alterTableEdit{Add: &alterConstraintDef{Unique: &d}})
				}
				for i := range add.ForeignKeys {
					d := add.ForeignKeys[i]
					inline = append(inline, alterTableEdit{Add: &alterConstraintDef{Foreign: &d}})
				}
				actions = append(inline, actions...)
				continue
			}
			if a.DropColumn != nil {
				ci := table.ColumnIndex(a.DropColumn.Name)
				// The 2BP01 Detail lists every dependent (error-fields.md §9.11), read before this
				// action edits the table. A primary-key column with dependents is refused with it
				// before the 0A000 a primary-key column drop otherwise is, as PostgreSQL refuses it.
				depDetail := ""
				if ci >= 0 && !a.DropColumn.Cascade {
					sources := columnSources
					depDetail = db.dropColumnDetail(&depColumnRef{
						snap: snap, tableKey: oldKey, table: &table, ci: ci,
						original: original, origOf: func(j int) int { return sources[j].original },
					})
					if depDetail != "" && slices.Contains(table.PK, ci) {
						return outcome{}, newError(DependentObjectsStillExist, fmt.Sprintf(
							"cannot drop column %s of table %s because other objects depend on it", a.DropColumn.Name, table.Name)).
							withDetail(depDetail).hinted(hintDropCascade)
					}
				}
				// A generated column reading this one is a dependent (generated-columns.md §6.6):
				// 2BP01 under RESTRICT; under CASCADE each such column is dropped first (requeued
				// ahead of this drop), so no stored expression is left naming the removed column.
				if ci >= 0 && !slices.Contains(table.PK, ci) {
					var genDeps []string
					for j := range table.Columns {
						if g := table.Columns[j].Generated; j != ci && g != nil && slices.Contains(checkReferencedColumns(g.Expr, table.Columns), ci) {
							genDeps = append(genDeps, table.Columns[j].Name)
						}
					}
					if len(genDeps) > 0 {
						name := a.DropColumn.Name
						if !a.DropColumn.Cascade {
							return outcome{}, newError(DependentObjectsStillExist, fmt.Sprintf(
								"cannot drop column %s of table %s because other objects depend on it", name, table.Name)).
								withDetail(depDetail).hinted(hintDropCascade)
						}
						requeued := make([]alterTableEdit, 0, len(genDeps)+1+len(actions))
						for _, dep := range genDeps {
							requeued = append(requeued, alterTableEdit{DropColumn: &alterDropColumn{Name: dep}})
						}
						requeued = append(requeued, a)
						actions = append(requeued, actions...)
						continue
					}
				}
				// A column a view references cannot be dropped (views.md §6): 2BP01. Under CASCADE those
				// views are dropped, with every view depending on them.
				if ci >= 0 && !slices.Contains(table.PK, ci) && viewPlan != nil && columnSources[ci].original >= 0 {
					if users := viewPlan.viewsUsing(columnSources[ci].original); len(users) > 0 {
						if !a.DropColumn.Cascade {
							return outcome{}, newError(DependentObjectsStillExist, fmt.Sprintf(
								"cannot drop column %s of table %s because view %s depends on it", a.DropColumn.Name, original.Name, users[0])).
								withDetail(depDetail).hinted(hintDropCascade)
						}
						closure := db.viewDropClosureAny(users)
						viewPlan.forget(closure)
						cascadeDroppedViews = append(cascadeDroppedViews, closure...)
					}
				}
				// The sequences the column owns go with it, and so do the views depending on them under
				// CASCADE (views.md §6.2); under RESTRICT such a view blocks the drop (2BP01).
				ownedViews := func(owned []string) error {
					closure, err := db.ownedSequenceViews(owned, a.DropColumn.Cascade,
						fmt.Sprintf("column %s of table %s", a.DropColumn.Name, original.Name))
					if err != nil {
						return err
					}
					if len(closure) > 0 {
						if viewPlan != nil {
							viewPlan.forget(closure)
						}
						cascadeDroppedViews = append(cascadeDroppedViews, closure...)
					}
					return nil
				}
				if err := dropAlterColumn(&table, a.DropColumn, snap, original, oldKey, &columnSources, &pendingSerials, constraintState, ownedViews); err != nil {
					return outcome{}, withDependentsDetail(err, func() string { return depDetail })
				}
				if ci >= 0 {
					rowSteps = append(rowSteps, alterRowStep{kind: alterRowDrop, column: ci})
					kept := virtualNNChecks[:0]
					for _, c := range virtualNNChecks {
						switch {
						case c > ci:
							kept = append(kept, c-1)
						case c < ci:
							kept = append(kept, c)
						}
					}
					virtualNNChecks = kept
				}
				continue
			}
			if a.AddPrimaryKey != nil {
				if len(table.PK) > 0 {
					return outcome{}, newError(InvalidTableDefinition, "multiple primary keys for table "+table.Name+" are not allowed")
				}
				var pk []int
				for _, name := range a.AddPrimaryKey {
					ci := table.ColumnIndex(name)
					if ci < 0 {
						return outcome{}, newError(UndefinedColumn, "column "+name+" named in key does not exist")
					}
					if slices.Contains(pk, ci) {
						return outcome{}, newError(DuplicateColumn, "column "+name+" appears twice in primary key")
					}
					ty := table.Columns[ci].Type
					if !db.typeIsKeyable(ty) {
						return outcome{}, newError(FeatureNotSupported, "a "+ty.CanonicalName()+" primary key is not supported yet")
					}
					pk = append(pk, ci)
				}
				// generated-columns.md §2.2.
				if anyVirtual(table.Columns, pk) {
					return outcome{}, virtualUseError("primary keys")
				}
				for _, ci := range pk {
					table.Columns[ci].PrimaryKey, table.Columns[ci].NotNull = true, true
				}
				table.PK = pk
				continue
			}
			if a.DropPrimaryKey != nil {
				if len(table.PK) == 0 {
					return outcome{}, newError(UndefinedObject, "primary key does not exist")
				}
				oldPK := sortedUnique(table.PK)
				if !a.DropPrimaryKey.Cascade {
					if deps := primaryKeyFkDependents(&table, original, oldKey, snap); len(deps) > 0 {
						return outcome{}, newError(DependentObjectsStillExist, "cannot drop primary key because other objects depend on it").
							withDetail(db.keyFkDetail(pkeyName(original.Name), deps)).hinted(hintDropCascade)
					}
				}
				if a.DropPrimaryKey.Cascade {
					kept := table.ForeignKeys[:0]
					for _, fk := range table.ForeignKeys {
						if !(fk.RefTable == table.Name && slices.Equal(sortedUnique(fk.RefColumns), oldPK)) {
							kept = append(kept, fk)
						}
					}
					table.ForeignKeys = kept
					for key, base := range snap.tables {
						if key == oldKey {
							continue
						}
						child := base
						if changed := constraintState.other[key]; changed != nil {
							child = changed
						}
						keptFKs := append([]foreignKey(nil), child.ForeignKeys...)
						keptFKs = slices.DeleteFunc(keptFKs, func(fk foreignKey) bool {
							return fk.RefTable == original.Name && slices.Equal(sortedUnique(fk.RefColumns), oldPK)
						})
						if len(keptFKs) != len(child.ForeignKeys) {
							cp := *child
							cp.ForeignKeys = keptFKs
							constraintState.other[key] = &cp
						}
					}
				}
				for _, ci := range table.PK {
					table.Columns[ci].PrimaryKey = false
				}
				table.PK = nil
				continue
			}
			if a.Add != nil {
				if isAttachmentScope(at.DB) && (a.Add.Foreign != nil || a.Add.Exclude != nil) {
					return outcome{}, newError(FeatureNotSupported, "this constraint is not supported on an attached-database table")
				}
				if err := db.addAlterConstraint(&table, a.Add, snap, workingRelationTaken, constraintState); err != nil {
					return outcome{}, err
				}
				continue
			}
			if a.Drop != nil {
				if err := db.dropAlterConstraint(&table, a.Drop, snap, columnSources, constraintState); err != nil {
					return outcome{}, err
				}
				continue
			}
			edit := a.Column
			ci := -1
			for i := range table.Columns {
				if table.Columns[i].Name == edit.Column {
					ci = i
					break
				}
			}
			if ci < 0 {
				return outcome{}, newError(UndefinedColumn, "column does not exist: "+edit.Column)
			}
			// generated-columns.md §6.5: a generation expression is not a default. DROP DEFAULT on a
			// virtual column has no hint (DROP EXPRESSION is 0A000).
			if (edit.Kind == alterSetDefault || edit.Kind == alterDropDefault) && table.Columns[ci].Generated != nil {
				gerr := newError(SyntaxError, fmt.Sprintf(
					"column %s of relation %s is a generated column", table.Columns[ci].Name, table.Name))
				switch {
				case edit.Kind == alterSetDefault:
					return outcome{}, gerr.hinted("Use ALTER TABLE ... ALTER COLUMN ... SET EXPRESSION instead.")
				case isVirtual(&table.Columns[ci]):
					return outcome{}, gerr.noHint()
				default:
					return outcome{}, gerr.hinted("Use ALTER TABLE ... ALTER COLUMN ... DROP EXPRESSION instead.")
				}
			}
			switch edit.Kind {
			case alterDropExpression:
				// generated-columns.md §6.2: a stored column keeps its stored values; a virtual one has
				// none to keep (0A000, IF EXISTS or not).
				if isVirtual(&table.Columns[ci]) {
					return outcome{}, virtualAlterError(
						"ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns",
						table.Columns[ci].Name, table.Name)
				}
				if table.Columns[ci].Generated == nil {
					if edit.IfExists {
						continue
					}
					return outcome{}, newError(ObjectNotInPrerequisiteState, fmt.Sprintf(
						"column %s of relation %s is not a generated column", table.Columns[ci].Name, table.Name))
				}
				table.Columns[ci].Generated = nil
			case alterSetExpression:
				// generated-columns.md §6.3.
				if table.Columns[ci].Generated == nil {
					return outcome{}, newError(ObjectNotInPrerequisiteState, fmt.Sprintf(
						"column %s of relation %s is not a generated column", table.Columns[ci].Name, table.Name))
				}
				virtualCol := isVirtual(&table.Columns[ci])
				if virtualCol && len(table.Checks) > 0 {
					return outcome{}, virtualAlterError(
						"ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables with check constraints",
						table.Columns[ci].Name, table.Name)
				}
				table.Columns[ci].Generated = &defaultExprDef{ExprText: edit.Expression.Text, Expr: edit.Expression.Expr}
				if err := db.admitGeneratedExpr(&table, ci); err != nil {
					return outcome{}, err
				}
				if virtualCol {
					virtualNNChecks = append(virtualNNChecks, ci)
					break
				}
				// A foreign key referencing the column would need its children re-checked against the
				// new values: a narrowing (§12).
				if old := columnSources[ci].original; old >= 0 {
					for _, child := range snap.tables {
						for _, fk := range child.ForeignKeys {
							if fk.RefTable == original.Name && slices.Contains(fk.RefColumns, old) {
								return outcome{}, newError(FeatureNotSupported, fmt.Sprintf(
									"SET EXPRESSION on column %s that a foreign key references is not supported yet",
									table.Columns[ci].Name))
							}
						}
					}
				}
				need := make([]bool, len(table.Columns))
				need[ci] = true
				g, err := db.resolveGeneratedExprs(&table, need, &paramTypes{})
				if err != nil {
					return outcome{}, err
				}
				rowSteps = append(rowSteps, alterRowStep{
					kind:      alterRowRecompute,
					column:    ci,
					added:     table.Columns[ci],
					addedType: resolveColType(table.Columns[ci].Type, snap.types, snap.enums),
					value:     g[ci],
				})
				for _, c := range table.Checks {
					constraintState.added[c.Name] = true
				}
				for _, ix := range table.Indexes {
					constraintState.added[ix.Name] = true
				}
				for _, fk := range table.ForeignKeys {
					constraintState.added[fk.Name] = true
				}
				for _, ex := range table.Exclusions {
					constraintState.added[ex.Name] = true
				}
			case alterSetDefault:
				if table.Columns[ci].Identity != nil {
					return outcome{}, newError(SyntaxError, "identity column cannot have a default")
				}
				dv, de, err := db.buildAlterDefault(table.Columns[ci], edit.Default)
				if err != nil {
					return outcome{}, err
				}
				table.Columns[ci].Default, table.Columns[ci].DefaultExpr = dv, de
			case alterDropDefault:
				if table.Columns[ci].Identity != nil {
					return outcome{}, newError(SyntaxError, "identity column cannot drop its default")
				}
				table.Columns[ci].Default, table.Columns[ci].DefaultExpr = nil, nil
			case alterAddIdentity:
				// alter.md §2.8, PostgreSQL's order: the owned sequence is defined first (type gate
				// 22023, option errors, the name), then the column's prerequisites (55000).
				if isAttachmentScope(at.DB) {
					return outcome{}, newError(FeatureNotSupported, "a serial / IDENTITY column on an attached-database table is not supported yet")
				}
				col := table.Columns[ci]
				dtype, ok := seqDataTypeForScalar(col.Type.ScalarTy())
				if !ok || !col.Type.IsInteger() {
					return outcome{}, newError(InvalidParameterValue, "identity column type must be smallint, integer, or bigint")
				}
				opts := edit.Identity.Options
				if opts.DataType != "" {
					return outcome{}, newError(SyntaxError, "conflicting or redundant options")
				}
				opts.DataType = dtype.PgName()
				explicitName := opts.SequenceName
				opts.SequenceName = ""
				var reserved []string
				for _, ix := range table.Indexes {
					reserved = append(reserved, ix.Name)
				}
				seqName := explicitName
				if seqName == "" {
					seqName = db.chooseSerialSeqName(table.Name, col.Name, pendingSerials, reserved)
				}
				seq, err := buildSequenceDef(seqName, opts, &seqOwner{Table: table.Name, Column: uint16(ci)})
				if err != nil {
					return outcome{}, err
				}
				if explicitName != "" {
					if err := db.checkIdentitySequenceName(table.Name, seqName, pendingSerials, reserved); err != nil {
						return outcome{}, err
					}
				}
				if !col.NotNull {
					return outcome{}, newError(ObjectNotInPrerequisiteState, fmt.Sprintf(
						"column \"%s\" of relation \"%s\" must be declared NOT NULL before identity can be added", col.Name, table.Name))
				}
				if col.Identity != nil {
					return outcome{}, newError(ObjectNotInPrerequisiteState, fmt.Sprintf(
						"column \"%s\" of relation \"%s\" is already an identity column", col.Name, table.Name))
				}
				// A stored generated column counts as having one (PostgreSQL keeps its expression as
				// the column's default).
				if col.Default != nil || col.DefaultExpr != nil || col.Generated != nil {
					return outcome{}, newError(ObjectNotInPrerequisiteState, fmt.Sprintf(
						"column \"%s\" of relation \"%s\" already has a default value", col.Name, table.Name))
				}
				pendingSerials = append(pendingSerials, seq)
				exprText := nextvalDefaultText(seqName)
				expr, err := parseExpression(exprText)
				if err != nil {
					return outcome{}, err
				}
				table.Columns[ci].DefaultExpr = &defaultExprDef{ExprText: exprText, Expr: expr}
				k := identityByDefault
				if edit.Identity.Always {
					k = identityAlways
				}
				table.Columns[ci].Identity = &k
			case alterSetIdentity:
				if table.Columns[ci].Identity == nil {
					return outcome{}, notIdentityColumn(&table, ci)
				}
				if (edit.SeqOptions != seqOptions{}) || edit.Restart != nil {
					dtype, ok := seqDataTypeForScalar(table.Columns[ci].Type.ScalarTy())
					if !ok {
						panic("identity column is integer")
					}
					pi, key := identitySequenceSlot(snap, original.Name, &table, ci, columnSources[ci].original, pendingSerials)
					if pi >= 0 {
						next, err := applySeqAlter(pendingSerials[pi], edit.SeqOptions, edit.Restart, dtype)
						if err != nil {
							return outcome{}, err
						}
						pendingSerials[pi] = next
					} else {
						next, err := applySeqAlter(snap.sequence(key), edit.SeqOptions, edit.Restart, dtype)
						if err != nil {
							return outcome{}, err
						}
						db.putSequenceRouted(next)
					}
				}
				if edit.Generated != nil {
					k := identityByDefault
					if *edit.Generated {
						k = identityAlways
					}
					table.Columns[ci].Identity = &k
				}
			case alterDropIdentity:
				if table.Columns[ci].Identity == nil {
					if edit.IfExists {
						continue
					}
					return outcome{}, notIdentityColumn(&table, ci)
				}
				pi, key := identitySequenceSlot(snap, original.Name, &table, ci, columnSources[ci].original, pendingSerials)
				if pi >= 0 {
					pendingSerials = slices.Delete(pendingSerials, pi, pi+1)
				} else {
					// A view depending on the sequence blocks the drop (2BP01; views.md §6.2).
					if _, err := db.ownedSequenceViews([]string{key}, false, "sequence "+key); err != nil {
						return outcome{}, withDependentsDetail(err, func() string {
							if seq := snap.sequence(key); seq != nil {
								return db.dropSequenceDetail(seq, false)
							}
							return ""
						})
					}
					db.removeSequenceRouted(key)
				}
				table.Columns[ci].Identity = nil
				table.Columns[ci].Default, table.Columns[ci].DefaultExpr = nil, nil
			case alterSetNotNull:
				table.Columns[ci].NotNull = true
			case alterDropNotNull:
				if table.Columns[ci].Identity != nil {
					return outcome{}, newError(SyntaxError, "identity column cannot drop not null")
				}
				if table.Columns[ci].PrimaryKey {
					return outcome{}, newError(InvalidTableDefinition, "column is in a primary key")
				}
				table.Columns[ci].NotNull = false
			case alterSetType:
				// generated-columns.md §6.4/§6.6: a generated column's own type takes no USING (42611,
				// PostgreSQL's rule), and a column a generated column reads cannot change type (0A000).
				if table.Columns[ci].Generated != nil && edit.Using != nil {
					return outcome{}, newError(InvalidColumnDefinition, "cannot specify USING when altering type of generated column").
						withDetail(fmt.Sprintf("Column \"%s\" is a generated column.", table.Columns[ci].Name))
				}
				if g := generatedReaderOf(&table, ci); g >= 0 {
					return outcome{}, newError(FeatureNotSupported, "cannot alter type of a column used by a generated column").
						withDetail(fmt.Sprintf("Column \"%s\" is used by generated column \"%s\".", table.Columns[ci].Name, table.Columns[g].Name))
				}
				// A column a view references cannot change type (views.md §6); checked after every
				// action, so a view a DROP COLUMN … CASCADE drops does not block it.
				if columnSources[ci].original >= 0 {
					viewTypeChecks = append(viewTypeChecks, columnSources[ci].original)
				}
				oldColumn := table.Columns[ci]
				target, err := db.buildAlterAddedColumn(&table, &columnDef{Name: table.Columns[ci].Name, TypeName: edit.TypeName, TypeMod: edit.TypeMod}, &[]*sequenceDef{}, nil, snap == db.tempSnap(), isAttachmentScope(at.DB))
				if err != nil {
					return outcome{}, err
				}
				if oldColumn.PrimaryKey && !db.typeIsKeyable(target.Type) {
					return outcome{}, newError(FeatureNotSupported, "a "+target.Type.CanonicalName()+" primary key is not supported yet")
				}
				if table.Columns[ci].Identity != nil && (!target.Type.IsInteger() || target.Domain != nil) {
					return outcome{}, newError(InvalidParameterValue, "identity column type must be smallint, integer, or bigint")
				}
				// A virtual generated column keeps a NULL slot: its new type passes the virtual rule, its
				// expression coerces to it, and its reads see the new type (generated-columns.md §6.4).
				if isVirtual(&oldColumn) {
					if err := db.checkVirtualColumnType(oldColumn.Name, target.Type, target.Domain); err != nil {
						return outcome{}, err
					}
					target.Generated = oldColumn.Generated
					target.GeneratedVirtual = true
					target.NotNull = oldColumn.NotNull
					if err := db.checkGeneratedRetype(&table, ci, &target); err != nil {
						return outcome{}, err
					}
					table.Columns[ci] = target
					columnSources[ci].typeChanged = true
					virtualNNChecks = append(virtualNNChecks, ci)
					// The slot stays NULL, but the leaves re-encode under the new type.
					rowSteps = append(rowSteps, alterRowStep{kind: alterRowType, column: ci, value: &rExpr{kind: reConstNull}})
					for _, c := range table.Checks {
						constraintState.added[c.Name] = true
					}
					continue
				}
				erased, err := db.readSnap().eraseDecl(edit.TypeName, edit.TypeMod)
				if err != nil {
					return outcome{}, err
				}
				// Without USING, convert to the unbounded base first — a domain's erased one — then
				// check the length by assignment, then the domain (alter.md §3.3). A retained default is
				// converted the same way and checked at its store site, with USING too.
				hasLength := target.VarcharLen != nil
				assignLength := edit.Using == nil && hasLength
				castType, castMod := edit.TypeName, edit.TypeMod
				defaultType, defaultMod := edit.TypeName, edit.TypeMod
				if hasLength {
					if erased != nil {
						defaultType = erased.TypeName
					}
					defaultMod = nil
				}
				if assignLength {
					castType, castMod = defaultType, defaultMod
				}
				source := exprNode{Kind: exprColumn, Column: table.Columns[ci].Name}
				if edit.Using != nil {
					source = *edit.Using
				}
				cast := exprNode{Kind: exprCast, Cast: &castExpr{Inner: source, TypeName: castType, TypeMod: castMod}}
				params := &paramTypes{}
				value, rt, err := resolve(singleScope(db, &table), cast, nil, &aggCtx{collecting: false}, params)
				if err != nil {
					return outcome{}, err
				}
				if !resolvedTypeEqual(rt, resolvedTypeOfCol(target.Type, db.readSnap())) {
					return outcome{}, typeError("USING expression is not of type " + target.Type.CanonicalName())
				}
				if assignLength {
					ct := resolveColType(target.Type, snap.types, snap.enums)
					value = &rExpr{kind: reAssignCoerce, operand: value, assignTy: &ct, assignTm: columnTypmod(&target), assignCol: target.Name}
					if erased != nil {
						if value, err = domainCoerce(db, value, erased.Domain, params); err != nil {
							return outcome{}, err
						}
					}
				}
				// A stored generated column converts its stored values like any column and keeps its
				// expression, which must coerce to the new type (generated-columns.md §6.4).
				if oldColumn.Generated != nil {
					target.Generated = oldColumn.Generated
					if err := db.checkGeneratedRetype(&table, ci, &target); err != nil {
						return outcome{}, err
					}
				}
				target.PrimaryKey, target.NotNull, target.Identity = oldColumn.PrimaryKey, oldColumn.NotNull, oldColumn.Identity
				if oldColumn.Default != nil {
					defaultTable := catTable{Name: table.Name, Columns: []catColumn{oldColumn}}
					defaultSource := exprNode{Kind: exprColumn, Column: oldColumn.Name}
					// A domain target converts the constant to its erased base: the domain's constraints
					// apply when the default is applied, not now (domain.md §4).
					constType, constMod := defaultType, defaultMod
					if erased != nil && !hasLength {
						constType, constMod = erased.TypeName, erased.TypeMod
					}
					defaultCast := exprNode{Kind: exprCast, Cast: &castExpr{Inner: defaultSource, TypeName: constType, TypeMod: constMod}}
					node, _, err := resolve(singleScope(db, &defaultTable), defaultCast, nil, &aggCtx{collecting: false}, &paramTypes{})
					if err != nil {
						return outcome{}, err
					}
					m := db.session.newMeter()
					v, err := node.eval(storedRow{*oldColumn.Default}, &evalEnv{exec: db, rng: db.session.statementRng()}, m)
					if err != nil {
						return outcome{}, err
					}
					prepCost += m.Accrued
					if target.Type.IsEnum() || target.Type.IsComposite() || target.Type.IsArray() || target.Type.IsRange() || target.Domain != nil || hasLength {
						// Keep a literal expression when assignment must still check the length, as for
						// an enum, a container (whose default is always an expression, constraints.md §2)
						// or a domain (enum.md §4, domain.md §7).
						if v.kind != ValNull {
							exprText := v.sqlLiteral()
							expr, err := parseExpression(exprText)
							if err != nil {
								return outcome{}, err
							}
							target.DefaultExpr = &defaultExprDef{ExprText: exprText, Expr: expr}
						}
					} else {
						target.Default = &v
					}
				} else if oldColumn.DefaultExpr != nil {
					if oldColumn.DefaultExpr.Unparsed {
						return outcome{}, unparsableDefaultError(original.Name, oldColumn.Name)
					}
					kept := oldColumn.DefaultExpr
					// A string literal default of an array, range or composite column is read as the old
					// type before it converts to another one.
					oldType := oldColumn.Type
					if (oldType.IsArray() || oldType.IsRange() || oldType.IsComposite()) && kept.Expr.Kind == exprLiteral &&
						oldType.CanonicalName() != target.Type.CanonicalName() {
						if kept, err = castDefault(kept, oldType.CanonicalName(), nil); err != nil {
							return outcome{}, err
						}
					}
					if kept, err = castDefault(kept, defaultType, defaultMod); err != nil {
						return outcome{}, err
					}
					if _, _, err := resolve(emptyScope(db), kept.Expr, nil, &aggCtx{collecting: false}, &paramTypes{}); err != nil {
						return outcome{}, err
					}
					target.DefaultExpr = kept
				}
				if oldColumn.Identity != nil {
					if err := db.retypeAlterIdentitySequence(&table, original, ci, oldColumn.Type, target.Type, columnSources, pendingSerials, snap); err != nil {
						return outcome{}, err
					}
				}
				table.Columns[ci] = target
				columnSources[ci].typeChanged = true
				typeChanged = true
				rowSteps = append(rowSteps, alterRowStep{kind: alterRowType, column: ci, value: value})
				for _, c := range table.Checks {
					constraintState.added[c.Name] = true
				}
				for _, ix := range table.Indexes {
					constraintState.added[ix.Name] = true
				}
				for _, fk := range table.ForeignKeys {
					constraintState.added[fk.Name] = true
				}
				for _, ex := range table.Exclusions {
					constraintState.added[ex.Name] = true
				}
			}
		}
	}
	if viewPlan != nil {
		for _, old := range viewTypeChecks {
			if viewPlan.viewUsing(old) != "" {
				return outcome{}, newError(FeatureNotSupported, "cannot alter type of a column used by a view")
			}
		}
	}
	if typeChanged {
		// Every surviving index keying a retyped column re-applies its CREATE INDEX column gate under
		// the new type before anything is rebuilt (alter.md §3.3, gin.md §3).
		for _, ix := range table.Indexes {
			for _, k := range ix.Keys {
				if k.Expr != nil || k.Col < 0 || k.Col >= len(columnSources) || !columnSources[k.Col].typeChanged {
					continue
				}
				if err := db.indexColumnTypeGate(ix.Kind, table.Columns[k.Col].Type); err != nil {
					return outcome{}, err
				}
			}
		}
		// A GiST exclusion over a retyped column re-resolves its operators under the new type, as
		// PostgreSQL re-creates the constraint, and a GiST index re-records its host opclasses
		// (builtin-registration.md §7 steps 7c–7d).
		if err := db.retypeGistDefinitions(&table, original, columnSources); err != nil {
			return outcome{}, err
		}
		for _, fk := range table.ForeignKeys {
			parent := &table
			if fk.RefTable != table.Name {
				parent, _ = snap.table(fk.RefTable)
			}
			for i, local := range fk.Columns {
				ref := fk.RefColumns[i]
				if !fkTypesComparable(table.Columns[local].Type, parent.Columns[ref].Type) {
					return outcome{}, typeError(fmt.Sprintf("foreign key constraint %s cannot be implemented: key columns %s and %s are of incompatible types: %s and %s", fk.Name, table.Columns[local].Name, parent.Columns[ref].Name, table.Columns[local].Type.CanonicalName(), parent.Columns[ref].Type.CanonicalName()))
				}
			}
		}
		for key, child := range snap.tables {
			if key == oldKey {
				continue
			}
			if changed := constraintState.other[key]; changed != nil {
				child = changed
			}
			for _, fk := range child.ForeignKeys {
				if fk.RefTable != original.Name {
					continue
				}
				for i, local := range fk.Columns {
					oldRef := fk.RefColumns[i]
					newRef := -1
					for j, source := range columnSources {
						if source.original == oldRef {
							newRef = j
							break
						}
					}
					if newRef >= 0 && !fkTypesComparable(child.Columns[local].Type, table.Columns[newRef].Type) {
						return outcome{}, typeError(fmt.Sprintf("foreign key constraint %s cannot be implemented: key columns %s and %s are of incompatible types: %s and %s", fk.Name, child.Columns[local].Name, table.Columns[newRef].Name, child.Columns[local].Type.CanonicalName(), table.Columns[newRef].Type.CanonicalName()))
					}
				}
			}
		}
		// Re-admit expressions with new input types even in an empty table.
		// Rebuilding unrelated trees must preserve their original overloads.
		for i, ix := range table.Indexes {
			if ix.unparsed() || (ix.Predicate != nil && exprUsesRetypedColumn(ix.Predicate.Expr, table.Columns, columnSources)) ||
				slices.ContainsFunc(ix.Keys, func(k indexKey) bool {
					return k.Expr != nil && exprUsesRetypedColumn(k.Expr.Expr, table.Columns, columnSources)
				}) {
				def, err := db.readmitIndexDef(&table, &ix, false)
				if err != nil {
					return outcome{}, err
				}
				table.Indexes[i] = def
			}
		}
	}

	alterPageSize := db.pageSize
	if isAttachmentScope(at.DB) {
		alterPageSize = db.attachPageSize(*at.DB)
	}
	rewriteNeeded := len(columnSources) != len(original.Columns)
	if !rewriteNeeded {
		for i, source := range columnSources {
			if source.original != i {
				rewriteNeeded = true
				break
			}
		}
	}
	pkRekeyed := len(table.PK) != len(original.PK)
	clearStatistics := false
	for _, step := range rowSteps {
		if step.kind == alterRowDrop || step.kind == alterRowType || step.kind == alterRowRecompute {
			clearStatistics = true
			break
		}
	}
	if !pkRekeyed {
		for i, next := range table.PK {
			if next < 0 || next >= len(columnSources) || columnSources[next].original != original.PK[i] || columnSources[next].typeChanged {
				pkRekeyed = true
				break
			}
		}
	}
	tableRewriteNeeded := rewriteNeeded || len(rowSteps) > 0 || pkRekeyed
	var rewriteColTypes []colType
	if tableRewriteNeeded {
		rewriteColTypes = make([]colType, len(table.Columns))
		for i := range table.Columns {
			rewriteColTypes[i] = storeColType(&table.Columns[i], db.readSnap().types, db.readSnap().enums)
		}
	}
	meter := db.session.newMeter()
	meter.chargeNested(prepCost)
	if err := meter.Checkpoint(); err != nil {
		return outcome{}, err
	}
	var rewriteRows []entry
	rewriteNextRowid := int64(0)
	// Make owned sequences (ADD COLUMN serial/identity, ADD IDENTITY) visible to their synthesized
	// nextval defaults. Statement-level rollback restores the prior working root if any later
	// validation fails.
	for _, seq := range pendingSerials {
		{
			var sw *snapshot
			if at.DB == nil {
				if snap == db.tempSnap() {
					db.session.tx.tempDirty = true
					sw = db.session.tx.tempWorking
				} else {
					sw = db.working()
				}
			} else {
				switch *at.DB {
				case "temp":
					db.session.tx.tempDirty = true
					sw = db.session.tx.tempWorking
				case "main":
					sw = db.working()
				default:
					sw = db.attachWriteSnap(*at.DB)
				}
			}
			sw.putSequence(seq)
		}
	}
	if tableRewriteNeeded {
		store := db.lkpStoreScoped(at.DB, original.Name)
		oldMask := make([]bool, len(original.Columns))
		for i := range oldMask {
			oldMask[i] = true
		}
		rows, pages, slabs, err := store.ScanWithUnits(oldMask)
		if err != nil {
			return outcome{}, err
		}
		rewriteNextRowid = store.nextRowid
		rewriteCap := store.cap
		if pkRekeyed && len(table.PK) == 0 {
			rewriteNextRowid = 0
		}
		meter.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
		rng := db.session.statementRng()
		env := &evalEnv{exec: db, rng: rng}
		colls := db.columnCollations(table.Columns)
		var rewriteStoreTypes []colType
		seenKeys := map[string]bool{}
		compressUnits := int64(0)
		for i := range rows {
			if err := meter.Step(); err != nil {
				return outcome{}, err
			}
			meter.Charge(costs.StorageRowRead)
			// A large value stays deferred: a step's expression reads it through the evaluator's
			// demand fault, and one the rewrite copies unchanged keeps its stored form and chain
			// (large-values.md §15.2), settled below once the row's key is known.
			row, err := store.resolveInlineColumns(rows[i].Row)
			if err != nil {
				return outcome{}, err
			}
			row = append(storedRow(nil), row...)
			for _, step := range rowSteps {
				switch step.kind {
				case alterRowAdd:
					// A virtual generated column's slot is NULL (generated-columns.md §6.1); its NOT
					// NULL is verified after the rewrite.
					if isVirtual(&step.added) {
						row = append(row, NullValue())
						continue
					}
					// A generated column's default slot is its expression over the row as built so
					// far (generated-columns.md §6.1).
					var v Value
					var err error
					if step.added.Generated != nil && step.defaultExpr != nil {
						v, err = step.defaultExpr.eval(row, env, meter)
					} else {
						v, err = db.evalDefault(step.added, step.defaultExpr, rng, meter)
					}
					if err != nil {
						return outcome{}, err
					}
					v, err = coerceForStore(v, step.addedType, columnTypmod(&step.added), step.added.NotNull, step.added.Name, db.meteredInputZone(meter))
					if err != nil {
						return outcome{}, err
					}
					// Each existing row's new value is checked (domain.md §4).
					if err := db.enforceColumnDomain(&step.added, v, rng, meter); err != nil {
						return outcome{}, err
					}
					row = append(row, v)
				case alterRowDrop:
					row = slices.Delete(row, step.column, step.column+1)
				case alterRowType:
					v, err := step.value.eval(row, env, meter)
					if err != nil {
						return outcome{}, err
					}
					row[step.column] = v
				case alterRowRecompute:
					v, err := step.value.eval(row, env, meter)
					if err != nil {
						return outcome{}, err
					}
					if !v.IsNull() {
						v, err = coerceForStore(v, step.addedType, columnTypmod(&step.added), false, step.added.Name, db.meteredInputZone(meter))
						if err != nil {
							return outcome{}, assignmentHint(stampTable(err, table.Name))
						}
					}
					if err := db.enforceColumnDomain(&step.added, v, rng, meter); err != nil {
						return outcome{}, err
					}
					row[step.column] = v
				}
			}
			for ci, v := range row {
				if table.Columns[ci].NotNull && !isVirtual(&table.Columns[ci]) && v.IsNull() {
					return outcome{}, newNotNullViolation(table.Columns[ci].Name)
				}
			}
			// A key member is resolved before the key is encoded from it.
			for _, k := range table.PK {
				if k >= 0 && k < len(row) && row[k].kind == valUnfetched {
					if row[k], err = resolveUnfetchedSelf(row[k].unfetched()); err != nil {
						return outcome{}, err
					}
				}
			}
			rows[i].Row = row
			if pkRekeyed {
				var key []byte
				if len(table.PK) == 0 {
					key = encodeInt(scalarInt64, rewriteNextRowid)
					rewriteNextRowid++
				} else {
					key, err = encodePkKey(rewriteColTypes, table.PK, colls, row)
				}
				if err != nil {
					return outcome{}, err
				}
				if seenKeys[string(key)] {
					return outcome{}, newUniqueViolation(table.Name, pkeyName(table.Name)).
						withDetail(db.pkDetail(table.Name, table.Columns, table.PK, row, detailDuplicated))
				}
				seenKeys[string(key)] = true
				rows[i].Key = key
			}
			if rewriteStoreTypes == nil {
				// The stored shape: a key column the leaf does not store has no weight (format.md "Record").
				rewriteStoreTypes = markKeyColumns(rewriteColTypes, table.PK)
			}
			// A copied large value of a non-key column stays deferred where the new row's plan stores
			// it in its stored form; every other deferred value is resolved, unmetered.
			if row, err = settleRewritten(rewriteStoreTypes, table.PK, rows[i].Key, row, rewriteCap); err != nil {
				return outcome{}, err
			}
			rows[i].Row = row
			compressUnits += int64(recordCompressUnits(rewriteStoreTypes, rows[i].Key, row, rewriteCap, nil))
		}
		meter.Charge(costs.ValueCompress * compressUnits)
		if err := meter.Step(); err != nil {
			return outcome{}, err
		}
		rewriteRows = rows
	}
	mask := make([]bool, len(original.Columns))
	notNullNames := make([]string, len(original.Columns))
	for i, source := range columnSources {
		if source.original >= 0 && !original.Columns[source.original].NotNull && table.Columns[i].NotNull {
			// A virtual column's NOT NULL reads its expression (generated-columns.md §4.1).
			if isVirtual(&table.Columns[i]) {
				if !slices.Contains(virtualNNChecks, i) {
					virtualNNChecks = append(virtualNNChecks, i)
				}
				continue
			}
			mask[source.original] = true
			notNullNames[source.original] = table.Columns[i].Name
		}
	}
	if slices.Contains(mask, true) {
		store := db.lkpStoreScoped(at.DB, original.Name)
		entries, pages, slabs, err := store.ScanWithUnits(mask)
		if err != nil {
			return outcome{}, err
		}
		meter.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
		for _, e := range entries {
			if err := meter.Step(); err != nil {
				return outcome{}, err
			}
			meter.Charge(costs.StorageRowRead)
			row, err := store.resolveInlineColumns(e.Row)
			if err != nil {
				return outcome{}, err
			}
			for i, check := range mask {
				if check && row[i].IsNull() {
					return outcome{}, newNotNullViolation(notNullNames[i])
				}
			}
		}
	}
	// Virtual generated columns' NOT NULL (generated-columns.md §4.1): evaluated over every row for a
	// column this statement added, re-expressed, retyped or made NOT NULL, and for every virtual NOT
	// NULL column when the table is rewritten (PostgreSQL's phase-3 scan).
	if tableRewriteNeeded {
		for i := range table.Columns {
			if isVirtual(&table.Columns[i]) && table.Columns[i].NotNull && !slices.Contains(virtualNNChecks, i) {
				virtualNNChecks = append(virtualNNChecks, i)
			}
		}
	}
	virtualNNChecks = slices.DeleteFunc(virtualNNChecks, func(i int) bool {
		return !table.Columns[i].NotNull || !isVirtual(&table.Columns[i])
	})
	slices.Sort(virtualNNChecks)
	if len(virtualNNChecks) > 0 {
		if err := db.checkVirtualNotNull(&table, virtualNNChecks, at.DB, original.Name, rewriteRows, meter); err != nil {
			return outcome{}, err
		}
	}
	constraintEntries, err := db.validateAlterConstraints(original, &table, at.DB, snap, constraintState, columnSources, meter, rewriteRows)
	if err != nil {
		return outcome{}, err
	}
	rekeyed := rewriteRows != nil && pkRekeyed
	if rekeyed {
		constraintEntries = map[string][]indexEntry{}
		colls := db.columnCollations(table.Columns)
		for _, ix := range table.Indexes {
			ri, err := db.resolveIndex(&table, ix)
			if err != nil {
				return outcome{}, err
			}
			key := ix.Name
			for _, entry := range rewriteRows {
				es, err := db.indexEntries(table.Columns, rewriteColTypes, colls, &ri, entry.Key, entry.Row)
				if err != nil {
					return outcome{}, err
				}
				for _, ek := range es {
					constraintEntries[key] = append(constraintEntries[key], indexEntry{ek, len(entry.Key)})
				}
			}
			sortIndexEntries(constraintEntries[key])
		}
	}
	var ws *snapshot
	if at.DB == nil {
		if db.isTempTable(original.Name) {
			db.session.tx.tempDirty = true
			ws = db.session.tx.tempWorking
		} else {
			ws = db.working()
		}
	} else {
		switch *at.DB {
		case "temp":
			db.session.tx.tempDirty = true
			ws = db.session.tx.tempWorking
		case "main":
			ws = db.working()
		default:
			ws = db.attachWriteSnap(*at.DB)
		}
	}
	if rewriteRows != nil {
		if err := ws.alterTableRewrite(&table, rewriteColTypes, rewriteRows, rewriteNextRowid, alterPageSize); err != nil {
			return outcome{}, err
		}
	} else {
		ws.alterTableCatalog(oldKey, &table, renameTable, indexOld, indexNew)
	}
	if clearStatistics {
		ws.clearStatistics(table.Name)
	}
	if rekeyed {
		err = ws.rebuildAlterIndexes(original, &table, constraintEntries, alterPageSize)
	} else {
		err = ws.syncAlterConstraintIndexes(original, &table, constraintEntries, alterPageSize, indexOld, indexNew)
	}
	if err != nil {
		return outcome{}, err
	}
	if len(constraintState.other) > 0 {
		ws.bumpCatGen() // direct catalog writes must still mark main changed (snapshot.changedSince)
	}
	for key, changed := range constraintState.other {
		ws.tables[key] = changed
	}
	if rewriteNeeded {
		originalToNew := make([]int, len(original.Columns))
		for i := range originalToNew {
			originalToNew[i] = -1
		}
		for next, source := range columnSources {
			if source.original >= 0 {
				originalToNew[source.original] = next
			}
		}
		pending := map[string]bool{}
		for _, seq := range pendingSerials {
			pending[seq.Name] = true
		}
		ws.remapAlterColumnDependents(table.Name, originalToNew, pending)
	}
	// Drop the views a DROP COLUMN … CASCADE took (views.md §6), then rewrite and re-validate the
	// surviving dependent views against the post-statement catalog (§7/§8); a failure is 0A000 and
	// discards the whole statement.
	for _, name := range cascadeDroppedViews {
		db.removeViewScoped(name)
	}
	if viewPlan != nil {
		if viewChange.kind == viewAlterOther {
			for old := range original.Columns {
				kept := false
				for _, source := range columnSources {
					if source.original == old {
						kept = true
						break
					}
				}
				if !kept {
					viewChange.dropped = append(viewChange.dropped, old)
				}
			}
		}
		if err := db.finishViewAlter(viewPlan, viewChange); err != nil {
			return outcome{}, err
		}
	}
	return outcome{Kind: outcomeStatement, Cost: meter.Accrued}, nil
}

// retypeAlterIdentitySequence keeps an IDENTITY column's owned sequence on the column's integer
// type. PostgreSQL preserves explicit bounds while replacing bounds that equal the old type's
// defaults, then validates the preserved START/current value against the new type and bounds.
// Existing sequences are staged immediately so a USING/default expression that calls nextval sees
// the final bounds; statement rollback restores the prior catalog root on any later failure.
func (db *engine) retypeAlterIdentitySequence(table, original *catTable, ci int, oldType, newType dataType, sources []alterColumnSource, pending []*sequenceDef, snap *snapshot) error {
	oldDtype, oldOK := seqDataTypeForScalar(oldType.ScalarTy())
	newDtype, newOK := seqDataTypeForScalar(newType.ScalarTy())
	if !oldOK || !newOK {
		panic("identity column is integer")
	}
	pi, key := identitySequenceSlot(snap, original.Name, table, ci, sources[ci].original, pending)
	if pi >= 0 {
		next, err := retypeIdentitySequence(pending[pi], oldDtype, newDtype)
		if err != nil {
			return err
		}
		*pending[pi] = *next
		return nil
	}
	next, err := retypeIdentitySequence(snap.sequence(key), oldDtype, newDtype)
	if err != nil {
		return err
	}
	db.putSequenceRouted(next)
	return nil
}

// identitySequenceSlot locates identity column ci's owned sequence during an ALTER TABLE action list
// (alter.md §2.8): a pending index (created by an earlier ADD COLUMN / ADD IDENTITY action of the
// same statement, key "") or, with index -1, the catalog key of an existing one. The column's
// synthesized nextval('<seq>') default names it — possibly wrapped in the CAST an earlier ALTER
// COLUMN … TYPE added — which tells the identity sequence apart from a leftover serial sequence the
// same column may still own after DROP DEFAULT. oldCi is the column's pre-statement ordinal (-1 for
// a column added by this statement). A sequence an earlier action dropped is already gone from snap.
func identitySequenceSlot(snap *snapshot, originalName string, table *catTable, ci, oldCi int, pending []*sequenceDef) (int, string) {
	defaultText := ""
	if de := table.Columns[ci].DefaultExpr; de != nil {
		defaultText = de.ExprText
	}
	namesIt := func(name string) bool { return strings.Contains(defaultText, nextvalDefaultText(name)) }
	pendingOwned := func(seq *sequenceDef) bool {
		return seq.OwnedBy != nil && seq.OwnedBy.Table == table.Name && int(seq.OwnedBy.Column) == ci
	}
	for i, seq := range pending {
		if pendingOwned(seq) && namesIt(seq.Name) {
			return i, ""
		}
	}
	for i, seq := range pending {
		if pendingOwned(seq) {
			return i, ""
		}
	}
	if oldCi < 0 {
		panic("an added identity column has a pending sequence")
	}
	var owned []string
	for _, key := range snap.sequencesOwnedBy(originalName) {
		seq := snap.sequence(key)
		if seq != nil && seq.OwnedBy != nil && int(seq.OwnedBy.Column) == oldCi {
			owned = append(owned, key)
		}
	}
	for _, key := range owned {
		if namesIt(key) {
			return -1, key
		}
	}
	if len(owned) == 0 {
		panic("identity column has an owned sequence")
	}
	return -1, owned[0]
}

// notIdentityColumn is the 55000 for an identity alteration of a column that is not an identity
// column (PostgreSQL's ATExecSetIdentity / ATExecDropIdentity).
func notIdentityColumn(table *catTable, ci int) error {
	return newError(ObjectNotInPrerequisiteState, fmt.Sprintf(
		"column \"%s\" of relation \"%s\" is not an identity column", table.Columns[ci].Name, table.Name))
}

func retypeIdentitySequence(existing *sequenceDef, oldType, newType seqDataType) (*sequenceDef, error) {
	def := *existing
	oldMin, oldMax := oldType.DefaultBounds(def.Increment)
	newMin, newMax := newType.DefaultBounds(def.Increment)
	if def.MinValue == oldMin {
		def.MinValue = newMin
	}
	if def.MaxValue == oldMax {
		def.MaxValue = newMax
	}
	typeMin, typeMax := newType.Range()
	if def.MaxValue > typeMax {
		return nil, newError(InvalidParameterValue, fmt.Sprintf("MAXVALUE (%d) is out of range for sequence data type %s", def.MaxValue, newType.PgName()))
	}
	if def.MinValue < typeMin {
		return nil, newError(InvalidParameterValue, fmt.Sprintf("MINVALUE (%d) is out of range for sequence data type %s", def.MinValue, newType.PgName()))
	}
	if def.MinValue >= def.MaxValue {
		return nil, newError(InvalidParameterValue, fmt.Sprintf("MINVALUE (%d) must be less than MAXVALUE (%d)", def.MinValue, def.MaxValue))
	}
	if err := seqBoundCheckStart(def.Start, def.MinValue, def.MaxValue); err != nil {
		return nil, err
	}
	if err := seqBoundCheckLast(def.LastValue, def.MinValue, def.MaxValue); err != nil {
		return nil, err
	}
	return &def, nil
}

// buildDomainDefault is the DEFAULT of a domain-typed column, or of a domain itself (domain.md §1):
// always an expression default over the erased base ty, validated as a column expression default
// and applied (then checked) per row. A bare DEFAULT NULL is no default.
func (db *engine) buildDomainDefault(ty dataType, name string, def *defaultDef) (*defaultExprDef, error) {
	if isBareNullDefault(def) {
		return nil, nil
	}
	if !ty.isScalar() {
		// A bare literal over a built-in's entry converts now, as a constant default does (the
		// scalar arm below): its conversion error is the DDL's; the text is still what persists.
		// A literal naming the transaction clock (date's 'today') stays an expression (date.md §6).
		if e := ty.hostEntry(); e != nil && e.preloaded() && e.inline && def.Expr.Kind == exprLiteral &&
			!(def.Expr.Literal.Kind == literalText && e.clockSpecial(def.Expr.Literal.Str)) {
			if _, err := coerceForStore(literalToValue(*def.Expr.Literal), hostColType(e), typmod{}, false, name, db.inputZone()); err != nil {
				return nil, assignmentHint(err)
			}
		}
		return db.buildContainerDefault(ty, name, def)
	}
	sty := ty.Scalar
	// A bare literal converts now, as a constant default does — its conversion error is the DDL's; the
	// text is still what persists.
	if def.Expr.Kind == exprLiteral {
		if _, err := storeValue(literalToValue(*def.Expr.Literal), sty, typmod{}, false, name, db.inputZone()); err != nil {
			return nil, assignmentHint(err)
		}
	}
	if err := rejectDefaultStructure(def.Expr, db.hostRegistry()); err != nil {
		return nil, err
	}
	ds := emptyScope(db)
	dn, rt, err := resolve(ds, def.Expr, &sty, &aggCtx{collecting: false}, &paramTypes{})
	if err != nil {
		return nil, err
	}
	// A host value stores through a registered assignment or implicit cast (host-types.md §5.2).
	_, rt, _ = hostAssignToScalar(ds, dn, rt, sty, nil)
	if !assignableTo(rt, sty) {
		return nil, assignmentError(fmt.Sprintf(
			"column %s is of type %s but default expression is of type %s", name, sty.CanonicalName(), rtName(rt)))
	}
	return &defaultExprDef{ExprText: def.Text, Expr: def.Expr}, nil
}

// hostConstDefault is a host column's constant default (layout-classes.md §13.1, host-types.md
// §8): a bare literal DEFAULT (NULL included) converts now by the column's store rule and persists
// as a value, as a built-in scalar column's does. ok=false (no error) leaves any other default, and
// any other column, to its own path.
func (db *engine) hostConstDefault(ty dataType, tm typmod, name string, def *defaultDef) (*Value, bool, error) {
	if !ty.hostPath() || def == nil || def.Expr.Kind != exprLiteral {
		return nil, false, nil
	}
	if def.Expr.Literal.Kind == literalText && ty.Host.entry.clockRelative(def.Expr.Literal.Str) {
		// A literal naming the transaction clock (date's 'today'/'now'/…) must NOT fold at CREATE
		// TABLE: it is an EXPRESSION default, re-resolved to the STABLE clock node and evaluated per
		// INSERT — where PostgreSQL folds the literal to the table-creation day, the documented
		// fold-footgun divergence (date.md §6). 'epoch' and every ordinary string stay constants.
		return nil, false, nil
	}
	// A built-in's own typmod (time(p)) applies as its scalar's did; a host use's is its reference's,
	// but a type with a typmod input reads the literal under it (host-types.md §2.5).
	ctm := typmod{Temporal: tm.Temporal}
	if ty.Host.entry.hasTypmodInput() {
		ctm.Host = ty.Host.Typmod
	}
	v, err := coerceForStore(literalToValue(*def.Expr.Literal), hostColType(ty.Host.entry), ctm, false, name, db.inputZone())
	if err != nil {
		return nil, true, assignmentHint(err)
	}
	if v.kind != ValNull && ty.Host.Typmod != nil && ty.Host.entry.classRule != nil {
		// A use whose class follows its typmod (layout-classes.md §13.7 7i) need not hold the
		// unapplied value its default converts to, so the default persists as expression text: it is
		// still converted now, and applied, checked and stored per row.
		return nil, false, nil
	}
	return &v, true, nil
}

// buildContainerDefault validates a composite, array or range column's DEFAULT (composite.md §12,
// constraints.md §2) and keeps it as an EXPRESSION default: the structural pre-walk (no column
// reference, subquery, …), then resolution against an empty scope by the column assignment rule — a
// ROW(…) coerces field-by-field, a string literal parses through record_in / array_in / range_in now
// (22P02 at CREATE, as in PostgreSQL), a bare NULL field adapts — so a bad default fails at DDL time.
// Every application re-evaluates it per row, an element's typmod included.
func (db *engine) buildContainerDefault(ty dataType, colName string, def *defaultDef) (*defaultExprDef, error) {
	if err := rejectDefaultStructure(def.Expr, db.hostRegistry()); err != nil {
		return nil, err
	}
	if _, err := resolveContainerDefault(emptyScope(db), ty, colName, def.Expr, &aggCtx{collecting: false}, &paramTypes{}); err != nil {
		return nil, err
	}
	return &defaultExprDef{ExprText: def.Text, Expr: def.Expr}, nil
}

func (db *engine) buildAlterDefault(col catColumn, def *defaultDef) (*Value, *defaultExprDef, error) {
	if col.Domain != nil {
		de, err := db.buildDomainDefault(col.Type, col.Name, def)
		return nil, de, err
	}
	if !col.Type.isScalar() {
		// A bare DEFAULT NULL on a container column is the same as no default (PostgreSQL stores
		// none for it); any other is an expression default (composite.md §12, constraints.md §2).
		if dv, ok, err := db.hostConstDefault(col.Type, columnTypmod(&col), col.Name, def); ok || err != nil {
			return dv, nil, err
		}
		if isBareNullDefault(def) {
			return nil, nil, nil
		}
		de, err := db.buildContainerDefault(col.Type, col.Name, def)
		return nil, de, err
	}
	ty := col.Type.Scalar
	if def.Expr.Kind == exprLiteral {
		v, err := storeValue(literalToValue(*def.Expr.Literal), ty, columnTypmod(&col), false, col.Name, db.inputZone())
		if err != nil {
			return nil, nil, assignmentHint(err)
		}
		return &v, nil, nil
	}
	if err := rejectDefaultStructure(def.Expr, db.hostRegistry()); err != nil {
		return nil, nil, err
	}
	ds := emptyScope(db)
	dn, rt, err := resolve(ds, def.Expr, &ty, &aggCtx{collecting: false}, &paramTypes{})
	if err != nil {
		return nil, nil, err
	}
	// A host value stores through a registered assignment or implicit cast (host-types.md §5.2).
	_, rt, _ = hostAssignToScalar(ds, dn, rt, ty, nil)
	if !assignableTo(rt, ty) {
		return nil, nil, assignmentError(fmt.Sprintf("column %s is of type %s but default expression is of type %s", col.Name, ty.CanonicalName(), rtName(rt)))
	}
	return nil, &defaultExprDef{ExprText: def.Text, Expr: def.Expr}, nil
}

func (db *engine) buildAlterAddedColumn(table *catTable, def *columnDef, pending *[]*sequenceDef, reservedRelationNames []string, tempScope, attachmentScope bool) (catColumn, error) {
	// A domain-typed column is its erased base plus the domain use (domain.md §2).
	erased, err := db.readSnap().eraseDecl(def.TypeName, def.TypeMod)
	if err != nil {
		return catColumn{}, err
	}
	if erased != nil {
		dcopy := *def
		dcopy.TypeName, dcopy.TypeMod = erased.TypeName, erased.TypeMod
		def = &dcopy
	}
	serialKind, isSerial := serialPseudoType(def.TypeName)
	var ty dataType
	var decimal *decimalTypmod
	var varcharLen *uint32
	var temporal *temporalTypmod
	if isSerial {
		if def.TypeMod != nil {
			return catColumn{}, newError(SyntaxError, "type modifier is not allowed for type "+def.TypeName)
		}
		ty = scalarT(serialKind)
	} else if base, ok := strings.CutSuffix(def.TypeName, "[]"); ok {
		var elem dataType
		if bt, ok := builtinTypeNamed(base); ok {
			elem = bt
		} else if ut, ok := db.readSnap().userType(base); ok {
			elem = ut
		} else {
			return catColumn{}, newError(UndefinedObject, "type does not exist: "+base).withPosition(int32(def.TypePos))
		}
		// The declaration's typmod is the element's (array.md §13).
		elem, tm, err := declArrayElem(elem, def.TypeMod)
		if err != nil {
			return catColumn{}, err
		}
		ty, decimal, varcharLen, temporal = arrayT(elem), tm.Decimal, tm.VarcharLen, tm.Temporal
	} else if r, ok := rangeByName(def.TypeName); ok {
		if def.TypeMod != nil {
			return catColumn{}, newError(FeatureNotSupported, "a type modifier on a range type is not supported")
		}
		ty = rangeT(rangeElemOf(r).dataType())
	} else if _, ok := builtinTypeNamed(def.TypeName); ok {
		bt, tm, err := resolveBuiltinDecl(def.TypeName, def.TypeMod)
		if err != nil {
			return catColumn{}, err
		}
		ty, decimal, varcharLen, temporal = bt, tm.Decimal, tm.VarcharLen, tm.Temporal
	} else if ut, ok := db.readSnap().userType(def.TypeName); ok {
		if ht, ok, err := hostDeclType(ut, def.TypeMod); ok {
			if err != nil {
				return catColumn{}, err
			}
			ut = ht
		} else if def.TypeMod != nil {
			return catColumn{}, userTypeTypmodErr(ut, def.TypeName)
		}
		ty = ut
	} else {
		return catColumn{}, newError(UndefinedObject, "type does not exist: "+def.TypeName).withPosition(int32(def.TypePos))
	}

	collation := ""
	if def.Collation != "" {
		if !ty.IsCollatable() {
			return catColumn{}, typeError("collations are not supported by type " + ty.CanonicalName())
		}
		if _, err := resolveCollationName(db, def.Collation); err != nil {
			return catColumn{}, err
		}
		if def.Collation != "C" {
			collation = def.Collation
		}
	} else if erased != nil && erased.HasColl {
		if erased.Collation != "C" {
			collation = erased.Collation
		}
	} else if ty.IsCollatable() {
		collation = db.readSnap().defaultCollation
	}
	if tempScope && collation != "" {
		return catColumn{}, newError(FeatureNotSupported, "COLLATE on a temporary-table column is not yet supported")
	}
	if attachmentScope && (ty.IsComposite() || ty.EnumRefOf() != nil || erased != nil || collation != "") {
		return catColumn{}, newError(FeatureNotSupported, "this column type or collation is not supported on an attached-database table")
	}

	col := catColumn{Name: def.Name, Type: ty, Decimal: decimal, VarcharLen: varcharLen, Temporal: temporal, PrimaryKey: def.PrimaryKey, NotNull: def.PrimaryKey || def.NotNull || isSerial || def.Identity != nil, Collation: collation, Generated: generatedExprOf(def.Generated)}
	if erased != nil {
		du := erased.Domain
		col.Domain = &du
	}
	if def.Generated != nil {
		if isSerial {
			return catColumn{}, newError(SyntaxError, fmt.Sprintf("both default and generation expression specified for column %s of table %s", def.Name, table.Name))
		}
		if def.Generated.Kind == generatedVirtual {
			col.GeneratedVirtual = true
			if err := db.checkVirtualColumnType(col.Name, col.Type, col.Domain); err != nil {
				return catColumn{}, err
			}
		}
	}
	if def.PrimaryKey {
		if len(table.PK) > 0 {
			return catColumn{}, newError(InvalidTableDefinition, "multiple primary keys for table "+table.Name+" are not allowed")
		}
		if !db.typeIsKeyable(ty) {
			return catColumn{}, newError(FeatureNotSupported, "a "+ty.CanonicalName()+" primary key is not supported yet")
		}
	}
	if isSerial || def.Identity != nil {
		if attachmentScope {
			return catColumn{}, newError(FeatureNotSupported, "a serial / IDENTITY column on an attached-database table is not supported yet")
		}
		if def.Identity != nil && (!ty.IsInteger() || erased != nil) {
			return catColumn{}, newError(InvalidParameterValue, "identity column type must be smallint, integer, or bigint")
		}
		if def.Identity != nil && (def.Default != nil || isSerial) {
			return catColumn{}, newError(SyntaxError, fmt.Sprintf("both default and identity specified for column %s of table %s", def.Name, table.Name))
		}
		if isSerial && def.Default != nil {
			return catColumn{}, newError(SyntaxError, fmt.Sprintf("multiple default values specified for column %s of table %s", def.Name, table.Name))
		}
		var opts seqOptions
		if def.Identity != nil {
			opts = def.Identity.Options
		}
		seqName := opts.SequenceName
		if seqName != "" {
			if err := db.checkIdentitySequenceName(table.Name, seqName, *pending, reservedRelationNames); err != nil {
				return catColumn{}, err
			}
		} else {
			seqName = db.chooseSerialSeqName(table.Name, def.Name, *pending, reservedRelationNames)
		}
		opts.SequenceName = ""
		if opts.DataType != "" {
			return catColumn{}, newError(SyntaxError, "conflicting or redundant options")
		}
		seqScalar := serialKind
		if !isSerial {
			seqScalar = ty.ScalarTy()
		}
		dtype, ok := seqDataTypeForScalar(seqScalar)
		if !ok {
			panic("serial/identity integer")
		}
		opts.DataType = dtype.PgName()
		seq, err := buildSequenceDef(seqName, opts, &seqOwner{Table: table.Name, Column: uint16(len(table.Columns))})
		if err != nil {
			return catColumn{}, err
		}
		*pending = append(*pending, seq)
		exprText := nextvalDefaultText(seqName)
		expr, err := parseExpression(exprText)
		if err != nil {
			return catColumn{}, err
		}
		col.DefaultExpr = &defaultExprDef{ExprText: exprText, Expr: expr}
		if def.Identity != nil {
			k := identityByDefault
			if def.Identity.Always {
				k = identityAlways
			}
			col.Identity = &k
		}
	} else if col.Domain != nil {
		if def.Default != nil {
			de, err := db.buildDomainDefault(col.Type, col.Name, def.Default)
			if err != nil {
				return catColumn{}, err
			}
			col.DefaultExpr = de
		}
	} else if def.Default != nil {
		dv, de, err := db.buildAlterDefault(col, def.Default)
		if err != nil {
			return catColumn{}, err
		}
		col.Default, col.DefaultExpr = dv, de
	}
	return col, nil
}

func rewriteAlterTableExpressions(table *catTable, old, next string, tableRename bool) error {
	return rewriteStoredExpressions(table, func(text string) (string, exprNode, error) {
		if tableRename {
			return rewriteTableQualifier(text, old, next, table.Columns)
		}
		return rewriteColumnIdentifier(text, table.Name, old, next, table.Columns)
	})
}

// unwrapRowFields writes each `(t).c` of table t's stored expressions as `t.c`, for an ADD COLUMN of a
// column named t, which `(t)` would read (grammar.md §15).
func unwrapRowFields(table *catTable) error {
	return rewriteStoredExpressions(table, func(text string) (string, exprNode, error) {
		w, err := lexStored(text, table.Name, table.Columns)
		if err != nil {
			return "", exprNode{}, err
		}
		return w.render(true)
	})
}

// rewriteStoredExpressions applies rewrite to the text of every stored expression of table.
func rewriteStoredExpressions(table *catTable, rewrite func(text string) (string, exprNode, error)) error {
	// The rewrite needs each expression's tokens to parse (spec/design/unparsable-definitions.md
	// §3.2–§3.4).
	if err := tableUnparsedError(table, true); err != nil {
		return err
	}
	for i := range table.Checks {
		text, expr, err := rewrite(table.Checks[i].ExprText)
		if err != nil {
			return err
		}
		table.Checks[i].ExprText, table.Checks[i].Expr = text, expr
	}
	for i := range table.Columns {
		if g := table.Columns[i].Generated; g != nil {
			ge := *g
			text, expr, err := rewrite(ge.ExprText)
			if err != nil {
				return err
			}
			ge.ExprText, ge.Expr = text, expr
			table.Columns[i].Generated = &ge
		}
		if table.Columns[i].DefaultExpr == nil {
			continue
		}
		de := *table.Columns[i].DefaultExpr
		text, expr, err := rewrite(de.ExprText)
		if err != nil {
			return err
		}
		de.ExprText, de.Expr = text, expr
		table.Columns[i].DefaultExpr = &de
	}
	for i := range table.Indexes {
		table.Indexes[i].Keys = append([]indexKey(nil), table.Indexes[i].Keys...)
		for j := range table.Indexes[i].Keys {
			if table.Indexes[i].Keys[j].Expr == nil {
				continue
			}
			e := *table.Indexes[i].Keys[j].Expr
			text, expr, err := rewrite(e.ExprText)
			if err != nil {
				return err
			}
			e.ExprText, e.Expr = text, expr
			table.Indexes[i].Keys[j].Expr = &e
		}
		if table.Indexes[i].Predicate != nil {
			e := *table.Indexes[i].Predicate
			text, expr, err := rewrite(e.ExprText)
			if err != nil {
				return err
			}
			e.ExprText, e.Expr = text, expr
			table.Indexes[i].Predicate = &e
		}
	}
	return nil
}

// checkIdentitySequenceName validates an explicit identity `SEQUENCE NAME` (sequences.md §13.1): the
// `jed_` reservation (42939), then the relation namespace as chooseSerialSeqName sees it — an
// existing relation, the owning table, a pending owned sequence, or a caller-reserved name is 42P07.
func (db *engine) checkIdentitySequenceName(table, name string, pending []*sequenceDef, reserved []string) error {
	if err := checkReservedName("sequence", name); err != nil {
		return err
	}
	taken := db.relationExists(name) || name == table || slices.Contains(reserved, name)
	for _, s := range pending {
		taken = taken || s.Name == name
	}
	if taken {
		return newError(DuplicateTable, "relation already exists: "+name)
	}
	return nil
}

// chooseSerialSeqName chooses the auto-generated name for a serial column's OWNED sequence
// (spec/design/sequences.md §12), matching PostgreSQL's ChooseRelationName(table, column, "seq"):
// <table>_<column>_seq, truncated to fit 63 bytes (grammar.md §3.1), with the smallest integer
// suffix seq1, seq2, … until the name is free in the relation namespace — not taken by an existing
// relation, not equal to the table being created, not already chosen by an earlier serial column of
// the same statement (pending), and not held by a caller-known pending relation.
func (db *engine) chooseSerialSeqName(table, column string, pending []*sequenceDef, reserved []string) string {
	return chooseObjectName(table, column, true, "seq", func(c string) bool {
		if db.relationExists(c) || c == table {
			return true
		}
		for _, s := range pending {
			if s.Name == c {
				return true
			}
		}
		return slices.Contains(reserved, c)
	})
}

// buildSequenceDef resolves a parsed SeqOptions set into a validated SequenceDef
// (spec/design/sequences.md §1/§14), shared by CREATE SEQUENCE and an IDENTITY column's
// `( seq_options )` (§13). The AS type (or the serial/identity-supplied default) sets the default +
// validated bounds; then validates INCREMENT (≠ 0), CACHE (≥ 1), explicit MIN/MAX within the type
// range, MINVALUE ≤ MAXVALUE, and START in [min, max] (each 22023); a fresh sequence starts with
// LastValue = Start, IsCalled = false. ownedBy carries the IDENTITY / serial owner link (nil for a
// plain CREATE SEQUENCE).
func buildSequenceDef(name string, options seqOptions, ownedBy *seqOwner) (*sequenceDef, error) {
	// The value type (§14): `AS <type>` → the named type (22023 if not an integer type), else bigint.
	dtype := seqBigInt
	if options.DataType != "" {
		dt, ok := seqDataTypeFromName(options.DataType)
		if !ok {
			return nil, newError(InvalidParameterValue,
				"sequence type must be smallint, integer, or bigint")
		}
		dtype = dt
	}
	typeMin, typeMax := dtype.Range()
	increment := int64(1)
	if options.Increment != nil {
		increment = *options.Increment
	}
	if increment == 0 {
		return nil, newError(InvalidParameterValue, "INCREMENT must not be zero")
	}
	cache := int64(1)
	if options.Cache != nil {
		cache = *options.Cache
	}
	if cache < 1 {
		return nil, newError(InvalidParameterValue,
			fmt.Sprintf("CACHE (%d) must be greater than zero", cache))
	}
	defMin, defMax := dtype.DefaultBounds(increment)
	// An explicit MAXVALUE/MINVALUE outside the type range is 22023 — checked (MAX first, PG order)
	// BEFORE the MIN > MAX consistency check (§14.2).
	if options.MaxValue != nil && !options.MaxValue.NoValue && options.MaxValue.Value > typeMax {
		return nil, newError(InvalidParameterValue, fmt.Sprintf(
			"MAXVALUE (%d) is out of range for sequence data type %s", options.MaxValue.Value, dtype.PgName(),
		))
	}
	if options.MinValue != nil && !options.MinValue.NoValue && options.MinValue.Value < typeMin {
		return nil, newError(InvalidParameterValue, fmt.Sprintf(
			"MINVALUE (%d) is out of range for sequence data type %s", options.MinValue.Value, dtype.PgName(),
		))
	}
	// A non-nil SeqBound with NoValue selects the default; with a value sets the explicit bound; a
	// nil SeqBound means the option was unset → the default (the Rust Some(Some)/Some(None)/None).
	minValue := defMin
	if options.MinValue != nil && !options.MinValue.NoValue {
		minValue = options.MinValue.Value
	}
	maxValue := defMax
	if options.MaxValue != nil && !options.MaxValue.NoValue {
		maxValue = options.MaxValue.Value
	}
	// PG requires MINVALUE strictly less than MAXVALUE (a one-value sequence is rejected); jed
	// previously allowed `==` — corrected here so CREATE and ALTER (sequences.md §15.2) agree with PG.
	if minValue >= maxValue {
		return nil, newError(InvalidParameterValue,
			fmt.Sprintf("MINVALUE (%d) must be less than MAXVALUE (%d)", minValue, maxValue))
	}
	// START defaults to MINVALUE (ascending) / MAXVALUE (descending) and must lie in [min, max].
	start := minValue
	if increment < 0 {
		start = maxValue
	}
	if options.Start != nil {
		start = *options.Start
	}
	if err := seqBoundCheckStart(start, minValue, maxValue); err != nil {
		return nil, err
	}
	cycle := false
	if options.Cycle != nil {
		cycle = *options.Cycle
	}
	return &sequenceDef{
		Name:      name,
		Increment: increment,
		MinValue:  minValue,
		MaxValue:  maxValue,
		Start:     start,
		Cache:     cache,
		Cycle:     cycle,
		LastValue: start,
		IsCalled:  false,
		OwnedBy:   ownedBy,
	}, nil
}

// seqBoundCheckStart is PG's START-in-bounds cross-check (init_params): start ∈ [min, max], else
// 22023 with PG's wording. Shared by CREATE (buildSequenceDef) and ALTER (applySeqAlter).
func seqBoundCheckStart(start, minValue, maxValue int64) error {
	if start < minValue {
		return newError(InvalidParameterValue,
			fmt.Sprintf("START value (%d) cannot be less than MINVALUE (%d)", start, minValue))
	}
	if start > maxValue {
		return newError(InvalidParameterValue,
			fmt.Sprintf("START value (%d) cannot be greater than MAXVALUE (%d)", start, maxValue))
	}
	return nil
}

// seqBoundCheckLast is PG's last_value (RESTART) cross-check (init_params): the post-edit last_value ∈
// [min, max], else 22023. PG uses the "RESTART value …" wording even with no RESTART written (§15.2).
func seqBoundCheckLast(lastValue, minValue, maxValue int64) error {
	if lastValue < minValue {
		return newError(InvalidParameterValue,
			fmt.Sprintf("RESTART value (%d) cannot be less than MINVALUE (%d)", lastValue, minValue))
	}
	if lastValue > maxValue {
		return newError(InvalidParameterValue,
			fmt.Sprintf("RESTART value (%d) cannot be greater than MAXVALUE (%d)", lastValue, maxValue))
	}
	return nil
}

// applySeqAlter re-edits an existing SequenceDef per ALTER SEQUENCE s <options>
// (spec/design/sequences.md §15.2) — PG init_params with isInit=false. Only the WRITTEN options
// change; LastValue/IsCalled are preserved unless restart is given. The value type is not persisted
// (§14.4), so for ALTER SEQUENCE dtype is bigint: NO MINVALUE/NO MAXVALUE reset the open direction
// to the bigint bound and an explicit bound is i64-checked only. An identity column's
// `ALTER TABLE … ALTER COLUMN … SET` passes the column type instead (alter.md §2.8). options.DataType
// must be "" (the caller rejects AS first).
func applySeqAlter(existing *sequenceDef, options seqOptions, restart *seqRestart, dtype seqDataType) (*sequenceDef, error) {
	def := *existing
	if options.Increment != nil {
		if *options.Increment == 0 {
			return nil, newError(InvalidParameterValue, "INCREMENT must not be zero")
		}
		def.Increment = *options.Increment
	}
	if options.Cache != nil {
		if *options.Cache < 1 {
			return nil, newError(InvalidParameterValue,
				fmt.Sprintf("CACHE (%d) must be greater than zero", *options.Cache))
		}
		def.Cache = *options.Cache
	}
	// NO MINVALUE/NO MAXVALUE recompute the default for the (possibly new) INCREMENT sign against
	// dtype: bigint for ALTER SEQUENCE (the value type is not persisted, §14.4), the column type for
	// an identity column's ALTER TABLE … ALTER COLUMN … SET (alter.md §2.8). An explicit bound must
	// lie in dtype's range (MAX checked first, PG order); an unwritten bound is preserved (PG keeps it
	// even when the sign flips).
	defMin, defMax := dtype.DefaultBounds(def.Increment)
	typeMin, typeMax := dtype.Range()
	if options.MaxValue != nil && !options.MaxValue.NoValue && options.MaxValue.Value > typeMax {
		return nil, newError(InvalidParameterValue, fmt.Sprintf(
			"MAXVALUE (%d) is out of range for sequence data type %s", options.MaxValue.Value, dtype.PgName()))
	}
	if options.MinValue != nil && !options.MinValue.NoValue && options.MinValue.Value < typeMin {
		return nil, newError(InvalidParameterValue, fmt.Sprintf(
			"MINVALUE (%d) is out of range for sequence data type %s", options.MinValue.Value, dtype.PgName()))
	}
	if options.MinValue != nil {
		if options.MinValue.NoValue {
			def.MinValue = defMin
		} else {
			def.MinValue = options.MinValue.Value
		}
	}
	if options.MaxValue != nil {
		if options.MaxValue.NoValue {
			def.MaxValue = defMax
		} else {
			def.MaxValue = options.MaxValue.Value
		}
	}
	if def.MinValue >= def.MaxValue {
		return nil, newError(InvalidParameterValue,
			fmt.Sprintf("MINVALUE (%d) must be less than MAXVALUE (%d)", def.MinValue, def.MaxValue))
	}
	if options.Start != nil {
		def.Start = *options.Start
	}
	// Cross-check 1: START ∈ [min, max].
	if err := seqBoundCheckStart(def.Start, def.MinValue, def.MaxValue); err != nil {
		return nil, err
	}
	// RESTART (applied last, before the last_value cross-check).
	if restart != nil {
		if restart.ToStart {
			def.LastValue = def.Start
		} else {
			def.LastValue = restart.Value
		}
		def.IsCalled = false
	}
	// Cross-check 2: the preserved/restarted last_value ∈ [min, max].
	if err := seqBoundCheckLast(def.LastValue, def.MinValue, def.MaxValue); err != nil {
		return nil, err
	}
	if options.Cycle != nil {
		def.Cycle = *options.Cycle
	}
	return &def, nil
}

// serialPseudoType maps a serial pseudo-type name to its underlying integer scalar
// (spec/design/sequences.md §12) — serial/serial4 → Int32, bigserial/serial8 → Int64,
// smallserial/serial2 → Int16. The bool is false for any other name. Recognized only in a
// CREATE TABLE column-type position; the match is on the exact (folded) name.
func serialPseudoType(name string) (scalarType, bool) {
	switch name {
	case "serial", "serial4":
		return scalarInt32, true
	case "bigserial", "serial8":
		return scalarInt64, true
	case "smallserial", "serial2":
		return scalarInt16, true
	default:
		return 0, false
	}
}

// findIndex finds the table owning the named index in the visible snapshot
// (exact name).
func (db *engine) findIndex(name string) (string, indexDef, bool) {
	return db.readSnap().findIndex(name)
}

// checkFkPersistence: a foreign key never crosses between the session-local temp domain and the main
// database (spec/design/temp-tables.md §8) — PostgreSQL's ATAddForeignKeyConstraint persistence rule,
// 42P16, checked once the parent resolves.
func checkFkPersistence(childTemp, parentTemp bool) error {
	if childTemp && !parentTemp {
		return newError(InvalidTableDefinition, "constraints on temporary tables may reference only temporary tables")
	}
	if !childTemp && parentTemp {
		return newError(InvalidTableDefinition, "constraints on permanent tables may reference only permanent tables")
	}
	return nil
}

// lkpFkParent resolves a FOREIGN KEY parent name (constraints.md §6.2 step 2). A bare name takes
// the temp-first resolution walk; a `main.` / `temp.` qualifier pins the implicit scope, so the name
// is looked up in that one scope alone (attached-databases.md §4 — a validation gate, since
// preclude-overlaps keeps a name in one scope); an attachment qualifier is a cross-database foreign
// key, which §8 forbids (0A000); any other qualifier is 42P01 "not attached". A found parent reports
// its domain for the caller's 42P16 persistence check; a missing one is fkParentMissing against the
// queried scope (a view there is 42809).
func (db *engine) lkpFkParent(q *string, name string) (parent *catTable, isTemp bool, err error) {
	if q == nil {
		if t, ok := db.tempSnap().table(name); ok {
			return t, true, nil
		}
		if t, ok := db.readSnap().table(name); ok {
			if err := rejectMatviewParent(db.readSnap(), name); err != nil {
				return nil, false, err
			}
			return t, false, nil
		}
		return nil, false, fkParentMissing(db.readSnap(), name)
	}
	switch *q {
	case "temp":
		if t, ok := db.tempSnap().table(name); ok {
			return t, true, nil
		}
		return nil, false, fkParentMissing(db.tempSnap(), name)
	case "main":
		if t, ok := db.readSnap().table(name); ok {
			if err := rejectMatviewParent(db.readSnap(), name); err != nil {
				return nil, false, err
			}
			return t, false, nil
		}
		return nil, false, fkParentMissing(db.readSnap(), name)
	default:
		if db.attachReadSnap(*q) == nil {
			return nil, false, newError(UndefinedTable, `database "`+*q+`" is not attached`)
		}
		return nil, false, newError(FeatureNotSupported,
			"a foreign key may not reference a table in another database")
	}
}

// rejectMatviewParent refuses a materialized view's table half as a FOREIGN KEY parent
// (materialized-views.md §6, 42809).
func rejectMatviewParent(snap *snapshot, name string) error {
	if snap.matview(name) != nil {
		return newError(WrongObjectType, `referenced relation "`+name+`" is not a table`)
	}
	return nil
}

// fkQualifierInScope reports whether a REFERENCES database qualifier names the child's own domain —
// the condition under which a parent spelled with the child's name is a self-reference (bare, or
// `temp.` for a temp child, `main.` for a persistent one; an attachment never is).
func fkQualifierInScope(q *string, childTemp bool) bool {
	if q == nil {
		return true
	}
	if childTemp {
		return *q == "temp"
	}
	return *q == "main"
}

// fkParentMissing is the error for a FOREIGN KEY parent that is not a table of the parent's
// database: a view is the wrong object kind (42809, views.md §2); any other name is missing (42P01).
func fkParentMissing(snap *snapshot, name string) error {
	if snap.view(name) != nil {
		return newError(WrongObjectType, `referenced relation "`+name+`" is not a table`)
	}
	return newError(UndefinedTable, "table does not exist: "+name)
}

// checkReservedName rejects a USER-written catalog object name beginning jed_ — the prefix is
// reserved for the engine's own catalog relations (spec/design/introspection.md §4). Checked on
// the exact name, byte-exact: a quoted "JED_x" is allowed, a bare JED_x folds and is rejected
// (grammar.md §3). Engine-GENERATED
// names (a serial's <table>_<col>_seq, an index auto-name — both legal for a table named jed) never
// pass through here; the check sits with each site's namespace-collision check so established
// validation orders (42P01/42703 before name checks) are preserved. kind is the object word in the
// message: table / index / sequence / type.
func checkReservedName(kind, name string) error {
	if len(name) >= 4 && name[:4] == "jed_" {
		return newError(ReservedName, kind+" name "+name+" is reserved (the jed_ prefix is reserved for system objects)")
	}
	return nil
}

// relationExists reports whether name is taken in the shared relation namespace (a table
// OR an index — spec/design/indexes.md §2), by exact name.
func (db *engine) relationExists(name string) bool {
	// Session-local temp tables + their (UNIQUE) index names join the namespace too, so a name colliding
	// with any temp relation is also 42P07 (preclude-overlaps — spec/design/temp-tables.md §3). db.Table
	// is persistent-only, so the temp snapshot is checked explicitly.
	if _, ok := db.table(name); ok {
		return true
	}
	if _, ok := db.tempSnap().table(name); ok {
		return true
	}
	if _, _, ok := db.findIndex(name); ok {
		return true
	}
	if _, _, ok := db.tempSnap().findIndex(name); ok {
		return true
	}
	// A view shares the relation namespace (spec/design/views.md §2), a temporary view included
	// (§10).
	if db.visibleView(name) != nil {
		return true
	}
	// The sequence funnel walks session-local → persistent, so an owned TEMP sequence's name joins the
	// namespace (temp-tables.md §8) — a collision with it is 42P07 too.
	return db.sequence(name) != nil
}

// executeCreateIndex analyzes and runs a CREATE INDEX (spec/design/indexes.md §2).
// Validation mirrors PostgreSQL's order (oracle-probed): the table must exist (42P01);
// each key column, in list order, must exist (42703) and be of a key-encodable type
// (0A000 — the same narrowing as a PRIMARY KEY member); then an explicit name is checked
// against the shared relation namespace (42P07), or an omitted name derives PG's choice —
// the exact-name <table>_<col>..._idx with the smallest free suffix. The index is then
// built by scanning the table once: page_read per node + storage_row_read per row (the
// metered build scan — cost.md §3); maintenance thereafter is unmetered.
func (db *engine) executeCreateIndex(ci *createIndex) (outcome, error) {
	// A standalone CREATE INDEX targets whichever scope owns the table — session-local temp,
	// persistent, or a host-attached database (spec/design/temp-tables.md §8, attached-databases.md §3).
	// A built-in catalog relation cannot be indexed (introspection.md §5): 42809, checked by NAME
	// before qualifier validation, like the DML targets.
	if err := checkCatalogRelWrite(ci.Table); err != nil {
		return outcome{}, err
	}
	// A DDL write to a READ-ONLY host attachment is 25006 before any work — checked BEFORE the qualifier
	// existence gate so a read-only attachment refuses the write deterministically (attached-databases.md §4).
	if err := db.checkAttachmentWritable(ci.DB); err != nil {
		return outcome{}, err
	}
	// An index on a view is the wrong object kind (views.md §2).
	if ci.DB == nil || *ci.DB == "main" {
		if _, ok := db.lkpTableScoped(ci.DB, ci.Table); !ok && db.isView(ci.Table) {
			return outcome{}, newError(WrongObjectType, `cannot create index on relation "`+ci.Table+`"`)
		}
	}
	if err := db.checkTableQualifier(ci.DB, ci.Table); err != nil { // attached-databases.md §3
		return outcome{}, err
	}
	attachName := ""
	if isAttachmentScope(ci.DB) {
		attachName = *ci.DB
	}
	table, ok := db.lkpTableScoped(ci.DB, ci.Table)
	if !ok {
		return outcome{}, newError(UndefinedTable, "table does not exist: "+ci.Table)
	}
	tableKey := table.Name
	columns := table.Columns
	// Refuse building a collated index on a version-skewed table (slice 2d, collation.md §12, XX002):
	// the new B-tree would be pinned inconsistently with the file's other structures.
	if err := db.ensureCollationsWritable(columns); err != nil {
		return outcome{}, err
	}
	// An index on a table with a column of an unavailable host type is XX002 (host-types.md §9).
	if err := db.readSnap().unavailableHostColumn(table); err != nil {
		return outcome{}, err
	}
	// Resolve the access method (spec/design/gin.md §3): the default / "btree" is the ordered
	// B-tree, "gin" a GIN inverted index; an unknown method is 42704. Resolved here (not in the
	// parser) so the error is the resolve-time undefined_object, after the table-exists check.
	var kind indexKind
	switch ci.Using {
	case "", "btree":
		kind = indexBtree
	case "gin":
		kind = indexGin
	case "gist":
		kind = indexGist
	default:
		return outcome{}, newError(UndefinedObject, "access method does not exist: "+ci.Using)
	}
	ciKeys := make([]indexKey, 0, len(ci.Keys))
	// Host-function dependencies this index's key/predicate expressions reference
	// (spec/design/extensibility.md §8.1, step 4) — collected as each expression resolves, then
	// persisted so a reopening binary can re-check them. nil for the common index with no host function
	// (byte-identical to v30 then).
	var hostDeps []hostFuncDep
	var timezoneDeps timeZoneDeps
	for elemI, elem := range ci.Keys {
		var key indexKey
		unknownClass := func() error {
			return newError(UndefinedObject, fmt.Sprintf("operator class \"%s\" does not exist for access method \"%s\"", elem.Opclass, indexMethodName(kind)))
		}
		if elem.isExpr() {
			if elem.Opclass != "" && kind != indexGist {
				return outcome{}, unknownClass()
			}
			if kind == indexGin {
				return outcome{}, newError(FeatureNotSupported, "an expression key on a gin index is not supported yet")
			}
			ty, err := db.admitIndexExpr(table, *elem.Expr, false, kind, &hostDeps, &timezoneDeps)
			if err != nil {
				return outcome{}, err
			}
			key.Expr = &indexKeyExpr{ExprText: elem.Text, Expr: *elem.Expr}
			if kind == indexGist {
				if elem.Opclass != "" && !hasGistOpclass(ty, elem.Opclass) {
					return outcome{}, unknownClass()
				}
				if err := db.indexColumnTypeGate(kind, ty); err != nil {
					return outcome{}, err
				}
				key.Expr.GistType = &ty
			}
		} else {
			key.Col = table.ColumnIndex(elem.Column)
			if key.Col < 0 {
				return outcome{}, newError(UndefinedColumn, "column does not exist: "+elem.Column)
			}
			if elem.Opclass != "" && !hasIndexOpclass(kind, columns, key.Col, elem.Opclass) {
				return outcome{}, unknownClass()
			}
			if err := db.indexColumnTypeGate(kind, columns[key.Col].Type); err != nil {
				return outcome{}, err
			}
		}
		// Ordering options (indexes.md §11): only an ordered B-tree takes them. PostgreSQL rejects any
		// WRITTEN option on an unordered access method, explicit ASC included — the direction first,
		// then the NULLS placement (0A000).
		if kind != indexBtree {
			var spec indexKeyOrderSpec
			if elemI < len(ci.KeyOrders) {
				spec = ci.KeyOrders[elemI]
			}
			method := "gist"
			if kind == indexGin {
				method = "gin"
			}
			if spec.Desc != nil {
				return outcome{}, newError(FeatureNotSupported,
					"access method \""+method+"\" does not support ASC/DESC options")
			}
			if spec.NullsFirst != nil {
				return outcome{}, newError(FeatureNotSupported,
					"access method \""+method+"\" does not support NULLS FIRST/LAST options")
			}
		}
		// A duplicate column in the list is ALLOWED (PostgreSQL allows it — indexes.md §1).
		if kind == indexGist {
			key.GistName = elem.Opclass
		}
		ciKeys = append(ciKeys, key)
	}
	// GIN has no uniqueness (undefined for an inverted index — spec/design/gin.md §3, 0A000). A
	// multi-column GIN takes up to 32 key columns (PostgreSQL's INDEX_MAX_KEYS, 54011), each with its
	// own operator class (§4.4).
	if kind == indexGin {
		if ci.Unique {
			return outcome{}, newError(FeatureNotSupported, "access method gin does not support unique indexes")
		}
		if len(ciKeys) > ginMaxKeyColumns {
			return outcome{}, newError(TooManyColumns, fmt.Sprintf("cannot use more than %d columns in an index", ginMaxKeyColumns))
		}
	}
	// GiST narrowings (gist.md §1/§5.2): no uniqueness (express it as EXCLUDE … WITH =, GX3). A
	// multi-column GiST index takes up to 32 key columns (PostgreSQL's INDEX_MAX_KEYS, 54011), each with
	// its own opclass. A temp table's GiST index keeps its root on the session temp snapshot
	// (gist.md §4.2).
	if kind == indexGist {
		if ci.Unique {
			return outcome{}, newError(FeatureNotSupported, "access method gist does not support unique indexes")
		}
		if len(ciKeys) > ginMaxKeyColumns {
			return outcome{}, newError(TooManyColumns, fmt.Sprintf("cannot use more than %d columns in an index", ginMaxKeyColumns))
		}
	}
	// A non-btree (GIN / GiST) index on an attached-database table is a deferred narrowing this slice
	// (attached-databases.md §8) — the attachment stores only btree PK / UNIQUE / secondary indexes.
	if attachName != "" && kind != indexBtree {
		return outcome{}, newError(FeatureNotSupported, "a "+ci.Using+" index on an attached-database table is not supported yet")
	}
	// The optional `WHERE predicate` making the index PARTIAL (spec/design/indexes.md §9): a boolean
	// expression over the table's own columns, validated with PG-agreeing codes. B-tree or GiST
	// (gist.md §5.1); a partial GIN index is a follow-on. Validated after the key elements and stored
	// as canonical text (format_version 27).
	var predicate *indexKeyExpr
	if ci.Predicate != nil {
		if kind == indexGin {
			return outcome{}, newError(FeatureNotSupported,
				"a partial (WHERE) "+ci.Using+" index is not supported yet")
		}
		p, err := db.resolveIndexPredicate(table, ci.Predicate, &hostDeps, &timezoneDeps)
		if err != nil {
			return outcome{}, err
		}
		predicate = p
	}
	// No index reads a virtual generated column (generated-columns.md §2.2): its key columns, then
	// its expressions and predicate, as PostgreSQL's DefineIndex checks them.
	readsVirtualKey := false
	for _, k := range ciKeys {
		if k.Expr == nil && isVirtual(&table.Columns[k.Col]) {
			readsVirtualKey = true
		}
	}
	for _, k := range ciKeys {
		if k.Expr != nil && readsVirtual(k.Expr.Expr, table.Columns) {
			readsVirtualKey = true
		}
	}
	if readsVirtualKey || (predicate != nil && readsVirtual(predicate.Expr, table.Columns)) {
		return outcome{}, virtualUseError("indexes")
	}
	// relationExistsScoped checks the namespace of the target scope: an attachment's OWN snapshot for an
	// attached table (each attached database is an independent namespace, §3), else the temp-aware
	// implicit namespace.
	relationTaken := func(n string) bool {
		if attachName != "" {
			as := db.attachReadSnap(attachName)
			if _, ok := as.table(n); ok || as.view(n) != nil {
				return true
			}
			_, _, ok := as.findIndex(n)
			return ok
		}
		return db.relationExists(n)
	}
	name := ci.Name
	if name != "" {
		if err := checkReservedName("index", name); err != nil {
			return outcome{}, err
		}
		if relationTaken(name) {
			// IF NOT EXISTS turns the collision into a no-op success, decided here — after the whole
			// definition validated, before the build scan (PostgreSQL's index_create order;
			// indexes.md §1). The jed_ reservation above still applies.
			if ci.IfNotExists {
				return outcome{Kind: outcomeStatement, Cost: 0}, nil
			}
			return outcome{}, newError(DuplicateTable, "relation already exists: "+name)
		}
	} else {
		// PG's ChooseIndexName / ChooseIndexColumnNames (probed): the exact table name + one name part
		// per key element (list order; a repeated part becomes part1, …) + "idx", truncated to fit 63
		// bytes, then the smallest free suffix. A column key's part is the column name; a
		// bare-function-call expression's is the function name (lower(email) → lower); any other
		// expression's is the literal expr (indexes.md §2, grammar.md §3.1).
		parts := make([]string, len(ci.Keys))
		for i, elem := range ci.Keys {
			parts[i] = indexNamePart(elem)
		}
		name = chooseObjectName(tableKey, nameAddition(indexColumnNames(parts)), true, "idx", relationTaken)
	}

	sortHostDeps(hostDeps)
	if err := timezoneDeps.validate(); err != nil {
		return outcome{}, err
	}
	effOrders := make([]keyOrder, len(ciKeys))
	for i := range effOrders {
		if i < len(ci.KeyOrders) {
			effOrders[i] = ci.KeyOrders[i].effective()
		}
	}
	def := indexDef{Name: name, Keys: ciKeys, Unique: ci.Unique, Kind: kind, Predicate: predicate, HostDeps: hostDeps, TimezoneDeps: timezoneDeps, Orders: canonicalKeyOrders(effOrders)}
	def.OpclassDeps = gistOpclassDeps(table.Columns, &def)
	// The build scan (cost.md §3): page_read per table-tree node + storage_row_read per row. The
	// touched set is the columns the key elements read — an index column for a column key, or every
	// column an expression key references (which may be variable-width, so a spilled value adds its
	// value_decompress slabs — indexes.md §5). An empty table charges 0. Entries are computed here
	// against the pre-index store; the writes below are unmetered. An expression key evaluating with
	// an error aborts the build (nothing is registered — indexes.md §4), preserving all-or-nothing.
	meter := db.session.newMeter()
	entries, err := db.buildIndexEntries(ci.DB, table, &def, meter)
	if err != nil {
		return outcome{}, err
	}
	if err := meter.Checkpoint(); err != nil {
		return outcome{}, err
	}

	nameKey := def.Name
	// Register the index catalog entry + its (empty) store in the snapshot that owns the table (the
	// resolution walk — temp-tables.md §2/§4/§8): a session-local temp table's index lives in the
	// session temp snapshot, so the index makes ZERO file writes (the dirty bit lets the commit skip the
	// main image).
	snap := db.writeRelationSnap(ci.DB, tableKey)
	pageSize := db.pageSize
	if attachName != "" {
		snap.storePaging = db.core.attachment(attachName).storage.paging
		pageSize = db.attachPageSize(attachName)
	}
	snap.putIndex(tableKey, def, pageSize)
	istore := snap.indexStore(nameKey)
	istore.setNetStaging(db.session.netStaging())
	if err := indexBuildInsert(istore, def.Kind, entries); err != nil {
		return outcome{}, err
	}
	return outcome{Kind: outcomeStatement, Cost: meter.Accrued}, nil
}

// reindexTarget is one table a REINDEX rebuilds indexes of (spec/design/indexes.md §10): its explicit
// scope ("main" / "temp" / an attachment), its catalog key, and the index names in catalog order.
type reindexTarget struct {
	scope    string
	tableKey string
	names    []string
}

// reindexRebuilt is one fully built replacement index, staged until every target is built.
type reindexRebuilt struct {
	scope    string
	tableKey string
	def      indexDef
	entries  []indexEntry
}

// executeReindex runs a REINDEX (spec/design/indexes.md §10): rebuild each target index in place from
// its stored definition, as if it were dropped and created again with the same name, keys, uniqueness,
// method, and predicate — but in one all-or-nothing statement that keeps the index's catalog position
// and constraint links. Every key expression and predicate is re-admitted against the handle's current
// environment, so the rebuilt index records the current host-function identities and timezone data
// (extensibility.md §8.1, index-dependencies.md). Every new tree is built before any is installed, so a
// failure (23505, a resolution error, the cost ceiling) changes nothing. Cost: each index charges
// exactly its CREATE INDEX build scan.
func (db *engine) executeReindex(rx *reindexStmt) (outcome, error) {
	targets, err := db.reindexTargets(rx)
	if err != nil {
		return outcome{}, err
	}
	meter := db.session.newMeter()
	var rebuilt []reindexRebuilt
	for _, tg := range targets {
		if len(tg.names) == 0 {
			continue
		}
		scope := tg.scope
		if err := db.checkAttachmentWritable(&scope); err != nil {
			return outcome{}, err
		}
		table, ok := db.snapForScope(scope).table(tg.tableKey)
		if !ok {
			panic("a REINDEX target table resolved above")
		}
		if err := db.readSnap().unavailableHostColumn(table); err != nil {
			return outcome{}, err
		}
		if err := db.ensureCollationsWritable(table.Columns); err != nil {
			return outcome{}, err
		}
		for _, name := range tg.names {
			var old *indexDef
			for i := range table.Indexes {
				if table.Indexes[i].Name == name {
					old = &table.Indexes[i]
					break
				}
			}
			if old == nil {
				panic("a REINDEX target index belongs to its table")
			}
			def, err := db.readmitIndexDef(table, old, true)
			if err != nil {
				return outcome{}, err
			}
			entries, err := db.buildIndexEntries(&scope, table, &def, meter)
			if err != nil {
				return outcome{}, err
			}
			rebuilt = append(rebuilt, reindexRebuilt{scope: scope, tableKey: tg.tableKey, def: def, entries: entries})
		}
	}
	if err := meter.Checkpoint(); err != nil {
		return outcome{}, err
	}
	for _, rb := range rebuilt {
		nameKey := rb.def.Name
		var snap *snapshot
		var pageSize uint32
		switch rb.scope {
		case "temp":
			db.session.tx.tempDirty = true
			snap, pageSize = db.session.tx.tempWorking, db.pageSize
		case "main":
			snap, pageSize = db.working(), db.pageSize
		default:
			snap = db.attachWriteSnap(rb.scope)
			snap.storePaging = db.core.attachment(rb.scope).storage.paging
			pageSize = db.attachPageSize(rb.scope) // the attachment's own page space (§2)
		}
		// putIndex inserts by name order, so the rebuilt definition keeps its catalog position.
		snap.removeIndex(rb.tableKey, nameKey)
		snap.putIndex(rb.tableKey, rb.def, pageSize)
		istore := snap.indexStore(nameKey)
		istore.setNetStaging(db.session.netStaging())
		// The same build insert as CREATE INDEX, so a GIN index's posting runs come out identical.
		if err := indexBuildInsert(istore, rb.def.Kind, rb.entries); err != nil {
			return outcome{}, err
		}
	}
	return outcome{Kind: outcomeStatement, Cost: meter.Accrued}, nil
}

// readmitIndexDef re-admits a stored index definition for REINDEX (spec/design/indexes.md §10): an
// unparsed key or predicate is XX003 (unparsable-definitions.md §3.4); every expression is resolved
// again and its host-function and timezone dependencies re-collected from the current environment
// exactly as CREATE INDEX collects them (a missing function 42883, a no-longer-admissible one 42P17, an
// unloaded named zone 22023). Column keys, their ordering options (§11), uniqueness, method, and
// predicate text carry over.
func (db *engine) readmitIndexDef(table *catTable, old *indexDef, reindex bool) (indexDef, error) {
	if old.unparsed() {
		return indexDef{}, unparsableIndexError(table.Name, old.Name)
	}
	var hostDeps []hostFuncDep
	var timezoneDeps timeZoneDeps
	var bindings *hostRegistry
	if reindex {
		// Refresh implementations without substituting a different overload.
		var err error
		bindings, err = db.hostRegistry().storedBindings(old.HostDeps, true)
		if err != nil {
			return indexDef{}, err
		}
	}
	for _, k := range old.Keys {
		if k.Expr != nil {
			ty, err := db.admitIndexExprWithBindings(table, k.Expr.Expr, false, old.Kind, &hostDeps, &timezoneDeps, bindings)
			if err != nil {
				return indexDef{}, err
			}
			if err := k.Expr.checkGistType(ty, old.Name); err != nil {
				return indexDef{}, err
			}
		}
	}
	if old.Predicate != nil {
		if _, err := db.admitIndexExprWithBindings(table, old.Predicate.Expr, true, indexBtree, &hostDeps, &timezoneDeps, bindings); err != nil {
			return indexDef{}, err
		}
	}
	if err := old.requireGistClasses(table.Columns); err != nil {
		return indexDef{}, err
	}
	// A replacement class must still support the exclusion's operators.
	for _, ex := range table.Exclusions {
		if ex.Index == old.Name {
			for j, el := range ex.Elements {
				if el.Op == exclHost {
					if _, err := db.hostExclusionElement(table.Columns[el.Column].Type, el.Symbol, old.Keys[j].GistName); err != nil {
						return indexDef{}, err
					}
				}
			}
			if err := db.exclusionHostDeps(table, ex.Elements, &hostDeps); err != nil {
				return indexDef{}, err
			}
		}
	}
	sortHostDeps(hostDeps)
	if err := timezoneDeps.validate(); err != nil {
		return indexDef{}, err
	}
	def := *old
	def.HostDeps = hostDeps
	def.TimezoneDeps = timezoneDeps
	// The opclasses are re-recorded from the current registrations; one now missing is 42704 as at
	// CREATE INDEX (builtin-registration.md §7 step 7c).
	def.OpclassDeps = gistOpclassDeps(table.Columns, &def)
	if def.Kind == indexGin && len(def.OpclassDeps) != len(old.OpclassDeps) {
		for _, dep := range old.OpclassDeps {
			if !slices.ContainsFunc(def.OpclassDeps, func(d hostOpclassDep) bool { return d.Type.equal(dep.Type) }) {
				return indexDef{}, newError(UndefinedObject, "data type "+dep.Type.CanonicalName()+
					" has no default operator class for access method gist")
			}
		}
	}
	return def, nil
}

// reindexTargets resolves a REINDEX's targets (spec/design/indexes.md §10), each scope explicit (main /
// temp / an attachment) and each table's indexes in catalog (name byte) order. INDEX names one index
// (42P01 when no relation has the name, 42809 when it is not an index); TABLE names one table (42809
// for a catalog relation, an index, a view, or a sequence; 42P01 when missing); DATABASE takes every
// table of the named database in name byte order — main (the default) followed by the session's
// temporary tables, or one attachment; SYSTEM has no system catalogs to rebuild. Any other database
// name is 0A000, as PostgreSQL.
func (db *engine) reindexTargets(rx *reindexStmt) ([]reindexTarget, error) {
	indexNames := func(t *catTable) []string {
		names := make([]string, len(t.Indexes))
		for i, ix := range t.Indexes {
			names[i] = ix.Name
		}
		return names
	}
	switch rx.Kind {
	case reindexIndex, reindexTable:
		name := rx.Name
		if rx.Kind == reindexTable {
			if err := checkCatalogRelWrite(name); err != nil {
				return nil, err
			}
		}
		var scope string
		switch {
		case rx.DB != nil:
			scope = *rx.DB
			if scope != "main" && scope != "temp" && db.attachReadSnap(scope) == nil {
				return nil, newError(UndefinedTable, `database "`+scope+`" is not attached`)
			}
		// The resolution walk: a name in the session's temporary domain (a table, an index, or an owned
		// sequence — preclude-overlaps keeps it in one scope), else main.
		case db.isTempTable(name) || db.isTempIndex(name) || db.isTempSequence(name):
			scope = "temp"
		default:
			scope = "main"
		}
		snap := db.snapForScope(scope)
		shown := name
		if rx.DB != nil {
			shown = *rx.DB + "." + name
		}
		if rx.Kind == reindexIndex {
			if tableKey, _, ok := snap.findIndex(name); ok {
				return []reindexTarget{{scope: scope, tableKey: tableKey, names: []string{name}}}, nil
			}
		} else if t, ok := snap.table(name); ok {
			return []reindexTarget{{scope: scope, tableKey: t.Name, names: indexNames(t)}}, nil
		}
		_, isTable := snap.table(name)
		_, _, isIndex := snap.findIndex(name)
		otherKind := isTable || isIndex || snap.view(name) != nil || snap.sequence(name) != nil ||
			(rx.Kind == reindexIndex && isCatalogRelName(name))
		if otherKind {
			what := "a table or materialized view"
			if rx.Kind == reindexIndex {
				what = "an index"
			}
			return nil, newError(WrongObjectType, `"`+shown+`" is not `+what)
		}
		return nil, newError(UndefinedTable, `relation "`+shown+`" does not exist`)
	default: // DATABASE / SYSTEM
		if rx.Kind == reindexSystem && rx.Concurrently {
			return nil, newError(FeatureNotSupported, "cannot reindex system catalogs concurrently")
		}
		scope := "main"
		if rx.HasName {
			scope = rx.Name
			if scope != "main" && (scope == "temp" || db.attachReadSnap(scope) == nil) {
				return nil, newError(FeatureNotSupported, "can only reindex the currently open database")
			}
		}
		if rx.Kind == reindexSystem {
			return nil, nil
		}
		scopes := []string{scope}
		if scope == "main" {
			scopes = append(scopes, "temp")
		}
		var out []reindexTarget
		for _, sc := range scopes {
			for _, t := range db.snapForScope(sc).tablesSorted() {
				out = append(out, reindexTarget{scope: sc, tableKey: t.Name, names: indexNames(t)})
			}
		}
		return out, nil
	}
}

// admitIndexExpr resolves one index key expression (predicate false) or partial-index predicate
// (predicate true) against table and admits it for a persisted index (spec/design/indexes.md
// §1/§2/§9): a subquery is 0A000 and a bind parameter 42P02 (structural pre-walk); an aggregate 42803 /
// window 42P20 / non-boolean predicate 42804 fall out of the resolver; a non-immutable operation is
// 42P17; a key's result type must be key-encodable (0A000). The host-function and timezone
// dependencies it reaches accumulate into hostDeps / tz (extensibility.md §8.1, index-dependencies.md).
// Shared by CREATE INDEX and REINDEX (§10), which re-admits every stored expression against the
// current environment.
func (db *engine) admitIndexExpr(table *catTable, expr exprNode, predicate bool, kind indexKind, hostDeps *[]hostFuncDep, tz *timeZoneDeps) (dataType, error) {
	return db.admitIndexExprWithBindings(table, expr, predicate, kind, hostDeps, tz, nil)
}

func (db *engine) admitIndexExprWithBindings(table *catTable, expr exprNode, predicate bool, kind indexKind, hostDeps *[]hostFuncDep, tz *timeZoneDeps, bindings *hostRegistry) (dataType, error) {
	var ty dataType
	// A subquery is not a deterministic function of the row — 0A000 (the resolver admits an
	// uncorrelated one, so it is rejected here, before resolution).
	if err := rejectIndexPredicateStructure(expr); err != nil {
		return dataType{}, err
	}
	s := indexScope(db, table)
	s.bindings = bindings
	pt := &paramTypes{indexContext: true}
	var node *rExpr
	if predicate {
		// Unfolded: a folded immutable host call is still a dependency (planner.md §3.7).
		pnode, err := resolveBooleanFilterUnfolded(s, &expr, pt)
		if err != nil {
			return dataType{}, err
		}
		// Dependencies accumulate at each resolved operation, through every child.
		if pt.nonimmutable {
			return dataType{}, newError(InvalidObjectDefinition, "functions in index predicate must be marked IMMUTABLE")
		}
		node = pnode
	} else {
		// Resolve against the table (an aggregate 42803 / window 42P20 / bind parameter 42P02 fall
		// out of the resolver, as for a CHECK).
		knode, rtype, err := resolve(s, expr, nil, &aggCtx{collecting: false}, pt)
		if err != nil {
			return dataType{}, err
		}
		if pt.nonimmutable {
			return dataType{}, newError(InvalidObjectDefinition, "functions in index expression must be marked IMMUTABLE")
		}
		ty, err = indexExprKeyType(rtype, kind)
		if err != nil {
			return dataType{}, err
		}
		node = knode
	}
	// Collect + admit any host functions the expression calls (§8.1, step 4): each must be IMMUTABLE +
	// carry a component identity, else 42P17 (this also closes the latent leak where a volatile host
	// function passed the syntactic immutability walk).
	if err := collectIndexHostDeps(node, db.hostRegistry(), hostDeps); err != nil {
		return dataType{}, err
	}
	tz.merge(pt.timezoneDeps)
	return ty, nil
}

// buildIndexEntries computes a new index's entry keys from table's current rows (the CREATE INDEX
// build, shared with REINDEX — spec/design/indexes.md §2/§10), sorted by entry key. The build scan is
// metered on meter (cost.md §3): page_read per table-tree node + storage_row_read per row, over the
// touched set of columns the keys and predicate read (a spilled value adds its value_decompress
// slabs). A UNIQUE definition verifies the rows (23505, indexes.md §8). An expression key evaluating
// with an error aborts the build, so nothing is registered. A nil scope keeps the bare temp-first
// funnel.
func (db *engine) buildIndexEntries(scope *string, table *catTable, def *indexDef, meter *costMeter) ([]indexEntry, error) {
	columns := table.Columns
	// Per-column frozen collations for the collated text key form (§2.12); nil everywhere for a
	// C-only / non-text table (the fast path).
	colls := db.columnCollations(columns)
	mask := make([]bool, len(columns))
	for _, k := range def.Keys {
		if k.Expr == nil {
			mask[k.Col] = true
			continue
		}
		for _, c := range checkReferencedColumns(k.Expr.Expr, columns) {
			mask[c] = true
		}
	}
	// A partial index's predicate is evaluated per row during the build (indexes.md §9), so the
	// columns it references join the touched set — keeping the build cost deterministic + cross-core.
	if def.Predicate != nil {
		for _, c := range checkReferencedColumns(def.Predicate.Expr, columns) {
			mask[c] = true
		}
	}
	// Resolve the index once (column ordinals + resolved expression keys); the maintenance helpers
	// build the unmetered eval env for any expression key (index expressions are immutable, so the
	// rng is never read).
	rindex, err := db.resolveIndex(table, *def)
	if err != nil {
		return nil, err
	}
	store := db.lkpStoreScoped(scope, table.Name)
	stored, nodes, slabs, err := store.ScanWithUnits(mask)
	if err != nil {
		return nil, err
	}
	meter.Charge(costs.PageRead*int64(nodes) + costs.ValueDecompress*int64(slabs))
	entries := make([]indexEntry, 0, len(stored))
	// A UNIQUE build verifies the existing rows before the index is registered
	// (indexes.md §8): two rows sharing a fully-non-NULL key tuple — i.e. an exempt-free
	// prefix — trap 23505 and create nothing. Unmetered validation (cost.md §3).
	seenPrefixes := make(map[string]bool)
	for _, e := range stored {
		if err := meter.Step(); err != nil { // enforce the cost ceiling per scanned row
			return nil, err
		}
		meter.Charge(costs.StorageRowRead)
		// The build reads the referenced columns; resolve a faulted row's touched columns before
		// encoding (an expression key may read a spilled value; the evaluator's unfetchedValue backstop
		// also handles it).
		row, err := store.resolveInlineColumns(e.Row)
		if err != nil {
			return nil, err
		}
		if def.Unique {
			prefix, ok, err := db.indexPrefix(store.colTypes, colls, &rindex, row)
			if err != nil {
				return nil, err
			}
			if ok {
				if seenPrefixes[string(prefix)] {
					return nil, newUniqueViolation(table.Name, def.Name).
						withDetail(db.indexDetail(table.Name, columns, def, &rindex, row, detailDuplicated))
				}
				seenPrefixes[string(prefix)] = true
			}
		}
		eks, err := db.indexEntries(columns, store.colTypes, colls, &rindex, e.Key, row)
		if err != nil {
			return nil, err
		}
		for _, ek := range eks {
			entries = append(entries, indexEntry{ek, len(e.Key)})
		}
	}
	if err := meter.Checkpoint(); err != nil {
		return nil, err
	}
	// Sorted by entry key (indexes.md §1): every insert is then a right-edge append, so the built tree
	// packs ~full instead of splintering under the storage-key order the scan produced (random in
	// entry-key space). Part of the byte contract — the sort fixes the built tree's shape across cores.
	sortIndexEntries(entries)
	return entries, nil
}

// dropIndexTarget is one resolved index of a DROP INDEX: the scope that owns it (`main`, `temp`, or a
// host attachment), its table's key, and its name.
type dropIndexTarget struct {
	scope, tableKey, name string
}

// executeDropIndex runs a DROP INDEX (spec/design/indexes.md §2, grammar.md §30): every name is
// resolved and checked before any index is dropped, and a name listed twice counts once. A table's name
// is 42809, a missing one 42704, which IF EXISTS alone skips. A pure catalog edit — zero cost, like
// DROP TABLE. An index is removed from the snapshot that owns it, so dropping a temp table's index makes
// zero file writes.
func (db *engine) executeDropIndex(di *dropIndex) (outcome, error) {
	var targets []dropIndexTarget
	for _, qn := range di.Names {
		target, found, err := db.resolveDropIndex(qn, targets)
		if err != nil {
			return outcome{}, err
		}
		if !found {
			if di.IfExists {
				continue
			}
			return outcome{}, newError(UndefinedObject, "index does not exist: "+qn.Name)
		}
		if !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
	}
	for _, t := range targets {
		var snap *snapshot
		switch t.scope {
		case "temp":
			snap = db.tempWorking()
		case "main":
			snap = db.working()
		default:
			snap = db.attachWriteSnap(t.scope)
		}
		snap.removeIndex(t.tableKey, t.name)
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// resolveDropIndex resolves one name of a DROP INDEX list and checks that the index may be dropped,
// dropping being the indexes the list already names. An unqualified index is resolved along the
// resolution walk (session-local → persistent — temp-tables.md §8); a qualifier names the database
// (`main`, `temp`, or a host attachment — attached-databases.md §3, an unknown one 42P01, a read-only
// attachment 25006). found is false for a name no relation has.
func (db *engine) resolveDropIndex(qn qualifiedName, dropping []dropIndexTarget) (target dropIndexTarget, found bool, err error) {
	var scope string
	switch {
	case qn.DB != nil:
		if err := db.checkAttachmentWritable(qn.DB); err != nil {
			return dropIndexTarget{}, false, err
		}
		scope = *qn.DB
		if scope != "main" && scope != "temp" && db.attachReadSnap(scope) == nil {
			return dropIndexTarget{}, false, newError(UndefinedTable, `database "`+scope+`" is not attached`)
		}
	case db.isTempIndex(qn.Name):
		scope = "temp"
	default:
		scope = "main"
	}
	// Unqualified, a table, view or sequence of either implicit scope is 42809; qualified, only the
	// named database's relations count.
	snaps := []*snapshot{db.snapForScope(scope)}
	if qn.DB == nil {
		snaps = []*snapshot{db.tempSnap(), db.readSnap()}
	}
	for _, snap := range snaps {
		if _, isTable := snap.table(qn.Name); isTable || snap.view(qn.Name) != nil || snap.sequence(qn.Name) != nil {
			return dropIndexTarget{}, false, newError(WrongObjectType, qn.Name+" is not an index")
		}
	}
	tableKey, def, ok := db.snapForScope(scope).findIndex(qn.Name)
	if !ok {
		return dropIndexTarget{}, false, nil
	}
	if err := db.checkIndexOwner(scope, tableKey, &def, dropping); err != nil {
		return dropIndexTarget{}, false, err
	}
	return dropIndexTarget{scope: scope, tableKey: tableKey, name: qn.Name}, true, nil
}

// checkIndexOwner refuses a DROP INDEX of an index a constraint owns — a UNIQUE constraint's backing
// index or an EXCLUDE constraint's (constraints.md §5.5, gist.md §7). 2BP01, matching PostgreSQL's
// "cannot drop index … because constraint … requires it"; ALTER TABLE … DROP CONSTRAINT drops both.
// scope is the index's own database (`main`, `temp`, or a host attachment); dropping is the indexes
// the same statement already drops.
func (db *engine) checkIndexOwner(scope, tableKey string, def *indexDef, dropping []dropIndexTarget) error {
	snap := db.snapForScope(scope)
	if snap == nil {
		return nil
	}
	t, ok := snap.table(tableKey)
	if !ok {
		return nil
	}
	owner := ""
	if def.isUniqueConstraint() {
		owner = def.Name
	}
	for _, e := range t.Exclusions {
		if e.Index == def.Name {
			owner = e.Name
		}
	}
	if owner == "" {
		return db.checkIndexFkDependents(scope, t, def, dropping)
	}
	return newError(DependentObjectsStillExist,
		"cannot drop index "+def.Name+" because constraint "+owner+" on table "+t.Name+" requires it").
		hinted(dropOwnerInsteadHint(owner, t.Name))
}

// checkIndexFkDependents refuses a DROP INDEX of a bare unique index that is the LAST unique key
// covering a FOREIGN KEY's referenced column set (constraints.md §5.5 / §6.2 step 4): the FK's
// existence probe walks that key, so dropping it would leave the constraint unenforceable (the
// buildFkProbe invariant). 2BP01 in the DROP TABLE message shape, naming the first dependent FK in
// table-key byte order then definition order. jed resolves the referenced set against ANY unique
// key of the parent, so the drop is refused only when neither the primary key nor another unique
// index still covers the same set — a documented divergence from PostgreSQL, which binds the FK to
// one index and refuses dropping that one even when a twin exists (§5.5). An FK never crosses
// domains (temp-tables.md §8), so only the index's own domain is scanned.
func (db *engine) checkIndexFkDependents(scope string, t *catTable, def *indexDef, dropping []dropIndexTarget) error {
	cols := def.columnOrdinals()
	if !def.Unique || cols == nil {
		return nil
	}
	set := sortedUnique(cols)
	if len(t.PK) > 0 && slices.Equal(sortedUnique(t.PK), set) {
		return nil
	}
	for i := range t.Indexes {
		ix := &t.Indexes[i]
		if ix.Name == def.Name || !ix.Unique {
			continue
		}
		if slices.Contains(dropping, dropIndexTarget{scope: scope, tableKey: t.Name, name: ix.Name}) {
			continue // the statement drops it too, so it covers nothing
		}
		if c := ix.columnOrdinals(); c != nil && slices.Equal(sortedUnique(c), set) {
			return nil
		}
	}
	snap := db.snapForScope(scope) // the index's own database, resolved by the caller
	tableKeys := make([]string, 0, len(snap.tables))
	for k := range snap.tables {
		tableKeys = append(tableKeys, k)
	}
	sort.Strings(tableKeys)
	var deps [][2]string
	for _, tk := range tableKeys {
		child := snap.tables[tk]
		for _, fk := range child.ForeignKeys {
			if fk.RefTable == t.Name && slices.Equal(sortedUnique(fk.RefColumns), set) {
				deps = append(deps, [2]string{fk.Name, child.Name})
			}
		}
	}
	if len(deps) > 0 {
		return newError(DependentObjectsStillExist,
			"cannot drop index "+def.Name+" because other objects depend on it: constraint "+
				deps[0][0]+" on table "+deps[0][1]).withDetail(db.keyFkDetail(def.Name, deps))
	}
	return nil
}

// executeCreateType analyzes and runs a CREATE TYPE (spec/design/composite.md): reject a duplicate
// type name (42710), resolve each field's type (a built-in scalar, or a previously-defined
// composite — 42704 if unknown; no self- or forward-reference), reject a duplicate field name
// (42701), then register the composite type in the catalog. Named composites only.
func (db *engine) executeCreateType(ct *createType) (outcome, error) {
	if err := checkReservedName("type", ct.Name); err != nil {
		return outcome{}, err
	}
	// The type namespace is shared by composite, enum, and domain types (enum.md §1, domain.md §1).
	if db.readSnap().typeNameTaken(ct.Name) {
		return outcome{}, newError(DuplicateObject, "type "+ct.Name+" already exists")
	}
	if ct.IsEnum {
		return db.executeCreateEnum(ct.Name, ct.EnumLabels)
	}
	fields := make([]compositeField, 0, len(ct.Fields))
	for _, f := range ct.Fields {
		for _, g := range fields {
			if g.Name == f.Name {
				return outcome{}, newError(DuplicateColumn, "attribute "+f.Name+" specified more than once")
			}
		}
		// A domain-typed field is its erased base plus the domain use (domain.md §2).
		erased, err := db.readSnap().eraseDecl(f.TypeName, f.TypeMod)
		if err != nil {
			return outcome{}, err
		}
		var fdomain *domainUse
		if erased != nil {
			f.TypeName, f.TypeMod = erased.TypeName, erased.TypeMod
			du := erased.Domain
			fdomain = &du
		}
		var fty dataType
		var fdecimal *decimalTypmod
		var fvarchar *uint32
		var ftemporal *temporalTypmod
		if base, ok := strings.CutSuffix(f.TypeName, "[]"); ok {
			// An array-typed field (spec/design/array.md §12 — the mirror of an array-of-composite
			// element). The element is a scalar or a previously-defined composite (element_type_code
			// 14 + name on disk); a nested-array element stays deferred (0A000), exactly as for an
			// array column. The declaration's typmod is the element's (array.md §13).
			var elem dataType
			if bt, ok := builtinTypeNamed(base); ok {
				elem = bt
			} else if ut, ok := db.readSnap().userType(base); ok {
				elem = ut
			} else {
				return outcome{}, newError(UndefinedObject, "type does not exist: "+base)
			}
			elem, tm, err := declArrayElem(elem, f.TypeMod)
			if err != nil {
				return outcome{}, err
			}
			fty, fdecimal, fvarchar, ftemporal = arrayT(elem), tm.Decimal, tm.VarcharLen, tm.Temporal
		} else if _, ok := builtinTypeNamed(f.TypeName); ok {
			bt, tm, err := resolveBuiltinDecl(f.TypeName, f.TypeMod)
			if err != nil {
				return outcome{}, err
			}
			fty, fdecimal, fvarchar, ftemporal = bt, tm.Decimal, tm.VarcharLen, tm.Temporal
		} else if rdesc, ok := rangeByName(f.TypeName); ok {
			// A range-typed field (spec/design/composite.md §3, format_version 41): the element is
			// carried inline like a range column's, and a range takes no typmod.
			if f.TypeMod != nil {
				return outcome{}, newError(FeatureNotSupported,
					"a type modifier on a range type is not supported")
			}
			fty = rangeT(rangeElemOf(rdesc).dataType())
		} else if ut, ok := db.readSnap().userType(f.TypeName); ok {
			// A composite or enum field (composite.md §3, enum.md §1); a host field's typmod is its
			// typmod_in's (host-types.md §2.5).
			if ht, ok, err := hostDeclType(ut, f.TypeMod); ok {
				if err != nil {
					return outcome{}, err
				}
				ut = ht
			} else if f.TypeMod != nil {
				return outcome{}, newError(FeatureNotSupported,
					"a type modifier is not supported for type "+f.TypeName)
			}
			fty = ut
		} else {
			return outcome{}, newError(UndefinedObject, "type does not exist: "+f.TypeName)
		}
		fields = append(fields, compositeField{Name: f.Name, Type: fty, Decimal: fdecimal, VarcharLen: fvarchar, Temporal: ftemporal, NotNull: f.NotNull, Domain: fdomain})
	}
	// Bound composite-type nesting depth (CLAUDE.md §13; cost.md §7b). A chain of CREATE TYPEs each
	// nesting the previous (`a`, `b AS (x a)`, …) builds unbounded depth across many cheap statements —
	// invisible to the per-statement input-size cap and the parser nesting counter — and every derived
	// recursive walk (codec, comparator, record_out/in, ResolveColType) recurses to this depth. Reject
	// at the producer so no over-deep type enters the catalog and every downstream walk stays
	// stack-safe. Fields reference only existing types (each already ≤ maxCompositeDepth), so this
	// depth computation's recursion is itself bounded.
	cache := make(map[string]int)
	maxField := 0
	for _, f := range fields {
		if d := db.readSnap().compositeTypeDepth(f.Type, cache); d > maxField {
			maxField = d
		}
	}
	if depth := 1 + maxField; depth > maxCompositeDepth {
		return outcome{}, newError(StatementTooComplex,
			fmt.Sprintf("composite type %s nesting depth %d exceeds the maximum of %d", ct.Name, depth, maxCompositeDepth))
	}
	db.working().putType(&compositeType{Name: ct.Name, Fields: fields})
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// executeDropType analyzes and runs a DROP TYPE (spec/design/composite.md §7). RESTRICT (the only
// behavior this slice): a missing type is 42704 unless IF EXISTS; if any table column or composite
// field still references the type, 2BP01; otherwise remove it from the catalog.
func (db *engine) executeDropType(dt *dropType) (outcome, error) {
	// DROP TYPE drops a domain too (PostgreSQL; domain.md §6).
	if db.readSnap().domain(dt.Name) != nil {
		return db.executeDropDomain(&dropDomain{Names: []string{dt.Name}, IfExists: dt.IfExists, Cascade: dt.Cascade})
	}
	ut, ok := db.readSnap().userType(dt.Name)
	if ok && ut.Host != nil {
		// A host type belongs to the environment, not the database (host-types.md §2).
		return outcome{}, newError(DependentObjectsStillExist, "cannot drop type "+dt.Name+" because it is registered by the host")
	}
	if !ok {
		if dt.IfExists {
			return outcome{Kind: outcomeStatement, Cost: 0}, nil
		}
		return outcome{}, newError(UndefinedObject, "type does not exist: "+dt.Name)
	}
	if dep, ok := db.compositeDependentAny(dt.Name); ok {
		// PostgreSQL's CASCADE would drop the column or field too: not supported (composite.md §7).
		// CASCADE drops only dependent views (views.md §6.1).
		if dt.Cascade {
			return outcome{}, newError(FeatureNotSupported,
				"DROP TYPE ... CASCADE of a type a column or field uses is not supported: "+dep)
		}
		return outcome{}, newError(DependentObjectsStillExist,
			"cannot drop type "+dt.Name+" because other objects depend on it: "+dep).withDetail(db.dropTypeDetail(dt.Name, nil))
	}
	// A stored expression that names the type in a cast or typed literal depends on it
	// (composite.md §7). CASCADE would drop the default, constraint, index, or column: 0A000.
	if dep, ok := db.storedExprTypeDependent(dt.Name, nil); ok {
		if dt.Cascade {
			return outcome{}, newError(FeatureNotSupported,
				"DROP TYPE ... CASCADE of a type a stored expression uses is not supported: "+dep)
		}
		return outcome{}, newError(DependentObjectsStillExist,
			"cannot drop type "+dt.Name+" because other objects depend on it: "+dep).withDetail(db.dropTypeDetail(dt.Name, nil))
	}
	// A function definition naming the type depends on it (builtin-registration.md D12 item 3):
	// 2BP01, or dropped with its users under CASCADE.
	if err := db.dropTypeFunctions(dt.Name, dt.Cascade); err != nil {
		return outcome{}, err
	}
	// A view that depends on the type blocks the drop under RESTRICT (2BP01); CASCADE drops it, with
	// every view that depends on it (views.md §6.1).
	views, err := db.dropDependentViews([]viewObject{{kind: viewDepType, name: dt.Name}}, dt.Cascade,
		func(d viewDep) string { return "type " + d.Name })
	if err != nil {
		return outcome{}, withDependentsDetail(err, func() string { return db.dropTypeDetail(dt.Name, nil) })
	}
	for _, name := range views {
		db.removeViewScoped(name)
	}
	if db.readSnap().enumType(dt.Name) != nil {
		db.working().removeEnum(dt.Name)
	} else {
		db.working().removeType(dt.Name)
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// executeCreateEnum runs CREATE TYPE name AS ENUM (labels…) (spec/design/enum.md §1): each label is
// at most 63 bytes (42602) and appears once (42710, checked in declaration order); the labels take
// the sort keys [0x80], after(…), … (§3).
func (db *engine) executeCreateEnum(name string, labels []string) (outcome, error) {
	seen := make(map[string]bool, len(labels))
	for _, l := range labels {
		if err := checkEnumLabel(l); err != nil {
			return outcome{}, err
		}
		if seen[l] {
			return outcome{}, newError(DuplicateObject, "enum label \""+l+"\" already exists")
		}
		seen[l] = true
	}
	db.working().putEnum(createEnumType(name, labels))
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// executeAlterType runs ALTER TYPE name ADD VALUE [IF NOT EXISTS] 'new' [BEFORE | AFTER 'existing']
// (spec/design/enum.md §1.1), checked in PostgreSQL's order: the type (42704 missing, 42809 not an
// enum), the label's length (42602), its existence (42710, or a silent no-op under IF NOT EXISTS),
// then the neighbor (22023). The new label's sort key lies strictly between its neighbors' (§3;
// 54000 past 255 bytes), so no stored row or key changes: only the type's catalog entry, and the
// resolved column types of the tables that use it.
func (db *engine) executeAlterType(at *alterType) (outcome, error) {
	done := outcome{Kind: outcomeStatement, Cost: 0}
	ut, ok := db.readSnap().userType(at.Name)
	if !ok && db.readSnap().domain(at.Name) != nil {
		return outcome{}, newError(WrongObjectType, "\""+at.Name+"\" is not an enum")
	}
	if !ok {
		return outcome{}, newError(UndefinedObject, "type \""+at.Name+"\" does not exist")
	}
	if ut.Comp != nil || ut.Host != nil {
		return outcome{}, newError(WrongObjectType, "\""+at.Name+"\" is not an enum")
	}
	et := db.readSnap().enumType(at.Name)
	if err := checkEnumLabel(at.Label); err != nil {
		return outcome{}, err
	}
	if et.byLabelText(at.Label) != nil {
		if at.IfNotExists {
			return done, nil
		}
		return outcome{}, newError(DuplicateObject, "enum label \""+at.Label+"\" already exists")
	}
	index := len(et.labels)
	if at.HasPosition {
		n := et.position(at.Neighbor)
		if n < 0 {
			return outcome{}, newError(InvalidParameterValue, "\""+at.Neighbor+"\" is not an existing enum label")
		}
		index = n
		if !at.Before {
			index = n + 1
		}
	}
	updated, err := et.withLabel(at.Label, index)
	if err != nil {
		return outcome{}, err
	}
	// A kernel that declares the enum's labels as its shape no longer matches it (D12 item 3).
	if err := db.checkEnumShapeUse(at.Name); err != nil {
		return outcome{}, err
	}
	db.working().putEnum(updated)
	// Every table whose columns use the type — main and session temp — re-resolves its stored column
	// types against the new label table, so its codec knows the new label.
	main := db.readSnap()
	types, enums := main.types, main.enums
	db.working().refreshEnumColumns(at.Name, types, enums)
	if len(db.tempSnap().tables) > 0 {
		db.tempWorking().refreshEnumColumns(at.Name, types, enums)
	}
	return done, nil
}

// executeCreateSequence analyzes and runs a CREATE SEQUENCE (spec/design/sequences.md). Resolve
// the option overrides against the INCREMENT sign's type defaults, validate the set (22023),
// reject a relation-namespace collision (42P07 unless IF NOT EXISTS), and register the sequence.
func (db *engine) executeCreateSequence(cs *createSequence) (outcome, error) {
	// The reservation is not a collision, so IF NOT EXISTS does not suppress it
	// (spec/design/introspection.md §4).
	if err := checkReservedName("sequence", cs.Name); err != nil {
		return outcome{}, err
	}
	if db.relationExists(cs.Name) {
		if cs.IfNotExists {
			return outcome{Kind: outcomeStatement, Cost: 0}, nil
		}
		return outcome{}, newError(DuplicateTable, "relation already exists: "+cs.Name)
	}
	if cs.Options.SequenceName != "" {
		return outcome{}, newError(SyntaxError, "invalid sequence option SEQUENCE NAME")
	}
	def, err := buildSequenceDef(cs.Name, cs.Options, nil)
	if err != nil {
		return outcome{}, err
	}
	db.working().putSequence(def)
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// executeDropSequence analyzes and runs a DROP SEQUENCE (spec/design/sequences.md §1).
// A missing sequence is 42P01 unless IF EXISTS; an owning identity or serial column, a column DEFAULT
// that names the sequence, or (under RESTRICT) a view blocks the drop with 2BP01. Every name resolves
// before any dependency is checked, and an identity column's sequence is refused before any other
// dependency, PostgreSQL's order; then the names are dropped left to right.
func (db *engine) executeDropSequence(ds *dropSequence) (outcome, error) {
	// A missing name is 42P01 even after a name the drop would refuse (PostgreSQL resolves the whole
	// list first, RemoveRelations).
	for _, name := range ds.Names {
		if db.sequence(name) == nil && !ds.IfExists {
			return outcome{}, newError(UndefinedTable, "sequence does not exist: "+name)
		}
	}
	for _, name := range ds.Names {
		if err := db.identitySequenceDropError(name); err != nil {
			return outcome{}, err
		}
	}
	for _, name := range ds.Names {
		// Missing → 42P01 (unless IF EXISTS; a name listed twice is gone the second time). An OWNED
		// (serial) sequence has a dependent — its column's default — so RESTRICT (the only mode this
		// slice; CASCADE 0A000) is 2BP01 (spec/design/sequences.md §12).
		seq := db.sequence(name)
		if seq == nil {
			if ds.IfExists {
				continue
			}
			return outcome{}, newError(UndefinedTable, "sequence does not exist: "+name)
		}
		if seq.OwnedBy != nil {
			if ds.Cascade {
				return outcome{}, newError(FeatureNotSupported, fmt.Sprintf(
					"DROP SEQUENCE ... CASCADE of the owned sequence %s is not supported", seq.Name))
			}
			// The owning table is always present (its own DROP TABLE would auto-drop this sequence
			// first), so the column name for the detail resolves. The scope-aware lkpTable finds an
			// owned TEMP sequence's temp owner (temp-tables.md §8).
			colName, tableName := "", seq.OwnedBy.Table
			if t, ok := db.lkpTable(seq.OwnedBy.Table); ok {
				tableName = t.Name
				if int(seq.OwnedBy.Column) < len(t.Columns) {
					colName = t.Columns[seq.OwnedBy.Column].Name
				}
			}
			return outcome{}, newError(DependentObjectsStillExist, fmt.Sprintf(
				"cannot drop sequence %s because other objects depend on it: default value for column %s of table %s depends on sequence %s",
				seq.Name, colName, tableName, seq.Name,
			)).withDetail(db.dropSequenceDetail(seq, true))
		}
		// A column DEFAULT that names the sequence depends on it (sequences.md §1): 2BP01, as in
		// PostgreSQL. Its CASCADE would drop the default too: not supported.
		dep, ok := db.readSnap().sequenceDefaultDependent(seq.Name)
		if !ok {
			dep, ok = db.tempSnap().sequenceDefaultDependent(seq.Name)
		}
		if ok {
			if ds.Cascade {
				return outcome{}, newError(FeatureNotSupported, fmt.Sprintf(
					"DROP SEQUENCE ... CASCADE of a sequence a column default uses is not supported: %s", dep))
			}
			return outcome{}, newError(DependentObjectsStillExist, fmt.Sprintf(
				"cannot drop sequence %s because other objects depend on it: %s depends on sequence %s",
				seq.Name, dep, seq.Name)).withDetail(db.dropSequenceDetail(seq, true))
		}
		// A view that depends on the sequence blocks the drop under RESTRICT (2BP01); CASCADE drops
		// it, with every view that depends on it (views.md §6.1).
		views, err := db.dropDependentViews([]viewObject{{kind: viewDepSequence, name: name}}, ds.Cascade,
			func(d viewDep) string { return "sequence " + d.Name })
		if err != nil {
			return outcome{}, withDependentsDetail(err, func() string { return db.dropSequenceDetail(seq, true) })
		}
		for _, view := range views {
			db.removeViewScoped(view)
		}
		// Not owned: remove from whichever scope owns it (a temp sequence is always owned, so this
		// routed path is reached only for a plain persistent sequence — temp-tables.md §8).
		db.removeSequenceRouted(name)
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// identitySequenceDropError is the 2BP01 for dropping name when it is an identity column's sequence,
// else nil. The sequence is internal to its column, so PostgreSQL refuses the drop as soon as it
// finds it, even under CASCADE: "cannot drop sequence s because column c of table t requires it",
// with the Hint "You can drop column c of table t instead." and no Detail (findDependentObjects;
// error-fields.md §11.9).
func (db *engine) identitySequenceDropError(name string) error {
	seq := db.sequence(name)
	if seq == nil || seq.OwnedBy == nil {
		return nil
	}
	// The scope-aware lkpTable finds an owned TEMP sequence's temp owner (temp-tables.md §8).
	t, ok := db.lkpTable(seq.OwnedBy.Table)
	ci := int(seq.OwnedBy.Column)
	if !ok || ci >= len(t.Columns) || t.Columns[ci].Identity == nil {
		return nil
	}
	seqDesc := "sequence " + quoteIdentifier(seq.Name)
	columnDesc := db.depColumnDesc(t, ci)
	return newError(DependentObjectsStillExist, "cannot drop "+seqDesc+" because "+columnDesc+" requires it").
		hinted(dropColumnInsteadHint(columnDesc))
}

// executeAlterSequence analyzes and runs an ALTER SEQUENCE [IF EXISTS] s <action>
// (spec/design/sequences.md §4/§15). A missing sequence is 42P01 unless IF EXISTS (then a no-op).
// The option form re-edits the definition (PG init_params, isInit=false — only written options
// change, the counter preserved unless RESTART); RENAME TO moves the catalog key. Touches no session
// state (currval/lastval unchanged). A catalog write (the write path, transactional, §5).
func (db *engine) executeAlterSequence(as *alterSequence) (outcome, error) {
	snapDef := db.sequence(as.Name)
	if snapDef == nil {
		if as.IfExists {
			return outcome{Kind: outcomeStatement, Cost: 0}, nil
		}
		return outcome{}, newError(UndefinedTable, "relation does not exist: "+as.Name)
	}
	existing := *snapDef
	if as.RenameTo != "" {
		if err := db.alterSequenceRename(&existing, as.RenameTo); err != nil {
			return outcome{}, err
		}
	} else {
		// AS type on ALTER is 0A000 — the value type is not persisted (sequences.md §14.4), so the
		// original type for re-deriving a default bound is gone.
		if as.Options.DataType != "" {
			return outcome{}, newError(FeatureNotSupported, "ALTER SEQUENCE ... AS type is not supported")
		}
		if as.Options.SequenceName != "" {
			return outcome{}, newError(SyntaxError, "invalid sequence option SEQUENCE NAME")
		}
		newDef, err := applySeqAlter(&existing, as.Options, as.Restart, seqBigInt)
		if err != nil {
			return outcome{}, err
		}
		db.putSequenceRouted(newDef)
	}
	return outcome{Kind: outcomeStatement, Cost: 0}, nil
}

// alterSequenceRename implements ALTER SEQUENCE s RENAME TO s2 (spec/design/sequences.md §15.3): a
// collision with any relation — including s itself — is 42P07; otherwise move the entry to the new
// key. For an OWNED sequence, the owning column's DEFAULT nextval('s') text is rewritten in place to
// nextval('s2') (the rows survive — not via putTable) so a later INSERT still advances the renamed
// sequence (jed resolves the sequence by name, unlike PG's OID reference).
func (db *engine) alterSequenceRename(existing *sequenceDef, newName string) error {
	if err := checkReservedName("sequence", newName); err != nil {
		return err
	}
	if db.relationExists(newName) {
		return newError(DuplicateTable, "relation already exists: "+newName)
	}
	if existing.OwnedBy != nil {
		exprText := nextvalDefaultText(newName)
		expr, err := parseExpression(exprText)
		if err != nil {
			return err
		}
		// Route to the owner's scope so a renamed owned TEMP sequence rewrites its column default in
		// the temp snapshot (temp-tables.md §8).
		db.setColumnDefaultExprRouted(existing.OwnedBy.Table,
			int(existing.OwnedBy.Column), &defaultExprDef{ExprText: exprText, Expr: expr})
	}
	// The views that name the sequence keep naming it (views.md §7.2).
	if err := db.renameSequenceInViews(existing.Name, newName); err != nil {
		return err
	}
	// So do the table and view column defaults that name it (sequences.md §15.3).
	db.renameSequenceInDefaults(existing.Name, newName)
	// Capture the owning scope BEFORE the remove: after dropping the old key the new name is in no
	// scope, so a post-remove route would wrongly default to the main image (temp-tables.md §8).
	isTemp := db.isTempSequence(existing.Name)
	def := *existing
	def.Name = newName
	var w *snapshot
	if isTemp {
		db.session.tx.tempDirty = true
		w = db.session.tx.tempWorking
	} else {
		w = db.working()
	}
	w.removeSequence(existing.Name)
	w.putSequence(&def)
	return nil
}

// renameSequenceInDefaults rewrites every table and view column DEFAULT, persistent and session
// temporary, that names sequence old in a constant nextval / currval / setval argument to name new
// (renameSequenceInDefault).
func (db *engine) renameSequenceInDefaults(old, new string) {
	for _, temp := range []bool{false, true} {
		snap := db.readSnap()
		if temp {
			snap = db.tempSnap()
		}
		tableKeys := make([]string, 0, len(snap.tables))
		for k := range snap.tables {
			tableKeys = append(tableKeys, k)
		}
		sort.Strings(tableKeys)
		for _, tk := range tableKeys {
			for i, c := range snap.tables[tk].Columns {
				if de := renameSequenceInDefault(c.DefaultExpr, old, new); de != nil {
					db.setColumnDefaultExprRouted(tk, i, de)
				}
			}
		}
		viewKeys := make([]string, 0, len(snap.views))
		for k := range snap.views {
			viewKeys = append(viewKeys, k)
		}
		sort.Strings(viewKeys)
		for _, vk := range viewKeys {
			view := snap.views[vk]
			var defaults []*defaultExprDef
			for i, d := range view.Defaults {
				if de := renameSequenceInDefault(d, old, new); de != nil {
					if defaults == nil {
						defaults = append([]*defaultExprDef(nil), view.Defaults...)
					}
					defaults[i] = de
				}
			}
			if defaults != nil {
				updated := *view
				updated.Defaults = defaults
				db.putViewScoped(&updated, temp)
			}
		}
	}
}

// nextvalDefaultText is the canonical expression text of an owned sequence's generated
// DEFAULT nextval('<seq>'): the sequence name rendered by grammar.md §3's quoting rule inside the
// string — bare when a plain lowercase identifier, else "…" — so the text argument parses back to
// exactly that name (sequences.md §12).
func nextvalDefaultText(seqName string) string {
	return "nextval ( '" + strings.ReplaceAll(quoteIdentifier(seqName), "'", "''") + "' )"
}

// castDefault is the default def cast to the type (typeName, tm): its text is the canonical token
// rendering of the cast (format.md "Check-expression text"), as a DEFAULT written that way stores it.
func castDefault(def *defaultExprDef, typeName string, tm *typeMod) (*defaultExprDef, error) {
	tokens, err := lex("CAST ( " + def.ExprText + " AS " + typeNameSQL(typeName, tm) + " )")
	if err != nil {
		return nil, err
	}
	cast := exprNode{Kind: exprCast, Cast: &castExpr{Inner: def.Expr, TypeName: typeName, TypeMod: tm}}
	return &defaultExprDef{ExprText: renderTokens(tokens[:len(tokens)-1]), Expr: cast}, nil
}

// isBareNullDefault reports whether a column DEFAULT is the bare NULL literal: on a composite-, array-
// or range-typed column it is the same as no default (PostgreSQL's AddRelationNewConstraints stores no
// default for a NULL constant), so it records nothing (composite.md §12).
func isBareNullDefault(def *defaultDef) bool {
	return def.Expr.Kind == exprLiteral && def.Expr.Literal != nil && def.Expr.Literal.Kind == literalNull
}

// userTypeTypmodErr is the error for a type modifier on a database or host type: 0A000, as for a
// built-in type that takes none (layout-classes.md §13.1).
func userTypeTypmodErr(ut dataType, name string) error {
	return newError(FeatureNotSupported, "a type modifier is not supported for type "+name)
}
