package jed

import (
	"slices"
	"strings"
	"testing"
)

// Compare exact rows, order and charges with the row executor. Path
// counts distinguish sharing an order from doing two native sorts.
func TestLeafTypedWindow(t *testing.T) {
	const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag,flag,x FROM t) "
	for _, file := range []string{"window.jed", ""} {
		s := distinctSession(t, file)
		tools := s.engine.session.lane
		for _, tc := range []struct {
			sql            string
			native, reused uint64
		}{
			{cte + "SELECT id,row_number() OVER (ORDER BY k,id) FROM c ORDER BY k,id LIMIT 10", 1, 1},
			{cte + "SELECT id,row_number() OVER (ORDER BY tag DESC NULLS FIRST) FROM c ORDER BY tag DESC NULLS FIRST LIMIT 351 OFFSET 257", 1, 1},
			{cte + "SELECT id,row_number() OVER (ORDER BY tag DESC NULLS FIRST) FROM c ORDER BY tag DESC NULLS LAST", 1, 0},
			{cte + "SELECT id,row_number() OVER (ORDER BY x) FROM c WHERE flag ORDER BY x LIMIT 390", 1, 1},
			{cte + "SELECT id,row_number() OVER (ORDER BY k) FROM c ORDER BY id", 1, 0},
			{cte + "SELECT id,row_number() OVER (PARTITION BY tag,flag,x ORDER BY k DESC) FROM c ORDER BY id", 1, 0},
			{cte + "SELECT id,row_number() OVER (PARTITION BY k ORDER BY id) FROM c ORDER BY id", 1, 0},
			{cte + "SELECT id,row_number() OVER (PARTITION BY k) FROM c", 1, 0},
			{cte + "SELECT id,row_number() OVER () FROM c WHERE k IS NULL OFFSET 3", 1, 0},
			{cte + "SELECT id,row_number() OVER (ORDER BY k) FROM c WHERE id<0 ORDER BY k", 1, 1},
			{cte + "SELECT id,row_number() OVER (ORDER BY k) FROM c ORDER BY k OFFSET 3000", 1, 1},
			{cte + "SELECT id,row_number() OVER (ORDER BY k)+1 FROM c ORDER BY k LIMIT 10", 1, 1},
			{cte + "SELECT id,1/(id-1),row_number() OVER (ORDER BY id DESC) FROM c ORDER BY id DESC LIMIT 10", 1, 1},
			{"SELECT id,row_number() OVER (ORDER BY k) FROM (SELECT id,k FROM t LIMIT 902) d ORDER BY k", 1, 1},
			{cte + "SELECT id,row_number() OVER (ORDER BY k+1) FROM c ORDER BY id", 0, 0},
			{cte + "SELECT id,row_number() OVER (ORDER BY k),rank() OVER (ORDER BY k) FROM c ORDER BY id", 0, 0},
			{cte + "SELECT DISTINCT id,row_number() OVER (ORDER BY k) FROM c ORDER BY id LIMIT 10", 0, 0},
			{"SELECT id,row_number() OVER (ORDER BY id) FROM t ORDER BY id LIMIT 10", 0, 0},
		} {
			tools.typed = executionPaths{}
			got, cost := laneMeteredOutcome(s, tc.sql)
			paths := tools.typed
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, tc.sql)
			tools.relationsOff = false
			if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || paths.rowNumber != tc.native || paths.reusedWindowOrder != tc.reused {
				t.Errorf("%s %s: %.100s (%d), want %.100s (%d), paths %+v", file, tc.sql, got, cost, want, wcost, paths)
			}
		}
	}
}

// A resident input can outgrow work_mem when the result column or
// the sort key is added. Exercise the exact hand-off while the sorter
// reuses the already consumed prefix of the input headers.
func TestLeafTypedWindowSpill(t *testing.T) {
	s := laneSession(t, "window_spill.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY,k i32)",
		"INSERT INTO t SELECT g,g%31 FROM generate_series(1,600) g",
	})
	const sql = "SELECT DISTINCT id,row_number() OVER (ORDER BY k,id) FROM t ORDER BY id DESC"
	want, wcost := laneMeteredOutcome(s, sql)
	if !strings.HasPrefix(want, "cost ") {
		t.Fatal(want)
	}
	for _, work := range []int{96001, 96000, 95999, 76801, 76800, 76799, 57601, 57600, 57599, 4096} {
		files := &joinTestSpill{}
		s.engine.spill = files
		s.setWorkMemRaw(work)
		got, cost := laneMeteredOutcome(s, sql)
		sortSpill := slices.Contains(files.kinds, "sort")
		if got != want || cost != wcost || sortSpill != (work < 96000) {
			t.Errorf("work_mem %d: %.100s (%d), want %.100s (%d), files %v", work, got, cost, want, wcost, files.kinds)
		}
	}
}

func TestLeafTypedWindowGuards(t *testing.T) {
	s := laneSession(t, "guards.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY,k numeric(38,4))",
		"INSERT INTO t SELECT g, CASE WHEN g%7=0 THEN NULL ELSE (g%5-2)*18446744073709551616.1234 END FROM generate_series(1,600) g",
	})
	const sql = "WITH c AS MATERIALIZED (SELECT id,k FROM t) SELECT id,row_number() OVER (ORDER BY k,id) FROM c ORDER BY k,id LIMIT 10"
	tools := s.engine.session.lane
	tools.relationsOff = true
	want, wcost := laneMeteredOutcome(s, sql)
	tools.relationsOff = false
	for _, limits := range [][2]int64{{0, 0}, {1 << 20, 0}, {0, wcost + 1}} {
		s.setMaxQueryMemoryBytesRaw(limits[0])
		s.setMaxCostRaw(limits[1])
		tools.typed = executionPaths{}
		got, cost := laneMeteredOutcome(s, sql)
		if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || (tools.typed.rowNumber != 0) != (limits == [2]int64{}) {
			t.Errorf("limits %v: %s (%d), want %s (%d), paths %+v", limits, got, cost, want, wcost, tools.typed)
		}
	}
}
