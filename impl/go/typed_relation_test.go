package jed

import (
	"context"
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
		check("WITH c AS MATERIALIZED (SELECT y,x,b,a,p,id,p AS dup FROM r) SELECT id,a,b,x,y,p,dup FROM c ORDER BY id", 1)
		check("SELECT id,v*3,v+v FROM (SELECT id,p*q AS v FROM r) d WHERE v>0 OFFSET 65", 1)
		check("SELECT a,b,x+y,-v FROM (SELECT a,b,x,y,x*y AS v FROM r ORDER BY id DESC LIMIT 813 OFFSET 95) d WHERE x*x>y", 1)
		check("WITH c AS NOT MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT v+id FROM c WHERE v%3=1", 1)
		check("WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT sum(v+1),count(*),max(v),min(id) FROM c WHERE v>0", 1)
		check("WITH d AS MATERIALIZED (SELECT x*x+y AS v FROM r) SELECT sum(v),avg(v),min(v),max(v),count(v) FROM d WHERE v IS NOT NULL", 1)
		check("WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT (SELECT sum(v) FROM c WHERE v>0),(SELECT count(*) FROM c WHERE v<0)", 2)
		check("WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r), f AS MATERIALIZED (SELECT v*2 AS w,id FROM c WHERE v>0) SELECT w+id FROM f WHERE w>20", 2)
		check("WITH e AS MATERIALIZED (SELECT z*2 AS v FROM (SELECT p*q AS z FROM r) d WHERE z>0) SELECT sum(v) FROM e", 2)
		check("SELECT id, v FROM (SELECT id,p AS v FROM r) d OFFSET 250", 1)
		check("SELECT 31 IN (SELECT p*q FROM r), EXISTS(SELECT p+q FROM r WHERE p*q>0), (SELECT p*q FROM r LIMIT 1)", 0)
		check("SELECT 12 = ANY (SELECT p+q FROM r),ARRAY(SELECT p*q FROM r LIMIT 3)", 0)
		check("WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM r) SELECT a.id,b.v FROM c a JOIN c b ON a.id=b.id LIMIT 5", 0)
	}
}

