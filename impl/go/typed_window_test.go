package jed

import (
	"reflect"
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
// the sort key is added. Sorting by k exercises that hand-off. A
// descending full PK uses the completed rows without a sort run.
func TestLeafTypedWindowSpill(t *testing.T) {
	s := laneSession(t, "window_spill.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY,k i32)",
		"INSERT INTO t SELECT g,g%31 FROM generate_series(1,600) g",
	})
	s.setMaxCostRaw(20_000)
	for _, tc := range []struct {
		sql   string
		sorts bool
	}{
		{"SELECT DISTINCT id,row_number() OVER (ORDER BY k,id) FROM t ORDER BY id DESC", false},
		{"SELECT DISTINCT k,row_number() OVER (ORDER BY k,id) FROM t ORDER BY k DESC", true},
	} {
		s.setWorkMemRaw(0)
		want, wcost := laneMeteredOutcome(s, tc.sql)
		if !strings.HasPrefix(want, "cost ") {
			t.Fatal(want)
		}
		for _, work := range []int{96001, 96000, 95999, 76801, 76800, 76799, 57601, 57600, 57599, 4096} {
			files := &joinTestSpill{}
			s.engine.spill = files
			s.setWorkMemRaw(work)
			got, cost := laneMeteredOutcome(s, tc.sql)
			sortSpill := slices.Contains(files.kinds, "sort")
			if got != want || cost != wcost || sortSpill != (tc.sorts && work < 96000) {
				t.Errorf("%s work_mem %d: %.100s (%d), want %.100s (%d), files %v", tc.sql, work, got, cost, want, wcost, files.kinds)
			}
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
	for _, limits := range [][2]int64{{0, 0}, {1 << 20, 0}, {0, wcost + 1}, {1 << 20, wcost + 1}} {
		s.setMaxQueryMemoryBytesRaw(limits[0])
		s.setMaxCostRaw(limits[1])
		tools.typed = executionPaths{}
		got, cost := laneMeteredOutcome(s, sql)
		if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || tools.typed.rowNumber != 1 {
			t.Errorf("limits %v: %s (%d), want %s (%d), paths %+v", limits, got, cost, want, wcost, tools.typed)
		}
	}
}

// Compare the live charge and the exact cost and memory prefixes at
// failures in the scan, partition table, result column and output.
func TestLeafTypedWindowMemory(t *testing.T) {
	const high = 1 << 27
	const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag,flag,x FROM t) "
	const byID = "WITH c AS MATERIALIZED (SELECT id FROM t) SELECT id,row_number() OVER (PARTITION BY id) FROM c LIMIT 1"
	for _, file := range []string{"", "window-memory.jed"} {
		s := distinctSession(t, file)
		run := blockingMemoryRun(t, s, file != "")
		for _, sql := range []string{
			byID,
			cte + "SELECT id,row_number() OVER (ORDER BY tag DESC NULLS FIRST,id) FROM c ORDER BY tag DESC NULLS FIRST,id LIMIT 351 OFFSET 257",
			cte + "SELECT id,row_number() OVER (ORDER BY x) FROM c WHERE flag ORDER BY x LIMIT 19",
			cte + "SELECT id,row_number() OVER (PARTITION BY tag,flag,x ORDER BY k) FROM c ORDER BY id LIMIT 15",
			cte + "SELECT id,row_number() OVER (PARTITION BY tag) FROM c",
			cte + "SELECT id,row_number() OVER () FROM c WHERE k IS NULL OFFSET 3",
			cte + "SELECT id,row_number() OVER (ORDER BY k) FROM c WHERE id<0 ORDER BY k",
			cte + "SELECT id,row_number() OVER (ORDER BY k) FROM c ORDER BY k LIMIT 0",
			cte + "SELECT id,row_number() OVER (ORDER BY k) FROM c ORDER BY k OFFSET 3000",
			cte + "SELECT id,row_number() OVER (ORDER BY k) FROM c WHERE 1/(id-300)>0 ORDER BY k",
			cte + "SELECT (SELECT row_number() OVER (ORDER BY id) FROM c ORDER BY id LIMIT 1),(SELECT count(*) FROM c)",
			"SELECT id,row_number() OVER (ORDER BY k) FROM (SELECT id,k FROM t LIMIT 902) d ORDER BY k",
		} {
			base := run(sql, true, high, 0)
			if !strings.HasPrefix(base.out, "cost ") && !strings.HasPrefix(base.out, "22012") {
				t.Fatal(sql, base.out)
			}
			limits := [][2]int64{{high, 0}, {base.peak, 0}, {base.peak - 1, 0}, {base.peak * 3 / 4, 0}, {base.peak, base.cost - 2}}
			if sql == byID {
				const input = 2 * 1103 * (memoryRow + memoryValue)
				const partitions = 1103 * (memoryEntry + memoryValue)
				for _, n := range []int64{input, input + partitions - 1, input + partitions + 257*memoryValue - 1} {
					limits = append(limits, [2]int64{n, 0})
				}
			}
			for _, limit := range limits {
				want := run(sql, true, limit[0], limit[1])
				got := run(sql, false, limit[0], limit[1])
				paths := s.engine.session.lane.typed
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s %s limits %v: got %.80s cost %d peak %d, want %.80s cost %d peak %d, paths %+v", file, sql, limit, got.out, got.cost, got.peak, want.out, want.cost, want.peak, paths)
				}
				if limit[1] == 0 && limit[0] >= base.peak && strings.HasPrefix(base.out, "cost ") && paths.rowNumber != 1 {
					t.Fatalf("%s %s: missed typed window %+v", file, sql, paths)
				}
			}
		}
	}
}

func TestLeafTypedWindowMemoryPull(t *testing.T) {
	s := distinctSession(t, "window-pull.jed")
	s.setMaxQueryMemoryBytesRaw(1 << 27)
	const sql = "SELECT id,row_number() OVER (ORDER BY k,id) FROM (SELECT id,k FROM t LIMIT 902) d ORDER BY k,id LIMIT 3 OFFSET 2"
	for _, drain := range []bool{false, true} {
		rows, err := s.queryValues(sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatal(rows.Err())
		}
		c := rows.cursor.(*bufferedScanCursor)
		const want = 902 * (memoryRow + 3*memoryValue)
		if c.em.typed == nil || c.em.typed.retained != want || *c.meter.query.used != want {
			t.Fatalf("expected %d bytes in extended rows, got %d", want, *c.meter.query.used)
		}
		if drain {
			for rows.Next() {
			}
			if rows.Err() != nil || *c.meter.query.used != 0 {
				t.Fatalf("drain: %v, held %d", rows.Err(), *c.meter.query.used)
			}
		}
		if err := rows.Close(); err != nil || *c.meter.query.used != 0 {
			t.Fatalf("close: %v, held %d", err, *c.meter.query.used)
		}
	}
}
