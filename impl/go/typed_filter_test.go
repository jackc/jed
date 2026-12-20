package jed

import (
	"reflect"
	"strings"
	"testing"
)

// The corpus cannot see which cells were converted or how many positions
// reached the evaluator. Compare both drives at the memory boundary too.
func TestLeafTypedResidual(t *testing.T) {
	for _, file := range []string{"residual.jed", ""} {
		s := distinctSession(t, file)
		tools := s.engine.session.lane
		const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag,flag,x FROM t) "
		const high = 1 << 28
		type result struct {
			out        string
			cost, peak int64
		}
		run := func(sql string, off bool, limit int64) result {
			tools.relationsOff = off
			tools.typed = executionPaths{}
			s.setMaxQueryMemoryBytesRaw(limit)
			resetQueryMemoryPeak()
			out, cost := laneMeteredOutcome(s, sql)
			return result{out, cost, queryMemoryPeakForTooling()}
		}
		for _, tc := range []struct {
			sql    string
			prefix string
			visits uint64
		}{
			{cte + "SELECT sum(k+1),min(tag),max(tag) FROM c WHERE abs(k-12)>5", "cost ", 1103},
			{cte + "SELECT k,count(*) FROM c WHERE abs(k-12)>5 GROUP BY k ORDER BY k", "cost ", 1103},
			{cte + "SELECT DISTINCT k FROM c WHERE abs(k-12)>5 ORDER BY k", "cost ", 1103},
			{cte + "SELECT count(DISTINCT k) FROM c WHERE abs(k-12)>5", "cost ", 1103},
			{cte + "SELECT id,abs(k),tag FROM c WHERE flag AND abs(k-12)>5 ORDER BY k,id LIMIT 41 OFFSET 67", "cost ", 1103},
			{cte + "SELECT (SELECT sum(k) FROM c WHERE abs(k-3)>1),(SELECT count(*) FROM c WHERE abs(k-3)<=1)", "cost ", 2206},
			{cte + "SELECT id FROM c WHERE flag AND abs(1/(id-13))>=0 ORDER BY id", "cost ", 1103},
			{cte + "SELECT id FROM c WHERE id=521 OR abs(1/(id-521))>=0 ORDER BY id", "cost ", 1103},
			{cte + "SELECT id FROM c WHERE abs(1/(id-521))>0 ORDER BY id LIMIT 1", "22012", 521},
			{cte + "SELECT sum(1/(id-1)) FROM c WHERE abs(1/(id-521))>=0", "22012", 521},
			{cte + "SELECT count(*) FROM c WHERE abs(CASE WHEN id=257 THEN -2147483647-1 ELSE k END)>0", "22003", 257},
			{cte + "SELECT id FROM c WHERE id>1050 AND (SELECT abs(c.k))>0 ORDER BY id", "cost ", 1103},
			{cte + "SELECT id,tag FROM c WHERE length(tag)>4 AND abs(k)>0 ORDER BY id DESC LIMIT 19", "cost ", 1103},
			{cte + "SELECT id,row_number() OVER (ORDER BY id) FROM c WHERE abs(k-9)>3 ORDER BY id LIMIT 65", "cost ", 1103},
			{cte + "SELECT id FROM c WHERE k>5 ORDER BY id", "cost ", 0},
			{"SELECT id FROM (SELECT id,k FROM t ORDER BY id DESC LIMIT 901 OFFSET 37) d WHERE abs(1/(id-510))>=0 ORDER BY id", "22012", 557},
			{"SELECT sum(2147483647+(id-1)) FROM (SELECT id FROM t ORDER BY id) d WHERE abs(1/(id-521))>=0", "22003", 0},
		} {
			base := run(tc.sql, true, high)
			if !strings.HasPrefix(base.out, tc.prefix) {
				t.Fatalf("%s: %.140s", tc.sql, base.out)
			}
			for _, limit := range []int64{0, high, base.peak, base.peak - 1} {
				want := run(tc.sql, true, limit)
				got := run(tc.sql, false, limit)
				if got != want {
					t.Fatalf("%s %s limit %d: %.120s (%d, peak %d), want %.120s (%d, peak %d)", file, tc.sql, limit, got.out, got.cost, got.peak, want.out, want.cost, want.peak)
				}
				if limit == 0 && tools.typed.residualRows != tc.visits {
					t.Errorf("%s %s: want %d visits, got %+v", file, tc.sql, tc.visits, tools.typed)
				}
			}
		}
	}
}

func TestLeafTypedResidualSelection(t *testing.T) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	src := &typedRelation{types: []colType{{Scalar: scalarText}, {Scalar: scalarBool}}}
	for i := range 513 {
		src.appendRow(storedRow{TextValue("unused"), BoolValue(i%2 == 0)})
	}
	f := &rExpr{kind: reColumn, index: 1}
	if got := filterScratch(f, 2).inputs; !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("unexpected inputs %v", got)
	}
	for _, cancel := range []bool{false, true} {
		done := make(chan struct{})
		if cancel {
			close(done)
		}
		m := &costMeter{cancel: done, cancelSteps: 254}
		r := &typedReader{env: &evalEnv{exec: s.engine}, source: src, plan: &selectPlan{filter: f}, count: 4, selected: make([][4]uint64, 3)}
		for _, i := range []int{1, 255, 256, 512} {
			r.selected[i/typedBatchRows][i%typedBatchRows/64] |= uint64(1) << (63 - i%64)
		}
		err := r.selectRows(m)
		if cancel {
			if cancelCode(t, err) != "57014" || m.cancelSteps != 1 {
				t.Fatal("missing poll at third selected position")
			}
		} else if err != nil || m.cancelSteps != 2 {
			t.Fatalf("err=%v, poll phase=%d", err, m.cancelSteps)
		}
		if r.count != 2 || r.selectedAt(1) || r.selectedAt(255) || !r.selectedAt(256) || !r.selectedAt(512) {
			t.Fatalf("count=%d selection=%x", r.count, r.selected)
		}
	}
}
