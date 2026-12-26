package jed

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// Closing before exhaustion must clean up both resident and spilled sets.
// A subsequent execution must rebuild against its own parameters.
func TestExistenceJoinCursorLifetime(t *testing.T) {
	dir := t.TempDir()
	db := spillDB(dir)
	defer db.Close()
	s := mustSession(db, SessionOptions{CapturePlan: true, MaxCost: 100000, LifetimeMaxCost: 1000000, MaxQueryMemoryBytes: 1 << 20})
	defer s.Close()
	mustExec(t, s, "CREATE TABLE t(id bigint PRIMARY KEY, flag bigint)")
	mustExec(t, s, "INSERT INTO t SELECT g,g%2 FROM generate_series(1,128) AS g")
	stmt := mustPrepare(t, s, "SELECT p.id FROM t p WHERE EXISTS (SELECT 1 FROM t c WHERE c.id=p.id AND c.flag=$1) ORDER BY p.id")
	var cost int64
	for _, work := range []int{0, 256} {
		s.setWorkMemRaw(work)
		for flag := range 2 {
			rows, err := s.QueryPrepared(context.Background(), stmt, flag)
			if err != nil {
				t.Fatal(err)
			}
			if !rows.Next() || rows.Value(0).num != int64(2-flag) {
				t.Fatalf("wrong first row for flag %d, error %v", flag, rows.Err())
			}
			if rows.direct == nil || len(rows.direct.plan.phys.existence) != 1 {
				t.Fatalf("expected a streaming existence join, got %+v", rows.Stats())
			}
			join := rows.direct.plan.phys.existence[0]
			if join.keys == nil || (join.keys.disk != nil) != (work > 0) {
				t.Fatalf("unexpected existence set with work_mem=%d", work)
			}
			if flag == 1 {
				for rows.Next() {
				}
				stats := rows.Stats()
				if rows.Err() != nil || !stats.Complete || stats.ActualRows != 64 ||
					!strings.Contains(stats.Plan[0].Detail, "Hash Semi Join") ||
					cost != 0 && cost != stats.ActualCost {
					t.Fatalf("work_mem=%d: %+v, error %v", work, stats, rows.Err())
				}
				cost = stats.ActualCost
			}
			rows.Close()
			if join.keys != nil || *rows.direct.meter.query.used != 0 {
				t.Fatal("existence set remained live after cursor close")
			}
			assertNoBlockingScratch(t, dir)
		}
	}
}

