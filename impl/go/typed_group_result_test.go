package jed

import (
	"fmt"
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
			"SELECT k,avg(v) FROM r GROUP BY k ORDER BY k LIMIT 10",
			"SELECT k,avg(v),sum(v::i64) FROM r GROUP BY k",
			"SELECT k,avg(v) AS a FROM r GROUP BY k ORDER BY a DESC NULLS FIRST,k LIMIT 17 OFFSET 3",
			"SELECT k,count(*) FROM r GROUP BY k ORDER BY avg(v),k LIMIT 13 OFFSET 249",
			"SELECT k,avg(v),sum(v),count(v) FROM r GROUP BY k HAVING avg(v) IS NULL OR avg(v)>0 ORDER BY avg(v)*2,k LIMIT 19",
			"SELECT k,avg(v)::text,sum(v::i64) FROM r GROUP BY k ORDER BY sum(v::i64),avg(v) DESC,k",
			"WITH c AS MATERIALIZED (SELECT k,v FROM r) SELECT k,avg(v) FROM c GROUP BY k ORDER BY avg(v) DESC,k LIMIT 17",
			"SELECT k,avg(x),max(x) FROM (SELECT k,v+1 AS x FROM r) d GROUP BY k HAVING avg(x)>0 ORDER BY avg(x),k LIMIT 11",
			"SELECT k,min(tag) FROM r GROUP BY k HAVING k>0 ORDER BY min(tag)||'x',k LIMIT 7",
			"SELECT k::text AS label,count(*) FROM r GROUP BY k ORDER BY label DESC NULLS FIRST,k LIMIT 10 OFFSET 2",
			"SELECT k,count(*) FROM r GROUP BY k ORDER BY k::varchar(2),k DESC LIMIT 17",
			"SELECT k,min(v) FROM r GROUP BY k ORDER BY CASE WHEN min(v)>0 THEN '' ELSE NULL END,k",
			"WITH c AS MATERIALIZED (SELECT k,v FROM r) SELECT k,count(*) FROM c GROUP BY k HAVING sum(v)>0 ORDER BY sum(v)::text,k LIMIT 13",
			"SELECT k,sum(v) FROM (SELECT k,v+1 AS v FROM r) d GROUP BY k ORDER BY sum(v)::text,k DESC LIMIT 20 OFFSET 8",
			"SELECT k/4096 AS bucket,count(*),sum(k/4096) FROM r GROUP BY 1 HAVING k/4096>9 ORDER BY sum(v)+count(*) DESC,bucket LIMIT 11 OFFSET 13",
			"SELECT k/4096 AS bucket,count(*) FROM r GROUP BY bucket ORDER BY bucket NULLS FIRST LIMIT 9",
			"SELECT v>0,b,k+0,min(tag),max(k) FROM r GROUP BY v>0,b,k+0 ORDER BY k+0,b,v>0",
			"SELECT count(*) FROM r GROUP BY k+1 ORDER BY k+1 NULLS FIRST LIMIT 10",
			"SELECT k::f64/2::f64,count(*) FROM r GROUP BY 1 ORDER BY 1 LIMIT 13",
			"SELECT (k/4096)::i16,count(*) FROM r GROUP BY 1 ORDER BY 1 LIMIT 13",
			"SELECT k::text,count(*) FROM r GROUP BY 1 ORDER BY 1 NULLS FIRST LIMIT 12",
			"WITH c AS MATERIALIZED (SELECT k,v,b FROM r) SELECT k+1,b,v>0,sum(k) FROM c GROUP BY k+1,b,v>0 ORDER BY 1,2,3 LIMIT 15",
			"SELECT k+0,sum(v) FROM (SELECT k,v+1 AS v FROM r) d GROUP BY k+0 HAVING sum(v)>0 ORDER BY sum(v)+1,k+0 LIMIT 17",
			"WITH c AS MATERIALIZED (SELECT k,v FROM r) SELECT k/4096,count(*) FROM c WHERE v>0 GROUP BY k/4096 HAVING count(*)>1 ORDER BY k/4096 LIMIT 17",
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
			"SELECT k,sum(v) FROM r GROUP BY k ORDER BY sum(v)+1 LIMIT 10",
			"SELECT k,sum(v) FROM r GROUP BY k HAVING k IS NOT NULL ORDER BY sum(v)::f64*1.25::f64,k LIMIT 10",
			"SELECT k,sum(v) FROM r GROUP BY k HAVING k>0 ORDER BY CASE WHEN count(*)>100 THEN sum(v) ELSE NULL END,k LIMIT 11",
			"SELECT k,count(*) FROM r GROUP BY k HAVING count(*)>1 ORDER BY k LIMIT 10",
			"SELECT k,sum(v) FROM r GROUP BY k HAVING count(v)>0 LIMIT 12 OFFSET 251",
			"SELECT k,sum(v) FROM r GROUP BY k HAVING count(v)>500 ORDER BY sum(v)+1",
			"SELECT k,min(tag) FROM r GROUP BY k HAVING min(tag) LIKE '東%' ORDER BY count(*)+1,min(tag),k LIMIT 21",
			"SELECT k,count(*) FROM r GROUP BY k HAVING abs(sum(v))>10 ORDER BY abs(sum(v)) DESC,k LIMIT 19 OFFSET 13",
			"SELECT k,sum(v) FROM r GROUP BY k HAVING k>1048576 ORDER BY sum(v)*2,k DESC",
			"SELECT k,sum(v) FROM r GROUP BY k HAVING k<>4096 ORDER BY 4096/(k-4096),k LIMIT 7",
			"SELECT k,sum(v) FROM r GROUP BY k HAVING count(v)>0 AND sum(v)/count(v)>-10 ORDER BY count(v)>2,CASE WHEN sum(v)>0 THEN sum(v) END,k LIMIT 15",
			"SELECT k,count(*) FROM r GROUP BY k HAVING k IS NULL OR count(v)>0 ORDER BY sum(v)+count(*),count(v) DESC,k OFFSET 19",
			"SELECT k,count(*) FROM (SELECT k,v+1 AS v FROM r) d GROUP BY k HAVING sum(v)>0 ORDER BY sum(v)+1,k LIMIT 17",
			"WITH c AS MATERIALIZED (SELECT k,v FROM r) SELECT k,count(*) FROM c GROUP BY k HAVING sum(v)>0 ORDER BY sum(v)+1,k LIMIT 17",
		} {
			check(sql, true)
		}
		check("SELECT a.k+1,count(*) FROM r a JOIN r b ON a.k=b.k GROUP BY a.k+1 ORDER BY 1 LIMIT 12", file != "")
		check("SELECT k%11,count(*) FROM r GROUP BY 1 ORDER BY 1", false)

		for _, sql := range []string{
			"SELECT k/4096,count(*) FROM r GROUP BY 1 HAVING k/4096>0 ORDER BY 1/(k/4096-300) LIMIT 2",
			"SELECT k,count(*) FROM r GROUP BY k HAVING 1/(k-1228800)>0 OR k>0 ORDER BY k+2147483647 LIMIT 1",
			"SELECT k,count(*) FROM r GROUP BY k ORDER BY k+2147479551,1/(k-4096) LIMIT 1",
			"SELECT k,count(*) FROM r GROUP BY k HAVING k>0 ORDER BY k,1/(k-1228800) LIMIT 0",
		} {
			tools.relationsOff = true
			want, cost := laneMeteredOutcome(s, sql)
			tools.relationsOff = false
			tools.typed = executionPaths{}
			got, spent := laneMeteredOutcome(s, sql)
			if got != want || spent != cost || !strings.HasPrefix(got, "22012") || tools.typed.replayed != 1 || tools.typed.groupResults != 1 {
				t.Fatalf("%s %s paths %+v: %s (%d) vs %s (%d)", file, sql, tools.typed, got, spent, want, cost)
			}
		}
		// A late key failure precedes an earlier row's operand error.
		// A typed attempt must rewind before replaying the two passes.
		sql := "WITH c AS MATERIALIZED (SELECT id,k FROM r) SELECT 1/(id-1025),sum(k+2147483647) FROM c GROUP BY 1"
		tools.relationsOff = true
		want, cost := laneMeteredOutcome(s, sql)
		tools.relationsOff = false
		tools.typed = executionPaths{}
		got, spent := laneMeteredOutcome(s, sql)
		if got != want || spent != cost || !strings.HasPrefix(got, "22012") || tools.typed.replayed != 1 {
			t.Fatalf("%s key replay %+v: %s (%d) vs %s (%d)", file, tools.typed, got, spent, want, cost)
		}
		s.setMaxQueryMemoryBytesRaw(1 << 26)
		check("SELECT k,count(*) FROM r GROUP BY k ORDER BY k LIMIT 10", true)
		check("SELECT k,avg(v) FROM r GROUP BY k ORDER BY avg(v) LIMIT 10", true)
		check("SELECT k+1,count(*) FROM r GROUP BY k+1 ORDER BY k+1 LIMIT 10", true)
	}
}

