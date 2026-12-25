package jed

import (
	"strings"
	"testing"
)

// SQL cannot observe path choice. Check the counters and compare the full
// result, errors and lifetime charges to execution without typed relations.
func TestLeafTypedExecutionPaths(t *testing.T) {
	for _, file := range []string{"typed_operators.jed", ""} {
		s := laneSession(t, file, []string{
			"CREATE TABLE a(id i32 PRIMARY KEY, k i32, v i32, tag text)",
			"INSERT INTO a SELECT g, CASE WHEN g%11=0 THEN NULL ELSE g%191 END, g%17-8, CASE WHEN g%7=0 THEN NULL WHEN g%9=0 THEN '' WHEN g%5=0 THEN '東京' ELSE 'blue' END FROM generate_series(1,1103) g",
			"CREATE TABLE b(id i32 PRIMARY KEY, k i32, v i32, tag text)",
			"INSERT INTO b SELECT g, CASE WHEN g%13=0 THEN NULL ELSE g%181 END,g%23-11,CASE WHEN g%3=0 THEN '東京' ELSE 'blue' END FROM generate_series(1,1025) g",
		})
		tools := s.engine.session.lane
		queries := []struct{ path, sql string }{
			{"ordered", "WITH c AS MATERIALIZED (SELECT id,tag,v FROM a) SELECT tag,id,v*2 FROM c WHERE v<>0 ORDER BY tag DESC NULLS LAST,id LIMIT 47 OFFSET 19"},
			{"ordered", "WITH c AS MATERIALIZED (SELECT id,tag,v FROM a) SELECT tag,id FROM c ORDER BY tag NULLS FIRST,v DESC"},
			{"grouped", "WITH c AS MATERIALIZED (SELECT id,tag,v FROM a) SELECT tag,count(*),sum(v),min(tag),max(tag) FROM c GROUP BY tag ORDER BY tag"},
			{"grouped", "WITH c AS MATERIALIZED (SELECT id,tag,v,k FROM a),d AS MATERIALIZED (SELECT tag,k,sum(v) AS z FROM c GROUP BY tag,k ORDER BY tag,k) SELECT min(tag),max(z) FROM d"},
			{"conditional", "WITH c AS MATERIALIZED (SELECT k,v FROM a) SELECT sum(CASE WHEN v=0 THEN 0 ELSE coalesce(k/nullif(v,0),9) END) FROM c WHERE coalesce(k,0)::i64<100"},
			{"replayed", "WITH c AS MATERIALIZED (SELECT id,v FROM a) SELECT CASE WHEN id>10 THEN 1/(id-720) ELSE 0 END FROM c ORDER BY id"},
			{"ordered", "WITH c AS MATERIALIZED (SELECT id,v=0 AS flag FROM a) SELECT id FROM c WHERE flag ORDER BY flag,id"},
			{"declinedLayout", "WITH c AS MATERIALIZED (SELECT id,v::decimal AS n FROM a) SELECT id FROM c WHERE n=0"},
			{"conditional", "WITH c AS MATERIALIZED (SELECT id,tag FROM a) SELECT tag||'!' FROM c"},
			{"declinedExpression", "WITH c AS MATERIALIZED (SELECT id,tag FROM a) SELECT length(tag) FROM c"},
			{"ordered", "WITH c AS MATERIALIZED (SELECT id,upper(tag)||id::text AS label FROM a) SELECT lower(label),id FROM c WHERE lower(label) LIKE 'blue%' ORDER BY label,id LIMIT 300"},
			{"replayed", "WITH c AS MATERIALIZED (SELECT id,repeat('x',300) AS tag FROM a) SELECT upper(tag)||id::text FROM c ORDER BY id"},
			{"joined", "SELECT count(*) FROM a JOIN b ON a.k=b.k"},
			{"joined", "SELECT a.id,b.id FROM a JOIN b ON a.k=b.k AND a.v>b.v ORDER BY a.id,b.id"},
			{"joined", "SELECT count(*),sum(a.v+b.v) FROM a JOIN b ON a.k=b.k AND a.tag=b.tag"},
			{"joined", "SELECT count(*),count(b.v) FROM a LEFT JOIN b ON a.k=b.k"},
		}
		for _, q := range queries {
			for _, tc := range []struct {
				work   int
				memory int64
			}{{1 << 24, 0}, {4096, 0}, {190000, 0}, {1 << 24, 1 << 24}, {1 << 24, 75000}} {
				s.setWorkMemRaw(tc.work)
				s.setMaxQueryMemoryBytesRaw(tc.memory)
				tools.typed = executionPaths{}
				got, cost := laneMeteredOutcome(s, q.sql)
				paths := tools.typed
				tools.relationsOff = true
				want, wcost := laneMeteredOutcome(s, q.sql)
				tools.relationsOff = false
				if got != want || cost != wcost {
					t.Fatalf("%q %s %+v: %.140s (%d), want %.140s (%d)", file, q.sql, tc, got, cost, want, wcost)
				}
				if tc.memory != 0 || tc.work != 1<<24 {
					continue
				}
				if !strings.HasPrefix(got, "cost ") && q.path != "replayed" {
					t.Fatalf("%s: %.140s", q.sql, got)
				}
				if q.path == "declinedLayout" {
					if paths.materializedRows != 1103 || paths.materializedBlocks != 0 {
						t.Errorf("%s: unexpected row materialization: %+v", q.sql, paths)
					}
				} else if q.path != "joined" && paths.materializedBlocks < 5 {
					t.Errorf("%s: expected at least five blocks: %+v", q.sql, paths)
				}
				used := map[string]uint64{
					"ordered": paths.ordered, "grouped": paths.grouped, "joined": paths.joined,
					"conditional": paths.conditional, "replayed": paths.replayed,
					"declinedExpression": paths.declinedExpression, "declinedLayout": paths.declinedLayout,
				}
				if used[q.path] == 0 && !(file == "" && q.path == "joined") {
					t.Errorf("%q %s: missing %s: %+v", file, q.sql, q.path, paths)
				}
			}
		}
	}
}