func TestExecutionStats(t *testing.T) {
	ctx := context.Background()
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{CapturePlan: true, MaxCost: 100000, LifetimeMaxCost: 1000000})
	defer s.Close()
	plain := mustSession(db, SessionOptions{MaxCost: 100000})
	defer plain.Close()
	seedOrders(t, s, 5)
	for _, sql := range []string{
		"SELECT id FROM orders",
		"SELECT id FROM orders WHERE amount > 0", // the in-memory store declines a columnar gather
		"SELECT count(*), sum(amount) FROM orders",
		"SELECT count(*), sum(amount) FROM orders WHERE amount > 0",
		"SELECT amount FROM orders WHERE amount > 0 LIMIT 2",
		"SELECT v FROM (SELECT amount+1 AS v FROM orders WHERE amount>0 LIMIT 4) d WHERE v>0 LIMIT 2",
		"SELECT id FROM orders ORDER BY amount LIMIT 2",
		"WITH a AS (SELECT id FROM orders) SELECT id FROM a",
		"SELECT id FROM orders UNION ALL SELECT id FROM orders",
	} {
		stmt, err := s.Prepare(sql)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			before := s.LifetimeCost()
			rows, err := s.QueryPrepared(ctx, stmt)
			if err != nil {
				t.Fatal(err)
			}
			if st := rows.Stats(); st.Complete || st.ActualRows != 0 || st.ActualCost != rows.Cost() {
				t.Fatal(st)
			}
			n := int64(0)
			for rows.Next() {
				n++
			}
			if rows.Err() != nil {
				t.Fatal(rows.Err())
			}
			st := rows.Stats()
			if !st.Complete || st.ActualRows != n || st.ActualCost != s.LifetimeCost()-before || len(st.Plan) == 0 || st.Plan[0].EstimatedCost <= 0 {
				t.Fatal(sql, st)
			}
			if st.Plan[0].ActualCost != st.ActualCost {
				t.Fatal(sql, st)
			}
			profile, err := plain.Query(ctx, "EXPLAIN ANALYZE "+sql)
			if err != nil {
				t.Fatal(err)
			}
			i := -1
			for profile.Next() {
				var op PlanNode
				if err := profile.Scan(&op.Depth, &op.Node, &op.Detail, &op.EstimatedRows, &op.EstimatedCost, &op.ActualCost); err != nil {
					t.Fatal(err)
				}
				if i >= 0 && (i >= len(st.Plan) || op.Node != st.Plan[i].Node || op.ActualCost != st.Plan[i].ActualCost) {
					t.Fatal(sql, op, st)
				}
				i++
			}
			if profile.Err() != nil || i != len(st.Plan) {
				t.Fatal(sql, profile.Err(), st)
			}
			st.Plan[0].Node = "changed"
			if rows.Stats().Plan[0].Node == "changed" {
				t.Fatal("mutable snapshot")
			}
			other, err := plain.QueryPrepared(ctx, stmt)
			if err != nil {
				t.Fatal(err)
			}
			for other.Next() {
				n--
			}
			if other.Err() != nil || n != 0 || other.Cost() != st.ActualCost || len(other.Stats().Plan) != 0 {
				t.Fatal(sql, other.Err(), other.Stats())
			}
		}
	}
	const sql = "SELECT id FROM orders WHERE id = $1"
	point, err := s.Prepare(sql)
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range []any{1, nil, 3, 1} {
		read, err := s.QueryPrepared(ctx, point, arg)
		if err != nil {
			t.Fatal(err)
		}
		plan := read.Stats().Plan
		read.Close()
		explain, err := plain.Query(ctx, "EXPLAIN "+sql, arg)
		if err != nil {
			t.Fatal(err)
		}
		for explain.Next() {
			var node PlanNode
			if err := explain.Scan(&node.Depth, &node.Node, &node.Detail, &node.EstimatedRows, &node.EstimatedCost); err != nil {
				t.Fatal(err)
			}
			node.frame = 1
			node.clearCounts()
			if len(plan) == 0 || plan[0] != node {
				t.Fatal(arg, plan, node)
			}
			plan = plan[1:]
		}
		if len(plan) != 0 || explain.Err() != nil {
			t.Fatal(plan, explain.Err())
		}
	}
	rows, err := s.Query(ctx, "SELECT id FROM orders")
	if err != nil || !rows.Next() {
		t.Fatal(err)
	}
	rows.Close()
	if rows.Next() || rows.Stats().Complete || rows.Stats().ActualRows != 1 {
		t.Fatal(rows.Stats())
	}
	s.SetMaxCost(1)
	rows, err = s.Query(ctx, "SELECT sum(amount) FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() || rows.Err() == nil || rows.Err().(*EngineError).Code() != "54P01" || rows.Stats().Complete || rows.Stats().ActualRows != 0 {
		t.Fatal(rows.Err(), rows.Stats())
	}
}

