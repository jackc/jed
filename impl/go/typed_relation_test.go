package jed

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func relationSession(t *testing.T, file string) *Session {
	t.Helper()
	return laneSession(t, file, []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,p i32,q i32,x f32,y f64,a i16,b i64)",
		"INSERT INTO r SELECT g,CASE WHEN g%13=0 THEN NULL ELSE g%101-50 END,g%11-5,(g%37-18)::f32,(g%13-6)::f64,(g%9)::i16,g::i64*10000000000 FROM generate_series(1,1457) g",
	})
}

func TestLeafTypedRelation(t *testing.T) {
	for _, file := range []string{"typed_rel.jed", ""} {
		s := relationSession(t, file)
		tools := s.engine.session.lane
		check := func(sql string, wantReaders int) {
			t.Helper()
			n, r := tools.relations, tools.readers
			got, cost := laneMeteredOutcome(s, sql)
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, sql)
			tools.relationsOff = false
			if got != want || cost != wcost || strings.HasPrefix(got, "error") {
				t.Fatalf("%s: got %.120s (%d), want %.120s (%d)", sql, got, cost, want, wcost)
			}
			if tools.relations == n || int(tools.readers-r) < wantReaders {
				t.Errorf("%s: %d producers, %d readers, wanted at least %d readers", sql, tools.relations-n, tools.readers-r, wantReaders)
			}
		}
		check("SELECT id,v*3,v+v FROM (SELECT id,p*q AS v FROM r) d WHERE v>0 OFFSET 65", 1)
		check("SELECT a,b,x+y,-v FROM (SELECT a,b,x,y,x*y AS v FROM r ORDER BY id DESC LIMIT 813 OFFSET 95) d WHERE x*x>y", 1)
		check("WITH c AS NOT MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT v+id FROM c WHERE v%3=1", 1)
		check("WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT sum(v+1),count(*),max(v),min(id) FROM c WHERE v>0", 1)
		check("SELECT sum(v),avg(v),min(v),max(v),count(v) FROM (SELECT x*x+y AS v FROM r) d WHERE v IS NOT NULL", 1)
		check("WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT (SELECT sum(v) FROM c WHERE v>0),(SELECT count(*) FROM c WHERE v<0)", 2)
		check("WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r), f AS MATERIALIZED (SELECT v*2 AS w,id FROM c WHERE v>0) SELECT w+id FROM f WHERE w>20", 2)
		check("SELECT sum(v) FROM (SELECT z*2 AS v FROM (SELECT p*q AS z FROM r) d WHERE z>0) e", 2)
		check("SELECT id, v FROM (SELECT id,p AS v FROM r) d OFFSET 250", 1)
		check("SELECT 31 IN (SELECT p*q FROM r), EXISTS(SELECT p+q FROM r WHERE p*q>0), (SELECT p*q FROM r LIMIT 1)", 0)
		check("SELECT 12 = ANY (SELECT p+q FROM r),ARRAY(SELECT p*q FROM r LIMIT 3)", 0)
		check("WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT a.id,b.v FROM c a JOIN c b ON a.id=b.id LIMIT 5", 0)
	}
}

func TestLeafTypedRelationPull(t *testing.T) {
	s := relationSession(t, "typed_pull.jed")
	for _, sql := range []string{
		"SELECT v*2, id FROM (SELECT id,p*q AS v FROM r) d WHERE v IS NULL OR v<>0 LIMIT 513 OFFSET 59",
		"SELECT 1/(id-533) FROM (SELECT id,p*q AS v FROM r) d WHERE v IS NULL OR v<>0",
		"SELECT v,1/(id-513) FROM (SELECT id,p*q AS v FROM r) d LIMIT 512",
		"SELECT v+1 FROM (SELECT id,p*q AS v FROM r) d WHERE 1/(id-513)>0",
	} {
		a, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		for {
			hit := a.Next()
			s.engine.session.lane.relationsOff = true
			want := b.Next()
			s.engine.session.lane.relationsOff = false
			if hit != want || a.Cost() != b.Cost() || fmt.Sprint(a.Err()) != fmt.Sprint(b.Err()) || hit && !reflect.DeepEqual(a.Row(), b.Row()) {
				t.Fatalf("%s: got %v %v cost %d, want %v %v cost %d", sql, a.Row(), a.Err(), a.Cost(), b.Row(), b.Err(), b.Cost())
			}
			if !hit {
				break
			}
		}
		_ = a.Close()
		_ = b.Close()
	}
}

func TestLeafTypedRelationLimits(t *testing.T) {
	s := relationSession(t, "typed_limits.jed")
	tools := s.engine.session.lane
	for _, sql := range []string{
		"WITH c AS MATERIALIZED (SELECT p*q AS v FROM r) SELECT (SELECT max(v) FROM c WHERE v<0),(SELECT sum(v) FROM c WHERE v>0)",
		"WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT v+1 FROM c WHERE v IS NOT NULL LIMIT 287 OFFSET 39",
		"SELECT count(*),min(v),max(v),sum(v+3) FROM (SELECT p*q AS v FROM r) d WHERE v IS NULL OR v<99",
		"SELECT count(*) FROM (SELECT id,p*q AS v FROM r) d WHERE v>2147483646",
		"SELECT sum(1/(id-513)) FROM (SELECT id,p*q AS v FROM r) d",
		"SELECT (SELECT p*q FROM r)",
		"SELECT 1 FROM (SELECT 1/(id-511) AS v FROM r) d LIMIT 1",
		"SELECT id FROM r WHERE id IN (SELECT p*q FROM r WHERE id<=313) ORDER BY id",
	} {
		for _, tc := range []struct {
			mem, cost int64
			work      int
		}{
			{0, 0, 1 << 24}, {0, 0, 1}, {0, 0, 4096}, {1 << 28, 0, 1 << 24}, {93400, 0, 1 << 24}, {197000, 0, 1 << 24}, {0, 700, 1 << 24}, {1 << 24, 8101, 1 << 24},
		} {
			s.setMaxQueryMemoryBytesRaw(tc.mem)
			s.setMaxCostRaw(tc.cost)
			s.setWorkMemRaw(tc.work)
			got, cost := laneMeteredOutcome(s, sql)
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, sql)
			tools.relationsOff = false
			if got != want || cost != wcost {
				t.Fatalf("%s %+v: %.170s (%d), want %.170s (%d)", sql, tc, got, cost, want, wcost)
			}
		}
	}
}

// A pull can stop inside the outer window, before the next producer trap.
// Preparing the typed batch must neither expose nor charge that later row.
func TestLeafTypedPipelinePull(t *testing.T) {
	s := relationSession(t, "typed_pipeline.jed")
	stmt, err := s.Prepare("SELECT v FROM (SELECT 10/(id-$1) AS v FROM r ORDER BY id) d LIMIT 1000")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []int32{3, 514, 258} {
		rows, err := s.QueryPrepared(t.Context(), stmt, k)
		if err != nil {
			t.Fatal(err)
		}
		var first int64
		for i := int32(1); i < k; i++ {
			if !rows.Next() || rows.Row()[0].num != int64(10/(i-k)) {
				t.Fatalf("k=%d, i=%d: %v", k, i, rows.Err())
			}
			if i == 1 {
				first = rows.Cost()
			}
			if got, want := rows.Cost(), first+int64(i-1)*5; got != want {
				t.Fatalf("row %d: cost %d want %d", i, got, want)
			}
		}
		if k != 258 && (rows.Next() || rows.Err() == nil) {
			t.Fatal("expected error on the next pull")
		}
		_ = rows.Close()
	}
}