// The group table fits at both budgets. The logical copies of a text
// key push only the full sort across work_mem, even for a tiny window.
// An alias for a computed expression adds a slot before the sort.
func TestLeafTypedGroupResultSpill(t *testing.T) {
	const n = 257
	prefix := strings.Repeat("東京", 70)
	s := laneSession(t, "group_sort.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY, tag text)",
		"INSERT INTO r SELECT g,'" + prefix + "' || g::text FROM generate_series(100,356) g",
	})
	for _, tc := range []struct {
		sql   string
		slots int
	}{
		{"SELECT lower(tag) AS keytext,count(*) FROM r GROUP BY 1 ORDER BY keytext LIMIT 7 OFFSET 5", 4},
		{"SELECT tag,count(*) FROM r GROUP BY tag ORDER BY tag,tag LIMIT 7 OFFSET 5", 4},
		{"SELECT tag,count(*) FROM r GROUP BY tag HAVING tag IS NOT NULL ORDER BY length(tag)+1,tag,tag LIMIT 7 OFFSET 5", 6},
	} {
		sql := tc.sql
		full := n * (int(memoryRow) + tc.slots*int(memoryValue) + 3*(len(prefix)+3))
		for _, limit := range []int64{0, 1 << 40} {
			s.setMaxCostRaw(limit)
			checkGroupSpill(t, s, sql, full)
		}
		cursor, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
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
}

