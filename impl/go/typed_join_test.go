package jed

import (
	"reflect"
	"strings"
	"testing"
)

// Hash partitions flush a map in unspecified physical order. Compare
// which files spilled, and compare ordered row streams byte for byte.
type joinTestSpill struct {
	kinds []string
	rows  []*memSpillFile
}

func (s *joinTestSpill) create(kind string) (spillFile, error) {
	s.kinds = append(s.kinds, kind)
	f := new(memSpillFile)
	if kind == "rows" {
		s.rows = append(s.rows, f)
	}
	return f, nil
}

// The corpus cannot observe whether a join kept typed inputs, or inspect
// the exact spill stream produced on either side of a residency boundary.
func TestLeafTypedResidentJoin(t *testing.T) {
	s := laneSession(t, "resident_join.jed", []string{
		"CREATE TABLE bin_a(id bigint PRIMARY KEY, b bytea, u uuid)",
		"CREATE TABLE bin_b(id bigint PRIMARY KEY, b bytea, u uuid)",
		"INSERT INTO bin_a SELECT g,CASE WHEN g%7=0 THEN NULL ELSE (g%97)::text::bytea END,md5((g%97)::text)::uuid FROM generate_series(1,503) g",
		"INSERT INTO bin_b SELECT g,(g%97)::text::bytea,md5((g%97)::text)::uuid FROM generate_series(1,151) g",
		"CREATE TABLE a(id i32 PRIMARY KEY,k i32,v i32,tag text)",
		"INSERT INTO a SELECT g,CASE WHEN g%13=0 THEN NULL ELSE g%183 END,g%23-11,CASE WHEN g%17=0 THEN NULL WHEN g%7=0 THEN '' ELSE '東京' END FROM generate_series(1,1103) g",
		"CREATE TABLE b(id i32 PRIMARY KEY,k i32,v i32,tag text)",
		"INSERT INTO b SELECT g,CASE WHEN g%11=0 THEN NULL ELSE g%177 END,g%29-14,CASE WHEN g%19=0 THEN NULL WHEN g%7=0 THEN '' ELSE '東京' END FROM generate_series(1,1025) g",
		"CREATE TABLE da(id i32 PRIMARY KEY,k numeric(12,2),w numeric(38,0),n numeric(8,-3))",
		"INSERT INTO da SELECT g,CASE WHEN g%13=0 THEN NULL ELSE (g%183-91)/100.0 END,(g%177-88)*18446744073709551616.0,(g%143-71)*1000 FROM generate_series(1,1103) g",
		"CREATE TABLE db(id i32 PRIMARY KEY,k numeric(27,5),w numeric(38,3),n numeric(12,1))",
		"INSERT INTO db SELECT g,CASE WHEN g%11=0 THEN NULL ELSE (g%177-88)/100.0 END,(g%177-88)*18446744073709551616.0,(g%143-71)*1000 FROM generate_series(1,1025) g",
	})
	tools := s.engine.session.lane
	const one = "WITH c AS MATERIALIZED (SELECT id,k,v,tag FROM a) "
	const pair = "WITH c AS MATERIALIZED (SELECT id,k,v,tag FROM a),d AS MATERIALIZED (SELECT id,k,v,tag FROM b) "
	const high = 1 << 24
	run := func(sql string, off bool) (string, int64, *joinTestSpill) {
		tools.relationsOff = off
		tools.typed = executionPaths{}
		files := &joinTestSpill{}
		s.engine.spill = files
		resetQueryMemoryPeak()
		before := queryMemoryUnderflowsForTooling()
		out, cost := laneMeteredOutcome(s, sql)
		if before != queryMemoryUnderflowsForTooling() {
			t.Fatalf("memory underflow for %s", sql)
		}
		return out, cost, files
	}
	var inputSpill, hashSpill, outputSpill bool
	var baseInputSpill, baseHashSpill, baseOutputSpill bool
	for _, tc := range []struct {
		sql    string
		refs   uint64
		prefix string
	}{
		{"SELECT count(*),max(b.id),sum(a.id) FROM bin_a a JOIN bin_b b ON a.b=b.b", 0, "cost "},
		{"SELECT count(*),min(b.id) FROM bin_a a JOIN bin_b b ON a.u=b.u", 0, "cost "},
		{"SELECT count(*),max(b.v),sum(a.v) FROM a JOIN b ON a.k=b.k", 0, "cost "},
		{"SELECT da.id,db.id,db.w FROM da LEFT JOIN db ON da.k=db.k AND da.id<>db.id ORDER BY db.w DESC NULLS FIRST,da.n,db.id LIMIT 53 OFFSET 11", 0, "cost "},
		{"SELECT a.id,b.id FROM a JOIN b ON a.k=b.k ORDER BY b.tag,a.v DESC LIMIT 0", 0, "cost "},
		{"SELECT a.id,b.id FROM a JOIN b ON a.k=b.k ORDER BY b.tag,a.v DESC OFFSET 6000", 0, "cost "},
		{"SELECT a.id,b.id FROM a JOIN b ON a.k=b.k ORDER BY b.tag,a.v DESC LIMIT 27 OFFSET 17", 0, "cost "},
		{"SELECT a.id,b.id FROM a JOIN b ON a.k=b.k WHERE 1/(a.id-b.id)>0 ORDER BY b.id,a.id LIMIT 0", 0, "22012"},
		{"SELECT a.id,1/(a.id-b.id) FROM a JOIN b ON a.k=b.k ORDER BY b.id,a.id LIMIT 1", 0, "22012"},
		{pair + "SELECT c.id,d.id,abs(c.v-d.v) FROM c LEFT JOIN d ON c.k=d.k AND c.id<>d.id WHERE d.v IS NULL OR d.v<c.v ORDER BY d.tag DESC NULLS LAST,c.id,d.id LIMIT 51 OFFSET 71", 2, "cost "},
		{pair + "SELECT c.k,count(*),min(d.tag),sum(c.v) FROM c JOIN d ON c.k=d.k WHERE c.v<d.v GROUP BY c.k ORDER BY sum(c.v),c.k LIMIT 10", 2, "cost "},
		{"SELECT count(*),sum(da.k),min(db.k),max(da.w) FROM da JOIN db ON da.k=db.k", 0, "cost "},
		{"SELECT count(*),sum(db.n) FROM da JOIN db ON da.w=db.w WHERE da.k<0 AND db.n>0", 0, "cost "},
		{"SELECT count(*),count(db.k),sum(db.w) FROM da LEFT JOIN db ON da.n=db.n AND da.k<>db.k", 0, "cost "},
		{"SELECT count(db.k),sum(da.k),max(da.w) FROM da LEFT JOIN db ON da.k=db.k AND db.n=100000", 0, "cost "},
		{"SELECT count(*),sum(da.k),max(db.k) FROM da JOIN db ON da.n=db.n WHERE 1/(da.id-db.id)>0", 0, "22012"},
		{"SELECT da.id,db.id,da.k,db.k FROM da JOIN db ON da.k=db.k AND da.w=db.w ORDER BY da.id,db.id LIMIT 21", 0, "cost "},
		{"SELECT count(*),sum(da.k*db.k) FROM da JOIN db ON da.id=db.id AND da.k=db.k", 0, "cost "},
		{"WITH c AS MATERIALIZED (SELECT id,k*1.00 AS k,w FROM da),d AS MATERIALIZED (SELECT id,k,w,n FROM db) SELECT count(*),sum(c.k),sum(d.k) FROM c JOIN d ON c.k=d.k WHERE c.id>5", 2, "cost "},
		{"WITH c AS MATERIALIZED (SELECT id,k,n,w FROM da) SELECT count(*),sum(l.w) FROM c l JOIN c r ON l.k=r.k WHERE l.id<800 AND r.id>200", 2, "cost "},
		{"SELECT count(*),sum(b.v) FROM a JOIN b ON a.k=b.k WHERE a.v>0 AND abs(a.v-b.v)>3", 0, "cost "},
		{"SELECT count(*) FROM a JOIN b ON a.k=b.k WHERE a.v>=-11", 0, "cost "},
		{"SELECT count(*),sum(a.v+b.v) FROM a JOIN b ON a.k=b.k WHERE a.v>0 AND b.v<3", 0, "cost "},
		{"SELECT count(*),min(b.tag) FROM a JOIN b ON a.k=b.k AND a.tag=b.tag WHERE b.v<3", 0, "cost "},
		{"SELECT b.id,a.id,a.tag FROM b JOIN a ON b.k=a.k WHERE a.v>0 ORDER BY b.id,a.id LIMIT 31", 0, "cost "},
		{"SELECT count(*),count(b.id),max(b.tag) FROM a LEFT JOIN b ON a.k=b.k AND a.v<>b.v AND b.v<>0 WHERE a.v>=0", 0, "cost "},
		{"SELECT count(*) FROM a JOIN b ON a.k=b.k WHERE a.v>0 AND b.v=999", 0, "cost "},
		{"SELECT count(*) FROM a LEFT JOIN b ON a.k=b.k WHERE a.id>2000 AND a.v>0", 0, "cost "},
		{"SELECT count(*) FROM a JOIN b ON a.k=b.k WHERE a.v>=-11 AND 1/(a.id-b.id)>0", 0, "22012"},
		{"WITH c AS MATERIALIZED (SELECT id,k+0 AS k FROM a) SELECT count(*) FROM c JOIN b ON c.k=b.k", 1, "cost "},
		{one + "SELECT count(*),sum(c.v+b.v) FROM c JOIN b ON c.k=b.k WHERE c.v>0 AND b.v<3", 1, "cost "},
		{one + "SELECT b.id,c.id FROM b JOIN c ON b.k=c.k AND b.id<>c.id ORDER BY b.id,c.id LIMIT 31", 1, "cost "},
		{pair + "SELECT count(*),max(c.tag),sum(d.v) FROM c LEFT JOIN d ON c.k=d.k AND c.v<>d.v AND d.v<>0 WHERE c.v>=0", 2, "cost "},
		{"WITH c AS MATERIALIZED (SELECT id,k,k>90 AS flag FROM a) SELECT count(*) FROM c l JOIN c r ON l.k=r.k AND l.flag=r.flag", 2, "cost "},
		{pair + "SELECT count(*),min(d.tag) FROM c JOIN d ON c.k=d.k AND c.tag=d.tag", 2, "cost "},
		{one + "SELECT count(*),min(l.tag),sum(r.id) FROM c l JOIN c r ON l.k=r.k WHERE l.v<0 AND r.v>0", 2, "cost "},
		{one + "SELECT count(*),count(d.id) FROM c LEFT JOIN c d ON c.k=d.k AND d.v=999", 2, "cost "},
		{"WITH c AS NOT MATERIALIZED (SELECT id,k+0 AS k FROM a) SELECT count(*) FROM b JOIN c ON b.k=c.k", 1, "cost "},
		{pair + "SELECT count(*) FROM c JOIN d ON c.k=d.k WHERE 1/(c.id-d.id)>0", 2, "22012"},
	} {
		for _, cfg := range []struct {
			work            int
			memory, ceiling int64
		}{
			{high, 0, 0},
			{230000, 0, 0},
			{360000, 0, 0},
			{4096, 0, 0},
			{high, 1 << 26, 0},
			{high, 80000, 0},
			{high, 0, 12000},
			{high, 1 << 26, 12000},
			{high, 1 << 26, 1 << 30},
			{230000, 1 << 26, 1 << 30},
			{high, 80000, 1 << 30},
		} {
			s.setWorkMemRaw(cfg.work)
			s.setMaxQueryMemoryBytesRaw(cfg.memory)
			s.setMaxCostRaw(cfg.ceiling)
			want, wcost, wfiles := run(tc.sql, true)
			peak := queryMemoryPeakForTooling()
			got, cost, files := run(tc.sql, false)
			paths := tools.typed
			if gotPeak := queryMemoryPeakForTooling(); gotPeak != peak {
				t.Fatalf("%s %+v: peak %d, want %d, paths %+v", tc.sql, cfg, gotPeak, peak, paths)
			}
			if cfg.memory == 0 && cfg.ceiling == 0 && len(files.kinds) > 0 {
				if tc.refs == 0 {
					baseInputSpill = baseInputSpill || cfg.work == 4096 && paths.joined == 0 && len(files.rows) > 0
					baseHashSpill = baseHashSpill || paths.declinedBudget > 0
					baseOutputSpill = baseOutputSpill || paths.joined > 0 && len(files.rows) > 0
				}
				inputSpill = inputSpill || paths.joinCTEInputs < tc.refs && paths.declinedBudget > 0
				hashSpill = hashSpill || paths.joinCTEInputs == 2 && paths.declinedBudget > 0
				outputSpill = outputSpill || paths.joined > 0 && paths.joinCTEInputs == 2
			}
			if got != want || cost != wcost || !reflect.DeepEqual(files, wfiles) {
				t.Fatalf("%s %+v: %.100s cost %d files %d, want %.100s cost %d files %d, paths %+v", tc.sql, cfg, got, cost, len(files.kinds), want, wcost, len(wfiles.kinds), paths)
			}
			if cfg.work == high && (cfg.memory == 0 || cfg.memory == 1<<26) && (cfg.ceiling == 0 || cfg.ceiling == 1<<30) {
				if strings.Contains(tc.sql, "FROM bin_a") && paths.joinAggregate != 1 {
					t.Errorf("%s: no positional reduction, paths %+v", tc.sql, paths)
				}
				if !strings.HasPrefix(got, tc.prefix) || paths.joinCTEInputs != tc.refs || tc.prefix == "cost " && paths.joined != 1 {
					t.Errorf("%s: %.90s paths %+v", tc.sql, got, paths)
				}
			}
		}
	}
	s.setMaxCostRaw(1 << 30)
	s.setMaxQueryMemoryBytesRaw(1 << 26)
	s.setWorkMemRaw(high)
	const explain = "EXPLAIN ANALYZE SELECT count(*) FROM a JOIN b ON a.k=b.k WHERE a.v>0"
	want, wcost, _ := run(explain, true)
	got, cost, _ := run(explain, false)
	if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || tools.typed.joined != 1 {
		t.Errorf("EXPLAIN ANALYZE: %.150s cost %d, want %.150s cost %d, paths %+v", got, cost, want, wcost, tools.typed)
	}
	if !baseInputSpill || !baseHashSpill || !baseOutputSpill {
		t.Errorf("missing base join handoff: input=%t hash=%t output=%t", baseInputSpill, baseHashSpill, baseOutputSpill)
	}
	if !inputSpill || !hashSpill || !outputSpill {
		t.Fatalf("missing budget handoff: input=%t hash=%t output=%t", inputSpill, hashSpill, outputSpill)
	}
}