func TestLeafTypedRelationPull(t *testing.T) {
	s := relationSession(t, "typed_pull.jed")
	for _, sql := range []string{
		"WITH c AS MATERIALIZED (SELECT p,q FROM r) SELECT DISTINCT p,q FROM c ORDER BY p,q LIMIT 513 OFFSET 59",
		"SELECT DISTINCT p,q FROM r LIMIT 513 OFFSET 59",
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

// Confirm direct batch consumption on disk. The control keeps the same
// pipeline and forces ordered row pulls, including after late traps.
func TestLeafTypedPipelineAggregate(t *testing.T) {
	s := relationSession(t, "typed_aggregate.jed")
	tools := s.engine.session.lane
	s.setMaxQueryMemoryBytesRaw(2048)
	s.setWorkMemRaw(1)
	for _, tc := range []struct{ sql, prefix string }{
		{"SELECT count(*),count(v),sum(v),min(v),max(v),sum(v+id) FROM (SELECT id,p*q AS v FROM r) d WHERE v>0", "cost"},
		{"WITH d AS (SELECT id,x*x+y AS v FROM r) SELECT sum(v),avg(v),min(v),max(v) FROM d WHERE v>25", "cost"},
		{"SELECT sum(v),avg(v),min(v),max(v) FROM (SELECT x*x+y AS v FROM r WHERE p>q ORDER BY id DESC LIMIT 535 OFFSET 77) d", "cost"},
		{"SELECT sum(v),avg(v),min(k),max(k) FROM (SELECT b+id AS v,a AS k FROM r ORDER BY id LIMIT 1025 OFFSET 193) d WHERE k<>2", "cost"},
		{"SELECT count(*),sum(v+q) FROM (SELECT q,p*q AS v FROM r WHERE p>0 ORDER BY id LIMIT 359 OFFSET 257) d WHERE v IS NULL OR v<>0", "cost"},
		{"SELECT sum(v) FROM (SELECT z*2 AS v FROM (SELECT p*q AS z FROM r) d WHERE z>0) e", "cost"},
		{"WITH a AS (SELECT id,p*q AS v FROM r WHERE q>0 ORDER BY id DESC LIMIT 623 OFFSET 23), b AS (SELECT id,v+id AS w FROM a WHERE v IS NULL OR v>0 LIMIT 271 OFFSET 11) SELECT count(*),count(w),sum(w),min(w),max(w) FROM (SELECT w*2 AS w FROM b WHERE id%3<>0 OFFSET 13) d WHERE w>0", "cost"},
		{"SELECT sum(v),avg(v),min(v),max(v) FROM (SELECT x+y AS v FROM (SELECT x*x AS x,y FROM r ORDER BY id DESC LIMIT 1101) d WHERE y>0 LIMIT 420 OFFSET 56) e WHERE v>25", "cost"},
		{"SELECT count(*),sum(v) FROM (SELECT id+v AS v FROM (SELECT id,2 AS v FROM r) d OFFSET 300) e WHERE v%2=0", "cost"},
		{"SELECT count(*) FROM (SELECT id,1/(id-861) AS v FROM (SELECT id FROM r LIMIT 1400) a OFFSET 90) b WHERE id>999", "22012"},
		{"SELECT sum(w) FROM (SELECT 1/(k-777) AS w FROM (SELECT id+0 AS k FROM r ORDER BY id) a WHERE k>1 LIMIT 712 OFFSET 40) b WHERE w<>0", "cost"},
		{"SELECT sum(2147483647+(k-615)) FROM (SELECT k,1/(k-617) AS x FROM (SELECT id+0 AS k FROM r ORDER BY id) a LIMIT 1000 OFFSET 5) b WHERE x IS NOT NULL", "22003"},
		{"SELECT sum(1/(k-617)) FROM (SELECT id+0 AS k FROM r) d", "22012"},
		{"SELECT sum(k) FROM (SELECT id+0 AS k FROM r) d WHERE 1/(k-617)>0", "22012"},
		{"SELECT sum(2147483647+(k-615)),min(v) FROM (SELECT id+0 AS k,1/(id-617) AS v FROM r ORDER BY id) d", "22003"},
	} {
		n, b := tools.relations, tools.pipelineBatches
		got, cost := laneMeteredOutcome(s, tc.sql)
		if tools.pipelineBatches-b < 2 || tools.relations != n {
			t.Errorf("%s: got %d batches and %d owned relations", tc.sql, tools.pipelineBatches-b, tools.relations-n)
		}
		tools.relationsOff = true
		want, wcost := laneMeteredOutcome(s, tc.sql)
		tools.relationsOff = false
		if got != want || cost != wcost || !strings.HasPrefix(got, tc.prefix) {
			t.Errorf("%s: %s (%d), want %s (%d)", tc.sql, got, cost, want, wcost)
		}
	}
}

// Compare typed grouping with ordered pulls, including a spill that
// forces previously committed compact statistics into the row table.
func TestLeafTypedPipelineGroup(t *testing.T) {
	s := relationSession(t, "typed_groups.jed")
	check := checkPipelineBatches(t, s)
	for _, sql := range []string{
		"WITH a AS (SELECT id,p*q AS v FROM r ORDER BY id DESC LIMIT 1105 OFFSET 13), b AS (SELECT id%17 AS k,v+id AS w FROM a WHERE v IS NULL OR v<>0 LIMIT 820 OFFSET 100) SELECT k,count(*),sum(z),min(z),max(z) FROM (SELECT k,w*2 AS z FROM b WHERE w>0 OFFSET 17) c GROUP BY k ORDER BY k",
		"SELECT k,count(*),count(v),sum(v),min(v),max(v),sum(v+id) FROM (SELECT id,p*4096 AS k,p*q AS v FROM r) d GROUP BY k ORDER BY k",
		"WITH d AS (SELECT id,p*q AS v FROM r WHERE p>q ORDER BY id DESC LIMIT 891 OFFSET 81) SELECT id%31,count(*),sum(v+id),max(v) FROM d WHERE v>0 GROUP BY id%31 HAVING count(*)>1 ORDER BY 2,1 LIMIT 13 OFFSET 2",
		"SELECT x,sum(v),avg(v),min(v),max(v) FROM (SELECT x,x*x+y AS v FROM r ORDER BY id DESC) d GROUP BY x ORDER BY x",
		"SELECT p,x,count(*),sum(y),avg(y) FROM (SELECT p,x,y FROM r ORDER BY id DESC LIMIT 936 OFFSET 97) d GROUP BY p,x ORDER BY p,x",
		"SELECT a,p%4,sum(b),avg(q),min(q),max(b) FROM (SELECT a,p,q,b+id AS b FROM r) d GROUP BY a,p%4 ORDER BY a,p%4",
		"SELECT k,count(*),sum(a),min(a),max(a) FROM (SELECT a,b AS k FROM r) d GROUP BY k ORDER BY k LIMIT 3",
		"SELECT a,count(*),count(p),sum(p) FROM (SELECT a,p FROM r) d GROUP BY a",
	} {
		check(sql, "cost", false)
	}
	check("SELECT sum(1/(k-617)) FROM (SELECT id+0 AS k FROM r) d GROUP BY k%5", "22012", false)
	check("SELECT sum(2147483647+(k-615)) FROM (SELECT id+0 AS k FROM r) d GROUP BY 1/(k-617)", "22003", false)
	const chain = "SELECT k,count(*),sum(v),min(v),max(v) FROM (SELECT id/32 AS k,z+id AS v FROM (SELECT id,p*q AS z FROM r ORDER BY id LIMIT 1385 OFFSET 7) d WHERE z IS NULL OR z<>0 LIMIT 931 OFFSET 73) e GROUP BY k ORDER BY k"
	s.setWorkMemRaw(4096)
	check(chain, "cost", true)
	check("SELECT k,count(*),sum(v),min(v),max(v) FROM (SELECT id/32 AS k,p*q AS v FROM r) d GROUP BY k ORDER BY k", "cost", true)
	s.setMaxCostRaw(1000000)
	s.setMaxQueryMemoryBytesRaw(1 << 23)
	check(chain, "cost", true)
	// The query account can reject a new group even with ample work memory.
	s.setWorkMemRaw(defaultWorkMem)
	s.setMaxQueryMemoryBytesRaw(4096)
	check("SELECT k,count(*),sum(v),min(v),max(v) FROM (SELECT id/32 AS k,p*q AS v FROM r) d GROUP BY k ORDER BY k", "cost", true)
}

func checkPipelineBatches(t *testing.T, s *Session) func(string, string, bool) {
	t.Helper()
	tools := s.engine.session.lane
	return func(sql, prefix string, spill bool) {
		t.Helper()
		n, b, h := tools.relations, tools.pipelineBatches, tools.handovers
		got, cost := laneMeteredOutcome(s, sql)
		if tools.pipelineBatches-b < 2 || tools.relations != n || (tools.handovers > h) != spill {
			t.Errorf("%s: %d batches, %d owned relations, %d handovers", sql, tools.pipelineBatches-b, tools.relations-n, tools.handovers-h)
		}
		tools.relationsOff = true
		want, wcost := laneMeteredOutcome(s, sql)
		tools.relationsOff = false
		if got != want || cost != wcost || !strings.HasPrefix(got, prefix) {
			t.Errorf("%s: got %.250s (%d), want %.250s (%d)", sql, got, cost, want, wcost)
		}
	}
}

// A text key can move between dictionary and plain regions, or lose
// batch eligibility on a later page. Verify the committed prefix in each
// case, including when a large key tips the table into spill.
func TestLeafTypedPipelineText(t *testing.T) {
	s := laneSession(t, "typed_text.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k text,s text,v i32)",
		"INSERT INTO r SELECT g, CASE WHEN g%13=0 THEN NULL WHEN g%11=0 THEN '' WHEN g<=710 THEN '東京' WHEN g<=1100 THEN 'café' ELSE 'x'||(g%151)::text END, CASE WHEN g%5=0 THEN '東京' WHEN g%7=0 THEN NULL ELSE 'red' END, g%47-23 FROM generate_series(1,2100) AS g",
	})
	check := checkPipelineBatches(t, s)
	for _, sql := range []string{
		"SELECT upper(label),count(*),sum(v) FROM (SELECT lower(k)||s AS label,v FROM r WHERE upper(s)='RED' ORDER BY id DESC) a WHERE lower(label) NOT LIKE 'x5%' GROUP BY 1 ORDER BY 1",
		"SELECT count(*),min(tag),max(tag) FROM (SELECT upper(label)||n::text AS tag FROM (SELECT lower(k) AS label,v+1 AS n FROM r WHERE upper(k)<>'ABC') d WHERE upper(label) LIKE 'X%') a",
		"WITH a AS (SELECT id,k AS name,s,v+1 AS n FROM r ORDER BY id DESC LIMIT 1700 OFFSET 39), b AS (SELECT name AS tag,n*2 AS w FROM a WHERE name IS NULL OR name LIKE 'x%' OR name<s LIMIT 1111 OFFSET 17) SELECT tag,count(*),count(tag),sum(z) FROM (SELECT w+1 AS z,tag FROM b WHERE tag IS NULL OR tag NOT LIKE 'x1%') c GROUP BY tag ORDER BY tag",
		"SELECT k,count(*),count(s),sum(n),min(n),max(n) FROM (SELECT k,s,v*2 AS n FROM r WHERE s='red' OR k IS NULL) a GROUP BY k ORDER BY k",
		"SELECT k,s,n%3,count(*),count(k),count(s),sum(n) FROM (SELECT s,k,v+2 AS n FROM (SELECT v,k,s FROM r ORDER BY id DESC) a WHERE s IS NOT NULL OR k<>'東京') b GROUP BY k,s,n%3 ORDER BY k,s,n%3",
		"SELECT count(*),count(t),sum(n) FROM (SELECT k AS t,v*2 AS n FROM (SELECT k,v FROM r ORDER BY id DESC) a WHERE k IS NULL OR '東京'>=k OFFSET 45) b WHERE t IS NULL OR NOT (t LIKE 'x%' AND n>2)",
		"SELECT a,b,count(*) FROM (SELECT k AS a,k AS b FROM r) d GROUP BY a,b ORDER BY a,b",
	} {
		check(sql, "cost", false)
	}
	check("SELECT sum(n) FROM (SELECT k,1/(id-1381) AS n FROM (SELECT id,k FROM r ORDER BY id) a WHERE k IS NOT NULL) b WHERE k LIKE 'x%'", "22012", false)
	// Four groups, but only two non-empty payloads. A single byte below
	// the exact size must replay the batch that introduces café.
	const keys = "SELECT tag,count(*) FROM (SELECT k AS tag FROM (SELECT k FROM r ORDER BY id LIMIT 1100) a) b GROUP BY tag ORDER BY tag"
	size := 4*int(laneGroupBaseBytes([]aggSpec{{plan: planCountStar}}, zoneRef{})) + len("東京café")
	s.setWorkMemRaw(size)
	check(keys, "cost", false)
	s.setWorkMemRaw(size - 1)
	check(keys, "cost", true)
	const grouped = "SELECT k,count(k),sum(n) FROM (SELECT k,v+1 AS n FROM (SELECT k,v FROM r ORDER BY id) a) b GROUP BY k ORDER BY k"
	s.setWorkMemRaw(4096)
	check(grouped, "cost", true)
	s.setWorkMemRaw(defaultWorkMem)
	s.setMaxQueryMemoryBytesRaw(4096)
	check(grouped, "cost", true)
	s.setMaxQueryMemoryBytesRaw(0)
	mustExec(t, s, "UPDATE r SET k=repeat('z',20000) WHERE id=1801")
	check(grouped, "cost", false)
}

func TestLeafTypedPipelineTextParameters(t *testing.T) {
	s := laneSession(t, "text_params.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k text)",
		"INSERT INTO r SELECT g,CASE WHEN g%3=0 THEN '東京' ELSE 'red' END FROM generate_series(1,1200) g",
	})
	stmt, err := s.Prepare("SELECT count(k) FROM (SELECT k FROM (SELECT k FROM r ORDER BY id DESC LIMIT 1000) a WHERE k LIKE $1 OFFSET 5) b WHERE k<>$2")
	if err != nil {
		t.Fatal(err)
	}
	tools := s.engine.session.lane
	for _, prefix := range []string{"東%", "r%", "東_", "%"} {
		params := []Value{TextValue(prefix), TextValue("blue")}
		before := tools.pipelineBatches
		got, err := prepOutcome(s, stmt, params)
		tools.relationsOff = true
		want, rowErr := prepOutcome(s, stmt, params)
		tools.relationsOff = false
		if err != nil || rowErr != nil || !reflect.DeepEqual(got, want) || (tools.pipelineBatches > before) != (prefix != "東_") {
			t.Fatalf("pattern %q, %d batches: got %v (%v), want %v (%v)", prefix, tools.pipelineBatches-before, got, err, want, rowErr)
		}
	}
}

