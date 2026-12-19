package jed

import (
	"reflect"
	"strings"
	"testing"
)

func TestLeafTypedDistinct(t *testing.T) {
	for _, file := range []string{"distinct.jed", ""} {
		s := laneSession(t, file, []string{
			"CREATE TABLE t(id i32 PRIMARY KEY,k i32,tag text,flag boolean,x f64)",
			"INSERT INTO t SELECT g,CASE WHEN g%11=0 THEN NULL ELSE g%37 END,CASE WHEN g%7=0 THEN NULL WHEN g%5=0 THEN '' WHEN g%3=0 THEN '東京' ELSE repeat('x',170) END,CASE WHEN g%13=0 THEN NULL ELSE g%2=0 END,CASE WHEN g%5=0 THEN 'NaN'::f64 WHEN g%3=0 THEN '-0'::f64 ELSE 0::f64 END FROM generate_series(1,1103) g",
		})
		tools := s.engine.session.lane
		const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag,flag,x FROM t) "
		for _, tc := range []struct {
			sql  string
			path bool
		}{
			{cte + "SELECT DISTINCT k FROM c", true},
			{cte + "SELECT DISTINCT tag,flag,x FROM c ORDER BY flag DESC NULLS LAST,tag NULLS FIRST,x", true},
			{cte + "SELECT DISTINCT k,tag,k FROM c WHERE flag OR flag IS NULL ORDER BY k LIMIT 390 OFFSET 32", true},
			{cte + "SELECT DISTINCT k,tag FROM c ORDER BY tag DESC,k OFFSET 3000", true},
			{cte + "SELECT DISTINCT x FROM c WHERE id<0", true},
			{cte + "SELECT DISTINCT id FROM c ORDER BY id DESC LIMIT 10 OFFSET 998", true},
			{cte + "SELECT count(*),count(k) FROM (SELECT DISTINCT k FROM c) d", true},
			{cte + "SELECT count(k) FROM (SELECT DISTINCT k FROM c ORDER BY k) d", true},
			{cte + "SELECT DISTINCT k FROM c WHERE 1/(id-600)>0", false},
			{"SELECT DISTINCT v FROM (SELECT k AS v FROM t LIMIT 1003) d ORDER BY v", true},
			{"SELECT DISTINCT k,tag FROM t WHERE id>=29 ORDER BY k,tag", true},
			{"SELECT DISTINCT flag,x FROM t", true},
			{cte + "SELECT DISTINCT k+1 FROM c", false},
			{cte + "SELECT DISTINCT ON (k) k,id FROM c ORDER BY k,id", false},
			{cte + "SELECT count(DISTINCT k) FROM c", false},
		} {
			tools.typed = executionPaths{}
			got, cost := laneMeteredOutcome(s, tc.sql)
			paths := tools.typed
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, tc.sql)
			tools.relationsOff = false
			prefix := "cost "
			if strings.Contains(tc.sql, "1/(id") {
				prefix = "22012"
			}
			if !strings.HasPrefix(got, prefix) || got != want || cost != wcost || (paths.distinct > 0) != tc.path {
				t.Errorf("%q %s: %.120s (%d), want %.120s (%d), paths %+v", file, tc.sql, got, cost, want, wcost, paths)
			}
			if tc.path && (paths.materializedRows != 0 || (paths.ordered > 0) != strings.Contains(tc.sql, "ORDER BY")) {
				t.Errorf("%q %s: unexpected materialization or ordering: %+v", file, tc.sql, paths)
			}
		}
	}
}

// Compare spill transitions and serialized spool rows. A masked text
// slot must not contribute to the sort size or appear in a replay.
func TestLeafTypedDistinctSpill(t *testing.T) {
	s := laneSession(t, "distinct_spill.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY,k i32,tag text)",
		"INSERT INTO t SELECT g,g%31,CASE WHEN g%2=0 THEN '東京' ELSE NULL END FROM generate_series(1,1000) g",
	})
	tools := s.engine.session.lane
	const one = "WITH c AS MATERIALIZED (SELECT id,k,tag FROM t) SELECT DISTINCT k FROM c ORDER BY k"
	const tags = "WITH c AS MATERIALIZED (SELECT k,tag FROM t) SELECT DISTINCT tag FROM c ORDER BY tag"
	const dup = "WITH c AS MATERIALIZED (SELECT id FROM t) SELECT DISTINCT id,id FROM c"
	run := func(sql string, off bool) (string, int64, *joinTestSpill) {
		tools.typed = executionPaths{}
		tools.relationsOff = off
		files := &joinTestSpill{}
		s.engine.spill = files
		out, cost := laneMeteredOutcome(s, sql)
		return out, cost, files
	}
	for _, tc := range []struct {
		sql           string
		work          int
		memory, limit int64
		typed         bool
	}{
		{one, 160000, 0, 0, true},
		{one, 159999, 0, 0, false},
		{one, 127999, 0, 0, false},
		{tags, 134000, 0, 0, true},
		{tags, 133999, 0, 0, false},
		{dup, 96000, 0, 0, true},
		{dup, 95999, 0, 0, false},
		{one, 200000, 200000, 0, false},
		{one, 200000, 0, 1800, false},
		{"SELECT DISTINCT k FROM t ORDER BY k", 4096, 0, 0, false},
	} {
		s.setWorkMemRaw(tc.work)
		s.setMaxQueryMemoryBytesRaw(tc.memory)
		s.setMaxCostRaw(tc.limit)
		want, wcost, wfiles := run(tc.sql, true)
		got, cost, files := run(tc.sql, false)
		if got != want || cost != wcost || !reflect.DeepEqual(files, wfiles) || (tools.typed.distinct > 0) != tc.typed {
			t.Errorf("%+v: %.100s (%d %v), want %.100s (%d %v), paths %+v", tc, got, cost, files.kinds, want, wcost, wfiles.kinds, tools.typed)
		}
	}
}

// Time the two operators on the same prepared blocks, outside the SQL
// driver, producer and output conversion. Neither benchmark times the other.
func BenchmarkTypedDistinct(b *testing.B) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	s.engine.spill = &joinTestSpill{}
	s.setWorkMemRaw(1 << 24)
	p := &selectPlan{distinct: true, projections: []*rExpr{{kind: reColumn, index: 1}}, order: []orderSlot{{idx: 1}}}
	r := &typedReader{env: &evalEnv{exec: s.engine}, plan: p, source: &typedRelation{types: []colType{{Scalar: scalarInt32}, {Scalar: scalarInt32}}}}
	for i := 1; i <= 10000; i++ {
		v := IntValue(int64(i%101 - 50))
		if i%19 == 0 {
			v = NullValue()
		}
		r.source.appendRow(storedRow{IntValue(int64(i)), v})
	}
	r.count = r.source.n
	m := newMeter()
	if err := r.selectRows(m); err != nil {
		b.Fatal(err)
	}
	b.Run("Dedup", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			kept, err := r.distinctPositions(m, nil)
			if err != nil || len(kept) != 102 {
				b.Fatalf("distinct: %d %v", len(kept), err)
			}
		}
	})
	b.Run("Sort", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			order, err := r.orderPositions(m)
			if err != nil || len(order) != 10000 {
				b.Fatalf("sort: %d %v", len(order), err)
			}
		}
	})
}
