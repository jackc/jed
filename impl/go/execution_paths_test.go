package jed

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// SQL cannot force the shared key prefix to end at a particular byte.
// Compare each possible split with the ordinary full-key decoder.
func TestCoveredOperandSplits(t *testing.T) {
	desc := keyOrder{Desc: true, NullsFirst: true}
	parts := []integerKeyPart{
		{column: 0, ty: scalarInt16, tagged: true},
		{column: 1, ty: scalarInt64, tagged: true, order: desc},
		{column: 2, ty: scalarInt32, tagged: true},
		{column: 3, ty: scalarInt16},
		{column: 4, ty: scalarInt64},
	}
	for _, absent := range []bool{false, true} {
		key := keyOrder{}.pushPresent(nil, encodeInt(scalarInt16, -7))
		if absent {
			key = append(key, desc.nullTag())
		} else {
			key = desc.pushPresent(key, encodeInt(scalarInt64, -1<<63))
		}
		key = keyOrder{}.pushPresent(key, encodeInt(scalarInt32, -123456))
		key = append(key, encodeInt(scalarInt16, 32)...)
		key = append(key, encodeInt(scalarInt64, 1<<63-1)...)
		want := decodeCoveredRow(key, parts, []bool{true, true, true, true, true}, make(storedRow, len(parts)))
		for c, v := range want {
			operand := bindCoveredOperand(parts, 1, c)
			for n := 0; n <= len(key); n++ {
				page := &packedLeaf{dirs: &paxLeaf{keyLen: len(key), keyPrefix: key[:n], keyBlob: key[n:]}}
				for _, leaf := range []*pnode{
					{packed: page},
					{lazyBase: page, lazy: []int32{0}},
					{keys: [][]byte{key}},
				} {
					x, ok, err := operand.read(leaf, 0)
					if err != nil || ok == v.IsNull() || ok && x != v.num {
						t.Fatalf("column %d split %d: got %d %t %v, want %v", c, n, x, ok, err, v)
					}
				}
			}
		}
		// A PK read must still reject malformed intervening slots.
		pk := bindCoveredOperand(parts, 1, 4)
		bad := slices.Clone(key)
		bad[3] = 7
		for _, entry := range [][]byte{bad, key[0:2], key[:len(key)-1], append(key, 1)} {
			if _, _, err := pk.read(&pnode{keys: [][]byte{entry}}, 0); err == nil {
				t.Fatalf("accepted invalid key %x", entry)
			}
		}
	}
}

func TestExecutionPathsIndexFold(t *testing.T) {
	s := laneSession(t, "index-fold.jed", []string{
		"CREATE TABLE t (id integer PRIMARY KEY,k integer,v bigint)",
		"INSERT INTO t SELECT g,g%64,g*12345 FROM generate_series(1,2048) g",
		"CREATE INDEX t_k ON t(k)",
		"ANALYZE t",
	})
	s.setMaxCostRaw(10_000)
	s.setLifetimeMaxCostRaw(100_000)
	s.setMaxQueryMemoryBytesRaw(512)
	for _, tc := range []struct {
		sql, path             string
		visited, materialized int64
	}{
		{"SELECT max(v) FROM t WHERE k=3", "scan/index", 32, 0},
		{"SELECT min(v),max(v),count(v),sum(v),sum(v) FROM t WHERE k=3", "scan/index", 32, 0},
		{"SELECT min(id),max(id),count(id),sum(id),count(*) FROM t WHERE k=3", "scan/covering", 32, 0},
		{"SELECT min(k) FROM t", "scan/covering", 1, 1},
		{"SELECT id FROM t WHERE k=3 LIMIT 3", "scan/covering", 3, 3},
		{"SELECT id FROM t ORDER BY k DESC LIMIT 3", "scan/covering", 3, 3},
		{"SELECT v FROM t ORDER BY k DESC LIMIT 3", "scan/index", 3, 3},
	} {
		stmt := mustPrepare(t, s, tc.sql)
		run := func(profile bool) ExecutionStats {
			t.Helper()
			s.engine.session.capturePlan = profile
			s.engine.session.capturePaths = profile
			rows, err := s.QueryPrepared(context.Background(), stmt)
			if err != nil {
				t.Fatal(tc.sql, err)
			}
			if _, err := drainOutcome(rows); err != nil {
				t.Fatal(tc.sql, err)
			}
			return rows.Stats()
		}
		plain, captured := run(false), run(true)
		if plain.ActualCost != captured.ActualCost || !slices.ContainsFunc(captured.Paths, func(p ExecutionPath) bool {
			return p.Path == tc.path && p.Rows == tc.visited && p.MaterializedRows == tc.materialized
		}) {
			t.Fatal(tc.sql, plain, captured)
		}
	}
}

