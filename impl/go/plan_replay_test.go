package jed

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestPlanReplay(t *testing.T) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{CapturePlan: true, MaxCost: 100000, LifetimeMaxCost: 1000000})
	defer s.Close()
	quiet := mustSession(db, SessionOptions{MaxCost: 100000, LifetimeMaxCost: 1000000})
	defer quiet.Close()
	seedOrders(t, s, 10)
	mustExec(t, s, `CREATE INDEX "order amount" ON orders(amount)`)
	ctx := context.Background()
	run := func(sess *Session, stmt *PreparedStatement, params ...any) (ExecutionStats, []int64) {
		t.Helper()
		rows, err := sess.QueryPrepared(ctx, stmt, params...)
		if err != nil {
			t.Fatal(err)
		}
		before := rows.Stats()
		var values []int64
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			values = append(values, v)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		after := rows.Stats()
		if !after.Complete || !slices.Equal(before.PlanChoices, after.PlanChoices) {
			t.Fatal(before, after)
		}
		return after, values
	}
	for _, q := range []string{
		"SELECT id FROM orders WHERE id=2",
		"SELECT id FROM orders ORDER BY id DESC LIMIT 4",
		"SELECT id FROM orders ORDER BY amount DESC LIMIT 4",
		"SELECT count(*) FROM orders a JOIN orders b ON a.id=b.id",
		"SELECT count(*) FROM orders a JOIN orders b ON a.id=b.id JOIN orders c ON b.id=c.id",
		"SELECT count(*) FROM orders a, orders b, orders c WHERE a.id=b.id AND b.id=c.id",
		"SELECT count(*) FROM orders WHERE id=(SELECT max(id) FROM orders)",
	} {
		natural, values := run(s, mustPrepare(t, s, q))
		if len(natural.PlanChoices) < 2 {
			t.Fatal(q, natural)
		}
		request := slices.Clone(natural.PlanChoices)
		stmt, err := s.PrepareWithPlan(q, request)
		if err != nil {
			t.Fatal(q, err)
		}
		request[1] = "changed"
		off, offValues := run(quiet, stmt)
		if len(off.PlanChoices) != 0 || off.ActualCost != natural.ActualCost || !slices.Equal(values, offValues) {
			t.Fatal(q, off, natural)
		}
		replay, got := run(s, stmt)
		if !reflect.DeepEqual(natural, replay) || !slices.Equal(values, got) {
			t.Fatal(q, replay, natural)
		}
	}
	const pair = "SELECT count(*) FROM orders a JOIN orders b ON a.id=b.id"
	costs := map[string]int64{}
	for _, step := range []string{"1 inl pk", "1 hash full", "1 nested full"} {
		request := []string{"v1", "2 scan full", step}
		stmt, err := s.PrepareWithPlan(pair, request)
		if err != nil {
			t.Fatal(err)
		}
		stats, result := run(s, stmt)
		if !slices.Equal(request, stats.PlanChoices) || !slices.Equal(result, []int64{10}) {
			t.Fatal(step, stats, result)
		}
		costs[step] = stats.ActualCost
	}
	if costs["1 nested full"] <= costs["1 hash full"] {
		t.Fatal(costs)
	}

	// A disconnected second input would be pruned by connected-extension
	// search. Both ON trees become ready only at the third step.
	const three = "SELECT count(*) FROM orders a JOIN orders b ON a.id=b.id JOIN orders c ON b.id=c.id"
	for _, request := range [][]string{
		{"v1", "1 * *", "3 nested full"},
		{"v1", "1 scan full", "3 nested full", "2 inl@1 pk"},
		{"v1", "1 scan full", "3 nested full", "2 inl@2 pk"},
	} {
		stmt, err := s.PrepareWithPlan(three, request)
		if err != nil {
			t.Fatal(err)
		}
		stats, result := run(s, stmt)
		if len(stats.PlanChoices) != 4 || stats.PlanChoices[2] != request[2] || len(request) == 4 && !slices.Equal(request, stats.PlanChoices) || !slices.Equal(result, []int64{10}) {
			t.Fatal(request, stats, result)
		}
	}

	const query = "SELECT id FROM orders WHERE amount=$1"
	request := []string{"v1", "1 scan btree:order amount"}
	stmt, err := s.PrepareWithPlan(query, request)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{2, 3, 2} {
		stats, result := run(s, stmt, id*100)
		if !slices.Equal(stats.PlanChoices, request) || !slices.Equal(result, []int64{id}) {
			t.Fatal(stats, result)
		}
	}
	mustExec(t, s, `DROP INDEX "order amount"`)
	if _, err := quiet.QueryPrepared(ctx, stmt, 200); errCodeOf(err) != "22023" {
		t.Fatal(err)
	}
	mustExec(t, s, `CREATE INDEX "order amount" ON orders(amount) WHERE id<4`)
	if _, err := s.QueryPrepared(ctx, stmt, 200); errCodeOf(err) != "22023" {
		t.Fatal(err)
	}

	// The same handle can be usable, then ineligible, then usable again.
	partial, err := s.PrepareWithPlan("SELECT id FROM orders WHERE amount=200 AND id<$1", request)
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int64{3, 8, 3} {
		if limit == 8 {
			if _, err := quiet.QueryPrepared(ctx, partial, limit); errCodeOf(err) != "22023" {
				t.Fatal(err)
			}
		} else if _, ids := run(s, partial, limit); !slices.Equal(ids, []int64{2}) {
			t.Fatal(ids)
		}
	}
}