// The materialized input and group table both fit. Only the extra
// synthetic key slot on rows surviving WHERE can spill.
func TestLeafTypedGroupKeySpill(t *testing.T) {
	s := laneSession(t, "group_key.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY, k i32)",
		"INSERT INTO r SELECT g,g%257 FROM generate_series(1,4096) g",
	})
	const sql = "WITH c AS MATERIALIZED (SELECT id,k FROM r) SELECT k+1,count(*) FROM c WHERE id>256 GROUP BY k+1 ORDER BY k+1 LIMIT 9"
	const full = (4096 - 256) * int(memoryRow+3*memoryValue)
	checkGroupSpill(t, s, sql, full)
}

func checkGroupSpill(t *testing.T, s *Session, sql string, full int) {
	t.Helper()
	checkGroupSpillAt(t, s, sql, full, false)
}

func checkGroupSpillAt(t *testing.T, s *Session, sql string, full int, duringDecoration bool) {
	t.Helper()
	tools := s.engine.session.lane
	run := func(off bool) (string, int64, *joinTestSpill) {
		files := &joinTestSpill{}
		s.engine.spill = files
		tools.relationsOff = off
		tools.typed = executionPaths{}
		out, cost := laneMeteredOutcome(s, sql)
		return out, cost, files
	}
	for _, budget := range []int{full - 1, full} {
		s.setWorkMemRaw(budget)
		want, wcost, wfiles := run(true)
		got, cost, files := run(false)
		if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || !reflect.DeepEqual(files, wfiles) || (tools.typed.groupResults == 1) != (duringDecoration || budget == full) ||
			(tools.typed.ordered != 0) != (budget == full) || (len(files.kinds) == 0) != (budget == full) {
			t.Fatalf("work_mem %d: paths %+v, spills %v vs %v, cost %d vs %d", budget, tools.typed, files.kinds, wfiles.kinds, cost, wcost)
		}
	}
}

