package jed

import (
	"reflect"
	"strings"
	"testing"
)

// Compare physical paths on the same session. The corpus cannot tell
// which queries skipped row spools or how many positions reached the reader.
func TestLeafTypedGroupResults(t *testing.T) {
	for _, file := range []string{"", "results.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE r (id i32 PRIMARY KEY,k i32,v i32,tag text,b bool)",
			"INSERT INTO r SELECT g,CASE WHEN g%19=0 THEN NULL ELSE (g%521)*4096 END,CASE WHEN g%521=7 OR g%5=0 THEN NULL ELSE g%37-18 END,CASE WHEN g%7=0 THEN NULL ELSE '東京' END,g%2=0 FROM generate_series(1,2059) g",
		})
		tools := s.engine.session.lane
		check := func(sql string, typed bool) {
			t.Helper()
			tools.relationsOff = true
			want, cost := laneMeteredOutcome(s, sql)
			tools.relationsOff = false
			before := tools.typed.groupResults
			got, spent := laneMeteredOutcome(s, sql)
			if got != want || spent != cost || !strings.HasPrefix(got, "cost") || (tools.typed.groupResults != before) != typed {
				t.Fatalf("%s %s typed=%v want %v\n%.200s (%d) vs %.200s (%d)", file, sql, tools.typed.groupResults != before, typed, got, spent, want, cost)
			}
		}
		for _, sql := range []string{
			"SELECT k,count(k),sum(v),min(v),max(v) FROM r GROUP BY k ORDER BY k DESC NULLS LAST LIMIT 10",
			"SELECT k,count(*),count(v),sum(v),min(v),max(v) FROM r GROUP BY k ORDER BY sum(v) DESC NULLS FIRST,k LIMIT 11 OFFSET 7",
			"SELECT k,sum(v) FROM r GROUP BY k ORDER BY count(*) LIMIT 12 OFFSET 311",
			"SELECT k,count(*) FROM r GROUP BY k ORDER BY count(*) LIMIT 9 OFFSET 2",
			"SELECT b,k,min(tag),max(tag) FROM r GROUP BY b,k ORDER BY max(tag),k,b LIMIT 0",
			"SELECT k,abs(min(v)),sum(v)+1 FROM r GROUP BY k ORDER BY k LIMIT 311 OFFSET 207",
			"SELECT k,count(*),sum(v) FROM r GROUP BY k",
			"SELECT k,min(v),max(v) FROM r GROUP BY k ORDER BY k LIMIT 7 OFFSET 9223372036854775807",
			"SELECT k,max(v) FROM (SELECT k,v+1 AS v FROM r) d GROUP BY k ORDER BY max(v) DESC,k LIMIT 5",
			"WITH c AS MATERIALIZED (SELECT k,v FROM r) SELECT k,count(*),sum(v) FROM c GROUP BY k ORDER BY k LIMIT 10",
		} {
			check(sql, true)
		}
		for _, sql := range []string{
			"SELECT k,sum(v) FROM r GROUP BY k ORDER BY sum(v)+1 LIMIT 10",
			"SELECT k,avg(v) FROM r GROUP BY k ORDER BY k LIMIT 10",
			"SELECT k,count(*) FROM r GROUP BY k HAVING count(*)>1 ORDER BY k LIMIT 10",
		} {
			check(sql, false)
		}
		s.setMaxQueryMemoryBytesRaw(1 << 26)
		check("SELECT k,count(*) FROM r GROUP BY k ORDER BY k LIMIT 10", false)
	}
}

// The group table fits at both budgets. Repeating a variable sort key
// pushes only the full sort across work_mem, even for a tiny window.
func TestLeafTypedGroupResultSpill(t *testing.T) {
	const n = 257
	prefix := strings.Repeat("東京", 70)
	s := laneSession(t, "group_sort.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY, tag text)",
		"INSERT INTO r SELECT g,'" + prefix + "' || g::text FROM generate_series(100,356) g",
	})
	const sql = "SELECT tag,count(*) FROM r GROUP BY tag ORDER BY tag,tag LIMIT 7 OFFSET 5"
	full := n * (int(memoryRow+4*memoryValue) + 3*(len(prefix)+3))
	tools := s.engine.session.lane
	for _, budget := range []int{full - 1, full} {
		s.setWorkMemRaw(budget)
		run := func(off bool) (string, int64, *joinTestSpill) {
			files := &joinTestSpill{}
			s.engine.spill = files
			tools.relationsOff = off
			tools.typed = executionPaths{}
			out, cost := laneMeteredOutcome(s, sql)
			return out, cost, files
		}
		want, wcost, wfiles := run(true)
		got, cost, files := run(false)
		if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || !reflect.DeepEqual(files, wfiles) || (tools.typed.groupResults == 1) != (budget == full) || (len(files.kinds) == 0) != (budget == full) {
			t.Fatalf("work_mem %d: paths %+v, spills %v vs %v, cost %d vs %d", budget, tools.typed, files.kinds, wfiles.kinds, cost, wcost)
		}
	}
	cursor, err := s.queryValues(sql, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cursor.Close()
	if !cursor.Next() {
		t.Fatalf("first group: %v", cursor.Err())
	}
	c := cursor.cursor.(*bufferedScanCursor)
	if c.em.typed == nil || c.em.typed.source.n != n || len(c.em.typed.order) != 7 || cap(c.em.typed.order) != 7 {
		t.Fatal("expected a full group relation and only the requested prefix of positions")
	}
	if err := cursor.Close(); err != nil || c.em.typed != nil {
		t.Fatalf("early close retained groups: %v", err)
	}
}
