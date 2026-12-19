package jed

import (
	"strings"
	"testing"
)

// Exercise packed bit offsets, selection tails, repeated gathers and the
// transition from native group ordinals to spilled SQL representatives.
func TestLeafTypedBoolean(t *testing.T) {
	s := laneSession(t, "typed_bool.jed", []string{
		"CREATE TABLE f(id i32 PRIMARY KEY,a boolean,b boolean,v i32)",
		"INSERT INTO f SELECT g,CASE WHEN g%7=0 THEN NULL ELSE g%3=0 END,CASE WHEN g%5=0 THEN NULL ELSE g%2=0 END,g%13-6 FROM generate_series(1,1457) g",
	})
	for _, sql := range []string{
		"SELECT count(*),count(a),max(v) FROM f WHERE a AND NOT b",
		"SELECT a,count(*),count(a),sum(v) FROM f WHERE id>31 GROUP BY a ORDER BY a",
		"SELECT a,b,count(*),count(b),sum(v) FROM f WHERE NOT a OR b IS NULL GROUP BY a,b ORDER BY a,b",
		"SELECT a,v,count(*) FROM f WHERE b<>a GROUP BY a,v ORDER BY a,v",
		"SELECT a OR b,count(*) FROM f GROUP BY a OR b ORDER BY a OR b",
	} {
		laneCheck(t, s, sql)
		laneCheckUnderBudgets(t, s, sql)
		laneSweepMaxCost(t, s, sql, 2301)
	}
	tools := s.engine.session.lane
	const cte = "WITH c AS MATERIALIZED (SELECT id,a,b,v,a AS dup FROM f) "
	for _, sql := range []string{
		cte + "SELECT a,b,dup,a<b,a>=b,NOT a,a AND b,a OR b FROM c ORDER BY b DESC,a,id LIMIT 617 OFFSET 199",
		cte + "SELECT a,b,count(*),count(b),sum(v) FROM c GROUP BY a,b ORDER BY a,b",
		cte + "SELECT count(*) FROM c WHERE a AND 1/(id-7)>0",
		cte + "SELECT a AND 1/(id-7)>0 FROM c ORDER BY id",
		"WITH c AS MATERIALIZED (SELECT id,a AND b AS ok,v<0 AS neg FROM f) SELECT ok,neg,count(*) FROM c GROUP BY ok,neg ORDER BY ok,neg",
		"WITH c AS MATERIALIZED (SELECT id,a,b FROM f), d AS MATERIALIZED (SELECT id,coalesce(a,b) AS k,a=b AS eq FROM c) SELECT id,k,eq FROM d WHERE k OR eq IS NULL ORDER BY id",
	} {
		tools.typed = executionPaths{}
		before := tools.readers
		got, cost := laneMeteredOutcome(s, sql)
		if tools.readers == before || tools.typed.materializedRows != 0 || tools.typed.materializedBlocks == 0 || strings.Contains(sql, "GROUP BY") && tools.typed.grouped == 0 {
			t.Errorf("missing typed path for %s: %+v", sql, tools.typed)
		}
		tools.relationsOff = true
		want, wcost := laneMeteredOutcome(s, sql)
		tools.relationsOff = false
		prefix := "cost "
		if strings.Contains(sql, "SELECT a AND 1/") {
			prefix = "22012"
		}
		if got != want || cost != wcost || !strings.HasPrefix(got, prefix) {
			t.Fatalf("%s: %.120s (%d), want %.120s (%d)", sql, got, cost, want, wcost)
		}
	}
	// Only the two scalar subquery results may be ordinary rows.
	before := tools.readers
	tools.typed = executionPaths{}
	sql := cte + "SELECT (SELECT count(*) FROM c WHERE a AND b),(SELECT count(*) FROM c WHERE NOT a OR dup IS NULL)"
	got, cost := laneMeteredOutcome(s, sql)
	if tools.readers-before != 2 || tools.typed.materializedRows != 2 {
		t.Fatalf("shared CTE: %d readers, %+v", tools.readers-before, tools.typed)
	}
	tools.relationsOff = true
	want, wcost := laneMeteredOutcome(s, sql)
	tools.relationsOff = false
	if got != want || cost != wcost || !strings.HasPrefix(got, "cost ") {
		t.Fatalf("shared CTE: %s (%d), want %s (%d)", got, cost, want, wcost)
	}

	check := checkPipelineBatches(t, s)
	check("SELECT a,count(*),count(b),sum(v) FROM (SELECT a,b,v FROM f ORDER BY id DESC LIMIT 1171 OFFSET 35) d GROUP BY a ORDER BY a", "cost ", false)
	check("SELECT ok,count(*),sum(v) FROM (SELECT a AND b AS ok,v FROM f LIMIT 1357) d GROUP BY ok ORDER BY ok", "cost ", false)
	check("SELECT ok,count(*) FROM (SELECT a OR b AS ok FROM (SELECT a,b FROM f LIMIT 1357) d LIMIT 1299) e GROUP BY ok ORDER BY ok", "cost ", false)
	s.setWorkMemRaw(4096)
	check("SELECT a,v,count(*) FROM (SELECT a,CASE WHEN id<=900 THEN 0 ELSE v END AS v FROM f LIMIT 1299) d GROUP BY a,v ORDER BY a,v", "cost ", true)
}