func TestLeafTypedTextExtrema(t *testing.T) {
	s := laneSession(t, "typed_extrema.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k text,s text,n i32)",
		"INSERT INTO r SELECT g, CASE WHEN g%11=0 THEN NULL WHEN g%13=0 THEN '' WHEN g<900 THEN '東京' WHEN g%2=0 THEN 'café' ELSE 'x'||g::text END, CASE WHEN g%7=0 THEN NULL WHEN g%5=0 THEN 'green' ELSE 'rose' END, g%37-18 FROM generate_series(1,2100) AS g",
	})
	for _, sql := range []string{
		"SELECT min(k),max(k),count(k),count(*),min(s),max(s),sum(n) FROM r WHERE n>0",
		"SELECT n,min(k),max(k),count(k),sum(n) FROM r WHERE s LIKE 'g%' OR n>0 GROUP BY n ORDER BY n",
		"SELECT s,min(k),max(k),count(s),count(k),sum(n) FROM r GROUP BY s ORDER BY s",
		"SELECT n,min(k||'!'),max(k||'!'),min(upper(s)),max(id::text) FROM r GROUP BY n ORDER BY n",
		"SELECT min(upper(k)),max(s||k),count(n::text) FROM r WHERE n>0",
		"SELECT n%4,count(s||k),min(s||k),max(s||k) FROM r GROUP BY n%4 ORDER BY n%4",
		"SELECT k,count(k),min(k),max(k),min(s),max(s) FROM r GROUP BY k ORDER BY k",
		"SELECT n%4,s,min(k),max(k),sum(n*2) FROM r WHERE n<8 GROUP BY n%4,s ORDER BY n%4,s",
	} {
		laneCheck(t, s, sql)
		laneCheckUnderBudgets(t, s, sql)
	}
	// A late filter error refunds the comparisons already made by the
	// direct scan. The ordered path finishes filtering before any folds.
	for _, tail := range []string{"", " GROUP BY s"} {
		sql := "SELECT min(k),max(k) FROM r WHERE 1/(id-1400)=0" + tail
		got, spent := laneMeteredOutcome(s, sql)
		if want := laneRowPathSpend(s, sql); !strings.HasPrefix(got, "22012") || spent != want {
			t.Errorf("%s: got %s after %d units, want 22012 after %d", sql, got, spent, want)
		}
	}
	check := checkPipelineBatches(t, s)
	check("SELECT min(k),max(k),count(k),sum(n) FROM (SELECT k,n FROM r ORDER BY id DESC LIMIT 1523 OFFSET 31) a WHERE k IS NULL OR k<>'x888'", "cost", false)
	check("SELECT min(k),max(k),count(k) FROM (SELECT k FROM r) d WHERE k IS NULL", "cost", false)
	check("WITH a AS (SELECT k,s,id,n*2 AS w FROM r ORDER BY id DESC LIMIT 1975 OFFSET 13), b AS (SELECT k AS tag,s,w+id AS v FROM a WHERE k IS NULL OR k NOT LIKE 'x1%' LIMIT 1200 OFFSET 21) SELECT s,min(tag),max(tag),min(s),max(s),count(tag),sum(z) FROM (SELECT tag,s,v*2 AS z FROM b WHERE v>0 OFFSET 20) c GROUP BY s ORDER BY s", "cost", false)
	check("SELECT n%4,s,min(k),max(k),count(k),sum(n) FROM (SELECT s,k,n FROM r ORDER BY id DESC) a GROUP BY n%4,s ORDER BY n%4,s", "cost", false)
	check("SELECT min(k),max(k),sum(1/(id-1400)) FROM (SELECT k,id FROM r) d", "22012", false)
	const spill = "SELECT k,min(s),max(s),count(s),sum(n) FROM (SELECT n,k,s FROM r ORDER BY id) d GROUP BY k ORDER BY k"
	s.setWorkMemRaw(4096)
	check(spill, "cost", true)
	s.setWorkMemRaw(defaultWorkMem)
	s.setMaxQueryMemoryBytesRaw(4096)
	check(spill, "cost", true)
	s.setMaxQueryMemoryBytesRaw(0)
	mustExec(t, s, "UPDATE r SET s=repeat('z',20000) WHERE id=1801")
	check(spill, "cost", false)
	laneCheck(t, s, "SELECT n,min(s),max(s) FROM r GROUP BY n ORDER BY n")
}

// The first replacement on row 750 grows MIN by 60 bytes. MAX then
// shrinks by 50. The next row drops the remaining MIN payload. Neither
// the final size nor just the row-end size captures both spill boundaries.
func TestLeafTypedTextExtremaPeaks(t *testing.T) {
	s := laneSession(t, "text_extrema_peaks.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,s text,u text)",
		"INSERT INTO r SELECT g,1,CASE WHEN g<750 THEN 'm' WHEN g=750 THEN 'a'||repeat('東',20) ELSE '' END,CASE WHEN g<750 THEN 'b'||repeat('é',25) ELSE 'z' END FROM generate_series(1,1000) AS g",
	})
	base := int(laneGroupBaseBytes([]aggSpec{{plan: planMin}, {plan: planMax}}, zoneRef{}))
	check := checkPipelineBatches(t, s)
	const chain = "SELECT k,min(s),max(u) FROM (SELECT k,s,u FROM (SELECT k,u,s FROM r ORDER BY id) a) b GROUP BY k"
	const direct = "SELECT k,min(s),max(u) FROM r GROUP BY k"
	for _, tc := range []struct {
		work, query int
		spill       bool
	}{
		{base + 62, 0, false},
		{base + 61, 0, true},
		{defaultWorkMem, base + 112, false},
		{defaultWorkMem, base + 111, true},
	} {
		s.setWorkMemRaw(tc.work)
		s.setMaxQueryMemoryBytesRaw(int64(tc.query))
		check(chain, "cost", tc.spill)
		tools := s.engine.session.lane
		h := tools.handovers
		got, _ := laneMeteredOutcome(s, direct)
		if !strings.HasPrefix(got, "cost") || (tools.handovers > h) != tc.spill {
			t.Errorf("direct scan %+v: %s, %d handovers", tc, got, tools.handovers-h)
		}
	}
}