// Cancel synchronously during the filtered input scan. A blocking join
// may read its inputs before the first cursor pull.
func TestLeafTypedJoinCancel(t *testing.T) {
	s := laneSession(t, "cancel_join.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY,k i32,v i32)",
		"INSERT INTO t SELECT g,g%1000,g%7 FROM generate_series(1,20000) g",
	})
	paging := s.core.storage.paging
	oldPool, oldStore := paging.pool, paging.pgr.store
	defer func() { paging.pool, paging.pgr.store = oldPool, oldStore }()
	var want int64
	for _, off := range []bool{true, false} {
		s.engine.session.lane.relationsOff = off
		done := make(chan struct{})
		s.engine.session.cancel = done
		paging.pool = newBufferPool(oldPool.capacity())
		store := &cancelOnReadStore{blockStore: oldStore, done: done}
		paging.pgr.store = store
		out, cost := laneMeteredOutcome(s, "SELECT count(*) FROM t a JOIN t b ON a.k=b.k WHERE a.v>=3 AND b.v<=5")
		s.engine.session.cancel = nil
		if !strings.HasPrefix(out, "57014") || store.reads < 2 || cost <= 0 || cost >= 20000 || !off && cost != want {
			t.Fatalf("relationsOff=%v: %.100s reads=%d cost=%d row cost=%d", off, out, store.reads, cost, want)
		}
		want = cost
	}
}

