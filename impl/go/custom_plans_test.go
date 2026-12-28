package jed

// Parameter-sensitive ("custom") plans (spec/design/estimator.md §6.1). That a bound statement plans,
// estimates, and costs exactly like its literal twin is pinned for every core by the shared corpus
// (suites/params/custom_plans.test). These white-box tests pin the plan cache: a value-blind statement
// keeps one cached plan, a sensitive one re-plans as its value moves between statistics classes, a
// memo hit equals fresh planning, and the cache is safe under concurrent sessions.

import (
	"reflect"
	"sync"
	"testing"
)

// runValues runs sql ad hoc (no statement cache) with params, fully drained: (rows, final cost).
func runValues(t *testing.T, s *Session, sql string, params ...Value) ([][]Value, int64) {
	t.Helper()
	stmt, err := s.Prepare(sql)
	if err != nil {
		t.Fatalf("prepare %s: %v", sql, err)
	}
	return drainValues(t, s, stmt, nil, params...)
}

// drainValues runs a prepared statement (through its cache when sc is non-nil), fully drained.
func drainValues(t *testing.T, s *Session, stmt *PreparedStatement, sc *stmtCache, params ...Value) ([][]Value, int64) {
	t.Helper()
	rows, err := s.queryStmt(stmt.ast, params, sc, nil)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var out [][]Value
	for rows.Next() {
		out = append(out, append([]Value(nil), rows.Row()...))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	return out, rows.Cost()
}

// seedItems: 1000 items, cat is 1 for nine rows in ten (an MCV) and unique otherwise; tags holds the
// common tag 'a' on every row and the rare tag 'r<i>' on one. Both are indexed and analyzed.
func seedItems(t *testing.T, s *Session) {
	t.Helper()
	mustExec(t, s, "CREATE TABLE items (id i32 PRIMARY KEY, cat i32, tags text[])")
	mustExec(t, s, "INSERT INTO items SELECT CAST(g AS i32), "+
		"CAST(CASE WHEN g % 10 = 0 THEN g ELSE 1 END AS i32), "+
		"ARRAY['a', 'r' || CAST(g AS text)] FROM generate_series(1, 1000) AS g")
	mustExec(t, s, "CREATE INDEX items_cat ON items (cat)")
	mustExec(t, s, "CREATE INDEX items_tags ON items USING gin (tags)")
	mustExec(t, s, "ANALYZE items")
}

func TestCustomPlanKeyLookupPlannedOnce(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	seedItems(t, s)
	stmt, err := s.Prepare("SELECT cat FROM items WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}
	_, c1 := drainValues(t, s, stmt, &stmt.sc, IntValue(5))
	entry := stmt.sc.p.Load()
	if entry == nil || entry.sensitive {
		t.Fatal("a full-key equality is value-blind and cached")
	}
	r2, c2 := drainValues(t, s, stmt, &stmt.sc, IntValue(900))
	if len(r2) != 1 || r2[0][0].num != 900 || c2 != c1 {
		t.Fatalf("second lookup: %v cost %d (first %d)", r2, c2, c1)
	}
	if stmt.sc.p.Load() != entry {
		t.Fatal("the value-blind plan is reused")
	}
	// A NULL binding takes its own custom plan (a known NULL proves no row) without disturbing the
	// cached one.
	r3, _ := drainValues(t, s, stmt, &stmt.sc, NullValue())
	if len(r3) != 0 || stmt.sc.p.Load() != entry {
		t.Fatalf("NULL lookup: %v", r3)
	}
}

func TestCustomPlanSensitiveReplansAndMemoizes(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	seedItems(t, s)
	stmt, err := s.Prepare("SELECT id FROM items WHERE cat = $1")
	if err != nil {
		t.Fatal(err)
	}
	commonRows, commonCost := drainValues(t, s, stmt, &stmt.sc, IntValue(1))
	entry := stmt.sc.p.Load()
	if len(commonRows) != 900 || entry == nil || !entry.sensitive || entry.memo.len() != 1 {
		t.Fatalf("common: %d rows, entry %+v", len(commonRows), entry)
	}
	rareRows, rareCost := drainValues(t, s, stmt, &stmt.sc, IntValue(70))
	if len(rareRows) != 1 || entry.memo.len() != 2 {
		t.Fatalf("rare: %v, memo %d", rareRows, entry.memo.len())
	}
	if _, c := runValues(t, s, "SELECT id FROM items WHERE cat = 1"); c != commonCost {
		t.Fatalf("common cost %d, literal %d", commonCost, c)
	}
	if _, c := runValues(t, s, "SELECT id FROM items WHERE cat = 70"); c != rareCost {
		t.Fatalf("rare cost %d, literal %d", rareCost, c)
	}
	// A memo hit equals fresh planning.
	againRows, againCost := drainValues(t, s, stmt, &stmt.sc, IntValue(70))
	if !reflect.DeepEqual(againRows, rareRows) || againCost != rareCost || entry.memo.len() != 2 {
		t.Fatal("a memo hit equals fresh planning and adds nothing")
	}
	for v := int64(0); v < 20; v++ {
		drainValues(t, s, stmt, &stmt.sc, IntValue(1000+v))
	}
	if entry.memo.len() > planMemoCapacity {
		t.Fatal("the memo is bounded")
	}
	// A relevant estimator-input change replaces the entry and its memo.
	mustExec(t, s, "INSERT INTO items VALUES (5000, 70, ARRAY['a'])")
	after, _ := drainValues(t, s, stmt, &stmt.sc, IntValue(70))
	if len(after) != 2 || stmt.sc.p.Load() == entry || stmt.sc.p.Load().memo.len() != 1 {
		t.Fatal("the refreshed entry starts a new memo")
	}
}

// The classification's soundness (estimator.md §6.1, "never the reverse"): a statement classified
// value-blind has one plan for every non-NULL binding, so its unbound EXPLAIN equals its EXPLAIN with
// values, estimates included.
func TestCustomPlanValueBlindClassificationIsSound(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	seedItems(t, s)
	mustExec(t, s, "CREATE TABLE t2 (id i32 PRIMARY KEY, v i32, w text)")
	mustExec(t, s, "INSERT INTO t2 SELECT CAST(g AS i32), CAST(g % 7 AS i32), CAST(g AS text) FROM generate_series(1, 50) AS g")
	mustExec(t, s, "CREATE INDEX t2_v ON t2 (v)")
	yes, no := true, false
	cases := []struct {
		sql    string
		params []Value
		expect *bool
	}{
		{"SELECT cat FROM items WHERE id = $1", []Value{IntValue(5)}, &no},
		{"SELECT id FROM items WHERE cat = $1", []Value{IntValue(70)}, &yes},
		{"SELECT id FROM items WHERE id > $1", []Value{IntValue(990)}, &yes},
		{"SELECT count(*) FROM items i JOIN items j ON i.id = j.cat WHERE i.id = $1", []Value{IntValue(70)}, nil},
		{"SELECT * FROM t2 WHERE v = $1", []Value{IntValue(3)}, &no},
		{"SELECT * FROM t2 WHERE v > $1", []Value{IntValue(3)}, &no},
		{"SELECT * FROM t2 WHERE v > $1 AND v < $2", []Value{IntValue(5), IntValue(1)}, &yes},
		{"SELECT * FROM t2 WHERE w = $1 OR v = $2", []Value{TextValue("4"), IntValue(2)}, nil},
		{"SELECT * FROM t2 WHERE id = $1 AND v = $2", []Value{IntValue(4), IntValue(4)}, nil},
		{"SELECT * FROM t2 WHERE v = $1 OR v = $2", []Value{IntValue(4), IntValue(4)}, nil},
		{"SELECT CAST($1 AS i32) + id FROM t2 WHERE id = 3", []Value{IntValue(9)}, &no},
		{"SELECT * FROM t2 WHERE v = 2 AND $1 = TRUE", []Value{BoolValue(false)}, &yes},
		{"SELECT * FROM t2 WHERE v BETWEEN $1 AND $2", []Value{IntValue(2), IntValue(3)}, nil},
	}
	for _, c := range cases {
		stmt, err := s.Prepare(c.sql)
		if err != nil {
			t.Fatal(err)
		}
		drainValues(t, s, stmt, &stmt.sc, c.params...)
		entry := stmt.sc.p.Load()
		if entry == nil {
			t.Fatalf("%s: no cache entry", c.sql)
		}
		if c.expect != nil && entry.sensitive != *c.expect {
			t.Fatalf("classification of %s: %v", c.sql, entry.sensitive)
		}
		if !entry.sensitive {
			unbound, _ := runValues(t, s, "EXPLAIN "+c.sql)
			bound, _ := runValues(t, s, "EXPLAIN "+c.sql, c.params...)
			if !reflect.DeepEqual(unbound, bound) {
				t.Fatalf("%s is classified value-blind:\n%v\n%v", c.sql, unbound, bound)
			}
		}
	}
}

// A parameter-sensitive statement shared by goroutines on separate sessions: each execution gets its
// own custom plan's rows while the shared memo fills concurrently (run under -race).
func TestCustomPlanSensitiveConcurrent(t *testing.T) {
	t.Parallel()
	db := memDB()
	s := mustSession(db, SessionOptions{})
	seedItems(t, s)
	stmt, err := s.Prepare("SELECT id FROM items WHERE cat = $1")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			sess := mustSession(db, SessionOptions{})
			for i := 0; i < 40; i++ {
				v, want := int64(1), 900
				if (g+i)%2 == 0 {
					v, want = int64(10*(1+(g+i)%12)), 1
				}
				rows, err := sess.queryStmt(stmt.ast, []Value{IntValue(v)}, &stmt.sc, nil)
				if err != nil {
					t.Error(err)
					return
				}
				n := 0
				for rows.Next() {
					n++
				}
				if err := rows.Err(); err != nil || n != want {
					t.Errorf("cat = %d: %d rows (%v), want %d", v, n, err, want)
				}
				rows.Close()
			}
		}(g)
	}
	wg.Wait()
}