// The group table and the known slots fit throughout. Compare the exact
// decorated and sorted spools when the text payload tips either one over
// work_mem. The first spill can occur before a later expression fails.
func TestLeafTypedGroupTextOrderSpill(t *testing.T) {
	const n = 521
	s := laneSession(t, "group_text_order.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32)",
		"INSERT INTO r SELECT g,g FROM generate_series(100,620) g",
	})
	tools := s.engine.session.lane
	run := func(sql string, off bool) (string, int64, *joinTestSpill) {
		files := &joinTestSpill{}
		s.engine.spill = files
		tools.relationsOff = off
		tools.typed = executionPaths{}
		got, cost := laneMeteredOutcome(s, sql)
		return got, cost, files
	}
	prefix := strings.Repeat("東京", 60)
	const base = "SELECT k,count(*) FROM r GROUP BY k "
	key := "'" + prefix + "'||k::text"
	// One computed key, its sort copy and a bare tie breaker.
	full := n * (int(memoryRow+5*memoryValue) + 2*(len(prefix)+3))
	for _, tc := range []struct {
		order  string
		budget int
		result string
	}{
		{"ORDER BY " + key + ",k LIMIT 9 OFFSET 3", full, "cost "},
		{"ORDER BY " + key + ",k LIMIT 9 OFFSET 3", full - 1, "cost "},
		{"HAVING k>355 ORDER BY " + key + ",k LIMIT 9 OFFSET 3", full / 3, "cost "},
		{"HAVING k%7<>0 ORDER BY count(*)," + key + ",k+1," + key + " DESC,k LIMIT 10", full / 2, "cost "},
		{"ORDER BY " + key + ",1/(k-619),k LIMIT 0", full / 3, "22012"},
		{"ORDER BY " + key + ",1/(k-619),k LIMIT 0", full * 2, "22012"},
	} {
		s.setWorkMemRaw(tc.budget)
		sql := base + tc.order
		want, wcost, wfiles := run(sql, true)
		got, cost, files := run(sql, false)
		if got != want || cost != wcost || !strings.HasPrefix(got, tc.result) || !reflect.DeepEqual(files, wfiles) ||
			tools.typed.groupResults != 1 || (tc.budget >= full) != (len(files.kinds) == 0) ||
			(tools.typed.ordered != 0) != (tc.budget == full) {
			t.Fatalf("work_mem %d: paths %+v, spills %v vs %v, cost %d vs %d, %.120s vs %.120s", tc.budget, tools.typed, files.kinds, wfiles.kinds, cost, wcost, got, want)
		}
	}
}

