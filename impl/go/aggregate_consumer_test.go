package jed

import (
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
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

// Exercise nullable matches and sibling FILTERs. SQL cannot tell whether
// the callback received one compacted batch or a separate call per hit.
func TestJoinLaneConsumer(t *testing.T) {
	t.Parallel()
	calls := &hostCalls{}
	b := NewEnvironmentBuilder()
	if err := b.RegisterType(NewHostCodecType("blobkey", "test/bytes", "bytea_io")); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(twiceLane(calls, -1)); err != nil {
		t.Fatal(err)
	}
	path, env := filepath.Join(t.TempDir(), "join.jed"), b.Build()
	createGeoFile(t, path, env,
		"CREATE TABLE s(id i32 PRIMARY KEY, k i32, v i64, b i32, note text, body blobkey)",
		"INSERT INTO s SELECT g, nullif(g%64,0), CASE WHEN g%7<>0 THEN (g-42)::i64 END, g%8, CASE WHEN g%4>1 THEN 'é' END,"+
			"CASE WHEN g%2=0 THEN '\\x'::blobkey ELSE '\\xff00'::blobkey END FROM generate_series(1,512) g",
		"CREATE TABLE d(id i32 PRIMARY KEY, k i32, w i64, note text, body bytea, tag blobkey)",
		"INSERT INTO d SELECT g, (g-1)%48+1, CASE WHEN g%11<>0 THEN g::i64 END, (g%11)::text, CASE WHEN g%5<>0 THEN '\\x00ff'::bytea END,"+
			"CASE WHEN g%2=0 THEN '\\x'::blobkey ELSE '\\xff00'::blobkey END FROM generate_series(1,96) g",
		"ANALYZE s", "ANALYZE d")
	db := openGeoFile(t, path, env)
	t.Cleanup(func() { db.Close() })
	s := mustSession(db, SessionOptions{MaxCost: 1_000_000, LifetimeMaxCost: 10_000_000, CapturePaths: true})
	s.setMaxQueryMemoryBytesRaw(1 << 24)
	expected := 0
	for i := 43; i <= 512; i++ {
		k := i % 64
		if i%7 != 0 && k != 0 && k <= 48 {
			for _, j := range []int{k, k + 48} {
				if j != i && j%11 != 0 {
					expected++
				}
			}
		}
	}
	join := " FROM s LEFT JOIN d ON d.k=s.k AND d.id<>s.id"
	for _, sql := range []string{
		"SELECT s.b%4,sum(host_twice(s.v+d.w)) FILTER (WHERE s.v>0),count(d.w) FILTER (WHERE s.b<4),count(*)" + join + " GROUP BY s.b%4",
		"WITH p AS MATERIALIZED (SELECT d.w AS z,s.v AS x,s.b AS y" + join + ") SELECT y%4,sum(host_twice(x+z)) FILTER (WHERE x>0),count(z) FILTER (WHERE y<4),count(*) FROM p GROUP BY y%4",
		// A later key comes from a nullable prefix. The second lookup
		// preserves multiplicity and the callback still sees no NULLs.
		"SELECT s.b%4,sum(host_twice(s.v+d.w+e.w)) FILTER (WHERE s.v>0),count(e.w),count(*)" + join + " LEFT JOIN d e ON e.id=d.id GROUP BY s.b%4",
		"WITH p AS MATERIALIZED (SELECT e.w AS z,s.v AS x,d.w AS w,s.b AS y" + join + " LEFT JOIN d e ON e.id=d.id) SELECT y%4,sum(host_twice(x+w+z)) FILTER (WHERE x>0),count(z),count(*) FROM p GROUP BY y%4",
		// Variable bodies must not force the callback back to one row per call.
		"SELECT s.note,s.body,sum(host_twice(s.v+d.w)) FILTER (WHERE s.v>0),count(d.body)" + join + " GROUP BY s.note,s.body",
		// Both hits have the same parity as the driver. A registered
		// comparison used only by ON must not split callback windows.
		"SELECT s.b%4,sum(host_twice(s.v+d.w)) FILTER (WHERE s.v>0),count(d.body)" + join + " AND d.tag=s.body GROUP BY s.b%4",
		"WITH p AS MATERIALIZED (SELECT s.note,s.body,s.v,d.w,e.w AS z,d.body AS raw,e.note AS detail" + join + " LEFT JOIN d e ON e.id=d.id) SELECT note,body,sum(host_twice(v+w+z)) FILTER (WHERE v>0),count(raw),count(detail) FROM p GROUP BY note,body",
	} {
		before := len(calls.get())
		rows, err := s.Query(context.Background(), sql)
		if err != nil {
			t.Fatal(err)
		}
		got, err := drainOutcome(rows)
		if err != nil || len(got.Rows) != 4 {
			t.Fatalf("%s: groups %v, err %v", sql, got.Rows, err)
		}
		batches := calls.get()[before:]
		total := 0
		for _, n := range batches {
			total += n
		}
		if total != expected || slices.Max(batches) <= 1 {
			t.Fatalf("%s: got %d positions in %d calls, want %d batched, paths %+v", sql, total, len(batches), expected, rows.Stats().Paths)
		}
	}
}

// Ownership and presence need no ordering. A key callback can merge
// unequal bodies, and the original representative must survive a reader.
func TestLeafTypedHostSpanCapabilities(t *testing.T) {
	b := NewEnvironmentBuilder()
	makeType := func(name string) *HostType {
		return NewHostType(name, "test/bytes", func(s string) ([]byte, error) {
			return []byte(s), nil
		}, func(body []byte) string { return string(body) })
	}
	for _, typ := range []*HostType{makeType("folded").WithKey(bytes.ToLower), makeType("opaque").NotComparable()} {
		if err := b.RegisterType(typ); err != nil {
			t.Fatal(err)
		}
	}
	path, env := filepath.Join(t.TempDir(), "custom.jed"), b.Build()
	createGeoFile(t, path, env,
		"CREATE TABLE t(id i32 PRIMARY KEY,k folded,v opaque)",
		"INSERT INTO t VALUES (1,'a',''),(2,'A',NULL),(3,'B','b')")
	db := openGeoFile(t, path, env)
	t.Cleanup(func() { db.Close() })
	s := mustSession(db, SessionOptions{MaxCost: 1_000_000, LifetimeMaxCost: 10_000_000})
	run := blockingMemoryRun(t, s, true)
	const source = "WITH p AS MATERIALIZED (SELECT k,v,id FROM t) "
	for i, query := range []string{
		"SELECT count(k),count(v) FROM p",
		"SELECT k,count(v) FROM p GROUP BY k ORDER BY k",
		"SELECT DISTINCT k FROM p ORDER BY k",
		"SELECT id FROM p ORDER BY k,id",
		"SELECT count(*) FROM p a JOIN p b ON a.k=b.k",
	} {
		want := run(source+query, true, 1<<24, 1<<20)
		got := run(source+query, false, 1<<24, 1<<20)
		paths := s.engine.session.lane.typed
		if !strings.HasPrefix(got.out, "cost ") || !got.matches(want, 1<<24) || paths.materializedBlocks == 0 ||
			i == 0 && paths.packedProjectionRows != 3 {
			t.Fatalf("%s: got %+v, want %+v, paths %+v", query, got, want, paths)
		}
	}
}

// Only the host can check the nominal tag, the number of callback
// submissions, and the peak when a filtered view aliases a payload.
func TestLeafTypedOwnedHostSpans(t *testing.T) {
	calls := &hostCalls{}
	b := NewEnvironmentBuilder()
	if err := b.RegisterType(NewHostCodecType("blobkey", "test/bytes", "bytea_io")); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(twiceLane(calls, -1)); err != nil {
		t.Fatal(err)
	}
	path, env := filepath.Join(t.TempDir(), "owned.jed"), b.Build()
	createGeoFile(t, path, env,
		"CREATE TABLE t(id i64 PRIMARY KEY,k blobkey,label text,d numeric(30,2),e numeric(8,-2))",
		"INSERT INTO t SELECT g,CASE WHEN g%4=0 THEN NULL WHEN g%4=1 THEN '\\x'::blobkey WHEN g%4=2 THEN '\\xff00'::blobkey ELSE ('item'||g::text)::blobkey END,"+
			"CASE WHEN g%11<>0 THEN 'é'||(g%5)::text END,CASE WHEN g%5<>0 THEN 123456789012345678901.25+g END,g*101 FROM generate_series(1,1025) g")
	db := openGeoFile(t, path, env)
	t.Cleanup(func() { db.Close() })
	const high = 1 << 24
	s := mustSession(db, SessionOptions{MaxCost: high, LifetimeMaxCost: 10_000_000})
	s.setMaxQueryMemoryBytesRaw(high)
	const source = "WITH p AS MATERIALIZED (SELECT k,id,k AS spare,d,label,e FROM t) "
	out, err := queryOutcome(s, source+"SELECT k,spare FROM p WHERE id<=4 ORDER BY id", nil)
	if err != nil || len(out.Rows) != 4 {
		t.Fatalf("read host aliases: %v, %v", out.Rows, err)
	}
	for i, body := range [][]byte{{}, {0xff, 0}, []byte("item3"), nil} {
		for _, v := range out.Rows[i] {
			if v.IsNull() != (body == nil) || body != nil && (v.HostTypeName() != "blobkey" || !reflect.DeepEqual(v.HostBody(), body)) {
				t.Fatalf("row %d: %q %x, want %x", i, v.HostTypeName(), v.HostBody(), body)
			}
		}
	}
	run := blockingMemoryRun(t, s, true)
	for _, query := range []string{
		"SELECT a,sum(host_twice(id)),count(b) FROM (SELECT id,k AS a,k AS b,k AS unused FROM p WHERE id>1) d GROUP BY a ORDER BY a",
		"SELECT sum(host_twice(id)),count(a) FROM (SELECT k AS unused,id,k AS a FROM p WHERE id>1) d",
		"SELECT k,label,d,sum(host_twice(id)),count(a),sum(d),sum(e) FROM (SELECT d AS unused,label,k,e,id,d,d AS a FROM p WHERE id>1) r GROUP BY k,label,d ORDER BY k,label,d",
		"SELECT sum(host_twice(id)),count(k),count(label),sum(d),avg(e) FROM (SELECT e,label,d,id,k,d AS unused FROM p WHERE id>1) r",
		"SELECT (SELECT count(k) FROM p WHERE id<700),(SELECT count(spare) FROM p WHERE id>400),(SELECT sum(id) FROM p)",
	} {
		sql := source + query
		s.setWorkMemRaw(high)
		base := run(sql, true, high, high)
		if !strings.HasPrefix(base.out, "cost ") {
			t.Fatal(base.out)
		}
		for _, limits := range [][2]int64{{high, high}, {base.peak, high}, {base.peak - 1, high}, {high, 4096}} {
			s.setWorkMemRaw(int(limits[1]))
			want := run(sql, true, limits[0], high)
			before := len(calls.get())
			got := run(sql, false, limits[0], high)
			if !got.matches(want, limits[0]) {
				t.Fatalf("limits %v: got %.60s cost %d peak %d files %v, want %.60s cost %d peak %d files %v", limits, got.out, got.cost, got.peak, got.files, want.out, want.cost, want.peak, want.files)
			}
			if strings.Contains(sql, "host_twice") && strings.HasPrefix(got.out, "cost ") {
				batches := calls.get()[before:]
				n := 0
				for _, size := range batches {
					n += size
				}
				if n != 1024 || limits[0] == high && limits[1] == high && (slices.Max(batches) <= 1 || s.engine.session.lane.typed.forwardedBlocks == 0) {
					t.Fatalf("limits %v: %d submissions in %d calls", limits, n, len(batches))
				}
			}
		}
	}
}

// Each slot has its own validity. A reordered host integer is also a
// nullable grouping key, so mutating the callback's input must not affect
// group admission. Neither the width nor a second submission is visible
// in an SQL result.
func TestMixedAggregateConsumer(t *testing.T) {
	t.Parallel()
	const n = 513
	var submitted [n + 1]bool
	var largestBatch int
	b := kernelTypesBuilder(t)
	f := NewHostLaneFunction("blend", []string{"small", "f32", "i32"}, "f64",
		func(_ *HostContext, args []Lane, out *LaneOut) error {
			h, x := args[0], args[1]
			largestBatch = max(largestBatch, len(out.Float64))
			for i, id := range args[2].Int32 {
				if id < 1 || id > n || submitted[id] ||
					(h.Nulls != nil && h.Nulls[i]) != (id%7 == 0) ||
					(x.Nulls != nil && x.Nulls[i]) != (id%5 == 0) {
					t.Fatalf("unexpected callback position %d for id %d", i, id)
				}
				submitted[id] = true
				out.Float64[i] = float64(h.Int16[i]) + float64(x.Float32[i])
				h.Int16[i] = 1000
			}
			return nil
		}).WithStrict(false).WithVolatility(VolatilityImmutable)
	if err := b.RegisterFunction(f); err != nil {
		t.Fatal(err)
	}
	path, env := filepath.Join(t.TempDir(), "mixed.jed"), b.Build()
	createGeoFile(t, path, env,
		"CREATE TABLE t(id i32 PRIMARY KEY, k i32, h small, x f32, v i64)",
		"INSERT INTO t SELECT g,g%4,CASE WHEN g%7<>0 THEN (g%3-1)::text::small END,CASE WHEN g%5<>0 THEN g::f32 END,9007199254740993::i64+g FROM generate_series(1,513) g")
	db := openGeoFile(t, path, env)
	t.Cleanup(func() { db.Close() })
	s := mustSession(db, SessionOptions{MaxCost: 1_000_000, LifetimeMaxCost: 10_000_000, CapturePaths: true})
	s.setMaxQueryMemoryBytesRaw(1 << 24)
	const head = "SELECT k,h,sum(blend(h,x,id)),sum(v*3),count(x) FROM "
	const tail = " WHERE k>0 GROUP BY k,h ORDER BY k,h"
	var want [][]Value
	for _, tc := range []struct {
		sql    string
		budget int
	}{
		{head + "t" + tail, defaultWorkMem},
		{head + "(SELECT x,id,h,v,k FROM t LIMIT 513) d" + tail, defaultWorkMem},
		{"WITH d AS MATERIALIZED (SELECT h,x,k,id,v FROM t) " + head + "d" + tail, defaultWorkMem},
		{head + "t" + tail, 1},
	} {
		s.setWorkMemRaw(tc.budget)
		clear(submitted[:])
		largestBatch = 0
		rows, err := s.Query(context.Background(), tc.sql)
		if err != nil {
			t.Fatal(err)
		}
		got, err := drainOutcome(rows)
		if err != nil {
			t.Fatal(err)
		}
		for id, seen := range submitted {
			if seen != (id%4 != 0) {
				t.Fatalf("%s: id %d submitted %t", tc.sql, id, seen)
			}
		}
		if want == nil {
			want = got.Rows
		}
		if len(got.Rows) != 12 || !reflect.DeepEqual(got.Rows, want) || largestBatch < 2 || largestBatch > typedBatchRows ||
			!slices.ContainsFunc(rows.Stats().Paths, func(p ExecutionPath) bool {
				return p.Path == "group/typed" && p.Rows > 0 && p.MaterializedRows == 0
			}) {
			t.Fatalf("%s: %d rows, largest batch %d, paths %+v", tc.sql, len(got.Rows), largestBatch, rows.Stats().Paths)
		}
	}
}