// The two inputs and the build table fit at every budget here. The
// joined row is four slots and the sort decorates it with two more.
func TestLeafTypedOrderedJoin(t *testing.T) {
	s := laneSession(t, "ordered_join.jed", []string{
		"CREATE TABLE a(id i32 PRIMARY KEY, k i32)",
		"CREATE TABLE b(id i32 PRIMARY KEY, k i32)",
		"INSERT INTO a SELECT g,g%100 FROM generate_series(1,1200) g",
		"INSERT INTO b SELECT g,g%100 FROM generate_series(1,1100) g",
	})
	const matches = 1200 * 11
	const rows = int(memoryRow+4*memoryValue) * matches
	const sorted = int(memoryRow+6*memoryValue) * matches
	const sql = "SELECT a.id,b.id FROM a JOIN b ON a.k=b.k ORDER BY b.k DESC,a.k LIMIT 7 OFFSET 19"
	tools := s.engine.session.lane
	// Pull only one row. The heap has kept OFFSET + LIMIT ordinals,
	// and no unrequested projection has been consumed.
	s.setWorkMemRaw(sorted)
	s.setMaxCostRaw(1 << 30)
	s.setMaxQueryMemoryBytesRaw(int64(2 * sorted))
	cursor, err := s.queryValues(sql, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cursor.Next() {
		t.Fatalf("first ordered pair: %v", cursor.Err())
	}
	c := cursor.cursor.(*bufferedScanCursor)
	if c.em.sorted == nil || !c.em.identity {
		t.Fatal("expected direct projection of the ordered matches")
	}
	stream, ok := c.em.sorted.stream.(*joinPositions)
	if !ok || len(stream.pairs) != matches || len(stream.order) != 6 || cap(stream.order) != 6 {
		t.Fatal("expected only the remaining top-k ordinals")
	}
	if *c.meter.query.used != int64(sorted) {
		t.Fatalf("expected %d bytes for all sorted matches, got %d", sorted, *c.meter.query.used)
	}
	if err := cursor.Close(); err != nil || *c.meter.query.used != 0 || stream.inputs[0] != nil || stream.inputs[1] != nil || stream.pairs != nil {
		t.Fatalf("early close retained the join: %v", err)
	}

	runMemory := blockingMemoryRun(t, s, true)
	for _, limit := range []int{2 * sorted, 2*sorted - 1, 2*rows - 1, rows - 1} {
		want := runMemory(sql, true, int64(limit), 0)
		got := runMemory(sql, false, int64(limit), 0)
		if !reflect.DeepEqual(got, want) || (tools.typed.ordered == 1) != (limit == 2*sorted) {
			t.Fatalf("limit %d peak %d files %v, want peak %d files %v, paths %+v", limit, got.peak, got.files.kinds, want.peak, want.files.kinds, tools.typed)
		}
	}
	s.setMaxQueryMemoryBytesRaw(0)
	for _, budget := range []int{sorted, sorted - 1, sorted - 5*(sorted/matches), rows - 1} {
		s.setWorkMemRaw(budget)
		run := func(off bool) (string, int64, *joinTestSpill) {
			files := &joinTestSpill{}
			s.engine.spill = files
			tools.relationsOff = off
			tools.typed = executionPaths{}
			result, cost := laneMeteredOutcome(s, sql)
			return result, cost, files
		}
		want, wcost, wfiles := run(true)
		got, cost, files := run(false)
		if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || !reflect.DeepEqual(files, wfiles) {
			t.Fatalf("budget %d: %.120s cost %d spills %v, want %.120s cost %d spills %v", budget, got, cost, files.kinds, want, wcost, wfiles.kinds)
		}
		if tools.typed.joined != 1 || (tools.typed.ordered == 1) != (budget == sorted) || (len(files.kinds) == 0) != (budget == sorted) {
			t.Fatalf("budget %d: paths %+v spills %v", budget, tools.typed, files.kinds)
		}
	}
}

// The last probe sees 300 candidates after 599 single-row outputs.
// One byte below its admission boundary the candidates spill first,
// independently of the output. Compare both ordered scratch streams.
func TestLeafTypedJoinMemory(t *testing.T) {
	s := laneSession(t, "join-memory.jed", []string{
		"CREATE TABLE a(id i32 PRIMARY KEY,k i32)",
		"CREATE TABLE b(id i32 PRIMARY KEY,k i32)",
		"INSERT INTO a SELECT g,g FROM generate_series(1,600) g",
		"INSERT INTO b SELECT g,CASE WHEN g<=300 THEN g ELSE 600 END FROM generate_series(1,600) g",
	})
	const input = memoryRow + 2*memoryValue
	const joined = memoryRow + 4*memoryValue
	const hash = memoryEntry + 2*memoryValue + 8 + input // framed i32
	const resident = 600 * (joined + hash)
	const bucket = resident + 599*joined + 300*input
	const high = 1 << 26
	s.setWorkMemRaw(high)
	run := blockingMemoryRun(t, s, true)
	const sql = "SELECT count(*),count(b.id),sum(a.id) FROM a LEFT JOIN b ON a.k=b.k AND a.id<>b.id"
	for _, limit := range []int64{high, 600*input - 1, 1200*input - 1, 1200*input + 600*joined - 1, resident + 600*input - 1, bucket - 1, bucket, bucket + 300*joined - 1, bucket + 300*joined} {
		want := run(sql, true, limit, 0)
		got := run(sql, false, limit, 0)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("limit %d: %.80s peak %d files %v, want %.80s peak %d files %v", limit, got.out, got.peak, got.files.kinds, want.out, want.peak, want.files.kinds)
		}
		if limit == bucket-1 || limit == bucket {
			if s.engine.session.lane.typed.joined != 1 || len(got.files.rows) != 1+int(bucket-limit) {
				t.Fatalf("limit %d: expected resident table, got %+v, files %v", limit, s.engine.session.lane.typed, got.files.kinds)
			}
		}
	}
	// Stop while the last probe is collecting candidates, including
	// after the candidate spool has spilled but before ON starts.
	base := run(sql, true, high, 0)
	sawSpill := false
	for _, limit := range laneCeilings(base.cost, 189) {
		const memory = bucket - 150*input
		want := run(sql, true, memory, limit)
		got := run(sql, false, memory, limit)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("candidate prefix at %d: got %+v want %+v", limit, got, want)
		}
		sawSpill = sawSpill || strings.HasPrefix(got.out, "54P01") && len(got.files.rows) > 0
	}
	if !sawSpill {
		t.Fatal("expected cost error after scratch admission")
	}
}