func TestLengthPredicatePrepared(t *testing.T) {
	s := laneSession(t, "lengths.jed", []string{
		"CREATE TABLE t(id integer PRIMARY KEY, body text)",
		"INSERT INTO t VALUES (1,NULL),(2,''),(3,'é'),(4,repeat('漢',4000))",
	})
	s.setMaxCostRaw(100_000)
	s.setLifetimeMaxCostRaw(1_000_000)
	s.engine.session.capturePaths = true
	stmt := mustPrepare(t, s, "SELECT count(*) FROM t WHERE $1::bigint <= octet_length(body)")
	for i, n := range []int64{0, 3, 1 << 40, -1, 1} {
		rows, err := s.QueryPrepared(context.Background(), stmt, n)
		if err != nil {
			t.Fatal(err)
		}
		out, err := drainOutcome(rows)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := out.Rows[0][0].num, []int64{3, 1, 0, 3, 2}[i]; got != want {
			t.Fatalf("threshold %d: got %d, want %d", n, got, want)
		}
		if !slices.ContainsFunc(rows.Stats().Paths, func(p ExecutionPath) bool {
			return p.Path == "aggregate/packed" && p.Rows == 4 && p.MaterializedRows == 0
		}) {
			t.Fatalf("threshold %d: %+v", n, rows.Stats().Paths)
		}
	}
}

// Each lane has fewer answers than the scan has input rows. Attribute
// every input once, including rejections and strict NULLs.
func TestHostFoldWindowPaths(t *testing.T) {
	t.Parallel()
	s := batchDB(t, twiceLane(&hostCalls{}, -1), 513)
	s.setLifetimeMaxCostRaw(200_000)
	s.engine.session.capturePlan = true
	s.engine.session.capturePaths = true
	run := func(limit int64) (cost, typed, column int64) {
		t.Helper()
		s.setMaxCostRaw(limit)
		rows, err := s.Query(context.Background(), "SELECT count(host_twice(a)),sum(host_twice(a)) FROM t WHERE a < 400 OR a IS NULL")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := drainOutcome(rows); err != nil {
			t.Fatal(err)
		}
		stats := rows.Stats()
		for _, p := range stats.Paths {
			switch p.Path {
			case "aggregate/typed":
				if p.MaterializedRows != 0 {
					t.Fatalf("unexpected materialization: %+v", p)
				}
				typed = p.Rows
			case "aggregate/column":
				column = p.Rows
			}
		}
		return stats.ActualCost, typed, column
	}
	cost, typed, column := run(100_000)
	if typed != 513 || column != 0 {
		t.Fatalf("typed %d, column %d", typed, column)
	}
	// A tighter ceiling fits the exact cost but can no longer admit
	// the conservative bound of a later window.
	if got, typed, column := run(cost + 1); got != cost || typed == 0 || column == 0 || typed+column != 513 {
		t.Fatalf("cost %d, want %d, typed %d, column %d", got, cost, typed, column)
	}
}

