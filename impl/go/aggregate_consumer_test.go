package jed

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// SQL can check the result but cannot see a kernel's invocation count,
// compact lane width or whether a handover submitted a position twice.
func TestAggregateConsumer(t *testing.T) {
	t.Parallel()
	open := func(f *HostFunction) *Session {
		path, env := filepath.Join(t.TempDir(), "consumer.jed"), envWith(t, f)
		createGeoFile(t, path, env,
			"CREATE TABLE t(id i64 PRIMARY KEY, a i64, k i32)",
			"INSERT INTO t SELECT g, CASE WHEN g%5<>0 THEN g END, g%8 FROM generate_series(1,1024) g")
		db := openGeoFile(t, path, env)
		t.Cleanup(func() { db.Close() })
		s := mustSession(db, SessionOptions{MaxCost: 1_000_000, LifetimeMaxCost: 10_000_000, CapturePaths: true})
		s.setMaxQueryMemoryBytesRaw(1 << 24)
		return s
	}
	calls := &hostCalls{}
	lane, row := open(twiceLane(calls, -1)), open(twiceRow(&hostCalls{}, -1))
	for _, tc := range []struct {
		source string
		budget int
	}{{"NOT MATERIALIZED", defaultWorkMem}, {"MATERIALIZED", defaultWorkMem}, {"NOT MATERIALIZED", 1}} {
		source := tc.source
		lane.setWorkMemRaw(tc.budget)
		row.setWorkMemRaw(tc.budget)
		for _, group := range []string{"", " GROUP BY k ORDER BY k"} {
			sql := "WITH d AS " + source + " (SELECT a,k FROM t ORDER BY id DESC LIMIT 1024) SELECT sum(host_twice(a)) FILTER (WHERE k<4),sum(host_twice(a)+1) FILTER (WHERE k>=4),count(*) FILTER (WHERE a>700),count(*) FROM d" + group
			want, err := queryOutcome(row, sql, nil)
			if err != nil {
				t.Fatal(err)
			}
			before := len(calls.get())
			rows, err := lane.Query(context.Background(), sql)
			if err != nil {
				t.Fatal(err)
			}
			got, err := drainOutcome(rows)
			if err != nil || got.Cost != want.Cost || !reflect.DeepEqual(got.Rows, want.Rows) {
				t.Fatalf("%s: got %v cost %d want %v cost %d, err %v", sql, got.Rows, got.Cost, want.Rows, want.Cost, err)
			}
			batches := calls.get()[before:]
			total := 0
			for _, n := range batches {
				total += n
			}
			if total != 820 || slices.Max(batches) <= 1 {
				t.Fatalf("%s: submitted %d rows in %d calls, paths %+v", sql, total, len(batches), rows.Stats().Paths)
			}
		}
	}
	// A callback error in a later window must not re-submit its prefix.
	failed := &hostCalls{}
	lane, row = open(twiceLane(failed, 651)), open(twiceRow(&hostCalls{}, 651))
	for _, source := range []string{"NOT MATERIALIZED", "MATERIALIZED"} {
		for _, group := range []string{"", " GROUP BY k"} {
			sql := "WITH d AS " + source + " (SELECT id,k FROM t LIMIT 1024) SELECT sum(host_twice(id)) FROM d" + group
			before := len(failed.get())
			wantCost, gotCost := row.LifetimeCost(), lane.LifetimeCost()
			_, want := queryOutcome(row, sql, nil)
			_, got := queryOutcome(lane, sql, nil)
			gotCost = lane.LifetimeCost() - gotCost
			wantCost = row.LifetimeCost() - wantCost
			if got == nil || want == nil || got.Error() != want.Error() || gotCost != wantCost {
				t.Fatalf("%s: got %v cost %d want %v cost %d", sql, got, gotCost, want, wantCost)
			}
			total := 0
			for _, n := range failed.get()[before:] {
				total += n
			}
			if total < 651 || total >= 651+typedBatchRows {
				t.Fatalf("%s: callback submitted %d rows", sql, total)
			}
		}
	}
}
