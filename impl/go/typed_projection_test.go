package jed

import (
	"fmt"
	"strings"
	"testing"
)

// Compare the order, error prefix and logical reservations with the row
// sorter. Counters distinguish native ordering from an equivalent row plan.
func TestLeafTypedMixedOrder(t *testing.T) {
	s := laneSession(t, "mixed.jed", []string{
		"CREATE TABLE a(id i32 PRIMARY KEY, x i32, tag text)",
		"INSERT INTO a SELECT g,CASE WHEN g%11=0 THEN NULL ELSE g%37-18 END,CASE WHEN g%13=0 THEN NULL WHEN g%9=0 THEN '' ELSE '東京' END FROM generate_series(1,1103) g",
	})
	tools := s.engine.session.lane
	const with = "WITH c AS MATERIALIZED (SELECT id,x,tag FROM a) "
	type result struct {
		out        string
		cost, peak int64
	}
	run := func(sql string, off bool, limit int64) result {
		tools.relationsOff = off
		tools.typed = executionPaths{}
		s.setMaxQueryMemoryBytesRaw(limit)
		resetQueryMemoryPeak()
		out, cost := laneMeteredOutcome(s, with+sql)
		return result{out, cost, queryMemoryPeakForTooling()}
	}
	for _, tc := range []struct {
		sql    string
		mixed  uint64
		prefix string
	}{
		{"SELECT id,x,abs(x) FROM c ORDER BY x,id LIMIT 10", 10, "cost "},
		{"SELECT id,tag AS k,tag||'!',abs(x)+1,CASE WHEN x>0 THEN x*2 ELSE id END FROM c WHERE x IS NOT NULL ORDER BY k DESC NULLS LAST,id LIMIT 517 OFFSET 283", 517, "cost "},
		{"SELECT abs(x) FROM c ORDER BY x DESC NULLS FIRST,id", 1103, "cost "},
		{"SELECT id,(SELECT abs(c.x)) FROM c ORDER BY id LIMIT 3", 3, "cost "},
		{"SELECT id,abs(1/(id-1)),1/(id-4) FROM c ORDER BY id LIMIT 2 OFFSET 1", 2, "cost "},
		{"SELECT abs(1/(id-1)) FROM c ORDER BY id LIMIT 0", 0, "cost "},
		{"SELECT abs(x) FROM c ORDER BY id OFFSET 9223372036854775807", 0, "cost "},
		{"SELECT CASE WHEN id>1 THEN x+1 ELSE -x END,abs(1/(id-3)),coalesce(x,id*2) FROM c ORDER BY id LIMIT 10", 3, "22012"},
		{"SELECT abs(x),1/(id-3) FROM c ORDER BY id LIMIT 10", 0, "22012"},
		{"SELECT CASE WHEN id>256 THEN x+id ELSE x END,abs(1/(id-265)),coalesce(x,id*2) FROM c ORDER BY id LIMIT 300", 265, "22012"},
		{", d AS MATERIALIZED (SELECT id,tag,tag||'!' AS t,abs(x) AS v,x*2 AS w FROM c ORDER BY x,id LIMIT 600 OFFSET 19) SELECT id,tag,t,v,w FROM d ORDER BY id", 600, "cost "},
	} {
		const high = 1 << 30
		base := run(tc.sql, true, high)
		if !strings.HasPrefix(base.out, tc.prefix) {
			t.Fatalf("%s: %.140s", tc.sql, base.out)
		}
		for _, limit := range []int64{0, high, base.peak, base.peak - 1} {
			want := run(tc.sql, true, limit)
			got := run(tc.sql, false, limit)
			if got != want {
				t.Fatalf("%s limit %d: %.120s (%d, peak %d), want %.120s (%d, peak %d)", tc.sql, limit, got.out, got.cost, got.peak, want.out, want.cost, want.peak)
			}
			paths := tools.typed
			if limit == high && (paths.ordered == 0 || paths.mixedProjectionRows != tc.mixed) {
				t.Errorf("%s: expected %d mixed rows, got %+v", tc.sql, tc.mixed, paths)
			}
		}
	}
}

// A failing residual on the fourth output must not be evaluated on the
// first three pulls or on close. Compare each pull's cost, including CASE.
func TestLeafTypedMixedPull(t *testing.T) {
	s := relationSession(t, "mixed_pull.jed")
	const sql = "SELECT id,CASE WHEN p>0 THEN p*2 ELSE q END,abs(1/(id-304)),coalesce(p,id*2) FROM (SELECT id,p,q FROM r) d ORDER BY id LIMIT 10 OFFSET 300"
	tools := s.engine.session.lane
	run := func(off bool, pulls int) string {
		tools.typed = executionPaths{}
		tools.relationsOff = off
		rows, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		for i := 0; i < pulls; i++ {
			hit := rows.Next()
			fmt.Fprintf(&out, "%t %d %v ", hit, rows.Cost(), rows.Err())
			if hit {
				fmt.Fprint(&out, rows.Row())
			}
			if hit != (i < 3) || (rows.Err() != nil) != (i == 3) {
				t.Fatalf("pull %d: %s", i, out.String())
			}
		}
		_ = rows.Close()
		if !off && tools.typed.mixedProjectionRows != uint64(pulls) {
			t.Fatalf("pulled %d: %+v", pulls, tools.typed)
		}
		return out.String()
	}
	for _, n := range []int{1, 3, 4} {
		want, got := run(true, n), run(false, n)
		if got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
}
