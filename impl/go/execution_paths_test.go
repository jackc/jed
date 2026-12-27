package jed

import (
	"context"
	"slices"
	"testing"
)

func TestExecutionPaths(t *testing.T) {
	s := laneSession(t, "paths.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY, amount i32)",
		"INSERT INTO t SELECT g,g FROM generate_series(1,1024) g",
		"CREATE TABLE arr(id i32 PRIMARY KEY, tags bigint[])",
		"INSERT INTO arr SELECT g,ARRAY[g::bigint,g::bigint+1] FROM generate_series(1,1024) g",
		"CREATE TABLE docs(id bigint PRIMARY KEY,tags integer[])",
		"INSERT INTO docs SELECT g,ARRAY[g,g+1] FROM generate_series(1,1024) g",
		"CREATE INDEX docs_gin ON docs USING gin(tags)",
	})
	if err := s.SetMaxCost(1000000); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLifetimeMaxCost(10000000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		sql, path string
		dense     bool
	}{
		{"SELECT amount FROM t WHERE id=4", "scan/point", false},
		{"SELECT id FROM docs WHERE tags @> ARRAY[7] ORDER BY id", "scan/covering", false},
		{"SELECT id FROM docs WHERE tags && ARRAY[4,7] ORDER BY id DESC LIMIT 2 OFFSET 1", "scan/covering", false},
		{"SELECT count(*),count(cardinality(tags)),sum(cardinality(tags)),min(cardinality(tags)),max(cardinality(tags)) FROM arr", "aggregate/packed", false},
		{"SELECT sum(cardinality(tags)) FROM arr WHERE tags @> ARRAY[1::bigint]", "aggregate/column", false},
		{"SELECT amount FROM t ORDER BY id LIMIT 3", "scan/stream", false},
		{"SELECT count(*),sum(amount) FROM t WHERE amount>10", "aggregate/packed", true},
		{"SELECT amount/10,count(*),sum(amount) FROM t GROUP BY amount/10", "group/typed", true},
		{"SELECT amount%3,amount/50,count(*),sum(amount) FROM t GROUP BY amount%3,amount/50", "group/typed", true},
		{"SELECT amount FROM (SELECT amount FROM t) AS d WHERE amount+0=4", "filter/row", false},
	} {
		stmt := mustPrepare(t, s, tc.sql)
		run := func(plan, paths bool) ExecutionStats {
			t.Helper()
			s.engine.session.capturePlan = plan
			s.engine.session.capturePaths = paths
			before := s.LifetimeCost()
			r, err := s.QueryPrepared(ctx, stmt)
			if err != nil {
				t.Fatal(err)
			}
			if !r.Next() || len(r.Stats().Paths) != 0 {
				t.Fatal(tc.sql, r.Err(), r.Stats())
			}
			for r.Next() {
			}
			st := r.Stats()
			if r.Err() != nil || !st.Complete || st.ActualCost != s.LifetimeCost()-before || (len(st.Plan) > 0) != plan || (len(st.Paths) > 0) != paths {
				t.Fatal(tc.sql, r.Err(), st)
			}
			if paths {
				want := slices.Clone(st.Paths)
				st.Paths[0].Path = "mutation"
				st = r.Stats()
				if !slices.Equal(st.Paths, want) {
					t.Fatal("paths aliased snapshot")
				}
			}
			return st
		}
		off := run(false, false)
		cache := stmt.sc.p.Load()
		logical := run(true, false)
		physical := run(false, true)
		both := run(true, true)
		if off.ActualCost != physical.ActualCost || off.ActualRows != physical.ActualRows ||
			!slices.Equal(physical.Paths, both.Paths) || !slices.Equal(logical.Plan, both.Plan) || stmt.sc.p.Load() != cache {
			t.Fatal(tc.sql, off, logical, physical, both)
		}
		if !slices.ContainsFunc(both.Paths, func(p ExecutionPath) bool { return p.Path == tc.path && p.Calls > 0 }) {
			t.Fatal(tc.sql, both.Paths)
		}
		if tc.path == "scan/stream" && !slices.ContainsFunc(both.Paths, func(p ExecutionPath) bool { return p.Path == "scan/stream" && p.Rows == 3 && p.MaterializedRows == 3 }) {
			t.Fatal("expected exactly three scratch rows", both.Paths)
		}
		// Both grouping expressions and SUM share one physical input.
		if tc.dense && !slices.ContainsFunc(both.Paths, func(p ExecutionPath) bool {
			return p.Path == "decode/integer" && p.Rows == 1024 && p.DecodedBytes > 0 && p.MaterializedRows == 0
		}) {
			t.Fatal("missing dense decode", both.Paths)
		}
	}
}

func TestExecutionPathsIncomplete(t *testing.T) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{CapturePaths: true, MaxCost: 1000000, LifetimeMaxCost: 10000000})
	defer s.Close()
	seedOrders(t, s, 10)
	ctx := context.Background()
	r, err := s.Query(ctx, "SELECT sum(amount) FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Next() {
		t.Fatal(r.Err())
	}
	r.Close()
	if len(r.Stats().Paths) != 0 {
		t.Fatal("closed early", r.Stats())
	}
	r, err = s.Query(ctx, "SELECT sum(amount) FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
	}
	if r.Err() != nil || len(r.Stats().Paths) == 0 {
		t.Fatal(r.Stats(), r.Err())
	}
	if err := s.SetMaxCost(1); err != nil {
		t.Fatal(err)
	}
	r, err = s.Query(ctx, "SELECT sum(amount) FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	if r.Next() || r.Err() == nil || len(r.Stats().Paths) > 0 {
		t.Fatal("failed cursor", r.Stats(), r.Err())
	}
}

// A partial leaf must report just the prefix to the packed path. The
// remaining rows are counted once by the regular visitor.
func TestExecutionPathsPartialLeaf(t *testing.T) {
	paths := &pathCapture{}
	cover := paths.newLeafCoverage()
	f := cover.measure(func(_ *pnode, _, _ int) (int, error) { return 10, nil }, "scan/column")
	if used, err := f(nil, 0, 14); used != 10 || err != nil {
		t.Fatal(used, err)
	}
	cover.publish(paths)
	paths.remainder(cover, 14, "scan/row", "fallback/scan", true)
	want := []ExecutionPath{{"scan/column", 1, 10, 0, -1}, {"fallback/scan", 1, 4, 0, 0}, {"scan/row", 1, 4, 4, -1}}
	if !slices.Equal(paths.entries, want) {
		t.Fatal(paths.entries)
	}
	paths.add("scan/row", 1, -1, 0)
	if paths.entries[2] != (ExecutionPath{"scan/row", 2, 5, -1, -1}) {
		t.Fatal("partial coverage must remain unknown", paths.entries)
	}
}