// A LIMIT / OFFSET count parameter is read at plan time (grammar.md §9), so it makes the statement
// parameter-sensitive: a prepared statement run with different counts never reuses a plan planned for
// another count, and a memo hit returns the rows of its own binding.
func TestCustomPlanLimitOffsetParameterIsSensitive(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	seedItems(t, s)
	stmt, err := s.Prepare("SELECT id FROM items ORDER BY id LIMIT $1 OFFSET $2")
	if err != nil {
		t.Fatal(err)
	}
	ids := func(rows [][]Value) []int64 {
		out := []int64{}
		for _, r := range rows {
			out = append(out, r[0].num)
		}
		return out
	}
	for range 2 {
		if r, _ := drainValues(t, s, stmt, &stmt.sc, IntValue(2), IntValue(0)); !reflect.DeepEqual(ids(r), []int64{1, 2}) {
			t.Fatalf("LIMIT 2: %v", ids(r))
		}
		if r, _ := drainValues(t, s, stmt, &stmt.sc, IntValue(3), IntValue(10)); !reflect.DeepEqual(ids(r), []int64{11, 12, 13}) {
			t.Fatalf("LIMIT 3 OFFSET 10: %v", ids(r))
		}
		if r, _ := drainValues(t, s, stmt, &stmt.sc, NullValue(), IntValue(998)); !reflect.DeepEqual(ids(r), []int64{999, 1000}) {
			t.Fatalf("LIMIT NULL OFFSET 998: %v", ids(r))
		}
	}
	if entry := stmt.sc.p.Load(); entry == nil || !entry.sensitive {
		t.Fatal("a count parameter makes the statement sensitive")
	}
	rows, err := s.queryStmt(stmt.ast, []Value{IntValue(-1), IntValue(0)}, &stmt.sc, nil)
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	if ee, ok := err.(*EngineError); !ok || ee.Code() != "2201W" {
		t.Fatalf("negative LIMIT: %v", err)
	}
}