// The keys share all low cache bits. Only a matching signed word or the
// separate NULL slot may reuse a group. Independently compacted lanes
// must still reach the same group without resubmitting any argument.
func TestHostFoldGroupedWindow(t *testing.T) {
	t.Parallel()
	open := func(f *HostFunction) *Session {
		path, env := filepath.Join(t.TempDir(), "groups.jed"), envWith(t, f)
		createGeoFile(t, path, env,
			"CREATE TABLE t(id i64 PRIMARY KEY, a i64, k i64, keep bool)",
			"INSERT INTO t SELECT g,CASE WHEN g%5<>0 THEN g END,CASE WHEN g%7<>0 THEN ((g%3)-1)*256 END,g%4<>0 FROM generate_series(1,1024) g")
		db := openGeoFile(t, path, env)
		t.Cleanup(func() { db.Close() })
		s := mustSession(db, SessionOptions{})
		s.setMaxCostRaw(100_000)
		s.setLifetimeMaxCostRaw(200_000)
		return s
	}
	calls := &hostCalls{}
	s := open(twiceLane(calls, -1))
	s.engine.session.capturePlan = true
	s.engine.session.capturePaths = true
	const sql = "SELECT k,count(host_twice(id)),sum((host_twice(a)-id)*2) FROM t WHERE keep GROUP BY k ORDER BY k"
	want, err := queryOutcome(open(twiceRow(&hostCalls{}, -1)), sql, nil)
	if err != nil {
		t.Fatal(err)
	}
	// One byte forces handover after the first group, leaving the
	// prefetched suffix for the spill consumer.
	for _, tc := range []struct {
		workMem int
		typed   int64
	}{{defaultWorkMem, 1024}, {1, 1}} {
		s.setWorkMemRaw(tc.workMem)
		before := len(calls.get())
		rows, err := s.Query(context.Background(), sql)
		if err != nil {
			t.Fatal(err)
		}
		got, err := drainOutcome(rows)
		if err != nil || got.Cost != want.Cost || !reflect.DeepEqual(got.Rows, want.Rows) {
			t.Fatalf("got %v cost %d, want %v cost %d, error %v", got.Rows, got.Cost, want.Rows, want.Cost, err)
		}
		if !slices.ContainsFunc(rows.Stats().Paths, func(p ExecutionPath) bool {
			return p.Path == "group/typed" && p.Rows == tc.typed && p.MaterializedRows == 0
		}) {
			t.Fatalf("work_mem %d: unexpected execution paths: %+v", tc.workMem, rows.Stats().Paths)
		}
		var submitted int
		for _, n := range calls.get()[before:] {
			submitted += n
		}
		// 768 selected, of which 153 have NULL in a.
		if submitted != 768+615 {
			t.Fatalf("work_mem %d: submitted %d arguments", tc.workMem, submitted)
		}
	}
}

// A typed expression may give back a prefetched suffix to the spill
// consumer. Each aggregate must still charge and consume every selected
// argument even when several expressions use one physical result.
func TestHostFoldFloatWindow(t *testing.T) {
	t.Parallel()
	open := func(f *HostFunction) *Session {
		path, env := filepath.Join(t.TempDir(), "floats.jed"), envWith(t, f.WithVolatility(VolatilityImmutable).WithCost(5))
		createGeoFile(t, path, env,
			"CREATE TABLE t(id i32 PRIMARY KEY, k i32, x f32, y f64)",
			"INSERT INTO t SELECT g,g%7,CASE WHEN g%5<>0 THEN (g-256)::f32 END,CASE WHEN g%11<>0 THEN (g%3+1)::f64 END FROM generate_series(1,513) g")
		db := openGeoFile(t, path, env)
		t.Cleanup(func() { db.Close() })
		s := mustSession(db, SessionOptions{})
		s.setMaxCostRaw(100_000)
		s.setLifetimeMaxCostRaw(300_000)
		return s
	}
	submitted := 0
	lane := open(NewHostLaneFunction("copy_real", []string{"f32"}, "f32",
		func(_ *HostContext, args []Lane, out *LaneOut) error {
			submitted += len(args[0].Float32)
			copy(out.Float32, args[0].Float32)
			return nil
		}))
	row := open(NewHostFunction("copy_real", []string{"f32"}, "f32",
		func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }))
	lane.engine.session.capturePlan = true
	lane.engine.session.capturePaths = true
	// The ordinary evaluator provides an independent cost and value check.
	row.engine.laneTools().ceilingOff = true
	const filtered = "SELECT k,count(*),sum(copy_real(x)) FILTER (WHERE id%3<>0), " +
		"avg(copy_real(x)/y) FILTER (WHERE id%3=0),sum(id) FILTER (WHERE FALSE) " +
		"FROM t WHERE k<6 GROUP BY k ORDER BY k"
	for _, tc := range []struct {
		sql, path string
		workMem   int
		typed     int64
	}{
		{filtered, "group/typed", defaultWorkMem, 513},
		{filtered, "group/typed", 1, 1},
		{"SELECT count(*),sum(copy_real(x)) FILTER (WHERE k<3),count(copy_real(x)) FILTER (WHERE k>=3),sum(copy_real(x)) FILTER (WHERE FALSE) FROM t WHERE k<6", "aggregate/typed", defaultWorkMem, 513},
		{"SELECT sum(copy_real(x)::f64*y+x::f64),min(-copy_real(x)) FROM t WHERE k<6", "aggregate/typed", defaultWorkMem, 513},
		{"SELECT k,sum(copy_real(x)),avg(copy_real(x)/y) FROM t WHERE k<6 GROUP BY k ORDER BY k", "group/typed", defaultWorkMem, 513},
		{"SELECT k,sum(copy_real(x)),avg(copy_real(x)/y) FROM t WHERE k<6 GROUP BY k ORDER BY k", "group/typed", 1, 1},
	} {
		submitted = 0
		lane.setWorkMemRaw(tc.workMem)
		want, err := queryOutcome(row, tc.sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := lane.Query(context.Background(), tc.sql)
		if err != nil {
			t.Fatal(err)
		}
		got, err := drainOutcome(rows)
		// Disjoint FILTERs partition 440 selected positions minus
		// 87 strict NULLs. No rejected call may reach the kernel.
		if err != nil || got.Cost != want.Cost || !reflect.DeepEqual(got.Rows, want.Rows) || submitted != 353 {
			t.Fatalf("%s: got %+v, want %+v, error %v, submitted %d", tc.sql, got, want, err, submitted)
		}
		if !slices.ContainsFunc(rows.Stats().Paths, func(p ExecutionPath) bool {
			return p.Path == tc.path && p.Rows == tc.typed && p.MaterializedRows == 0
		}) {
			t.Fatalf("%s: %+v", tc.sql, rows.Stats().Paths)
		}
	}
}