// Compare the entire admission and charge prefix, including cost errors
// inside a bucket, an ON recheck, a repeated sort key and a cursor pull.
func TestLeafTypedJoinCeiling(t *testing.T) {
	s := laneSession(t, "join-prefix.jed", []string{
		"CREATE TABLE t(id i32 PRIMARY KEY,k i32,tag text,body bytea)",
		"INSERT INTO t SELECT g, nullif(g%4,0),CASE WHEN g%5=0 THEN NULL WHEN g%2=0 THEN '東京' ELSE 'a' END," +
			"CASE WHEN g%7=0 THEN NULL WHEN g%2=0 THEN '\\x'::bytea ELSE '\\xff000080ff'::bytea END FROM generate_series(1,11) g",
	})
	const high = 1 << 22
	const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag FROM t) "
	const direct = "SELECT a.id,b.id FROM t a LEFT JOIN t b ON a.k=b.k AND a.id<>b.id ORDER BY b.tag,b.tag,a.id LIMIT 4 OFFSET 2"
	run := blockingMemoryRun(t, s, true)
	for _, sql := range []string{
		direct,
		"SELECT count(*),sum(a.id+b.id) FROM t a JOIN t b ON a.k=b.k AND a.tag=b.tag",
		"SELECT count(*),sum(a.id+b.id) FROM t a JOIN t b ON a.body=b.body AND a.k=b.k AND a.tag=b.tag",
		cte + "SELECT a.id,b.id FROM c a JOIN c b ON a.k=b.k AND a.id<>b.id WHERE a.id>3 AND a.id<b.id ORDER BY a.tag,b.tag LIMIT 4",
		cte + "SELECT count(*),count(b.id) FROM c a LEFT JOIN t b ON a.k=b.k AND a.id<>b.id WHERE a.id>2",
		"SELECT a.k,count(*),sum(b.id) FROM t a JOIN t b ON a.k=b.k GROUP BY a.k ORDER BY sum(b.id),a.k",
		"SELECT count(*) FROM t a JOIN t b ON a.k=b.k WHERE 1/(a.id-b.id)>0",
	} {
		base := run(sql, true, high, 0)
		for limit := int64(1); limit <= base.cost+1; limit++ {
			want := run(sql, true, high, limit)
			got := run(sql, false, high, limit)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s limit %d: got %+v want %+v", sql, limit, got, want)
			}
		}
		if strings.HasPrefix(base.out, "cost ") && s.engine.session.lane.typed.joined != 1 {
			t.Fatalf("missed typed join for %s: %+v", sql, s.engine.session.lane.typed)
		}
		laneSweepLifetime(t, s, sql, 47)
	}
	checkTypedCeilingPull(t, s, direct)
	// Some ceilings are reached after the ordered join has handed
	// its prefix to scratch. Compare the files as well as the error.
	s.setWorkMemRaw(4096)
	for _, limit := range laneCeilings(laneRowPathSpend(s, direct), 17) {
		want := run(direct, true, high, limit)
		got := run(direct, false, high, limit)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("work_mem crossing at %d: got %+v want %+v", limit, got, want)
		}
	}
}