// The partial-index prover reads a parameter premise only when the predicate mentions its operand
// (indexes.md §9.1, estimator.md §6.1): a key lookup on a table with a partial index stays
// value-blind, while a premise on the predicate's column makes the statement sensitive and each
// value plans its own proof.
func TestCustomPlanPartialIndexProverReadsParameters(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	mustExec(t, s, "CREATE TABLE pp (id i32 PRIMARY KEY, amt i32, n i32)")
	mustExec(t, s, "INSERT INTO pp SELECT g, g % 50 - 10, g % 37 FROM generate_series(1, 400) AS g")
	mustExec(t, s, "INSERT INTO pp SELECT g, NULL, NULL FROM generate_series(1001, 3000) AS g")
	mustExec(t, s, "ANALYZE pp")
	mustExec(t, s, "CREATE INDEX pp_amt_pos ON pp (n) WHERE amt > 0")
	lookup, err := s.Prepare("SELECT amt FROM pp WHERE id = $1")
	if err != nil {
		t.Fatal(err)
	}
	drainValues(t, s, lookup, &lookup.sc, IntValue(5))
	if entry := lookup.sc.p.Load(); entry == nil || entry.sensitive {
		t.Fatal("no predicate mentions id: value-blind")
	}
	stmt, err := s.Prepare("SELECT id FROM pp WHERE amt > $1 AND n = 7")
	if err != nil {
		t.Fatal(err)
	}
	implied, impliedCost := drainValues(t, s, stmt, &stmt.sc, IntValue(30))
	if entry := stmt.sc.p.Load(); entry == nil || !entry.sensitive {
		t.Fatal("the prover read $1: sensitive")
	}
	notImplied, fullCost := drainValues(t, s, stmt, &stmt.sc, IntValue(-5))
	if rows, c := runValues(t, s, "SELECT id FROM pp WHERE amt > 30 AND n = 7"); !reflect.DeepEqual(rows, implied) || c != impliedCost {
		t.Fatalf("implied: %v cost %d, literal %v cost %d", implied, impliedCost, rows, c)
	}
	if rows, c := runValues(t, s, "SELECT id FROM pp WHERE amt > -5 AND n = 7"); !reflect.DeepEqual(rows, notImplied) || c != fullCost {
		t.Fatalf("not implied: %v cost %d, literal %v cost %d", notImplied, fullCost, rows, c)
	}
	if impliedCost >= fullCost {
		t.Fatalf("only the implied value uses the index: %d vs %d", impliedCost, fullCost)
	}
}

