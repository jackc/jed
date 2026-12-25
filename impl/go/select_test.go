package jed

// Phase D/E: SELECT — projection, WHERE (=, ordering ops, IS [NOT] NULL),
// three-valued logic, ORDER BY (NULLs last), and CAST. These complement the
// conformance corpus with finer-grained per-feature assertions.

import "testing"

func query(t *testing.T, db dbHandle, sql string) [][]Value {
	t.Helper()
	out, err := queryOutcome(db, sql, nil)
	if err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	if out.Kind != outcomeQuery {
		t.Fatalf("expected query result for %q", sql)
	}
	return out.Rows
}

func queryIDs(t *testing.T, db dbHandle, sql string) []int64 {
	t.Helper()
	rows := query(t, db, sql)
	out := make([]int64, len(rows))
	for i, r := range rows {
		out[i] = r[0].num
	}
	return out
}

func setupT(t *testing.T) *Session {
	return dbWith(
		t,
		"CREATE TABLE t (id i32 PRIMARY KEY, v i16)",
		"INSERT INTO t VALUES (1, 10)",
		"INSERT INTO t VALUES (2, 20)",
		"INSERT INTO t VALUES (3, NULL)",
	)
}

func TestUnknownColumnTraps(t *testing.T) {
	t.Parallel()
	db := setupT(t)
	wantErr(t, db, "SELECT nope FROM t", "42703")
	wantErr(t, db, "SELECT id FROM t WHERE nope = 1", "42703")
}

func limitDB(t *testing.T) *Session {
	return dbWith(
		t,
		"CREATE TABLE t (id i32 PRIMARY KEY, v i32)",
		"INSERT INTO t VALUES (1, 10)",
		"INSERT INTO t VALUES (2, 20)",
		"INSERT INTO t VALUES (3, 30)",
		"INSERT INTO t VALUES (4, 40)",
		"INSERT INTO t VALUES (5, 50)",
	)
}

func TestLimitOffsetWindowReducesProducedCost(t *testing.T) {
	t.Parallel()
	// ORDER BY on a NON-primary-key column (`v`) is a blocking sort the scan does not satisfy, so it
	// reads every row before windowing; the slice runs before projection, so only windowed rows
	// charge row_produced: 1 page_read (t is one leaf) + 5 scanned + 2 produced = 8
	// (spec/design/cost.md §3). (Ordering by the PK instead short-circuits — pinned cross-core in
	// query/limit_offset.test, cost 5.)
	db := limitDB(t)
	out, err := queryOutcome(db, "SELECT id FROM t ORDER BY v LIMIT 2", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Cost != 18 {
		t.Errorf("cost got %d want 18", out.Cost)
	}
}