func TestExecutionPaths(t *testing.T) {
	s := laneSession(t, "paths.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY, amount i32)",
		"INSERT INTO t SELECT g,g FROM generate_series(1,1024) g",
		"CREATE TABLE arr(id i32 PRIMARY KEY, tags bigint[])",
		"INSERT INTO arr SELECT g,ARRAY[g::bigint,g::bigint+1] FROM generate_series(1,1024) g",
		"CREATE TABLE docs(id bigint PRIMARY KEY,tags integer[])",
		"INSERT INTO docs SELECT g,ARRAY[g,g+1] FROM generate_series(1,1024) g",
		"CREATE INDEX docs_gin ON docs USING gin(tags)",
		"CREATE TABLE opaque(id i32 PRIMARY KEY, a uuid, b bytea)",
		"INSERT INTO opaque SELECT g,md5((g%17)::text)::uuid,decode('00ff'||md5((g%7)::text),'hex') FROM generate_series(1,1024) g",
	})
	if err := s.SetMaxCost(1000000); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLifetimeMaxCost(10000000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		sql, path string
		dense     bool
	}{
		{"SELECT amount FROM t WHERE id=4", "scan/point", false},
		{"SELECT id FROM docs WHERE tags @> ARRAY[7] ORDER BY id", "scan/covering", false},
		{"SELECT id FROM docs WHERE tags && ARRAY[4,7] ORDER BY id DESC LIMIT 2 OFFSET 1", "scan/covering", false},
		{"SELECT count(*),count(cardinality(tags)),sum(cardinality(tags)),min(cardinality(tags)),max(cardinality(tags)) FROM arr", "aggregate/packed", false},
		{"SELECT sum(cardinality(tags)) FROM arr WHERE tags @> ARRAY[1::bigint]", "aggregate/column", false},
		{"SELECT amount FROM t ORDER BY id LIMIT 3", "scan/stream", false},
		{"SELECT count(*),sum(amount) FROM t WHERE amount>10", "aggregate/packed", true},
		{"SELECT count(*) FROM opaque WHERE 8 <= length(b) AND bit_length(b) < 512", "aggregate/packed", false},
		{"SELECT amount/10,count(*),sum(amount) FROM t GROUP BY amount/10", "group/typed", true},
		{"SELECT amount%3,amount/50,count(*),sum(amount) FROM t GROUP BY amount%3,amount/50", "group/typed", true},
		{"SELECT a,count(*) FROM opaque GROUP BY a", "group/packed", false},
		{"SELECT b,count(b) FROM opaque GROUP BY b", "group/packed", false},
		{"SELECT a,b,count(a),count(b) FROM opaque GROUP BY a,b", "group/packed", false},
		{"WITH c AS MATERIALIZED (SELECT amount FROM t) SELECT amount/3,count(*),sum(amount) FROM c GROUP BY amount/3 HAVING sum(amount)>0 ORDER BY sum(amount)+count(*) DESC,1 LIMIT 10", "group/typed", false},
		{"SELECT amount FROM (SELECT amount FROM t) AS d WHERE amount+0=4", "filter/row", false},
	} {
		stmt := mustPrepare(t, s, tc.sql)
		run := func(plan, paths bool) ExecutionStats {
			t.Helper()
			s.engine.session.capturePlan = plan
			s.engine.session.capturePaths = paths
			before := s.LifetimeCost()
			r, err := s.QueryPrepared(ctx, stmt)
			if err != nil {
				t.Fatal(err)
			}
			if !r.Next() || len(r.Stats().Paths) != 0 {
				t.Fatal(tc.sql, r.Err(), r.Stats())
			}
			for r.Next() {
			}
			st := r.Stats()
			if r.Err() != nil || !st.Complete || st.ActualCost != s.LifetimeCost()-before || (len(st.Plan) > 0) != plan || (len(st.Paths) > 0) != paths {
				t.Fatal(tc.sql, r.Err(), st)
			}
			if paths {
				want := slices.Clone(st.Paths)
				st.Paths[0].Path = "mutation"
				st = r.Stats()
				if !slices.Equal(st.Paths, want) {
					t.Fatal("paths aliased snapshot")
				}
			}
			return st
		}
		off := run(false, false)
		cache := stmt.sc.p.Load()
		logical := run(true, false)
		physical := run(false, true)
		both := run(true, true)
		if off.ActualCost != physical.ActualCost || off.ActualRows != physical.ActualRows ||
			!slices.Equal(physical.Paths, both.Paths) || !slices.Equal(logical.Plan, both.Plan) || stmt.sc.p.Load() != cache {
			t.Fatal(tc.sql, off, logical, physical, both)
		}
		if !slices.ContainsFunc(both.Paths, func(p ExecutionPath) bool { return p.Path == tc.path && p.Calls > 0 }) {
			t.Fatal(tc.sql, both.Paths)
		}
		if tc.path == "scan/stream" && !slices.ContainsFunc(both.Paths, func(p ExecutionPath) bool { return p.Path == "scan/stream" && p.Rows == 3 && p.MaterializedRows == 3 }) {
			t.Fatal("expected exactly three scratch rows", both.Paths)
		}
		// Both grouping expressions and SUM share one physical input.
		if tc.dense && !slices.ContainsFunc(both.Paths, func(p ExecutionPath) bool {
			return p.Path == "decode/integer" && p.Rows == 1024 && p.DecodedBytes > 0 && p.MaterializedRows == 0
		}) {
			t.Fatal("missing dense decode", both.Paths)
		}
	}
}