// Simulate hash collisions with both shorter and longer encodings.
// The charged prefix and cancellation phase must match individual probes.
func TestLeafTypedJoinBucket(t *testing.T) {
	key := []byte("abcdef")
	entries := make([]hashJoinEntry, 524)
	for i := range entries {
		entries[i] = hashJoinEntry{key: [][]byte{key, []byte("a"), []byte("abcdeff"), nil}[i%4], pos: i}
	}
	for _, limit := range []int64{1, 2, 3, 6, 7, 8, 14, 200, 383, 384, 385, 10000} {
		m := costMeter{Limit: limit, cancel: make(chan struct{}), cancelSteps: 251}
		ref := m
		var want []int
		var expected error
		for i := range entries {
			var matched bool
			matched, expected = probeEntry(&entries[i], key, &ref)
			if expected != nil {
				break
			}
			if matched {
				want = append(want, i)
			}
		}
		got, err := probeTypedBucket(entries, key, nil, &m)
		if !reflect.DeepEqual(err, expected) || !reflect.DeepEqual(got, want) || m.Accrued != ref.Accrued || m.cancelSteps != ref.cancelSteps {
			t.Fatalf("limit %d: got %d/%d %v, want %d/%d %v", limit, len(got), m.Accrued, err, len(want), ref.Accrued, expected)
		}
	}
}