// Compare direct block gathering to the columnar emitter, including exact
// logical peaks, failure prefixes and aliases of an owned text payload.
func TestLeafTypedBareProjection(t *testing.T) {
	s := laneSession(t, "bare.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,v i32,tag text,note text)",
		"INSERT INTO r SELECT g,CASE WHEN g%13=0 THEN NULL ELSE g%101-50 END,CASE WHEN g%11=0 THEN NULL WHEN g%3=0 THEN '' ELSE '東京' END,'n' || (g%31)::text FROM generate_series(1,1103) g",
		"UPDATE r SET note=repeat('a',30000) WHERE id=517",
		"CREATE TABLE prices(id i32 PRIMARY KEY,a numeric(4,2),b numeric(8,1),c numeric(18,2),d numeric(38,4),z numeric(24,-3))",
		"INSERT INTO prices SELECT g,g%11-5,g%23-11,g%157-78,CASE WHEN g%7=0 THEN NULL ELSE (g%5-2)*18446744073709551616.1234 END,(g%17-8)*1000 FROM generate_series(1,1103) g",
	})
	tools := s.engine.session.lane
	type result struct {
		out        string
		cost, peak int64
	}
	run := func(sql string, off bool, mem, cost int64) result {
		tools.relationsOff = off
		tools.typed = executionPaths{}
		s.setMaxQueryMemoryBytesRaw(mem)
		s.setMaxCostRaw(cost)
		resetQueryMemoryPeak()
		out, spent := laneMeteredOutcome(s, sql)
		return result{out, spent, queryMemoryPeakForTooling()}
	}
	for _, tc := range []struct {
		sql    string
		packed int
	}{
		{"WITH c AS MATERIALIZED (SELECT tag,id,v,tag AS dup FROM r) SELECT id,tag,v,dup FROM c ORDER BY id", 1103},
		{"WITH c AS MATERIALIZED (SELECT tag,id,tag AS dup FROM r WHERE id>=37 AND id<1037 AND v IS NOT NULL) SELECT count(*),min(tag),max(dup),sum(id) FROM c", 1000 - (1036/13 - 36/13)},
		{"WITH c AS MATERIALIZED (SELECT note,id,note AS dup FROM r WHERE id>=513 AND id<521) SELECT note,dup FROM c ORDER BY id", -1},
		{"WITH c AS MATERIALIZED (SELECT id,tag FROM r WHERE abs(v)>10) SELECT count(*),max(tag) FROM c", -1},
		{"WITH c AS MATERIALIZED (SELECT id,tag FROM r WHERE v>100) SELECT count(*) FROM c", 0},
		{"WITH t AS MATERIALIZED (SELECT id,a,b,c,d,z,d AS dup FROM prices) SELECT sum(a),avg(b),sum(c),avg(d),sum(z),count(dup) FROM t", 1103},
		{"WITH t AS MATERIALIZED (SELECT id,d,z FROM prices) SELECT (SELECT sum(d) FROM t WHERE id>57),(SELECT sum(z) FROM t)", 1103},
		{"WITH t AS MATERIALIZED (SELECT id,d,z FROM prices) SELECT id,d,z FROM t ORDER BY d DESC NULLS FIRST,id LIMIT 519 OFFSET 273", 1103},
		{"WITH t AS MATERIALIZED (SELECT id,d,z FROM prices ORDER BY id DESC LIMIT 987) SELECT id,d,z FROM t WHERE d IS NOT NULL ORDER BY z,id", -1},
	} {
		const high = 1 << 30
		base := run(tc.sql, true, high, 0)
		if !strings.HasPrefix(base.out, "cost ") {
			t.Fatal(tc.sql, base.out)
		}
		for _, limits := range [][2]int64{{high, 0}, {base.peak, 0}, {base.peak - 1, 0}, {high, 700}, {high, base.cost - 1}, {high, base.cost + 1}} {
			want := run(tc.sql, true, limits[0], limits[1])
			got := run(tc.sql, false, limits[0], limits[1])
			if got != want {
				t.Fatalf("%s limits %v: got %.90s cost %d peak %d, want %.90s cost %d peak %d", tc.sql, limits, got.out, got.cost, got.peak, want.out, want.cost, want.peak)
			}
			if limits == [2]int64{high, 0} && tc.packed >= 0 && int(tools.typed.packedProjectionRows) != tc.packed {
				t.Errorf("%s: gathered %d packed rows, want %d", tc.sql, tools.typed.packedProjectionRows, tc.packed)
			}
		}
	}
}

// The gather has already copied its values. Compare the output reservation
// and both meters at the edges of a full block and the final partial block.
func TestLeafTypedProjectionAdmission(t *testing.T) {
	text := colType{Scalar: scalarText}
	r := &typedRelation{types: []colType{text, text}}
	for i := range 2*typedBatchRows + 1 {
		v := TextValue("東京")
		if i%7 == 0 {
			v = NullValue()
		}
		r.appendRow([]Value{v, v})
	}
	var prefix int64
	for i := range r.n {
		prefix += r.sizeAt(i, nil)
		if i < typedBatchRows-2 || i > typedBatchRows && i < r.n-2 {
			continue
		}
		charge := int64(i+1) * costs.RowProduced
		for _, limits := range [][3]int64{
			{0, 0, prefix},
			{charge, charge, prefix},
			{charge + 1, charge, prefix},
			{charge + 1, charge + 1, prefix - 1},
			{charge, charge + 1, prefix - 1},
		} {
			meter := func() *costMeter {
				return &costMeter{
					Limit: limits[0], lifetimeLimit: limits[1], lifetimeTotal: new(int64),
					query: queryAccount{limit: limits[2], used: new(int64)},
				}
			}
			got, want := meter(), meter()
			var expected error
			for j := range r.n {
				want.Charge(costs.RowProduced)
				if expected = want.Guard(); expected != nil {
					break
				}
				if expected = want.reserveQuery(r.sizeAt(j, nil)); expected != nil {
					break
				}
			}
			err := r.admitProjection(got)
			if !reflect.DeepEqual(err, expected) || got.Accrued != want.Accrued ||
				*got.lifetimeTotal != *want.lifetimeTotal || *got.query.used != *want.query.used {
				t.Fatalf("limits %v: cost %d/%d bytes %d/%d error %v/%v", limits, got.Accrued, want.Accrued, *got.query.used, *want.query.used, err, expected)
			}
		}
	}
}

// A materialized pipeline must finish before its first reader. Compare
// ordered pulls with batch writes, including competing admission and arithmetic errors.
func TestLeafTypedPipelineMaterialize(t *testing.T) {
	s := laneSession(t, "pipeline_owned.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,v i32,s text,tag text)",
		"INSERT INTO r SELECT g,CASE WHEN g%13=0 THEN NULL ELSE g%47-23 END,CASE WHEN g%5=0 THEN NULL WHEN g%7=0 THEN '' WHEN g<611 THEN '東京' ELSE 'x'||g::text END,'東京' FROM generate_series(1,1801) g",
	})
	tools := s.engine.session.lane
	check := func(sql, prefix string, memory, ceiling int64, batched bool) {
		t.Helper()
		s.setMaxQueryMemoryBytesRaw(memory)
		s.setMaxCostRaw(ceiling)
		tools.relationsOff = true
		want, wcost := laneMeteredOutcome(s, sql)
		tools.relationsOff = false
		b, n := tools.pipelineBatches, tools.relations
		got, cost := laneMeteredOutcome(s, sql)
		if got != want || cost != wcost || !strings.HasPrefix(got, prefix) {
			t.Fatalf("%s memory=%d ceiling=%d: %.160s (%d), want %.160s (%d)", sql, memory, ceiling, got, cost, want, wcost)
		}
		if (tools.pipelineBatches-b >= 2) != batched || prefix == "cost" && tools.relations == n {
			t.Errorf("%s: %d batches, %d relations", sql, tools.pipelineBatches-b, tools.relations-n)
		}
	}
	const shared = "WITH a AS (SELECT id,v*2 AS z,s FROM r ORDER BY id DESC LIMIT 1651 OFFSET 37), b AS (SELECT z+id AS w,s,id FROM a WHERE z IS NULL OR z>0 LIMIT 731 OFFSET 42), c AS MATERIALIZED (SELECT id,s,s AS dup,coalesce(w,0) AS n FROM b WHERE id%3<>0 LIMIT 413 OFFSET 19) SELECT (SELECT sum(n) FROM c WHERE s IS NULL),(SELECT max(dup) FROM c WHERE n>0),(SELECT count(*) FROM c WHERE s='')"
	check(shared, "cost", 0, 0, true)
	check(shared, "cost", 1<<24, 0, true)
	check(shared, "54P01", 0, 3000, true)
	check("WITH c AS MATERIALIZED (SELECT 10/(id-1) AS q FROM (SELECT id,1/(id-703) AS v FROM r ORDER BY id) a LIMIT 701 OFFSET 1) SELECT count(*) FROM c", "cost", 0, 0, true)
	check("WITH c AS MATERIALIZED (SELECT id,s FROM (SELECT id,s FROM r ORDER BY id DESC LIMIT 1221) a WHERE id>0 LIMIT 517 OFFSET 255) SELECT id,s FROM c ORDER BY id", "cost", 0, 0, true)
	check("WITH c AS MATERIALIZED (SELECT abs(v) AS n FROM (SELECT v FROM r LIMIT 1441) a LIMIT 831) SELECT sum(n) FROM c", "cost", 0, 0, false)

	// 807 outputs precede the division by zero. Both aliases owe their
	// own payload bytes. Rejecting row 807 must win over row 808's trap.
	const trap = "WITH c AS MATERIALIZED (SELECT 1/(id-811) AS q,tag,tag AS dup FROM (SELECT id,tag FROM r ORDER BY id LIMIT 1400) a LIMIT 1201 OFFSET 3) SELECT count(*) FROM c"
	const size = 807 * (memoryRow + 3*memoryValue + 2*int64(len("東京")))
	check(trap, "22012", size, 0, true)
	check(trap, "54P05", size-1, 0, true)
	check(trap, "22012", size, 100000, true)
	check(trap, "54P05", size-1, 100000, true)
	check(shared, "54P05", 50000, 0, true)
}