// An inline projection and a sealed CTE can feed the same ordered floating
// fold. Compare their native profiles with a forced spill of each query.
func TestLeafTypedFloatGroupPaths(t *testing.T) {
	s := laneSession(t, "float-readers.jed", []string{
		"CREATE TABLE r (id integer PRIMARY KEY,k integer,v integer,x real,y double precision)",
		// The inline fold can consume at least one batch before its
		// group map exceeds the small work_mem setting.
		"INSERT INTO r SELECT g,CASE WHEN g<=512 THEN 1 ELSE g%257 END,g%23,CASE WHEN g%17=0 THEN NULL ELSE (g%37-18)::real END,CASE WHEN g%13=0 THEN NULL ELSE (g%31-15)::double precision END FROM generate_series(1,1024) g",
		"UPDATE r SET x='NaN', y='Infinity' WHERE id=256",
		"UPDATE r SET x='-Infinity', y='-Infinity' WHERE id=513",
	})
	s.setMaxCostRaw(1_000_000)
	s.setLifetimeMaxCostRaw(10_000_000)
	s.setMaxQueryMemoryBytesRaw(1 << 24)
	s.engine.session.capturePlan = true
	s.engine.session.capturePaths = true
	run := func(sql string, work int) (string, ExecutionStats) {
		t.Helper()
		s.setWorkMemRaw(work)
		rows, err := s.Query(context.Background(), sql)
		if err != nil {
			t.Fatal(sql, err)
		}
		out, err := drainOutcome(rows)
		if err != nil {
			t.Fatal(sql, err)
		}
		return laneRows(out, sql), rows.Stats()
	}
	const inline = "SELECT k,count(z),sum(z),avg(z),min(z),max(z) FROM (SELECT k,y+y AS z FROM r) d GROUP BY k ORDER BY k"
	for _, sql := range []string{
		"WITH c AS MATERIALIZED (SELECT k,y FROM r) SELECT k,count(y),sum(y),avg(y),min(y),max(y) FROM c GROUP BY k ORDER BY k",
		"WITH c AS MATERIALIZED (SELECT k,v,x,y FROM r) SELECT k,count(*),sum(x),avg(y),min(x),max(y),sum(v) FROM c GROUP BY k ORDER BY k",
		inline,
		"WITH c AS MATERIALIZED (SELECT k,x,y FROM r) SELECT k,avg(x),sum(z) FROM (SELECT k,x,y+y AS z FROM c) d GROUP BY k ORDER BY k",
	} {
		got, resident := run(sql, defaultWorkMem)
		if !slices.ContainsFunc(resident.Paths, func(p ExecutionPath) bool {
			return p.Path == "group/typed" && p.Rows == 1024 && p.MaterializedRows == 0
		}) {
			t.Fatal(sql, resident.Paths)
		}
		want, spilled := run(sql, 4096)
		var typed, rows int64
		for _, path := range spilled.Paths {
			switch path.Path {
			case "group/row":
				rows = path.Rows
			case "group/typed":
				typed = path.Rows
			}
		}
		if rows == 0 || rows+typed != 1024 || sql == inline && typed == 0 ||
			got != want || !slices.Equal(resident.Plan, spilled.Plan) || resident.ActualCost != spilled.ActualCost {
			t.Fatal(sql, resident, spilled)
		}
	}

	// A scalar fold in row mode counts only inputs passing the consumer
	// predicate. There are 512 even ids and the producer skips the first.
	s.engine.session.lane.relationsOff = true
	_, stats := run("SELECT sum(z) FROM (SELECT id,y+y AS z FROM r ORDER BY id OFFSET 2) d WHERE id%2=0", defaultWorkMem)
	if !slices.ContainsFunc(stats.Paths, func(p ExecutionPath) bool { return p.Path == "aggregate/row" && p.Rows == 511 }) {
		t.Fatal(stats.Paths)
	}
}