// The corpus covers the SQL counters. Check that a cached native plan
// keeps them private to each execution and publishes them only at EOF.
func TestExecutionStatsActualRows(t *testing.T) {
	s := laneSession(t, "counts.jed", []string{
		"CREATE TABLE orders(id i32 PRIMARY KEY, amount i32)",
		"INSERT INTO orders SELECT g,g FROM generate_series(1,1024) g",
	})
	s.engine.session.capturePlan = true
	if err := s.SetMaxCost(1000000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, sql := range []string{
		"SELECT id FROM orders WHERE amount > $1 LIMIT 2",
		"SELECT count(*) FROM orders WHERE amount > $1",
		"SELECT DISTINCT amount FROM orders WHERE amount > $1 ORDER BY amount",
	} {
		stmt, err := s.Prepare(sql)
		if err != nil {
			t.Fatal(err)
		}
		for _, cutoff := range []int64{100, 1024, 100} {
			rows, err := s.QueryPrepared(ctx, stmt, cutoff)
			if err != nil {
				t.Fatal(err)
			}
			if rows.Next() {
				for _, n := range rows.Stats().Plan {
					if n.ActualRows != -1 || n.InputRows != -1 || n.RowsRemoved != -1 || n.Loops != -1 || n.HashBuildRows != -1 || n.HashProbeRows != -1 {
						t.Fatalf("%s before EOF: %+v", sql, n)
					}
				}
				for rows.Next() {
				}
			}
			st := rows.Stats()
			if rows.Err() != nil || !st.Complete || len(st.Plan) < 3 || st.Plan[0].ActualRows != st.ActualRows {
				t.Fatal(sql, rows.Err(), st)
			}
			scan, filter := st.Plan[len(st.Plan)-1], st.Plan[len(st.Plan)-2]
			read := int64(1024)
			if st.Plan[0].Node == "Limit" {
				read = min(read, cutoff+2)
			}
			if scan.InputRows != read || scan.ActualRows != read || scan.RowsRemoved != 0 || scan.Loops != 1 ||
				filter.InputRows != read || filter.ActualRows != read-cutoff || filter.RowsRemoved != cutoff || filter.Loops != 1 {
				t.Fatal(sql, cutoff, st)
			}
		}
	}
}

// A cached columnar projection can publish its scan and optional Filter
// without the general checkpoint queues. Compare all fields, including
// inapplicable ones, with the same query on a fresh planning boundary.
func TestExecutionStatsCachedProjection(t *testing.T) {
	s := laneSession(t, "projection.jed", []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, v i32)",
		"INSERT INTO t VALUES (1,10),(2,NULL),(3,30)",
	})
	s.engine.session.capturePlan = true
	if err := s.SetMaxCost(100000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		sql  string
		args []any
	}{
		{"SELECT id, v FROM t", nil},
		{"SELECT id, v FROM t WHERE v > 15", nil},
		{"SELECT id, v FROM t WHERE id = $1", []any{1}},
		{"SELECT id, v FROM t WHERE id = $1", []any{99}},
	} {
		stmt, err := s.Prepare(tc.sql)
		if err != nil {
			t.Fatal(err)
		}
		var first []PlanNode
		for i := range 3 {
			// Compare fresh and cached gathers with a cached row scan.
			s.engine.session.lane = &laneTooling{ceilingOff: i == 2}
			rows, err := s.QueryPrepared(ctx, stmt, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if rows.Next() {
				st := rows.Stats()
				if st.Complete || st.Plan[0].ActualRows != -1 || st.Plan[0].ActualCost != 0 {
					t.Fatal(st)
				}
				for rows.Next() {
				}
			}
			st := rows.Stats()
			if rows.Err() != nil || !st.Complete || len(st.Plan) == 0 || st.Plan[0].ActualRows != st.ActualRows {
				t.Fatal(tc.sql, rows.Err(), st)
			}
			if i == 0 {
				first = st.Plan
				continue
			}
			c := rows.cursor.(*bufferedScanCursor)
			if c.eng.explainActual.gather.complete != (i == 1) || !slices.Equal(first, st.Plan) {
				t.Fatal(tc.sql, first, st.Plan)
			}
			st.Plan[0].ActualRows = 99
			if !slices.Equal(first, rows.Stats().Plan) {
				t.Fatal("snapshot aliases the prepared plan")
			}
			if i == 1 && st.ActualRows > 1 {
				partial, err := s.QueryPrepared(ctx, stmt, tc.args...)
				if err != nil || !partial.Next() {
					t.Fatal("expected a nonempty cached scan", err)
				}
				partial.Close()
				if st := partial.Stats(); st.Complete || st.ActualRows != 1 || st.Plan[0].ActualRows != -1 {
					t.Fatal("early close exposed the completed gather", st)
				}
			}
		}
	}
}