// Exercise the lifetime boundary shared by typed projections and pipelines.
// Scratch is overwritten after each append. Only the tail of the buffer
// may be reused, even across an intervening large value or a NULL.
func TestLeafTypedRetainedText(t *testing.T) {
	text := colType{Scalar: scalarText}
	r := &typedRelation{types: []colType{text, text}}
	var src batchColumn
	src.init(layoutVarbytes)
	long := strings.Repeat("東", maxBufferedText)
	row := []Value{TextValue("row"), TextValue("")}
	for i := range 2*typedBatchRows + 1 {
		cols, at := r.appendSlot()
		scratch := []byte(fmt.Sprintf("東京-%d", i))
		src.text[0] = scratch
		cols[0].transfer(at, &src, 0, &r.text)
		used := len(r.text.chunk)
		src.text[1] = []byte(long)
		if i%2 == 0 {
			src.put(1, NullValue()) // stale payload beneath a NULL bit
		}
		cols[1].transfer(at, &src, 1, &r.text)
		if len(r.text.chunk) != used {
			t.Fatal("NULL or large value displaced the free suffix")
		}
		clear(scratch)
		clear(src.text[1])
		clear(src.nulls[:])
	}
	r.appendRow(row)
	for i := range r.n - 1 {
		a, at := r.slot(i, 0)
		b, _ := r.slot(i, 1)
		if got := a.textAt(at); string(got) != fmt.Sprintf("東京-%d", i) || cap(got) != len(got) {
			t.Fatalf("row %d: short span %q, cap %d", i, got, cap(got))
		}
		if i%2 == 0 {
			if !b.missing(at) || b.textAt(at) != nil {
				t.Fatalf("row %d retained stale text", i)
			}
		} else if got := b.textAt(at); string(got) != long || cap(got) != len(got) {
			t.Fatalf("row %d: long span length %d, cap %d", i, len(got), cap(got))
		}
	}
	last, at := r.slot(r.n-1, 1)
	if last.missing(at) || last.textAt(at) == nil || len(last.textAt(at)) != 0 {
		t.Fatal("empty text became NULL")
	}
	if allocs := testing.AllocsPerRun(5, func() {
		var buf retainedText
		c := batchColumn{class: layoutVarbytes}
		for i := range typedBatchRows {
			buf.store(&c, i, []byte("東京"))
		}
	}); allocs > 3 {
		t.Fatalf("packing one batch allocated %v times", allocs)
	}
}

// Switching storage after a prefix must preserve NULLs, empty strings,
// and the borrowed bytes even if the original column is released.
func TestLeafTypedSpanDirectory(t *testing.T) {
	var dst batchColumn
	dst.class = layoutVarbytes
	var buf retainedText
	buf.store(&dst, 0, nil)
	buf.store(&dst, 1, []byte{})
	for i := range 17 {
		var src batchColumn
		src.class = layoutVarbytes
		var owner retainedText
		owner.store(&src, 0, []byte{byte(i)})
		dst.copySlot(i+2, &src, 0)
		if (dst.spans != nil) != (i < 16) || &dst.textAt(i + 2)[0] != &src.textAt(0)[0] {
			t.Fatalf("borrowed buffer %d", i)
		}
		if dst.spans != nil && dst.spans.payload != int64(i+1) {
			t.Fatalf("borrowed payload %d after %d non-empty spans", dst.spans.payload, i+1)
		}
	}
	if dst.textAt(0) != nil || !dst.missing(0) || dst.textAt(1) == nil || dst.payloadBytes(1) != 0 {
		t.Fatal("lost empty or NULL prefix")
	}
	for i := range 17 {
		if got := dst.textAt(i + 2); len(got) != 1 || got[0] != byte(i) || cap(got) != 1 {
			t.Fatalf("borrowed span %d: %v", i, got)
		}
	}

	var wide batchColumn
	wide.class = layoutVarbytes
	for i := range typedBatchRows {
		buf.store(&wide, i, []byte(strings.Repeat("a", maxBufferedText-1)+string(rune('0'+i%10))))
	}
	if wide.spans == nil {
		t.Fatal("wide inline text exhausted the directory")
	}
	if wide.spans.payload != typedBatchRows*maxBufferedText {
		t.Fatalf("owned payload %d", wide.spans.payload)
	}
	for i := range typedBatchRows {
		got := wide.textAt(i)
		if wide.payloadBytes(i) != maxBufferedText || len(got) != maxBufferedText || got[len(got)-1] != byte('0'+i%10) {
			t.Fatalf("wide span %d", i)
		}
	}
}

// The logical copies of a CTE outlive different parts of the fold. Check
// peak usage and the first failing reservation against a forced row reader.
func TestLeafTypedCTEMemory(t *testing.T) {
	for _, file := range []string{"", "cte-memory.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE r(id i32 PRIMARY KEY,k i32,d numeric(12,2),tag text)",
			"INSERT INTO r SELECT g,g%521,CASE WHEN g%521=7 THEN NULL ELSE (g%97-40)/100.0 END,CASE WHEN g%7=0 THEN NULL WHEN g<=521 THEN 'long initial text winner' WHEN g%2=0 THEN '東京' ELSE 'abc' END FROM generate_series(1,1600) g",
		})
		run := blockingMemoryRun(t, s, file != "")
		const high = 1 << 28
		const cte = "WITH c AS MATERIALIZED (SELECT id,k,d,tag FROM r) "
		for _, query := range []string{
			"SELECT k,count(*) FROM c GROUP BY k ORDER BY k LIMIT 3",
			"SELECT k,min(tag),sum(d) FROM c WHERE id>12 GROUP BY k HAVING avg(d)>0 ORDER BY sum(d),k LIMIT 11 OFFSET 17",
			"SELECT k%21,sum(id),min(d),max(d),count(d) FROM c GROUP BY k%21 ORDER BY k%21",
			"SELECT lower(tag),min(d),max(d) FROM c GROUP BY lower(tag) ORDER BY lower(tag)",
			"SELECT count(*),sum(k) FROM c WHERE id>21",
			"SELECT count(*),sum(d),avg(d),min(tag),max(tag),min(d),max(d) FROM c WHERE k>0",
			"SELECT sum(d),max(tag) FROM c WHERE k<0",
			"SELECT k,count(*) FROM c GROUP BY k ORDER BY 1/(k-300),k LIMIT 4",
		} {
			sql := cte + query
			s.setWorkMemRaw(high)
			base := run(sql, true, high, 0)
			if !strings.HasPrefix(base.out, "cost ") && !strings.HasPrefix(base.out, "22012") {
				t.Fatal(sql, base.out)
			}
			for _, limits := range [][3]int64{
				{high, 0, high},
				{base.peak, 0, high},
				{base.peak - 1, 0, high},
				{base.peak * 3 / 4, 0, high},
				{high, base.cost - 2, high},
				{high, 0, 150000},
				{base.peak, base.cost + 1, high},
				{base.peak - 1, base.cost + 1, high},
				{base.peak - 1, base.cost - 1, high},
				{high, base.cost + 1, 150000},
				{high, base.cost - 2, 150000},
			} {
				s.setWorkMemRaw(int(limits[2]))
				want := run(sql, true, limits[0], limits[1])
				got := run(sql, false, limits[0], limits[1])
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s %s limits %v: got %.80s cost %d peak %d spills %v, want %.80s cost %d peak %d spills %v", file, sql, limits, got.out, got.cost, got.peak, got.files, want.out, want.cost, want.peak, want.files)
				}
				if (limits[1] == 0 || limits[1] > base.cost) && limits[0] >= base.peak && limits[2] == high && strings.HasPrefix(base.out, "cost ") && strings.Contains(query, "GROUP BY") && s.engine.session.lane.typed.grouped == 0 {
					t.Fatalf("%s: expected typed groups for %s: %+v", file, query, s.engine.session.lane.typed)
				}
			}
		}
	}
}

