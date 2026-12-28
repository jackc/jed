package jed

// White-box tests for the prepared-statement plan cache (spec/design/api.md §2.4). A prepared
// statement caches its resolved scan plan and reuses it across executes while its exact estimator
// inputs remain unchanged. The behavior is invisible to the conformance corpus (which never reuses a plan
// across statements), and the interesting properties are internal — that a hit
// reuses the exact plan (not re-plans), that reuse is cost-identical, that DDL invalidates, that a
// foldable subquery / precompiled-regex / temp plan is never cached, and that a plan first executed inside a
// transaction is not cached from the uncommitted working set — so they live here, not in the corpus
// (CLAUDE.md §10).

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
)

// drainQ runs a prepared query with params on session s (a statement is standalone — the handle
// supplies the session, api.md §2.4), fully drains it, and returns the rows as an int matrix
// (every column read via Value.Int — the tests use integer columns) plus the final accrued cost.
func drainQ(t *testing.T, s *Session, stmt *PreparedStatement, params ...Value) ([][]int64, int64) {
	t.Helper()
	rows, err := s.queryStmt(stmt.ast, params, &stmt.sc, &stmt.ic)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var out [][]int64
	for rows.Next() {
		src := rows.Row()
		row := make([]int64, len(src))
		for i, v := range src {
			row[i] = v.num
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	return out, rows.Cost()
}

func planCacheRowsEq(got [][]int64, want [][]int64) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if len(got[i]) != len(want[i]) {
			return false
		}
		for j := range got[i] {
			if got[i][j] != want[i][j] {
				return false
			}
		}
	}
	return true
}

// cachedExplain renders the exact physical plan held by stmt's cache. Public EXPLAIN performs a
// fresh planning pass, so this white-box helper is what lets P2 compare a refilled cached plan with
// an independently fresh prepared plan rather than merely comparing their executions.
func cachedExplain(t *testing.T, s *Session, stmt *PreparedStatement) [][]Value {
	t.Helper()
	entry := stmt.sc.p.Load()
	if entry == nil {
		t.Fatal("expected cached plan")
	}
	var r explainRender
	if err := s.engine.renderSelectPlan(&r, entry.sp, 0); err != nil {
		t.Fatalf("render cached plan: %v", err)
	}
	return r.rows
}

func seedOrders(t *testing.T, db *Session, n int) {
	t.Helper()
	mustExec(t, db, "CREATE TABLE orders (id i32 PRIMARY KEY, amount i32)")
	for i := 1; i <= n; i++ {
		mustExec(t, db, fmt.Sprintf("INSERT INTO orders VALUES (%d, %d)", i, i*100))
	}
}

// A point lookup fills the cache on the first execute and REUSES the exact plan (same pointer) on
// later executes — no re-plan — and reuse is cost-identical (the regex-cost-drift guard: if a plan
// with per-execution mutable cost state were cached, the 2nd execute would report a different cost).
func TestPlanCachePointLookupReuses(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	seedOrders(t, db, 5)
	stmt, err := db.Prepare("SELECT id, amount FROM orders WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}

	// Execute 1 (MISS): plans and fills the cache.
	r1, cost1 := drainQ(t, db, stmt, IntValue(3))
	entry := stmt.sc.p.Load()
	if entry == nil {
		t.Fatal("expected the cache to fill on the first cacheable execute")
	}
	sp := entry.sp
	if !planCacheRowsEq(r1, [][]int64{{3, 300}}) {
		t.Fatalf("execute 1 rows = %v", r1)
	}

	// Execute 2 (HIT, same param): the exact cached plan is reused (pointer unchanged) and cost is
	// identical to the fresh plan.
	r2, cost2 := drainQ(t, db, stmt, IntValue(3))
	if c := stmt.sc.p.Load(); c == nil || c.sp != sp {
		t.Fatal("plan pointer changed on a cache hit — statement re-planned")
	}
	if cost2 != cost1 {
		t.Fatalf("cache-hit cost = %d, want %d (reuse must be cost-identical)", cost2, cost1)
	}
	if !planCacheRowsEq(r2, [][]int64{{3, 300}}) {
		t.Fatalf("execute 2 rows = %v", r2)
	}

	// Execute 3 (HIT, different param): plan still reused, params still bound per execute.
	r3, _ := drainQ(t, db, stmt, IntValue(5))
	if c := stmt.sc.p.Load(); c == nil || c.sp != sp {
		t.Fatal("plan pointer changed on a param-only change")
	}
	if !planCacheRowsEq(r3, [][]int64{{5, 500}}) {
		t.Fatalf("execute 3 rows = %v", r3)
	}

	// A no-match param still binds correctly against the cached plan.
	r4, _ := drainQ(t, db, stmt, IntValue(999))
	if len(r4) != 0 {
		t.Fatalf("execute 4 (no match) rows = %v", r4)
	}
}

func TestInsertCacheEstimatorRevisionDoesNotInvalidate(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	mustExec(t, s, "CREATE TABLE ins (id i32 PRIMARY KEY, v i32)")
	stmt, err := s.Prepare("INSERT INTO ins VALUES ($1, $2) RETURNING id, v")
	if err != nil {
		t.Fatal(err)
	}
	first, err := prepOutcome(s, stmt, []Value{IntValue(1), IntValue(10)})
	if err != nil {
		t.Fatal(err)
	}
	entry := stmt.ic.p.Load()
	if entry == nil {
		t.Fatal("expected INSERT cache fill")
	}
	plan := entry.plan
	second, err := prepOutcome(s, stmt, []Value{IntValue(2), IntValue(20)})
	if err != nil {
		t.Fatal(err)
	}
	if got := stmt.ic.p.Load(); got == nil || got.plan != plan {
		t.Fatal("successful INSERT estimator revision caused a re-plan")
	}
	if first.Cost != second.Cost {
		t.Fatalf("cache-hit cost = %d, want %d", second.Cost, first.Cost)
	}
	if len(second.Rows) != 1 || second.Rows[0][0].num != 2 || second.Rows[0][1].num != 20 {
		t.Fatalf("second rows = %v", second.Rows)
	}
}

func TestInsertCacheFillsInRowOnlyTransaction(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	stmt, err := s.Prepare("INSERT INTO t VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.beginBlockCtx(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(s, stmt, []Value{IntValue(1), IntValue(10)}); err != nil {
		t.Fatal(err)
	}
	entry := stmt.ic.p.Load()
	if entry == nil {
		t.Fatal("first INSERT in a row-only transaction did not fill")
	}
	if _, err := prepOutcome(s, stmt, []Value{IntValue(2), IntValue(20)}); err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan != entry.plan {
		t.Fatal("second INSERT in transaction did not hit")
	}
	if err := s.rollbackBlock(); err != nil {
		t.Fatal(err)
	}
}

func TestInsertCacheEligibilityExcludesMutableAndComplexShapes(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, note text)")

	rx, err := s.Prepare("INSERT INTO t VALUES ($1, $2) RETURNING note ~ 'a'")
	if err != nil {
		t.Fatal(err)
	}
	first, err := prepOutcome(s, rx, []Value{IntValue(1), TextValue("abc")})
	if err != nil {
		t.Fatal(err)
	}
	second, err := prepOutcome(s, rx, []Value{IntValue(2), TextValue("abd")})
	if err != nil {
		t.Fatal(err)
	}
	if rx.ic.p.Load() != nil || first.Cost != second.Cost {
		t.Fatal("precompiled-regex RETURNING must re-resolve with identical per-execute cost")
	}

	subquery, err := s.Prepare("INSERT INTO t VALUES ($1, $2) RETURNING (SELECT max(id) FROM t)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(s, subquery, []Value{IntValue(3), TextValue("x")}); err != nil {
		t.Fatal(err)
	}
	if subquery.ic.p.Load() != nil {
		t.Fatal("RETURNING subquery plan must not cache")
	}

	for _, sql := range []string{
		"INSERT INTO t SELECT 4, 'select'",
		"INSERT INTO t VALUES (4, 'conflict') ON CONFLICT DO NOTHING",
	} {
		stmt, err := s.Prepare(sql)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := prepOutcome(s, stmt, nil); err != nil {
			t.Fatal(err)
		}
		if stmt.ic.p.Load() != nil {
			t.Fatalf("ineligible shape cached: %s", sql)
		}
	}
}