// A prepared statement is shared across sessions. Enabling capture on
// the second session must not plan afresh on every later cache hit.
func TestExecutionStatsLateCapture(t *testing.T) {
	db := memDB()
	defer db.Close()
	plain := mustSession(db, SessionOptions{MaxCost: 1000000})
	defer plain.Close()
	profiled := mustSession(db, SessionOptions{MaxCost: 1000000, CapturePlan: true})
	defer profiled.Close()
	seedItems(t, plain)
	ctx := context.Background()
	for _, tc := range []struct {
		sql        string
		warm, next int64
	}{
		{"SELECT id FROM items WHERE id=$1 LIMIT 1", 1, 7},
		{"SELECT id FROM items WHERE cat=$1", 1, 1},
		{"SELECT id FROM items WHERE cat=$1", 510, 520},
		{"SELECT id FROM items ORDER BY id LIMIT $1", 3, 3},
	} {
		stmt, err := plain.Prepare(tc.sql)
		if err != nil {
			t.Fatal(err)
		}
		// Frequency proofs are installed on a custom memo miss after
		// the first planning boundary has populated the type signature.
		if tc.warm == 510 {
			drainValues(t, plain, stmt, &stmt.sc, IntValue(1))
		}
		drainValues(t, plain, stmt, &stmt.sc, IntValue(tc.warm))
		entry := stmt.sc.p.Load()
		var snapshot *PlanNode
		for _, arg := range []int64{tc.next, tc.next, tc.warm} {
			r, err := profiled.QueryPrepared(ctx, stmt, arg)
			if err != nil || len(r.plan) == 0 {
				t.Fatal(tc.sql, err)
			}
			if snapshot != nil && snapshot != &r.plan[0] {
				t.Fatalf("%s (%d) rebuilt a proven capture", tc.sql, arg)
			}
			snapshot = &r.plan[0]
			for r.Next() {
			}
			if r.Err() != nil {
				t.Fatal(r.Err())
			}
			fresh, err := profiled.Query(ctx, tc.sql, arg)
			if err != nil {
				t.Fatal(err)
			}
			for fresh.Next() {
			}
			if fresh.Err() != nil || !slices.Equal(r.Stats().Plan, fresh.Stats().Plan) || stmt.sc.p.Load() != entry {
				t.Fatal(tc.sql, arg, r.Stats(), fresh.Stats(), fresh.Err())
			}
		}
	}
}

// Running a LATERAL body per input may only retain the first execution's
// checkpoint queues, regardless of the number of outer rows.
func TestExecutionStatsLateralStorage(t *testing.T) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{MaxCost: 1000000, CapturePlan: true})
	defer s.Close()
	seedOrders(t, s, 40)
	rows, err := s.Query(context.Background(), "SELECT count(*) FROM orders o CROSS JOIN LATERAL (SELECT o.id AS x WHERE o.id>0) a CROSS JOIN LATERAL (SELECT o.id AS y WHERE o.id>3) b")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal(rows.Err())
	}
	f := rows.profile.frames[0]
	key := actualCostKey{frame: 2, node: "Filter"}
	for _, ri := range []int{1, 2} {
		body := f.bodies[ri]
		if len(body.counts[key]) != 1 || len(body.costs[key]) != 1 {
			t.Fatalf("body %d retained %d counts and %d costs", ri, len(body.counts[key]), len(body.costs[key]))
		}
	}
}