// A ceiling can interrupt the CTE scan, a predicate, a fold, HAVING,
// ordering or a lazy projection. Compare the exact error and spent costs
// with the ordinary reader, including both ceilings hitting the same row.
func TestLeafTypedCTECeiling(t *testing.T) {
	const cte = "WITH c AS MATERIALIZED (SELECT id,k,v,tag FROM r) "
	for _, file := range []string{"", "cte-cost.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE r(id i32 PRIMARY KEY,k i32,v i32,tag text)",
			"INSERT INTO r SELECT g,g%301,CASE WHEN g%13=0 THEN NULL ELSE g%31 END,CASE WHEN g%5=0 THEN NULL ELSE '東京' END FROM generate_series(1,790) g",
		})
		tools := s.engine.session.lane
		group := cte + "SELECT k,count(*)+1,sum(v) FROM c WHERE v>0 GROUP BY k HAVING count(v)>1 ORDER BY sum(v)+1,k LIMIT 5 OFFSET 13"
		total := cte + "SELECT count(*),sum(v*2),min(tag),max(tag) FROM c WHERE k>11 AND v IS NOT NULL"
		for _, mem := range []int64{0, 1 << 24} {
			s.setMaxQueryMemoryBytesRaw(mem)
			for _, sql := range []string{
				group, total,
				cte + "SELECT DISTINCT tag,k,tag FROM c WHERE v>0 ORDER BY tag,k LIMIT 5",
				cte + "SELECT count(DISTINCT tag) FROM c WHERE v>0",
				cte + "SELECT id,row_number() OVER (ORDER BY tag,id) FROM c ORDER BY tag,id LIMIT 5",
				cte + "SELECT id,v+1 FROM c WHERE v>0 ORDER BY tag,k LIMIT 5",
			} {
				top := laneRowPathSpend(s, sql)
				s.setMaxCostRaw(top + 1)
				s.setLifetimeMaxCostRaw(s.LifetimeCost() + top + 1)
				tools.typed = executionPaths{}
				readers := tools.readers
				got, cost := laneMeteredOutcome(s, sql)
				s.setLifetimeMaxCostRaw(0)
				s.setMaxCostRaw(0)
				if !strings.HasPrefix(got, "cost ") || cost != top || tools.readers != readers+1 || tools.typed.replayed != 0 || sql == group && (tools.typed.grouped != 1 || tools.typed.groupResults != 1 || tools.typed.ordered != 1) {
					t.Fatalf("%s %s memory %d: %.100s spent %d/%d readers %d paths %+v", file, sql, mem, got, cost, top, tools.readers-readers, tools.typed)
				}
				laneSweepLifetime(t, s, sql, 947)
			}
			for _, sql := range []string{
				group, total,
				cte + "SELECT sum(1/(id-601)) FROM c",
				cte + "SELECT k,sum(1/(id-601)) FROM c GROUP BY k",
				cte + "SELECT k,min(tag) FROM c GROUP BY k ORDER BY min(tag)||'!',k LIMIT 4",
				cte + "SELECT k,count(*) FROM c GROUP BY k HAVING 1/(k-291)>0 ORDER BY k",
				cte + "SELECT k,count(*) FROM c GROUP BY k ORDER BY 1/(k-291) LIMIT 0",
				cte + "SELECT count(*) FROM c WHERE v<0",
				cte + "SELECT sum(v) FROM c WHERE 1/(id-513)>0",
				cte + "SELECT (SELECT sum(v) FROM c WHERE k>200),(SELECT count(*) FROM c WHERE k<17)",
			} {
				laneSweepMaxCost(t, s, sql, 227)
			}
		}
	}
}

// Exhaust every crossing in a small input, including the last CTE row,
// the final rejected predicate and a partially accumulated group.
func TestLeafTypedCTEPrefix(t *testing.T) {
	for _, file := range []string{"", "cte-prefix.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE t(id i32 PRIMARY KEY,k i32,v i32,tag text)",
			"INSERT INTO t SELECT g,g%3,g-6,CASE WHEN g%4=0 THEN NULL WHEN g%2=0 THEN '東京' ELSE 'a' END FROM generate_series(1,11) g",
		})
		run := blockingMemoryRun(t, s, file != "")
		const high = 1 << 22
		for _, tail := range []string{
			"SELECT k,v+1 FROM c WHERE v>0 ORDER BY tag,k LIMIT 3",
			"SELECT k,tag||'x',abs(v) FROM c ORDER BY tag,k LIMIT 3",
			"SELECT count(*) FROM (SELECT tag,k,tag FROM c) d",
			"SELECT k,count(*),sum(w) FROM (SELECT k,v*2 AS w FROM c WHERE v<>1 LIMIT 8 OFFSET 1) d GROUP BY k ORDER BY k",
			"SELECT sum(w) FROM (SELECT 10/v AS w FROM c) d WHERE w>0",
			"SELECT sum(w) FROM (SELECT 10/v AS w FROM c LIMIT 5) d",
			"SELECT count(*),min(t) FROM (SELECT tag||'!' AS t FROM c ORDER BY v DESC LIMIT 7) d",
			"SELECT count(*) FROM (SELECT DISTINCT tag,k FROM c) d",
			"SELECT k,count(tag) FROM (SELECT DISTINCT tag,k FROM c) d WHERE k<>2 GROUP BY k ORDER BY k",
			"SELECT DISTINCT tag,k,tag FROM c ORDER BY tag,k LIMIT 3 OFFSET 1",
			"SELECT DISTINCT k FROM c",
			"SELECT count(DISTINCT tag) FROM c",
			"SELECT count(DISTINCT k) FROM c WHERE v>0",
			"SELECT v,row_number() OVER (ORDER BY tag,tag,v) FROM c ORDER BY tag,tag,v LIMIT 4",
			"SELECT v,row_number() OVER (PARTITION BY tag,tag ORDER BY tag,v) FROM c ORDER BY v",
			"SELECT count(*),sum(v) FROM c WHERE v>0",
			"SELECT count(*) FROM c WHERE v< -100",
			"SELECT k,count(*),sum(v*2) FROM c WHERE v>0 GROUP BY k HAVING sum(v)>0 ORDER BY sum(v),k",
			"SELECT k,count(*),sum(1/v) FROM c GROUP BY k ORDER BY k",
		} {
			sql := "WITH c AS MATERIALIZED (SELECT k,v,tag FROM t) " + tail
			base := run(sql, true, high, 0)
			for limit := int64(1); limit <= base.cost+1; limit++ {
				want := run(sql, true, high, limit)
				got := run(sql, false, high, limit)
				if !got.matches(want, high) {
					t.Fatalf("%s %s at %d: got %+v want %+v", file, sql, limit, got, want)
				}
			}
		}
	}
}