// The cast writes into block-owned spans. Exercise the two float
// renderers, a 20-byte integer and NULLs against the scalar evaluator.
func TestLeafTypedGroupTextCasts(t *testing.T) {
	s := laneSession(t, "group_text_casts.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY, a f32, b f64, c i64)",
		"INSERT INTO r SELECT g,CASE WHEN g%3=0 THEN '-0'::f32 ELSE '0.000000123456'::f32 END,CASE WHEN g%5=0 THEN 'NaN'::f64 ELSE 'Infinity'::f64 END,CASE WHEN g%7=0 THEN NULL ELSE '-9223372036854775808'::i64 END FROM generate_series(1,521) g",
	})
	tools := s.engine.session.lane
	for _, order := range []string{"min(a)::text,max(b)::text,min(c)::text", "min(c)::text NULLS FIRST,min(a)::text DESC", "'" + strings.Repeat("東京", 200) + "'||min(c)::text"} {
		sql := "SELECT id,count(*) FROM r GROUP BY id ORDER BY " + order + ",id"
		tools.relationsOff = true
		want, wcost := laneMeteredOutcome(s, sql)
		tools.relationsOff = false
		tools.typed = executionPaths{}
		got, cost := laneMeteredOutcome(s, sql)
		if got != want || cost != wcost || !strings.HasPrefix(got, "cost ") || tools.typed.groupResults != 1 || tools.typed.ordered != 1 {
			t.Fatalf("paths %+v: %.100s vs %.100s (%d vs %d)", tools.typed, got, want, cost, wcost)
		}
	}
}

// Each large group sum needs more than 128 bits. The average can still
// be small, and the same ordered column has several display scales.
func TestLeafTypedGroupExactResults(t *testing.T) {
	s := laneSession(t, "exact.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,w numeric(38,0),d numeric(12,2),x f64)",
		"INSERT INTO r SELECT g,g%521,CASE WHEN g%521=0 THEN NULL WHEN g%3=1 THEN -99999999999999999999999999999999999999 ELSE 99999999999999999999999999999999999999 END,CASE WHEN g%521=0 THEN NULL WHEN g%5=0 THEN 0 ELSE (g%111-55)/100.0 END,g%7 FROM generate_series(1,5210) g",
	})
	tools := s.engine.session.lane
	for _, sql := range []string{
		"SELECT k,sum(w),avg(w),avg(d),sum(d),min(d),max(d),avg(x) FROM r GROUP BY k ORDER BY avg(d) NULLS FIRST,sum(w) DESC,k",
		"SELECT k,sum(w),avg(w) FROM r GROUP BY k ORDER BY sum(w) DESC,k LIMIT 10 OFFSET 256",
		"SELECT k,avg(d)::text FROM r GROUP BY k HAVING sum(w)>0 ORDER BY avg(d)+0.001 DESC,k LIMIT 10",
		"SELECT k,avg(w),sum(w) FROM r GROUP BY k ORDER BY sum(w) LIMIT 0",
	} {
		tools.relationsOff = true
		want, wcost := laneMeteredOutcome(s, sql)
		tools.relationsOff = false
		tools.typed = executionPaths{}
		got, cost := laneMeteredOutcome(s, sql)
		if got != want || cost != wcost || !strings.HasPrefix(got, "cost ") || tools.typed.groupResults != 1 || tools.typed.ordered != 1 {
			t.Fatalf("%s paths %+v, cost %d vs %d, %.140s vs %.140s", sql, tools.typed, cost, wcost, got, want)
		}
	}
}

func TestLeafTypedGroupExactSpill(t *testing.T) {
	const n = 521
	s := laneSession(t, "exact_spill.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32)",
		"INSERT INTO r SELECT g,g FROM generate_series(100,620) g",
	})
	// Every AVG has three integer digits and sixteen fractional digits.
	// The hidden result, appended expression and sort key all own it.
	const sql = "SELECT k FROM r GROUP BY k ORDER BY avg(k),k,k,k,k,k LIMIT 7"
	full := n * int(memoryRow+9*memoryValue+3*5*memoryDecimalGroup)
	checkGroupSpill(t, s, sql, full)

	// The scale and width of the computed key become known during
	// decoration. Check the last-row spill without repeating the addition.
	const computed = "SELECT k FROM r GROUP BY k ORDER BY avg(k)+1.0,k,k,k,k,k LIMIT 7"
	checkGroupSpillAt(t, s, computed, full, true)
	s.setMaxCostRaw(1 << 40)
	checkGroupSpillAt(t, s, computed, full, true)
}