// A VALUES expression slot without a subquery caches with the plan; reuse rebinds params and is
// result- and cost-identical (grammar.md §16).
func TestInsertCacheReusesValuesExpressions(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	stmt, err := s.Prepare("INSERT INTO t VALUES ($1, $2 * 10 + 1) RETURNING v")
	if err != nil {
		t.Fatal(err)
	}
	first, err := prepOutcome(s, stmt, []Value{IntValue(1), IntValue(2)})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Rows) != 1 || first.Rows[0][0].num != 21 {
		t.Fatalf("first rows = %v", first.Rows)
	}
	entry := stmt.ic.p.Load()
	if entry == nil {
		t.Fatal("expected INSERT cache fill")
	}
	second, err := prepOutcome(s, stmt, []Value{IntValue(2), IntValue(3)})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Rows) != 1 || second.Rows[0][0].num != 31 {
		t.Fatalf("second rows = %v", second.Rows)
	}
	if got := stmt.ic.p.Load(); got == nil || got.plan != entry.plan {
		t.Fatal("expression INSERT re-planned")
	}
	if second.Cost != first.Cost {
		t.Fatalf("cache-hit cost = %d, want %d", second.Cost, first.Cost)
	}
}

// A VALUES subquery folds against each execution's snapshot, so the plan is never cached and every
// execute re-reads the table.
func TestInsertValuesSubqueryIsNotCached(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	mustExec(t, s, "INSERT INTO t VALUES (1, 0)")
	stmt, err := s.Prepare("INSERT INTO t VALUES ((SELECT max(id) FROM t) + 1, $1) RETURNING id")
	if err != nil {
		t.Fatal(err)
	}
	first, err := prepOutcome(s, stmt, []Value{IntValue(10)})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Rows) != 1 || first.Rows[0][0].num != 2 {
		t.Fatalf("first rows = %v", first.Rows)
	}
	if stmt.ic.p.Load() != nil {
		t.Fatal("VALUES subquery plan must not cache")
	}
	second, err := prepOutcome(s, stmt, []Value{IntValue(20)})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Rows) != 1 || second.Rows[0][0].num != 3 {
		t.Fatalf("second rows = %v", second.Rows)
	}
}