// A logical scan and the ROW_NUMBER result loop both guard before charging.
// Check the cancellation phase too, including the first poll after a wrap.
func TestLeafTypedCTEFixedRuns(t *testing.T) {
	cancel := make(chan struct{})
	closed := make(chan struct{})
	close(closed)
	for _, ch := range []<-chan struct{}{nil, cancel, closed} {
		for _, limit := range []int64{0, 1, 7, 512, 513, 1026} {
			for _, phase := range []uint8{0, 1, 253, 255} {
				got := costMeter{Limit: limit, cancel: ch, cancelSteps: phase}
				want := got
				for left := 513; left > 0; {
					n, err := got.chargeFixedRun(left, 2)
					if n > left || n <= 0 && err == nil {
						t.Fatalf("invalid run length %d for %d steps", n, left)
					}
					var expected error
					for range max(1, n) {
						if expected = want.Step(); expected != nil {
							break
						}
						want.Charge(2)
					}
					if !reflect.DeepEqual(err, expected) || got.Accrued != want.Accrued || got.cancelSteps != want.cancelSteps {
						t.Fatalf("limit %d, phase %d, left %d: got %d/%d %v, want %d/%d %v", limit, phase, left, got.Accrued, got.cancelSteps, err, want.Accrued, want.cancelSteps, expected)
					}
					if err != nil {
						break
					}
					left -= n
				}
			}
		}
	}
}

// The batch ending at a guard must leave the preceding windows, exact
// totals and winners intact. Compare the full visible prefix, including
// the peak of the query account and the spill host's file activity.
func TestLeafTypedPipelineCeilings(t *testing.T) {
	s := laneSession(t, "pipeline-limits.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,d numeric(12,2),tag text)",
		"INSERT INTO r SELECT g,g%317,CASE WHEN g%7=0 THEN NULL ELSE (g%99-41)/100.0 END,CASE WHEN g%11=0 THEN NULL WHEN g%5=0 THEN '東京' ELSE 'name'||g::text END FROM generate_series(1,1901) g",
	})
	tools := s.engine.session.lane
	run := blockingMemoryRun(t, s, true)
	const high = 1 << 26
	const source = "(SELECT k,d,tag FROM r ORDER BY id DESC LIMIT 1751 OFFSET 37) a"
	const ordered = "SELECT k,sum(d),avg(d),min(tag),max(tag) FROM " + source + " GROUP BY k HAVING count(*)>1 ORDER BY sum(d)+1,k LIMIT 11"
	for _, sql := range []string{
		"SELECT count(*),min(tag),sum(d),avg(d),max(tag),min(d),max(d) FROM " + source + " WHERE k>7",
		ordered,
		"WITH b AS (SELECT k+1 AS v,d,tag FROM " + source + " WHERE k>0 LIMIT 1307 OFFSET 71) SELECT v,sum(d),avg(d),count(*) FROM b GROUP BY v ORDER BY v LIMIT 13",
		"SELECT tag,count(*),min(d),max(d) FROM " + source + " GROUP BY tag ORDER BY tag LIMIT 13",
		"WITH b AS MATERIALIZED (SELECT k,tag,tag AS dup,d FROM " + source + " WHERE k>1 LIMIT 1200 OFFSET 27) SELECT sum(d),max(dup) FROM b",
		"SELECT sum(z) FROM (SELECT 1/(id-1000) AS z FROM r ORDER BY id) a",
		"SELECT sum(z) FROM (SELECT 1/(id-1000) AS z FROM r ORDER BY id LIMIT 999) a",
	} {
		base := run(sql, true, high, 0)
		if !strings.HasPrefix(base.out, "cost ") && !strings.HasPrefix(base.out, "22012") {
			t.Fatal(sql, base.out)
		}
		for _, limits := range [][2]int64{{high, base.cost + 1}, {base.peak, base.cost + 1}, {base.peak - 1, base.cost + 1}, {high, base.cost}, {0, base.cost / 2}, {high, base.cost / 2}, {base.peak / 2, base.cost - 2}, {base.peak, base.cost - 1}} {
			want := run(sql, true, limits[0], limits[1])
			start := tools.pipelineBatches
			got := run(sql, false, limits[0], limits[1])
			if !got.matches(want, limits[0]) {
				t.Fatalf("%s limits %v: got %.90s cost %d peak %d spills %v, want %.90s cost %d peak %d spills %v", sql, limits, got.out, got.cost, got.peak, got.files, want.out, want.cost, want.peak, want.files)
			}
			if limits[0] == high && limits[1] == base.cost+1 {
				if tools.pipelineBatches-start < 2 || sql == ordered && tools.typed.ordered != 1 {
					t.Fatalf("%s: %d batches, paths %+v", sql, tools.pipelineBatches-start, tools.typed)
				}
			}
		}
		s.setMaxQueryMemoryBytesRaw(high)
		laneSweepLifetime(t, s, sql, max(1, base.cost/7))
	}
}

// A stable dictionary can use direct ordinal scratch. Add a late group
// to exercise the return to ordinary admission with a wide prefix.
func TestLeafTypedProjectedIntegerPaths(t *testing.T) {
	s := laneSession(t, "projected-integers.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,v i64)",
		"INSERT INTO r SELECT g, CASE WHEN g>1500 THEN 17 ELSE g%8 END, CASE WHEN g%8=6 OR g%11=0 THEN NULL WHEN g%23=0 THEN -9000000000000000000::i64 ELSE 9000000000000000000::i64 END FROM generate_series(1,1792) g",
	})
	s.setMaxCostRaw(1_000_000)
	s.setLifetimeMaxCostRaw(20_000_000)
	s.setMaxQueryMemoryBytesRaw(1 << 24)
	s.engine.session.capturePlan = true
	s.engine.session.capturePaths = true
	const aliases = "WITH c AS MATERIALIZED (SELECT k,id,v,v AS w FROM r) SELECT k,sum(x),avg(y),count(*) FROM (SELECT k,v AS x,w AS y FROM c WHERE id%2=0) d GROUP BY k ORDER BY k"
	run := func(sql string, ordered bool) (string, ExecutionStats) {
		t.Helper()
		s.engine.session.lane.relationsOff = ordered
		ctx := context.Background()
		if sql == aliases {
			ctx = t.Context()
		}
		rows, err := s.Query(ctx, sql)
		if err != nil {
			t.Fatal(sql, err)
		}
		out, err := drainOutcome(rows)
		if err != nil {
			t.Fatal(sql, err)
		}
		return laneRows(out, sql), rows.Stats()
	}
	const body = "(SELECT v AS x,k AS g FROM r WHERE id%2=0)"
	const grouped = "SELECT k,sum(v),avg(v),count(v),min(v),max(v) FROM "
	for _, tc := range []struct{ sql, kind string }{
		{grouped + "(SELECT g AS k,x AS v FROM " + body + " p) d GROUP BY k ORDER BY k", "group"},
		{"WITH c AS MATERIALIZED " + body + " " + grouped + "(SELECT g AS k,x AS v FROM c) d GROUP BY k ORDER BY k", "group"},
		{aliases, "group"},
		{"WITH c AS MATERIALIZED " + body + " SELECT sum(x),avg(x),count(*) FROM c", "aggregate"},
		{"WITH c AS NOT MATERIALIZED " + body + " SELECT sum(x),avg(x),count(*) FROM c", "aggregate"},
	} {
		forwarded := s.engine.session.lane.typed.forwardedBlocks
		got, typed := run(tc.sql, false)
		if tc.sql == aliases && s.engine.session.lane.typed.forwardedBlocks == forwarded {
			t.Fatal("missing projected blocks under cancellation", tc.sql)
		}
		want, rows := run(tc.sql, true)
		if got != want || typed.ActualCost != rows.ActualCost || !reflect.DeepEqual(typed.Plan, rows.Plan) {
			t.Fatalf("%s: typed %s %+v, ordered %s %+v", tc.sql, got, typed, want, rows)
		}
		var folded int64
		for _, p := range typed.Paths {
			if strings.HasPrefix(p.Path, tc.kind+"/") {
				if p.Path != tc.kind+"/typed" || p.MaterializedRows != 0 {
					t.Fatal(tc.sql, typed.Paths)
				}
				folded += p.Rows
			}
		}
		if folded != 896 {
			t.Fatal(tc.sql, typed.Paths)
		}
	}
}