func TestPlanReplayRefusal(t *testing.T) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{MaxCost: 100000, LifetimeMaxCost: 1000000})
	defer s.Close()
	seedOrders(t, s, 10)
	const pair = "SELECT count(*) FROM orders a JOIN orders b ON a.id=b.id"
	for _, bad := range [][]string{
		nil,
		{"v1"},
		{"v2", "1 * *"},
		{"v1", "0 scan full"},
		{"v1", "01 scan full"},
		{"v1", "1 scan full", "1 hash full"},
		{"v1", "1 ignore pk"},
		{"v1", "1 inl@64 pk"},
		{"v1", "1 scan btree:"},
		{"v1", "1 scan gin:\x00"},
		{"v1", "1 scan gin:" + strings.Repeat("a", 16384)},
	} {
		if _, err := s.PrepareWithPlan(pair, bad); errCodeOf(err) != "22023" {
			t.Fatal(bad, err)
		}
	}
	for _, sql := range []string{"DELETE FROM orders", "SELECT nextval('seq')", "EXPLAIN " + pair, "VALUES (1)", "SELECT 1 UNION SELECT 2"} {
		if _, err := s.PrepareWithPlan(sql, []string{"v1", "1 * *"}); errCodeOf(err) != "0A000" {
			t.Fatal(sql, err)
		}
	}
	ctx := context.Background()
	for _, test := range []struct {
		q          string
		choices    []string
		code, step string
	}{
		{pair, []string{"v1", "3 * *"}, "22023", "step 1"},
		{pair, []string{"v1", "1 scan full", "2 inl full"}, "22023", "step 2"},
		{pair + " JOIN orders c ON b.id=c.id", []string{"v1", "2 scan full", "3 inl@2 pk", "1 inl@2 pk"}, "22023", "step 3"},
		{pair + " JOIN orders c ON b.id=c.id", []string{"v1", "1 scan full", "2 inl@2 pk"}, "22023", "step 2"},
		{"SELECT count(*) FROM orders a CROSS JOIN orders b", []string{"v1", "1 * *", "2 hash full"}, "22023", "step 2"},
		{"SELECT count(*) FROM orders a LEFT JOIN orders b ON a.id=b.id", []string{"v1", "2 * *"}, "0A000", ""},
	} {
		stmt, err := s.PrepareWithPlan(test.q, test.choices)
		if err != nil {
			t.Fatal(test.q, err)
		}
		before := s.LifetimeCost()
		if _, err = s.QueryPrepared(ctx, stmt); errCodeOf(err) != test.code || !strings.HasSuffix(err.Error(), test.step) || s.LifetimeCost() != before {
			t.Fatal(test.q, err)
		}
	}
	stmt, err := s.PrepareWithPlan(pair, []string{"v1", "1 scan full", "2 nested full"})
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range []SessionOptions{{MaxCost: 50, LifetimeMaxCost: 100000}, {MaxCost: 100000, LifetimeMaxCost: 50, CapturePlan: true}} {
		limited := mustSession(db, opts)
		_, err = limited.ExecPrepared(ctx, stmt)
		limited.Close()
		want := "54P01"
		if opts.CapturePlan {
			want = "54P02"
		}
		if errCodeOf(err) != want {
			t.Fatal(err, want)
		}
	}
}