// A subquery in a prepared INSERT ... VALUES slot plans with each execution's bound value
// (estimator.md §6.1): every run costs what its literal twin does, whichever value ran before it.
func TestCustomPlanInsertValuesSlotSubquery(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{})
	seedItems(t, s)
	mustExec(t, s, "CREATE TABLE picked (id i32 PRIMARY KEY)")
	stmt, err := s.Prepare("INSERT INTO picked VALUES ((SELECT min(id) FROM items WHERE cat = $1))")
	if err != nil {
		t.Fatal(err)
	}
	literal := func(v string) int64 {
		mustExec(t, s, "DELETE FROM picked")
		_, c := runValues(t, s, "INSERT INTO picked VALUES ((SELECT min(id) FROM items WHERE cat = "+v+"))")
		mustExec(t, s, "DELETE FROM picked")
		return c
	}
	common, rare := literal("1"), literal("70")
	if common == rare {
		t.Fatalf("the two values should plan differently: %d", common)
	}
	for range 2 {
		for _, c := range []struct {
			v    int64
			want int64
		}{{1, common}, {70, rare}} {
			if _, got := drainValues(t, s, stmt, &stmt.sc, IntValue(c.v)); got != c.want {
				t.Fatalf("cat = %d: cost %d, literal twin %d", c.v, got, c.want)
			}
			mustExec(t, s, "DELETE FROM picked")
		}
	}
}