// Blocking work can be discarded. After the first pull, the exact
// expression that trips the guard and all previously returned rows matter.
func TestLeafTypedGroupCeiling(t *testing.T) {
	for _, file := range []string{"", "ceiling.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE r(id i32 PRIMARY KEY,k i32,v i32,d numeric(12,2),tag text)",
			"INSERT INTO r SELECT g,g%521,CASE WHEN g%13=0 THEN NULL ELSE g%31 END,(g%97-40)/100.0,CASE WHEN g%5=0 THEN NULL ELSE '東京' END FROM generate_series(1,1600) g",
		})
		tools := s.engine.session.lane
		for _, sql := range []string{
			"SELECT k,count(*),sum(v),min(v),max(v) FROM r GROUP BY k ORDER BY k LIMIT 10 OFFSET 251",
			"SELECT k+1,count(*)+1 FROM r GROUP BY k HAVING count(v)>0 ORDER BY sum(v)+1 DESC,k LIMIT 7",
			"SELECT k,avg(d)::text FROM r GROUP BY k HAVING avg(d)>0 ORDER BY avg(d) DESC,k LIMIT 5",
			"SELECT k,min(tag) FROM r GROUP BY k ORDER BY min(tag)||'!',k LIMIT 0",
			"SELECT k,abs(sum(v)),(k+1)*2 FROM r GROUP BY k ORDER BY k LIMIT 4",
			"SELECT k,count(*),CASE WHEN k>1 THEN (k+1)*2 ELSE k END FROM r GROUP BY k ORDER BY k LIMIT 5",
		} {
			top := laneRowPathSpend(s, sql)
			s.setMaxCostRaw(top + 1)
			tools.typed = executionPaths{}
			before := tools.fallbacks
			laneMatchesRowPath(t, s, sql, "one unit left")
			if tools.typed.groupResults != 1 || tools.typed.ordered != 1 || tools.fallbacks != before {
				t.Fatalf("%s %s: paths %+v fallbacks %d", file, sql, tools.typed, tools.fallbacks-before)
			}
			for limit := top - 18; limit <= top; limit++ {
				s.setMaxCostRaw(limit)
				laneMatchesRowPath(t, s, sql, fmt.Sprintf("limit %d", limit))
			}
			s.setMaxCostRaw(0)
		}
		for _, sql := range []string{
			"SELECT k,count(*) FROM r GROUP BY k HAVING 1/(k-300)>0 ORDER BY k",
			"SELECT k,count(*) FROM r GROUP BY k ORDER BY 1/(k-300) LIMIT 0",
			"SELECT k,sum(v)+1 FROM r GROUP BY k HAVING sum(v)>0 LIMIT 4",
		} {
			laneSweepMaxCost(t, s, sql, 347)
		}
		laneSweepLifetime(t, s, "SELECT k,count(*)+1 FROM r GROUP BY k HAVING k>0 ORDER BY k+1 LIMIT 5", 1267)
	}
}

func TestLeafTypedGroupCeilingPull(t *testing.T) {
	s := laneSession(t, "pull.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY,k i32)",
		"INSERT INTO r SELECT g,g%521 FROM generate_series(1,1600) g",
	})
	checkGroupCeilingPull(t, s, "", "r")
	s.setMaxQueryMemoryBytesRaw(1 << 24)
	checkGroupCeilingPull(t, s, "WITH c AS MATERIALIZED (SELECT k FROM r) ", "c")
}

