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
		"CREATE TABLE a(id i32 PRIMARY KEY,k i32,v i32,tag text)",
		"INSERT INTO a SELECT g,CASE WHEN g%13=0 THEN NULL ELSE g%183 END,g%23-11,CASE WHEN g%17=0 THEN NULL WHEN g%7=0 THEN '' ELSE '東京' END FROM generate_series(1,1103) g",
		"CREATE TABLE b(id i32 PRIMARY KEY,k i32,v i32,tag text)",
		"INSERT INTO b SELECT g,CASE WHEN g%11=0 THEN NULL ELSE g%177 END,g%29-14,CASE WHEN g%19=0 THEN NULL WHEN g%7=0 THEN '' ELSE '東京' END FROM generate_series(1,1025) g",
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
		out, cost := laneMeteredOutcome(s, sql)
		return out, cost, files
	}
	var inputSpill, hashSpill, outputSpill bool
	var baseInputSpill, baseHashSpill, baseOutputSpill bool
	for _, tc := range []struct {
		sql    string
		refs   uint64
		prefix string
	}{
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
			{high, 0, 0}, {230000, 0, 0}, {360000, 0, 0}, {4096, 0, 0}, {high, 1 << 26, 0}, {high, 80000, 0}, {high, 0, 12000},
		} {
			s.setWorkMemRaw(cfg.work)
			s.setMaxQueryMemoryBytesRaw(cfg.memory)
			s.setMaxCostRaw(cfg.ceiling)
			want, wcost, wfiles := run(tc.sql, true)
			got, cost, files := run(tc.sql, false)
			paths := tools.typed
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
			if cfg.work == high && cfg.memory == 0 && cfg.ceiling == 0 {
				if !strings.HasPrefix(got, tc.prefix) || paths.joinCTEInputs != tc.refs || tc.prefix == "cost " && paths.joined != 1 {
					t.Errorf("%s: %.90s paths %+v", tc.sql, got, paths)
				}
			} else if (cfg.memory != 0 || cfg.ceiling != 0) && (paths.joinCTEInputs != 0 || paths.joined != 0) {
				t.Fatalf("guarded join used resident input: %+v", paths)
			}
		}
	}
	s.setMaxCostRaw(0)
	const explain = "EXPLAIN ANALYZE SELECT count(*) FROM a JOIN b ON a.k=b.k WHERE a.v>0"
	want, wcost, _ := run(explain, true)
	got, cost, _ := run(explain, false)
	if !strings.HasPrefix(got, "cost ") || got != want || cost != wcost || tools.typed.joined != 0 {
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