// Distinct parameters with identical frequency observations must share a plan
// while the executor and native instrumentation still see each binding.
func TestCustomPlanFrequencyReuse(t *testing.T) {
	s := mustSession(memDB(), SessionOptions{MaxCost: 250000000, CapturePlan: true})
	defer s.Close()
	seedItems(t, s)
	mustExec(t, s, "CREATE TABLE ints (id bigint PRIMARY KEY, tags bigint[])")
	mustExec(t, s, "INSERT INTO ints SELECT g, ARRAY[0,g] FROM generate_series(1,1000) AS g")
	mustExec(t, s, "CREATE INDEX by_tag ON ints USING gin(tags)")
	mustExec(t, s, "ANALYZE ints")
	for _, tc := range []struct {
		sql     string
		entries int
	}{
		{"SELECT id FROM items WHERE cat = $1", 2},
		{"SELECT id FROM ints WHERE tags @> ARRAY[$1::bigint] ORDER BY id", 2},
		{"SELECT id FROM ints WHERE tags && ARRAY[$1::bigint] ORDER BY id", 2},
		{"SELECT id FROM ints WHERE tags @> ARRAY[$1::bigint] ORDER BY id LIMIT $1", 8},
		{"SELECT id FROM items WHERE cat = $1 AND $1 < 560", 8},
	} {
		sql := tc.sql
		stmt, err := s.Prepare(sql)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []int64{510, 520, 530, 540, 550, 560, 570, 580, 590, 600} {
			rows, c := drainValues(t, s, stmt, &stmt.sc, IntValue(v))
			want, cost := runValues(t, s, sql, IntValue(v))
			if !reflect.DeepEqual(rows, want) || c != cost {
				t.Fatalf("%s (%d): cached results or charges differ", sql, v)
			}
		}
		if n := stmt.sc.p.Load().memo.len(); n != tc.entries {
			t.Errorf("%s: got %d memo entries, want %d", sql, n, tc.entries)
		}
		for _, v := range []Value{IntValue(0), IntValue(1), NullValue(), IntValue(520)} {
			got, c := drainValues(t, s, stmt, &stmt.sc, v)
			want, cost := runValues(t, s, sql, v)
			if !reflect.DeepEqual(got, want) || c != cost {
				t.Fatalf("%s (%v): results or charges differ after class change", sql, v)
			}
		}
	}
}

// Compare the complete captured plan on misses, including a first observation
// of a plan cached by a session with instrumentation off.
func TestCustomPlanResolvedScan(t *testing.T) {
	t.Parallel()
	db := memDB()
	s := mustSession(db, SessionOptions{MaxCost: 250000000, LifetimeMaxCost: 1000000000, CapturePlan: true, CapturePaths: true})
	seedItems(t, s)
	mustExec(t, s, "CREATE INDEX items_high ON items (cat, id) WHERE cat >= 50")
	stmt, err := s.Prepare("SELECT a.id FROM items AS a WHERE a.cat = $1 AND a.id < $2 AND a.id > 5 ORDER BY a.id DESC LIMIT 20")
	if err != nil {
		t.Fatal(err)
	}
	plain := mustSession(db, SessionOptions{MaxCost: 250000000, LifetimeMaxCost: 1000000000})
	drainValues(t, plain, stmt, &stmt.sc, IntValue(1), IntValue(700))
	entry := stmt.sc.p.Load()
	if entry == nil || entry.logical == nil || entry.logical.pushdown != nil || entry.logical.phys.relBounds != nil {
		t.Fatal("expected the pre-rewrite input")
	}
	run := func(sc *stmtCache, args []Value) ([][]Value, ExecutionStats) {
		t.Helper()
		rows, err := s.queryStmt(stmt.ast, args, sc, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out [][]Value
		for rows.Next() {
			out = append(out, append([]Value(nil), rows.Row()...))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out, rows.Stats()
	}
	for i, args := range [][]Value{
		{IntValue(1), IntValue(700)},
		{IntValue(70), IntValue(80)},
		{NullValue(), IntValue(500)},
		{IntValue(1), IntValue(2)},
		{IntValue(1), NullValue()},
		{IntValue(1), IntValue(600)},
		{IntValue(90), IntValue(700)},
		{IntValue(1), IntValue(75)},
	} {
		if i == 6 {
			mustExec(t, s, "ANALYZE items")
		}
		want, stats := run(nil, args)
		got, observed := run(&stmt.sc, args)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(stats, observed) {
			t.Fatalf("binding %d differs from fresh planning: got %v %+v, want %v %+v", i, got, observed, want, stats)
		}
		if (stmt.sc.p.Load() == entry) != (i < 6) {
			t.Fatalf("unexpected cache invalidation at binding %d", i)
		}
	}
}

func TestCustomPlanResolutionDependsOnRowCount(t *testing.T) {
	t.Parallel()
	s := mustSession(memDB(), SessionOptions{MaxCost: 250000000, LifetimeMaxCost: 1000000000})
	seedItems(t, s)
	stmt, err := s.Prepare("SELECT id FROM items WHERE cat = $1 ORDER BY id LIMIT $2")
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int64{1, 9, 0} {
		rows, _ := drainValues(t, s, stmt, &stmt.sc, IntValue(1), IntValue(limit))
		if int64(len(rows)) != limit || stmt.sc.p.Load().logical != nil {
			t.Fatalf("LIMIT %d returned %d rows", limit, len(rows))
		}
	}
}