func checkGroupCeilingPull(t *testing.T, s *Session, prefix, source string) {
	t.Helper()
	tools := s.engine.session.lane
	for _, output := range []string{"k", "k,(k+1)*2", "abs(k),k+1,(k+1)*2", "k,1/(k-4)"} {
		sql := prefix + "SELECT " + output + ",count(*) FROM " + source + " GROUP BY k ORDER BY k LIMIT 8"
		checkTypedCeilingPull(t, s, sql)
		if tools.typed.ordered != 1 {
			t.Fatalf("%s: expected typed order, got %+v", sql, tools.typed)
		}
	}
}

func TestLeafTypedCTECeilingPull(t *testing.T) {
	for _, file := range []string{"", "cte-pull.jed"} {
		s := distinctSession(t, file)
		s.setMaxQueryMemoryBytesRaw(1 << 26)
		for _, tail := range []string{
			"SELECT DISTINCT k,tag FROM c ORDER BY k,tag LIMIT 8",
			"SELECT DISTINCT k FROM c LIMIT 8",
			"SELECT id,row_number() OVER (ORDER BY tag,id) FROM c ORDER BY tag,id LIMIT 8",
			"SELECT k,id+1,abs(k) FROM c ORDER BY tag,id LIMIT 8",
		} {
			checkTypedCeilingPull(t, s, "WITH c AS MATERIALIZED (SELECT id,k,tag FROM t) "+tail)
		}
	}
}

func checkTypedCeilingPull(t *testing.T, s *Session, sql string) {
	t.Helper()
	tools := s.engine.session.lane
	top := laneRowPathSpend(s, sql)
	for limit := top - 10; limit <= top+1; limit++ {
		tools.typed = executionPaths{}
		s.setMaxCostRaw(limit)
		a, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		for {
			got := a.Next()
			tools.ceilingOff = true
			want := b.Next()
			tools.ceilingOff = false
			if got != want || a.Cost() != b.Cost() || fmt.Sprint(a.Err()) != fmt.Sprint(b.Err()) || got && !reflect.DeepEqual(a.Row(), b.Row()) {
				t.Fatalf("%s limit %d: got %t %v cost %d vs %t %v cost %d", sql, limit, got, a.Err(), a.Cost(), want, b.Err(), b.Cost())
			}
			if !got {
				break
			}
		}
		_ = a.Close()
		_ = b.Close()
	}
}

type blockingMemoryOutcome struct {
	out        string
	cost, peak int64
	files      *joinTestSpill
}

// Scratch peaks can differ when execution stops within a batch. Keep
// checking the actual bound, budget debit, result and spill cleanup.
func (got blockingMemoryOutcome) matches(want blockingMemoryOutcome, memory int64) bool {
	if strings.HasPrefix(got.out, "54P01") && (memory == 0 || got.peak <= memory && want.peak <= memory) {
		return got.out == want.out && got.cost == want.cost && reflect.DeepEqual(got.files, want.files)
	}
	return reflect.DeepEqual(got, want)
}

func blockingMemoryRun(t *testing.T, s *Session, disk bool) func(string, bool, int64, int64) blockingMemoryOutcome {
	tools := s.engine.session.lane
	return func(sql string, off bool, mem, limit int64) blockingMemoryOutcome {
		tools.relationsOff = off
		tools.typed = executionPaths{}
		s.setMaxQueryMemoryBytesRaw(mem)
		s.setMaxCostRaw(limit)
		var files *joinTestSpill
		if disk {
			files = &joinTestSpill{}
			s.engine.spill = files
		}
		resetQueryMemoryPeak()
		before := queryMemoryUnderflowsForTooling()
		out, cost := laneMeteredOutcome(s, sql)
		if queryMemoryUnderflowsForTooling() != before {
			t.Fatalf("account underflow for %s", sql)
		}
		return blockingMemoryOutcome{out, cost, queryMemoryPeakForTooling(), files}
	}
}