// Exercise the actual ownership boundary without relying on the global
// idle cache returning a particular set or on when the GC runs.
func TestJoinBuffers(t *testing.T) {
	var storage columnBuffers
	var matches typedMatches
	matches.touched[0], matches.touched[1] = true, true
	schema := []colType{{Scalar: scalarInt64}, {Scalar: scalarText}}
	if !matches.initMatchBlock(schema, &storage) {
		t.Fatal("failed to bind match window")
	}
	matches.input.columns[0].i64[0] = 42
	headers := matches.input.columns[1].text
	headers[0], headers[typedBatchRows-1] = []byte("kept"), []byte("tail")
	var out rowSpool
	out.startTyped(&typedReader{}, schema)
	if err := matches.retain(&out, 0, nil, false); err != nil {
		t.Fatal(err)
	}
	storage.reset()
	if reused := storage.textHeaders(); reused != headers || reused[0] != nil || reused[typedBatchRows-1] != nil {
		t.Fatal("recycled headers still hold byte bodies")
	}
	headers[0] = []byte("next")
	numericColumn[int64](&storage)[0] = 99
	kept := out.native.source.blocks[0].columns
	if kept[0].i64[0] != 42 || string(kept[1].textAt(0)) != "kept" {
		t.Fatal("retained result shares mutable join scratch")
	}
}

func TestJoinBuffersSeek(t *testing.T) {
	var db engine
	var scratch seekBuffers
	sources := []*rExpr{{kind: reColumn, index: 0}, {kind: reColumn, index: 1}}
	bound := &indexBoundPlan{eqCols: []indexEqCol{
		{colType: scalarInt32, srcs: sources},
		{colType: scalarInt64, srcs: []*rExpr{{kind: reColumn, index: 2}}, order: keyOrder{Desc: true}},
	}}
	for _, row := range []storedRow{
		{IntValue(1), IntValue(1), IntValue(-1)},
		{IntValue(1), IntValue(2), IntValue(2)},
		{NullValue(), IntValue(2), IntValue(2)},
		{IntValue(-1), IntValue(-1), IntValue(0)},
	} {
		want, size, empty := db.buildIndexBound(bound, nil, nil, row)
		got, width, miss := db.buildIndexBoundInto(bound, nil, nil, row, &scratch)
		if miss != empty || size != width || !reflect.DeepEqual(want, got) {
			t.Fatalf("reused seek changed bound for %v", row)
		}
	}
}