func TestExecutionPathsIncomplete(t *testing.T) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{CapturePaths: true, MaxCost: 1000000, LifetimeMaxCost: 10000000})
	defer s.Close()
	seedOrders(t, s, 10)
	ctx := context.Background()
	r, err := s.Query(ctx, "SELECT sum(amount) FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Next() {
		t.Fatal(r.Err())
	}
	r.Close()
	if len(r.Stats().Paths) != 0 {
		t.Fatal("closed early", r.Stats())
	}
	r, err = s.Query(ctx, "SELECT sum(amount) FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
	}
	if r.Err() != nil || len(r.Stats().Paths) == 0 {
		t.Fatal(r.Stats(), r.Err())
	}
	if err := s.SetMaxCost(1); err != nil {
		t.Fatal(err)
	}
	r, err = s.Query(ctx, "SELECT sum(amount) FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	if r.Next() || r.Err() == nil || len(r.Stats().Paths) > 0 {
		t.Fatal("failed cursor", r.Stats(), r.Err())
	}
}

// A partial leaf must report just the prefix to the packed path. The
// remaining rows are counted once by the regular visitor.
func TestExecutionPathsPartialLeaf(t *testing.T) {
	paths := &pathCapture{}
	cover := paths.newLeafCoverage()
	f := cover.measure(func(_ *pnode, _, _ int) (int, error) { return 10, nil }, "scan/column")
	if used, err := f(nil, 0, 14); used != 10 || err != nil {
		t.Fatal(used, err)
	}
	cover.publish(paths)
	paths.remainder(cover, 14, "scan/row", "fallback/scan", true)
	want := []ExecutionPath{{"scan/column", 1, 10, 0, -1}, {"fallback/scan", 1, 4, 0, 0}, {"scan/row", 1, 4, 4, -1}}
	if !slices.Equal(paths.entries, want) {
		t.Fatal(paths.entries)
	}
	paths.add("scan/row", 1, -1, 0)
	if paths.entries[2] != (ExecutionPath{"scan/row", 2, 5, -1, -1}) {
		t.Fatal("partial coverage must remain unknown", paths.entries)
	}
}