// More than one window of matches for a single probe. A post-join filter can
// trap in the second window after the first has already been committed.
// Keep b as the smaller build input even after estimating a.k > 0, so
// one a row still probes all 300 matches in the filtered case.
func TestLeafTypedJoinWindows(t *testing.T) {
	s := laneSession(t, "join_windows.jed", []string{
		"CREATE TABLE a(id i32 PRIMARY KEY, k i32)",
		"INSERT INTO a SELECT g,g FROM generate_series(1,4200) g",
		"CREATE TABLE b(id i32 PRIMARY KEY, k i32)",
		"INSERT INTO b SELECT g,CASE WHEN g<=300 THEN 1 ELSE g END FROM generate_series(1,1050) g",
	})
	s.setWorkMemRaw(1 << 24)
	tools := s.engine.session.lane
	for _, tc := range []struct {
		cond string
		trap bool
	}{
		{"a.id<=b.id", false},
		{"a.id<=b.id WHERE 1/(b.id-a.id-280)>0", true},
		{"a.id<=b.id WHERE a.k>0 AND 1/(b.id-a.id-280)>0", true},
	} {
		sql := "SELECT count(*),sum(b.id) FROM a JOIN b ON a.k=b.k AND " + tc.cond
		tools.typed = executionPaths{}
		got, cost := laneMeteredOutcome(s, sql)
		paths := tools.typed
		tools.relationsOff = true
		want, wcost := laneMeteredOutcome(s, sql)
		tools.relationsOff = false
		if got != want || cost != wcost || paths.joined == 0 || paths.multiWindowProbes == 0 || tc.trap && (paths.replayed == 0 || !strings.HasPrefix(got, "22012")) {
			t.Fatalf("%s: %.150s (%d), want %.150s (%d), paths %+v", sql, got, cost, want, wcost, paths)
		}
	}
}