// Views retain physical positions across a private window and its outer
// predicate. Spilling must still see exactly the selected rows in order.
func TestLeafTypedSealedSelection(t *testing.T) {
	s := relationSession(t, "sealed.jed")
	s.setLifetimeMaxCostRaw(20_000_000)
	run := blockingMemoryRun(t, s, true)
	const high = 1 << 25
	const prefix = "WITH c AS MATERIALIZED (SELECT id,b,p,q FROM r) "
	for _, tc := range []struct {
		sql    string
		blocks uint64
	}{
		{"SELECT g,sum(x),avg(y),count(k) FROM (SELECT q AS g,b AS x,b AS y,p AS k FROM c WHERE id<=40 OR id>1280 LIMIT 170 OFFSET 7) d WHERE k>0 GROUP BY g ORDER BY g", 2},
		{"SELECT sum(b),count(p) FROM (SELECT id,b,p,q FROM c LIMIT 314 OFFSET 13) d WHERE q>=0", 2},
		{"SELECT sum(v),count(k) FROM (SELECT b AS v,p AS k FROM c) d", 6},
		{"SELECT (SELECT sum(v) FROM (SELECT b AS v FROM c WHERE id<0) d), (SELECT sum(v) FROM (SELECT b AS v FROM c WHERE id%2=1) e)", 6},
		{"SELECT sum(x),avg(y) FROM (SELECT b AS x,b AS y FROM c WHERE id%133=0) d", 0},
	} {
		sql := prefix + tc.sql
		base := run(sql, true, high, 0)
		if !strings.HasPrefix(base.out, "cost ") {
			t.Fatal(sql, base.out)
		}
		for _, limits := range [][3]int64{
			{high, base.cost + 1, high},
			{base.peak, base.cost + 1, high},
			{base.peak - 1, base.cost + 1, high},
			{high, base.cost - 1, high},
			{high, base.cost + 1, 4096},
		} {
			s.setWorkMemRaw(int(limits[2]))
			want := run(sql, true, limits[0], limits[1])
			got := run(sql, false, limits[0], limits[1])
			if !got.matches(want, limits[0]) {
				t.Fatalf("%s limits %v: got %+v, want %+v", sql, limits, got, want)
			}
			if paths := s.engine.session.lane.typed; limits[0] == high && limits[1] > base.cost && limits[2] == high && paths.forwardedBlocks != tc.blocks {
				t.Fatalf("%s: want %d borrowed blocks, paths %+v", sql, tc.blocks, paths)
			}
		}
		s.setWorkMemRaw(high)
	}
}

func TestLeafTypedPipelinePollBatch(t *testing.T) {
	for _, closed := range []bool{true, false} {
		ch := make(chan struct{})
		if closed {
			close(ch)
		}
		for _, phase := range []uint8{0, 1, 127, 254, 255} {
			for n := 0; n <= typedBatchRows; n++ {
				want := costMeter{cancel: ch, cancelSteps: phase}
				got := want
				var expected error
				for range n {
					if expected = want.PollStep(); expected != nil {
						break
					}
				}
				if err := got.pollBatch(n); !reflect.DeepEqual(err, expected) || got.cancelSteps != want.cancelSteps {
					t.Fatalf("closed=%v, phase=%d, n=%d: got %d %v, want %d %v", closed, phase, n, got.cancelSteps, err, want.cancelSteps, expected)
				}
			}
		}
	}
}

// A projection above a completed CTE keeps its own result reservation.
// A declined group or sort must reuse that output without scanning the CTE again.
func TestLeafTypedDerivedCTE(t *testing.T) {
	const high = 1 << 26
	for _, file := range []string{"", "derived-cte.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE r(id i32 PRIMARY KEY,k i32,v i32,d numeric(12,2),tag text)",
			"INSERT INTO r SELECT g,g%317,CASE WHEN g%7=0 THEN NULL ELSE g%97 END,(g%111-55)/100.0,CASE WHEN g%11=0 THEN NULL WHEN g%5=0 THEN '東京' ELSE 'text'||g::text END FROM generate_series(1,1701) g",
		})
		run := blockingMemoryRun(t, s, file != "")
		tools := s.engine.session.lane
		const cte = "WITH c AS MATERIALIZED (SELECT id,k,v,d,tag FROM r)"
		const layer = "(SELECT k,id,v*2 AS z,d,tag,tag AS unused FROM c WHERE v IS NULL OR v>2 LIMIT 1301 OFFSET 17) a"
		for _, tc := range []struct {
			sql     string
			readers int
			grouped bool
		}{
			{cte + " SELECT k,count(*),sum(z) FROM " + layer + " GROUP BY k HAVING count(*)>1 ORDER BY sum(z)+1,k LIMIT 7", 2, true},
			{cte + " SELECT k/2,count(*),sum(z+id) FROM " + layer + " GROUP BY k/2 HAVING count(*)>1 ORDER BY sum(z+id)+1,k/2 LIMIT 7", 2, true},
			{cte + " SELECT k,min(tag),sum(w),avg(q) FROM (SELECT k,tag,z+1 AS w,d*2 AS q FROM " + layer + " WHERE k>3 OFFSET 3) b GROUP BY k ORDER BY avg(q),k LIMIT 9", 3, true},
			{cte + ", a AS NOT MATERIALIZED (SELECT k,v+id AS w FROM c LIMIT 1000) SELECT count(*),sum(z) FROM (SELECT k,w+1 AS z FROM a WHERE k<>0) b", 3, false},
			{cte + " SELECT DISTINCT tag,k FROM " + layer + " ORDER BY tag,k LIMIT 7", 2, false},
			{cte + " SELECT count(DISTINCT k) FROM " + layer, 2, false},
			{cte + " SELECT k,row_number() OVER (ORDER BY tag,id) FROM " + layer + " ORDER BY tag,id LIMIT 5", 2, false},
			{cte + " SELECT sum(z),min(tag) FROM " + layer, 2, false},
		} {
			sql := tc.sql
			base := run(sql, true, high, 0)
			if !strings.HasPrefix(base.out, "cost ") {
				t.Fatal(sql, base.out)
			}
			for _, limits := range [][3]int64{
				{high, base.cost + 1, high},
				{0, base.cost + 1, high},
				{high, 0, high},
				{base.peak, base.cost + 1, high},
				{base.peak - 1, base.cost + 1, high},
				{base.peak * 2 / 3, base.cost - 1, high},
				{high, base.cost - 1, high},
				{high, base.cost + 1, 4096},
				{high, base.cost - 1, 4096},
			} {
				s.setWorkMemRaw(int(limits[2]))
				want := run(sql, true, limits[0], limits[1])
				readers := tools.readers
				got := run(sql, false, limits[0], limits[1])
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s %s limits %v: got %.80s cost %d peak %d spills %v, want %.80s cost %d peak %d spills %v", file, sql, limits, got.out, got.cost, got.peak, got.files, want.out, want.cost, want.peak, want.files)
				}
				if limits[2] == high && (limits[0] == high || limits[0] == 0) && (limits[1] == 0 || limits[1] > base.cost) {
					if int(tools.readers-readers) != tc.readers || tc.grouped && (tools.typed.grouped != 1 || tools.typed.ordered != 1) {
						t.Fatalf("%s %s limits %v readers %d paths %+v", file, sql, limits, tools.readers-readers, tools.typed)
					}
				}
			}
			s.setWorkMemRaw(high)
			s.setMaxQueryMemoryBytesRaw(high)
			laneSweepLifetime(t, s, sql, max(1, base.cost/6))
		}
	}
}
