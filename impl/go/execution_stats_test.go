package jed

import (
	"context"
	"testing"
)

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