// Hold the input and settings constant while forcing the ordinary group
// output path. Compare admission and failure prefixes as well as SQL rows.
func TestLeafTypedGroupMemory(t *testing.T) {
	for _, file := range []string{"", "group-memory.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE r(id i32 PRIMARY KEY,k i32,d numeric(12,2),tag text)",
			"INSERT INTO r SELECT g,g%521,CASE WHEN g%521=7 THEN NULL ELSE (g%97-40)/100.0 END,CASE WHEN g%7=0 THEN NULL WHEN g%2=0 THEN '東京' ELSE 'xyz' END FROM generate_series(1,1600) g",
		})
		tools := s.engine.session.lane
		run := blockingMemoryRun(t, s, file != "")
		for _, sql := range []string{
			"SELECT k,count(*) FROM r GROUP BY k",
			"SELECT k,count(*) FROM r GROUP BY k HAVING count(*)>5",
			"SELECT k,min(tag),sum(d) FROM r GROUP BY k HAVING avg(d)>0 ORDER BY sum(d),k LIMIT 11 OFFSET 17",
			"SELECT k,min(d),max(d),sum(d),count(d) FROM r GROUP BY k ORDER BY min(d),max(d),sum(d),count(d),k LIMIT 10",
			"SELECT k,avg(d) FROM r GROUP BY k ORDER BY avg(d)+1.0,k,k,k,k,k LIMIT 5",
			"SELECT k,min(tag) FROM r GROUP BY k HAVING k>40 ORDER BY min(tag)||'東京',k LIMIT 0",
			"SELECT k,count(*) FROM r GROUP BY k HAVING 1/(k-300)>0 ORDER BY k",
			"SELECT k,count(*) FROM r GROUP BY k ORDER BY 1/(k-300),k LIMIT 4",
		} {
			const high = 1 << 28
			base := run(sql, true, high, 0)
			if !strings.HasPrefix(base.out, "cost ") && !strings.HasPrefix(base.out, "22012") {
				t.Fatal(sql, base.out)
			}
			for _, limits := range [][2]int64{{high, 0}, {base.peak, 0}, {base.peak - 1, 0}, {high, base.cost + 1}, {base.peak, base.cost - 2}} {
				want := run(sql, true, limits[0], limits[1])
				got := run(sql, false, limits[0], limits[1])
				if !got.matches(want, limits[0]) {
					t.Fatalf("%s %s limits %v: got %.80s cost %d peak %d spills %v, want %.80s cost %d peak %d spills %v", file, sql, limits, got.out, got.cost, got.peak, got.files, want.out, want.cost, want.peak, want.files)
				}
				if limits[1] == 0 && limits[0] >= base.peak && strings.HasPrefix(base.out, "cost ") && tools.typed.groupResults != 1 {
					t.Fatalf("no typed groups for %s", sql)
				}
			}
		}
	}
}

func TestLeafTypedGroupMemoryPull(t *testing.T) {
	s := laneSession(t, "group-memory-pull.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32)",
		"INSERT INTO r SELECT g,g%521 FROM generate_series(1,1600) g",
	})
	s.setMaxQueryMemoryBytesRaw(1 << 26)
	for _, drain := range []bool{false, true} {
		rows, err := s.queryValues("SELECT k,count(*) FROM r GROUP BY k ORDER BY k LIMIT 2 OFFSET 7", nil)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatal(rows.Err())
		}
		c := rows.cursor.(*bufferedScanCursor)
		want := int64(521) * (memoryRow + 3*memoryValue)
		if c.em.typed == nil || c.em.typed.retained != want || *c.meter.query.used != want {
			t.Fatalf("expected full spool of %d bytes, got %d", want, *c.meter.query.used)
		}
		if drain {
			for rows.Next() {
			}
			if rows.Err() != nil {
				t.Fatal(rows.Err())
			}
			if *c.meter.query.used != 0 {
				t.Fatal("exhausted cursor retained group results")
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if *c.meter.query.used != 0 {
			t.Fatal("closed cursor retained group results")
		}
	}
}