// Placement, dynamic probes and intermediate prefixes have distinct
// lifetimes. Compare the resident peak and every serialized spill row
// against the row drive on both sides of those handovers.
func TestLeafTypedJoinChain(t *testing.T) {
	s := laneSession(t, "chain.jed", []string{
		"CREATE TABLE a(id i32 PRIMARY KEY,k i32,v i64,note text)",
		"INSERT INTO a SELECT g,nullif(g%17,0),g::i64,CASE WHEN g%3<>0 THEN 'λ'||g::text END FROM generate_series(1,97) g",
		"CREATE TABLE b(id i32 PRIMARY KEY,k i32,v i64,note text)",
		"INSERT INTO b SELECT g,g%13,CASE WHEN g%7<>0 THEN g::i64 END,CASE WHEN g%4=0 THEN '' ELSE g::text END FROM generate_series(1,26) g",
		"CREATE TABLE d(id i32 PRIMARY KEY,k i32,v i64,body bytea)",
		"INSERT INTO d SELECT g,CASE WHEN g<=26 THEN g%13 ELSE g END,g::i64,CASE WHEN g=3 THEN repeat('a',9000)::bytea WHEN g%4<>0 THEN '\\x00ff'::bytea END FROM generate_series(1,2048) g",
		"CREATE INDEX dim ON d(k,v)",
		"CREATE TABLE f(id i32 PRIMARY KEY,k i32,x f64,flag boolean,amount numeric(12,2),body text)",
		"INSERT INTO f SELECT g,CASE WHEN g<=32 THEN g%13 ELSE g END,nullif(g%5,2)::f64,CASE WHEN g%7<>0 THEN g%3=0 END,nullif(g%5,3)::numeric(12,2),CASE WHEN g%4<>0 THEN 'ξ'||g::text END FROM generate_series(1,2048) g",
		"CREATE INDEX f_key ON f(k)", "ANALYZE f",
		// A long first probe followed by singletons. Child keys mix
		// misses, NULLs and hits while the parent still has unread rows.
		"CREATE TABLE fan(id i32 PRIMARY KEY,k i32,child i32,note text)",
		"INSERT INTO fan SELECT g,CASE WHEN g<=301 THEN 1 ELSE g-300 END,CASE WHEN g%11=0 THEN 9000 WHEN g%13<>0 THEN 1+g%31 END,CASE WHEN g%5=0 THEN '' WHEN g%7<>0 THEN 'λ'||g::text END FROM generate_series(1,4096) g",
		"CREATE INDEX fan_key ON fan(k)", "ANALYZE fan",
		"ANALYZE a", "ANALYZE b", "ANALYZE d",
	})
	tools := s.engine.session.lane
	run := func(sql string, off bool) (string, int64, *joinTestSpill) {
		tools.relationsOff = off
		files := &joinTestSpill{}
		s.engine.spill = files
		resetQueryMemoryPeak()
		before := queryMemoryUnderflowsForTooling()
		out, _ := laneMeteredOutcome(s, sql)
		if before != queryMemoryUnderflowsForTooling() {
			t.Fatalf("memory underflow for %s", sql)
		}
		return out, queryMemoryPeakForTooling(), files
	}
	s.setMaxCostRaw(1 << 27)
	const nested = "SELECT count(a.note),count(b.note),min(b.note),max(b.note),count(c.body),min(c.body),max(t.body),sum(b.id) FROM a JOIN fan b ON b.k=a.id JOIN f c ON c.id=b.child JOIN f t ON t.k=c.k WHERE a.id<=3"
	// Ensure the resident run exercises three simultaneously live
	// probes. A hash or row plan could otherwise hide a lifetime bug.
	s.engine.session.capturePaths = true
	s.setWorkMemRaw(1 << 20)
	s.setMaxQueryMemoryBytesRaw(1 << 24)
	rows, err := s.queryValues(nested, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = drainOutcome(rows); err != nil {
		t.Fatal(err)
	}
	var indexed, typed int64
	for _, path := range rows.Stats().Paths {
		switch path.Path {
		case "join/index":
			indexed = path.Calls
		case "join/typed":
			typed = path.Calls
		}
	}
	if indexed != 3 || typed != 3 {
		t.Fatalf("expected three typed index probes: %+v", rows.Stats().Paths)
	}
	s.engine.session.capturePaths = false
	for _, sql := range []string{
		nested,
		// Retire k and note before the last aggregate. A spill must
		// still see the original text bytes and NULL extensions.
		"SELECT count(*),sum(d.v) FROM a LEFT JOIN b ON a.k=b.k LEFT JOIN b c ON b.note=c.note LEFT JOIN b d ON d.k=c.k AND d.id<>a.id",
		"SELECT count(*) FROM a LEFT JOIN b ON a.note=b.note LEFT JOIN b c ON c.note=b.note",
		// Widen a primary-key match over a terminal secondary run.
		"SELECT count(a.note),count(b.note),min(b.note),max(b.note),count(c.note),min(c.note),max(c.note),sum(c.id) FROM a JOIN fan b ON b.id=a.k JOIN fan c ON c.k=b.id WHERE a.id<=8",
		"SELECT sum(a.v+b.v+c.v),count(c.v) FROM a JOIN b ON a.k=b.k JOIN b c ON c.k=b.k",
		"SELECT sum(a.v+b.v+c.v),count(c.v) FROM a LEFT JOIN b ON a.k=b.k LEFT JOIN b c ON c.k=b.k AND a.id<>c.id",
		"SELECT count(*),sum(a.v+b.v+c.v+d.v) FROM a JOIN b ON a.k=b.k LEFT JOIN b c ON c.k=b.k AND c.id<>a.id LEFT JOIN d ON d.id=c.id",
		"SELECT sum(a.v+b.v+c.v),count(c.v) FROM a JOIN d b ON a.k=b.k JOIN d c ON c.k=b.k",
		"WITH p AS MATERIALIZED (SELECT c.v AS z,a.v AS x,b.v AS y FROM a LEFT JOIN b ON a.k=b.k LEFT JOIN b c ON c.k=b.k) SELECT count(z),sum(x+y+z) FROM p",
		"SELECT count(a.note),count(b.note),count(c.note) FROM a LEFT JOIN b ON a.k=b.k LEFT JOIN b c ON c.k=b.k AND a.id<>c.id",
		"SELECT count(a.note),count(d.body) FROM a LEFT JOIN d ON d.id=a.k",
		"SELECT count(a.note),count(b.body),count(c.body) FROM a JOIN d b ON a.k=b.k JOIN d c ON c.k=b.k",
		"WITH p AS MATERIALIZED (SELECT a.note,b.note AS x,c.body FROM a LEFT JOIN b ON a.k=b.k LEFT JOIN d c ON c.id=b.id) SELECT count(note),count(x),count(body) FROM p",
		// A filtered probe admits only survivors. Compare both the
		// spill stream and the account peak when the first hits fail.
		"SELECT count(a.note),count(d.body) FROM a LEFT JOIN d ON d.id=a.k AND d.id>2 WHERE a.id<=72",
		"SELECT count(f.x),count(f.flag),count(f.amount),count(*) FROM a LEFT JOIN f ON f.k=a.k AND f.body LIKE '%ξ1%'",
		"SELECT count(f.x),count(f.flag),count(f.amount) FROM f JOIN a ON f.k=a.k WHERE f.k=1",
		"SELECT count(x),sum(x) FROM (SELECT a.v+b.v AS x FROM (SELECT v,k FROM a WHERE id<87) a JOIN b ON a.k=b.k) z",
		"WITH src AS MATERIALIZED (SELECT a.id,a.k,a.v FROM a) SELECT count(b.body) FROM src a LEFT JOIN d b ON a.k=b.k WHERE a.v>3",
		// Keep membership entries beside live groups, even when a
		// sibling reads the unmasked slot. Cross a window with multiple
		// distinct operands and compare the serialized spill records.
		"SELECT a.k,count(DISTINCT b.v),count(b.v),count(DISTINCT a.id) FROM a LEFT JOIN b ON a.k=b.k LEFT JOIN b c ON a.k=c.k GROUP BY a.k",
		"SELECT a.k,count(DISTINCT b.v) FILTER (WHERE a.id>5),count(DISTINCT b.v),count(b.v) FROM a LEFT JOIN b ON a.k=b.k GROUP BY a.k",
		"SELECT a.k,count(DISTINCT f.k),min(f.body) FROM a LEFT JOIN f ON f.k=a.k AND f.body IN ('ξ1','ξ2','ξ3') GROUP BY a.k",
	} {
		for _, cfg := range []struct {
			work  int
			bytes int64
		}{
			{1 << 20, 1 << 24}, {1 << 20, 16000}, {1 << 20, 54000}, {6400, 1 << 24}, {41000, 1 << 24}, {320, 1 << 24},
		} {
			s.setWorkMemRaw(cfg.work)
			s.setMaxQueryMemoryBytesRaw(cfg.bytes)
			want, peak, files := run(sql, true)
			tools.typed = executionPaths{}
			got, actual, observed := run(sql, false)
			if want != got || actual != peak || !reflect.DeepEqual(files, observed) {
				t.Fatalf("%s %+v: got %s peak %d spills %v, want %s peak %d spills %v", sql, cfg, got, actual, observed.kinds, want, peak, files.kinds)
			}
			if cfg.work == 1<<20 && cfg.bytes == 1<<24 && strings.Contains(sql, "GROUP BY") &&
				(!strings.HasPrefix(got, "cost ") || tools.typed.grouped != 1) {
				t.Fatalf("expected resident grouped reduction for %s: %s, paths %+v", sql, got, tools.typed)
			}
		}
	}
}