func TestInsertCacheInvalidationIdentities(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	stmt, err := s.Prepare("INSERT INTO t VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(s, stmt, []Value{IntValue(1), IntValue(10)}); err != nil {
		t.Fatal(err)
	}
	plan := stmt.ic.p.Load().plan

	mustExec(t, s, "CREATE TABLE unrelated (id i32 PRIMARY KEY)")
	if _, err := prepOutcome(s, stmt, []Value{IntValue(2), IntValue(20)}); err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan == plan {
		t.Fatal("documented conservative unrelated-DDL miss did not occur")
	}
	plan = stmt.ic.p.Load().plan
	mustExec(t, s, "CREATE INDEX t_v_idx ON t (v)")
	if _, err := prepOutcome(s, stmt, []Value{IntValue(3), IntValue(30)}); err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan == plan {
		t.Fatal("index DDL did not invalidate")
	}
	plan = stmt.ic.p.Load().plan

	if err := s.beginBlockCtx(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, "DROP INDEX t_v_idx")
	if _, err := prepOutcome(s, stmt, []Value{IntValue(4), IntValue(40)}); err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan != plan {
		t.Fatal("working DDL execution replaced the committed cache entry")
	}
	if err := s.rollbackBlock(); err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(s, stmt, []Value{IntValue(5), IntValue(50)}); err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan != plan {
		t.Fatal("rollback did not restore the old cache hit")
	}

	mustExec(t, s, "DROP TABLE t")
	mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	if _, err := prepOutcome(s, stmt, []Value{IntValue(9), IntValue(90)}); err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan == plan {
		t.Fatal("DROP/CREATE served a stale target plan")
	}

	other := mustSession(memDB(), SessionOptions{})
	mustExec(t, other, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	beforeOther := stmt.ic.p.Load().plan
	if _, err := prepOutcome(other, stmt, []Value{IntValue(1), IntValue(100)}); err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan == beforeOther {
		t.Fatal("cross-database false hit")
	}

	base := memDB()
	if err := base.Attach(context.Background(), "aux", AttachMemory(), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	attachedSession := mustSession(base, SessionOptions{})
	mustExec(t, attachedSession, "CREATE TABLE aux.t (id i32 PRIMARY KEY, v i32)")
	attached, err := base.Prepare("INSERT INTO aux.t VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(attachedSession, attached, []Value{IntValue(1), IntValue(10)}); err != nil {
		t.Fatal(err)
	}
	attachedPlan := attached.ic.p.Load().plan
	if err := base.Detach("aux"); err != nil {
		t.Fatal(err)
	}
	if err := base.Attach(context.Background(), "aux", AttachMemory(), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, attachedSession, "CREATE TABLE aux.t (id i32 PRIMARY KEY, v i32)")
	if _, err := prepOutcome(attachedSession, attached, []Value{IntValue(2), IntValue(20)}); err != nil {
		t.Fatal(err)
	}
	if attached.ic.p.Load().plan == attachedPlan {
		t.Fatal("re-attached database false hit")
	}

	shadowed := memDB()
	b := mustSession(shadowed, SessionOptions{})
	mustExec(t, b, "CREATE TEMP TABLE t (id i32 PRIMARY KEY, v i32)")
	a := mustSession(shadowed, SessionOptions{})
	mustExec(t, a, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	shadowStmt, err := shadowed.Prepare("INSERT INTO t VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(a, shadowStmt, []Value{IntValue(1), IntValue(10)}); err != nil {
		t.Fatal(err)
	}
	persistentPlan := shadowStmt.ic.p.Load().plan
	if _, err := prepOutcome(b, shadowStmt, []Value{IntValue(1), IntValue(111)}); err != nil {
		t.Fatal(err)
	}
	if shadowStmt.ic.p.Load().plan != persistentPlan {
		t.Fatal("temp execution replaced the persistent entry")
	}
	if _, err := prepOutcome(a, shadowStmt, []Value{IntValue(2), IntValue(20)}); err != nil {
		t.Fatal(err)
	}
	if shadowStmt.ic.p.Load().plan != persistentPlan {
		t.Fatal("temp shadow poisoned the old hit")
	}
}

func TestInsertCacheRechecksPrivilegeAndReadOnly(t *testing.T) {
	t.Parallel()
	base := memDB()
	writer := mustSession(base, SessionOptions{})
	mustExec(t, writer, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	stmt, err := base.Prepare("INSERT INTO t VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(writer, stmt, []Value{IntValue(1), IntValue(10)}); err != nil {
		t.Fatal(err)
	}
	plan := stmt.ic.p.Load().plan
	readOnlyPrivileges := PrivSetEmpty.With(PrivSelect)
	restricted := mustSession(base, SessionOptions{DefaultPrivileges: &readOnlyPrivileges})
	if _, err := prepOutcome(restricted, stmt, []Value{IntValue(2), IntValue(20)}); sessCode(t, err) != "42501" {
		t.Fatalf("cached INSERT privilege gate = %v, want 42501", err)
	}
	if stmt.ic.p.Load().plan != plan {
		t.Fatal("failed privilege gate changed cache")
	}
	if err := writer.beginBlockCtx(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(writer, stmt, []Value{IntValue(2), IntValue(20)}); sessCode(t, err) != "25006" {
		t.Fatalf("cached INSERT read-only gate = %v, want 25006", err)
	}
	_ = writer.rollbackBlock()
	if stmt.ic.p.Load().plan != plan {
		t.Fatal("failed read-only gate changed cache")
	}
}

func TestInsertCacheCollationUpgradeInvalidates(t *testing.T) {
	env := loadFixtureBundle(t)
	base := memDBIn(env)
	s := mustSession(base, SessionOptions{})
	mustExec(t, s, `CREATE TABLE t (id i32 PRIMARY KEY, x text COLLATE "unicode")`)
	stmt, err := base.Prepare("INSERT INTO t VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(s, stmt, []Value{IntValue(1), TextValue("a")}); err != nil {
		t.Fatal(err)
	}
	plan := stmt.ic.p.Load().plan
	loaded := env.collation("unicode")
	skewed := *loaded
	skewed.UnicodeVersion = "0.0.0"
	s.engine.committed.collations["unicode"] = &skewed
	if n, err := s.UpgradeCollations(context.Background()); err != nil || n != 1 {
		t.Fatalf("upgrade = (%d, %v), want (1, nil)", n, err)
	}
	if _, err := prepOutcome(s, stmt, []Value{IntValue(2), TextValue("b")}); err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan == plan {
		t.Fatal("collation upgrade retained stale resolved collation identities")
	}
}

func TestInsertCacheHitMatchesFreshResolution(t *testing.T) {
	t.Parallel()
	cachedDB := mustSession(memDB(), SessionOptions{})
	freshDB := mustSession(memDB(), SessionOptions{})
	for _, s := range []*Session{cachedDB, freshDB} {
		mustExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, v i32 CHECK (v > 0), note text DEFAULT 'x')")
		mustExec(t, s, "CREATE UNIQUE INDEX t_v_idx ON t (v)")
	}
	stmt, err := cachedDB.Prepare("INSERT INTO t (id, v) VALUES ($1, $2) RETURNING id, note")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepOutcome(cachedDB, stmt, []Value{IntValue(1), IntValue(10)}); err != nil {
		t.Fatal(err)
	}
	if _, err := queryOutcome(freshDB, "INSERT INTO t (id, v) VALUES (1, 10) RETURNING id, note", nil); err != nil {
		t.Fatal(err)
	}
	plan := stmt.ic.p.Load().plan
	hit, err := prepOutcome(cachedDB, stmt, []Value{IntValue(2), IntValue(20)})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := queryOutcome(freshDB, "INSERT INTO t (id, v) VALUES (2, 20) RETURNING id, note", nil)
	if err != nil {
		t.Fatal(err)
	}
	if stmt.ic.p.Load().plan != plan || !reflect.DeepEqual(hit.Rows, fresh.Rows) || hit.Cost != fresh.Cost {
		t.Fatalf("hit/fresh differ: rows=%v/%v cost=%d/%d", hit.Rows, fresh.Rows, hit.Cost, fresh.Cost)
	}
	cachedImage, err := cachedDB.toImage(8192, 1)
	if err != nil {
		t.Fatal(err)
	}
	freshImage, err := freshDB.toImage(8192, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cachedImage, freshImage) {
		t.Fatal("cache hit and fresh resolution produced different tree bytes")
	}
	_, hitErr := prepOutcome(cachedDB, stmt, []Value{IntValue(2), IntValue(20)})
	_, freshErr := queryOutcome(freshDB, "INSERT INTO t (id, v) VALUES (2, 20) RETURNING id, note", nil)
	if sessCode(t, hitErr) != sessCode(t, freshErr) || hitErr.Error() != freshErr.Error() {
		t.Fatalf("hit/fresh errors differ: %v / %v", hitErr, freshErr)
	}
}

func TestInsertCacheConcurrentSessions(t *testing.T) {
	base := memDB()
	seed := mustSession(base, SessionOptions{})
	mustExec(t, seed, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	stmt, err := base.Prepare("INSERT INTO t VALUES ($1, $2)")
	if err != nil {
		t.Fatal(err)
	}
	const goroutines, iterations = 8, 40
	errCh := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			s := mustSession(base, SessionOptions{})
			defer s.Close()
			for i := 0; i < iterations; i++ {
				id := int64(g*iterations + i + 1)
				if _, err := prepOutcome(s, stmt, []Value{IntValue(id), IntValue(id)}); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if stmt.ic.p.Load() == nil {
		t.Fatal("concurrent fills left cache empty")
	}
}

// P2 estimator-input validity is relation-scoped for row statistics: mutating an unrelated table
// keeps the exact cached plan, while mutating a referenced table forces a fresh plan. The refilled
// plan's rows and actual cost must equal an independently fresh prepared statement.
func TestPlanCacheEstimatorRevisionRelevantAndUnrelated(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TABLE a (id i32 PRIMARY KEY, v i32)")
	mustExec(t, db, "CREATE TABLE b (id i32 PRIMARY KEY, v i32)")
	mustExec(t, db, "INSERT INTO a VALUES (1, 10)")
	mustExec(t, db, "INSERT INTO b VALUES (1, 10)")
	stmt, err := db.Prepare("SELECT id FROM a WHERE v = $1")
	if err != nil {
		t.Fatal(err)
	}

	if _, _ = drainQ(t, db, stmt, IntValue(10)); stmt.sc.p.Load() == nil {
		t.Fatal("expected fill")
	}
	first := stmt.sc.p.Load()
	firstPlan := first.sp
	firstRevision := first.inputs[0].revision

	mustExec(t, db, "INSERT INTO b VALUES (2, 20)")
	if _, _ = drainQ(t, db, stmt, IntValue(10)); stmt.sc.p.Load().sp != firstPlan {
		t.Fatal("an unrelated table row-count change invalidated the plan")
	}

	// Return a's count to its prior value before executing again. Revision identity, not count
	// equality, must still force a re-plan because structure/future statistics may differ.
	mustExec(t, db, "INSERT INTO a VALUES (2, 20)")
	mustExec(t, db, "DELETE FROM a WHERE id = 2")
	gotRows, gotCost := drainQ(t, db, stmt, IntValue(10))
	refilled := stmt.sc.p.Load()
	if refilled.sp == firstPlan || refilled.inputs[0].revision == firstRevision {
		t.Fatal("a referenced relation mutation did not invalidate the estimator signature")
	}
	fresh, err := db.Prepare("SELECT id FROM a WHERE v = $1")
	if err != nil {
		t.Fatal(err)
	}
	freshRows, freshCost := drainQ(t, db, fresh, IntValue(10))
	if !planCacheRowsEq(gotRows, freshRows) || gotCost != freshCost {
		t.Fatalf("refilled vs fresh = rows %v/%v cost %d/%d", gotRows, freshRows, gotCost, freshCost)
	}
	if got, want := cachedExplain(t, db, stmt), cachedExplain(t, db, fresh); !reflect.DeepEqual(got, want) {
		t.Fatalf("refilled vs fresh EXPLAIN = %v / %v", got, want)
	}

	// A zero-row disposition preserves both the statistics and the cached plan.
	beforeNoop := stmt.sc.p.Load().sp
	mustExec(t, db, "INSERT INTO a VALUES (1, 99) ON CONFLICT DO NOTHING")
	if _, _ = drainQ(t, db, stmt, IntValue(10)); stmt.sc.p.Load().sp != beforeNoop {
		t.Fatal("ON CONFLICT DO NOTHING invalidated an unchanged target")
	}
	for _, step := range []struct {
		sql   string
		param int64
	}{
		{"UPDATE a SET v = 11 WHERE id = 1", 11},
		{"INSERT INTO a SELECT 2, 20", 11},
		{"INSERT INTO a VALUES (1, 12) ON CONFLICT (id) DO UPDATE SET v = excluded.v", 12},
		{"DELETE FROM a WHERE id = 2", 12},
	} {
		before := stmt.sc.p.Load().sp
		mustExec(t, db, step.sql)
		if _, _ = drainQ(t, db, stmt, IntValue(step.param)); stmt.sc.p.Load().sp == before {
			t.Fatalf("row mutation did not invalidate: %s", step.sql)
		}
	}
}

func TestPlanCacheAnalyzeInvalidatesOnlyRelevantRelation(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TABLE a (id i32 PRIMARY KEY, v i32)")
	mustExec(t, db, "CREATE INDEX a_v_idx ON a (v)")
	mustExec(t, db, "INSERT INTO a VALUES (1,0),(2,0),(3,0),(4,0),(5,0),(6,0),(7,0),(8,0),(9,1),(10,NULL)")
	mustExec(t, db, "CREATE TABLE b (id i32 PRIMARY KEY, v i32)")
	mustExec(t, db, "INSERT INTO b VALUES (1, 1)")
	stmt, err := db.Prepare("SELECT id FROM a WHERE v = 0")
	if err != nil {
		t.Fatal(err)
	}
	drainQ(t, db, stmt)
	initial := stmt.sc.p.Load().sp

	mustExec(t, db, "ANALYZE b")
	drainQ(t, db, stmt)
	if stmt.sc.p.Load().sp != initial {
		t.Fatal("ANALYZE of an unrelated relation invalidated the plan")
	}

	mustExec(t, db, "ANALYZE a (v)")
	rows, cost := drainQ(t, db, stmt)
	if stmt.sc.p.Load().sp == initial {
		t.Fatal("ANALYZE of the referenced relation did not invalidate the plan")
	}
	fresh, err := db.Prepare("SELECT id FROM a WHERE v = 0")
	if err != nil {
		t.Fatal(err)
	}
	freshRows, freshCost := drainQ(t, db, fresh)
	if !planCacheRowsEq(rows, freshRows) || cost != freshCost {
		t.Fatalf("refilled vs fresh = rows %v/%v cost %d/%d", rows, freshRows, cost, freshCost)
	}
	if got, want := cachedExplain(t, db, stmt), cachedExplain(t, db, fresh); !reflect.DeepEqual(got, want) {
		t.Fatalf("refilled vs fresh EXPLAIN = %v / %v", got, want)
	}
}

// A working transaction receives its own revision token, but cannot overwrite a committed cache
// entry. Rollback restores the committed token, so the original plan becomes a hit again.
func TestPlanCacheEstimatorRevisionRollback(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 10)")
	stmt, err := db.Prepare("SELECT id FROM t WHERE v = $1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _ = drainQ(t, db, stmt, IntValue(10)); stmt.sc.p.Load() == nil {
		t.Fatal("expected fill")
	}
	committed := stmt.sc.p.Load()
	if err := db.beginBlockCtx(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO t VALUES (2, 10)")
	inTx, _ := drainQ(t, db, stmt, IntValue(10))
	if !planCacheRowsEq(inTx, [][]int64{{1}, {2}}) {
		t.Fatalf("in-tx rows = %v", inTx)
	}
	if stmt.sc.p.Load() != committed {
		t.Fatal("working-transaction statistics populated the committed cache slot")
	}
	if err := db.rollbackBlock(); err != nil {
		t.Fatal(err)
	}
	after, _ := drainQ(t, db, stmt, IntValue(10))
	if !planCacheRowsEq(after, [][]int64{{1}}) || stmt.sc.p.Load() != committed {
		t.Fatalf("rollback did not restore the committed cache hit: rows=%v", after)
	}
}

// An attachment contributes its own identity/generation/revision. Main-database changes do not
// invalidate an attachment-only plan; a row mutation in the referenced attachment does.
func TestPlanCacheAttachmentEstimatorSignature(t *testing.T) {
	t.Parallel()
	base := memDB()
	if err := base.Attach(context.Background(), "aux", AttachMemory(), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	db := mustSession(base, SessionOptions{})
	mustExec(t, db, "CREATE TABLE aux.t (id i32 PRIMARY KEY, v i32)")
	mustExec(t, db, "INSERT INTO aux.t VALUES (1, 10)")
	stmt, err := base.Prepare("SELECT id FROM aux.t WHERE v = $1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _ = drainQ(t, db, stmt, IntValue(10)); stmt.sc.p.Load() == nil {
		t.Fatal("expected attachment plan fill")
	}
	firstPlan := stmt.sc.p.Load().sp
	mustExec(t, db, "CREATE TABLE local_only (id i32 PRIMARY KEY)")
	if _, _ = drainQ(t, db, stmt, IntValue(10)); stmt.sc.p.Load().sp != firstPlan {
		t.Fatal("main catalog change invalidated an attachment-only plan")
	}
	mustExec(t, db, "INSERT INTO aux.t VALUES (2, 10)")
	rows, cost := drainQ(t, db, stmt, IntValue(10))
	if stmt.sc.p.Load().sp == firstPlan {
		t.Fatal("attachment row-count change did not invalidate its plan")
	}
	fresh, err := base.Prepare("SELECT id FROM aux.t WHERE v = $1")
	if err != nil {
		t.Fatal(err)
	}
	freshRows, freshCost := drainQ(t, db, fresh, IntValue(10))
	if !planCacheRowsEq(rows, freshRows) || cost != freshCost {
		t.Fatalf("attachment refilled vs fresh = rows %v/%v cost %d/%d", rows, freshRows, cost, freshCost)
	}

	// Replacing an attachment with a new database at the same name must not alias even when its
	// catalog generation and table shape happen to match the old database.
	old := stmt.sc.p.Load()
	if err := base.Detach("aux"); err != nil {
		t.Fatal(err)
	}
	if err := base.Attach(context.Background(), "aux", AttachMemory(), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "CREATE TABLE aux.t (id i32 PRIMARY KEY, v i32)")
	mustExec(t, db, "INSERT INTO aux.t VALUES (9, 10), (10, 10)")
	replacedRows, _ := drainQ(t, db, stmt, IntValue(10))
	replaced := stmt.sc.p.Load()
	if replaced.inputs[0].database == old.inputs[0].database || replaced.sp == old.sp {
		t.Fatal("detach/reattach falsely reused the prior attachment identity")
	}
	if !planCacheRowsEq(replacedRows, [][]int64{{9}, {10}}) {
		t.Fatalf("reattached rows = %v", replacedRows)
	}
}

// DROP INDEX bumps the catalog generation on a table that survives, so the next execute re-plans and
// falls back from the (now-gone) index lookup to a full scan — a stale cached index plan would try to
// use a dropped index. Exercises the removeIndex catGen bump.
func TestPlanCacheDropIndexInvalidation(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32)")
	for i := 1; i <= 50; i++ {
		mustExec(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, %d)", i, i))
	}
	mustExec(t, db, "CREATE INDEX t_a ON t (a)")
	stmt, err := db.Prepare("SELECT id FROM t WHERE a = $1")
	if err != nil {
		t.Fatal(err)
	}

	rIdx, costIdx := drainQ(t, db, stmt, IntValue(25)) // index lookup
	if !planCacheRowsEq(rIdx, [][]int64{{25}}) {
		t.Fatalf("index rows = %v", rIdx)
	}
	entry := stmt.sc.p.Load()
	if entry == nil {
		t.Fatal("expected fill")
	}
	gen1 := entry.inputs[0].catGen

	mustExec(t, db, "DROP INDEX t_a")
	rScan, costScan := drainQ(t, db, stmt, IntValue(25)) // re-plan → full scan
	if !planCacheRowsEq(rScan, [][]int64{{25}}) {
		t.Fatalf("rows after DROP INDEX = %v", rScan)
	}
	if costScan <= costIdx {
		t.Fatalf("expected full scan costlier than index after DROP INDEX: scan=%d idx=%d "+
			"(stale index plan served?)", costScan, costIdx)
	}
	if c := stmt.sc.p.Load(); c != nil && c.inputs[0].catGen == gen1 {
		t.Fatal("catGen did not advance after DROP INDEX — plan cache would serve a stale plan")
	}
}

// DROP + re-CREATE with a different shape must re-plan (the rollback-collision guard's positive case:
// under fill-only-from-committed the new committed generation differs).
func TestPlanCacheDropCreateInvalidation(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 10)")
	stmt, err := db.Prepare("SELECT * FROM t WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}

	r1, _ := drainQ(t, db, stmt, IntValue(1))
	if len(r1[0]) != 2 {
		t.Fatalf("before = %v", r1)
	}

	mustExec(t, db, "DROP TABLE t")
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, c i32)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 10, 20)")

	r2, _ := drainQ(t, db, stmt, IntValue(1))
	if len(r2) != 1 || len(r2[0]) != 3 || r2[0][2] != 20 {
		t.Fatalf("after DROP/CREATE = %v, want one 3-column row {1,10,20}", r2)
	}
}

// CREATE INDEX between executes invalidates the cached full-scan plan; the re-plan picks up the new
// secondary index (cheaper cost), proving the invalidation actually forces a fresh plan.
func TestPlanCacheIndexInvalidation(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32)")
	for i := 1; i <= 50; i++ {
		mustExec(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, %d)", i, i))
	}
	stmt, err := db.Prepare("SELECT id FROM t WHERE a = $1")
	if err != nil {
		t.Fatal(err)
	}

	rScan, costScan := drainQ(t, db, stmt, IntValue(25))
	if !planCacheRowsEq(rScan, [][]int64{{25}}) {
		t.Fatalf("full-scan rows = %v", rScan)
	}

	mustExec(t, db, "CREATE INDEX t_a ON t (a)")
	rIdx, costIdx := drainQ(t, db, stmt, IntValue(25))
	if !planCacheRowsEq(rIdx, [][]int64{{25}}) {
		t.Fatalf("index rows = %v", rIdx)
	}
	if costIdx >= costScan {
		t.Fatalf("expected index lookup cheaper than full scan after CREATE INDEX: idx=%d scan=%d "+
			"(cached full-scan plan served?)", costIdx, costScan)
	}
}

// A plan containing an uncorrelated subquery or a precompiled (constant-pattern) regex is never
// cached — reusing it would bake in one execution's folded params / under-charge the regex compile.
func TestPlanCacheNonCacheable(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, note text)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 'abc'), (2, 'xyz'), (3, 'abd')")

	// Constant-pattern regex → precompiled program → uncacheable. Re-planned each execute, so the
	// regex_compile cost is charged every time and the two executes are cost-identical (this would
	// FAIL if the regex plan were wrongly cached: the 2nd execute would skip the compile charge).
	rx, err := db.Prepare("SELECT id FROM t WHERE note ~ 'ab'")
	if err != nil {
		t.Fatal(err)
	}
	got, c1 := drainQ(t, db, rx)
	if rx.sc.p.Load() != nil {
		t.Fatal("a precompiled-regex plan must not be cached")
	}
	if !planCacheRowsEq(got, [][]int64{{1}, {3}}) {
		t.Fatalf("regex rows = %v", got)
	}
	_, c2 := drainQ(t, db, rx)
	if c1 != c2 {
		t.Fatalf("regex cost drift across executes: %d vs %d (regex plan wrongly cached?)", c1, c2)
	}

	// Uncorrelated subquery → uncacheable.
	sq, err := db.Prepare("SELECT id FROM t WHERE id = (SELECT max(id) FROM t)")
	if err != nil {
		t.Fatal(err)
	}
	sr, _ := drainQ(t, db, sq)
	if sq.sc.p.Load() != nil {
		t.Fatal("a subquery plan must not be cached")
	}
	if !planCacheRowsEq(sr, [][]int64{{3}}) {
		t.Fatalf("subquery rows = %v", sr)
	}
}

// Fill-only-from-committed: a plan first executed INSIDE an open transaction reads the uncommitted
// working set, so it must not be cached (else a rolled-back DDL generation could later alias a
// different committed catalog). After the transaction commits, the autocommit execute reads committed
// and caches normally.
func TestPlanCacheFillOnlyFromCommitted(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 10)")
	stmt, err := db.Prepare("SELECT * FROM t WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}

	if err := db.beginBlockCtx(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	inTx, _ := drainQ(t, db, stmt, IntValue(1))
	if !planCacheRowsEq(inTx, [][]int64{{1, 10}}) {
		t.Fatalf("in-tx rows = %v", inTx)
	}
	if stmt.sc.p.Load() != nil {
		t.Fatal("a plan first executed inside a transaction must not be cached (fill-only-from-committed)")
	}
	if err := db.commitBlock(); err != nil {
		t.Fatal(err)
	}

	// Now autocommit (reads committed) fills the cache.
	if _, _ = drainQ(t, db, stmt, IntValue(1)); stmt.sc.p.Load() == nil {
		t.Fatal("expected the cache to fill on a committed-state execute after the transaction")
	}
}

// A statement is a standalone value: a plan filled on one session is REUSED (same plan pointer, same
// cost) by a different session over the same Database — the cache is keyed on the shared core's
// committed catalog generation, not on the session that happened to fill it.
func TestPlanCacheSharedAcrossSessions(t *testing.T) {
	base := memDB()
	sA := mustSession(base, SessionOptions{})
	defer sA.Close()
	seedOrders(t, sA, 5)
	stmt, err := base.Prepare("SELECT id, amount FROM orders WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}

	rA, costA := drainQ(t, sA, stmt, IntValue(3))
	entry := stmt.sc.p.Load()
	if entry == nil {
		t.Fatal("expected fill on session A")
	}
	if !planCacheRowsEq(rA, [][]int64{{3, 300}}) {
		t.Fatalf("session A rows = %v", rA)
	}

	sB := mustSession(base, SessionOptions{})
	defer sB.Close()
	rB, costB := drainQ(t, sB, stmt, IntValue(3))
	if c := stmt.sc.p.Load(); c == nil || c.sp != entry.sp {
		t.Fatal("session B re-planned — the cached plan must be shared across sessions of one Database")
	}
	if costB != costA {
		t.Fatalf("cross-session cache-hit cost = %d, want %d (reuse must be cost-identical)", costB, costA)
	}
	if !planCacheRowsEq(rB, [][]int64{{3, 300}}) {
		t.Fatalf("session B rows = %v", rB)
	}
}

// A statement executed against a DIFFERENT Database must not falsely hit: catGen is only monotonic
// within one core, so two databases can share a generation number with different schemas. The entry's
// core identity forces a re-plan against the other database (and the refill re-keys to it).
func TestPlanCacheDistinctDatabasesNoFalseHit(t *testing.T) {
	db1 := mustSession(memDB(), SessionOptions{})
	db2 := mustSession(memDB(), SessionOptions{})
	// One CREATE each → both cores sit at the SAME catalog generation with different table shapes.
	mustExec(t, db1, "CREATE TABLE t (id i32 PRIMARY KEY, a i32)")
	mustExec(t, db2, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
	mustExec(t, db1, "INSERT INTO t VALUES (1, 10)")
	mustExec(t, db2, "INSERT INTO t VALUES (1, 10, 20)")

	stmt, err := db1.Prepare("SELECT * FROM t WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}
	r1, _ := drainQ(t, db1, stmt, IntValue(1))
	if len(r1) != 1 || len(r1[0]) != 2 {
		t.Fatalf("db1 rows = %v, want one 2-column row", r1)
	}
	if stmt.sc.p.Load() == nil {
		t.Fatal("expected fill on db1")
	}

	// Same catGen, different core: a false hit would serve db1's 2-column plan against db2.
	r2, _ := drainQ(t, db2, stmt, IntValue(1))
	if len(r2) != 1 || len(r2[0]) != 3 || r2[0][2] != 20 {
		t.Fatalf("db2 rows = %v, want one 3-column row {1,10,20} (stale cross-database plan served?)", r2)
	}
}

// A plan cached where a relation name is persistent must not be served on a session whose
// session-local temp table shadows that name — the temp domain is invisible to the committed catGen
// the cache is keyed on, so the hit path re-checks the plan's relations against the executing
// session's temp catalog (planTouchesTemp) and re-plans.
func TestPlanCacheTempShadowReplans(t *testing.T) {
	base := memDB()
	// Session B creates its temp table FIRST (a temp name may not shadow an existing persistent
	// table, but a later persistent CREATE in another session cannot see B's temp domain).
	sB := mustSession(base, SessionOptions{})
	defer sB.Close()
	mustExec(t, sB, "CREATE TEMP TABLE t (id i32 PRIMARY KEY, v i32)")
	mustExec(t, sB, "INSERT INTO t VALUES (1, 111)")

	sA := mustSession(base, SessionOptions{})
	defer sA.Close()
	mustExec(t, sA, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i32)")
	mustExec(t, sA, "INSERT INTO t VALUES (1, 10, 20)")

	stmt, err := base.Prepare("SELECT * FROM t WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}
	rA, _ := drainQ(t, sA, stmt, IntValue(1))
	if len(rA) != 1 || len(rA[0]) != 3 {
		t.Fatalf("persistent rows = %v, want one 3-column row", rA)
	}
	if stmt.sc.p.Load() == nil {
		t.Fatal("expected fill on the persistent session")
	}

	// Session B: same core, same catGen — but t resolves temp-first there. The cached persistent
	// plan must not be served; the re-plan reads B's temp table (and is not cached: temp plans never
	// fill).
	rB, _ := drainQ(t, sB, stmt, IntValue(1))
	if len(rB) != 1 || len(rB[0]) != 2 || rB[0][1] != 111 {
		t.Fatalf("temp-shadowed rows = %v, want one 2-column row {1,111} (stale persistent plan served?)", rB)
	}

	// And back on A the persistent plan still serves (B's run did not poison the cache).
	rA2, _ := drainQ(t, sA, stmt, IntValue(1))
	if len(rA2) != 1 || len(rA2[0]) != 3 {
		t.Fatalf("persistent rows after temp run = %v", rA2)
	}
}

// One statement, many goroutines, each on its own session: the atomic cache slot makes concurrent
// fill/hit safe (run under -race in CI), and every execute sees correct rows.
func TestPlanCacheConcurrentSessions(t *testing.T) {
	base := memDB()
	seed := mustSession(base, SessionOptions{})
	seedOrders(t, seed, 10)
	seed.Close()
	stmt, err := base.Prepare("SELECT id, amount FROM orders WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}

	const goroutines, iters = 8, 100
	errs := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := mustSession(base, SessionOptions{})
			defer s.Close()
			for i := 0; i < iters; i++ {
				id := int64(i%10) + 1
				var gotID, gotAmount int64
				row := s.QueryRowPrepared(context.Background(), stmt, id)
				if err := row.Scan(&gotID, &gotAmount); err != nil {
					errs <- fmt.Errorf("scan: %w", err)
					return
				}
				if gotID != id || gotAmount != id*100 {
					errs <- fmt.Errorf("row = (%d,%d), want (%d,%d)", gotID, gotAmount, id, id*100)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestWithCache(t *testing.T) {
	base := memDB()
	shadow := mustSession(base, SessionOptions{})
	defer shadow.Close()
	mustExec(t, shadow, "CREATE TEMP TABLE orders(id i32 PRIMARY KEY,amount i32)")
	mustExec(t, shadow, "INSERT INTO orders VALUES (1,50)")
	s := mustSession(base, SessionOptions{MaxCost: 100000, LifetimeMaxCost: 1000000})
	defer s.Close()
	seedOrders(t, s, 3)
	stmt, err := s.Prepare("WITH a AS (SELECT id, amount FROM orders) SELECT sum(amount) FROM a")
	if err != nil {
		t.Fatal(err)
	}
	want, cost := drainQ(t, s, stmt)
	entry := stmt.sc.with.Load()
	if entry == nil {
		t.Fatal("missing prepared WITH plan")
	}
	got, cost2 := drainQ(t, s, stmt)
	if entry != stmt.sc.with.Load() || !reflect.DeepEqual(want, got) || cost != cost2 {
		t.Fatal("WITH hit changed plan, result or cost")
	}
	mustExec(t, s, "INSERT INTO orders VALUES (4,400)")
	got, _ = drainQ(t, s, stmt)
	if entry == stmt.sc.with.Load() || got[0][0] != 1000 {
		t.Fatalf("stale WITH result %v", got)
	}
	got, _ = drainQ(t, shadow, stmt)
	if got[0][0] != 50 {
		t.Fatalf("ignored temp shadow %v", got)
	}
}

// The corpus checks results, but cannot observe statement reuse or share
// one prepared statement across sessions with distinct name resolution.
func TestPlanCacheCorrelatedIndexProbes(t *testing.T) {
	base := memDB()
	defer base.Close()
	opts := SessionOptions{MaxCost: 250000, LifetimeMaxCost: 10000000, CapturePlan: true, CapturePaths: true}
	shadow := mustSession(base, opts)
	defer shadow.Close()
	mustExec(t, shadow, "CREATE TEMP TABLE b (id bigint PRIMARY KEY, flag bigint)")
	s := mustSession(base, opts)
	defer s.Close()
	for _, sql := range []string{
		"CREATE TABLE p (id bigint PRIMARY KEY)",
		"CREATE TABLE d (pid bigint, target bigint)",
		"CREATE TABLE b (id bigint PRIMARY KEY, flag bigint)",
		"INSERT INTO p VALUES (1),(2),(3)",
		"INSERT INTO d VALUES (1,1),(1,2),(2,3)",
		"INSERT INTO d SELECT g+100,g FROM generate_series(1,1024) g",
		"INSERT INTO b SELECT g,g%2 FROM generate_series(1,1024) g",
		"CREATE INDEX d_pid ON d (pid)",
	} {
		mustExec(t, s, sql)
	}
	const joined = "EXISTS (SELECT 1 FROM d JOIN b ON b.id=d.target WHERE d.pid=p.id AND b.flag=1)"
	const count = "(SELECT count(*) FROM d WHERE d.pid=p.id)"
	const query = "SELECT p.id FROM p WHERE " + joined + " AND " + count + ">1 ORDER BY p.id LIMIT 10"
	prepare := func(sql string) *PreparedStatement {
		t.Helper()
		stmt, err := base.Prepare(sql)
		if err != nil {
			t.Fatal(err)
		}
		return stmt
	}
	stmt := prepare(query)
	check := func(sess *Session, want [][]int64) {
		t.Helper()
		rows, cost := drainQ(t, sess, stmt)
		fresh, freshCost := drainQ(t, sess, prepare(query))
		if !planCacheRowsEq(rows, want) || !planCacheRowsEq(rows, fresh) || cost != freshCost {
			t.Fatalf("cached %v cost %d, fresh %v cost %d, want %v", rows, cost, fresh, freshCost, want)
		}
	}
	check(s, [][]int64{{1}})
	entry := stmt.sc.p.Load()
	if entry == nil || len(entry.inputs) != 4 {
		t.Fatal("expected parent, driver, target and count input")
	}
	check(s, [][]int64{{1}})
	if stmt.sc.p.Load() != entry {
		t.Fatal("indexed probes replanned")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reader := mustSession(base, opts)
			defer reader.Close()
			for range 8 {
				got, _ := drainQ(t, reader, stmt)
				if !planCacheRowsEq(got, [][]int64{{1}}) {
					t.Errorf("shared probe rows %v", got)
				}
			}
		}()
	}
	wg.Wait()
	check(shadow, nil)
	if stmt.sc.p.Load() != entry {
		t.Fatal("temp shadow replaced committed plan")
	}
	mustExec(t, s, "UPDATE b SET flag=0 WHERE id=1")
	check(s, nil)
	if stmt.sc.p.Load() == entry {
		t.Fatal("target update did not invalidate probe")
	}
	entry = stmt.sc.p.Load()
	mustExec(t, s, "INSERT INTO d VALUES (2,1)")
	check(s, [][]int64{{2}})
	if stmt.sc.p.Load() == entry {
		t.Fatal("driver update did not invalidate probe")
	}
	for _, sql := range []string{
		"SELECT (SELECT 1) FROM p WHERE " + joined + " LIMIT 10",
		"SELECT p.id FROM p WHERE " + joined + " AND (SELECT count(*) FROM d WHERE pid=1)>0 LIMIT 10",
		"SELECT p.id FROM p WHERE (SELECT count(*) FROM d WHERE pid=p.id AND target=(SELECT 1))>0 LIMIT 10",
	} {
		other := prepare(sql)
		drainQ(t, s, other)
		if other.sc.p.Load() != nil {
			t.Fatalf("cached mutable body in %s", sql)
		}
	}
}
