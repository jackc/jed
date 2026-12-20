package jed

import (
	"strings"
	"testing"
)

// Compare representation, exact costs, error prefixes and the admission
// boundary with the ordinary set-operation executor.
func TestLeafTypedUnion(t *testing.T) {
	for _, file := range []string{"union.jed", ""} {
		s := distinctSession(t, file)
		tools := s.engine.session.lane
		const cte = "WITH c AS MATERIALIZED (SELECT id,k,tag,flag,x FROM t) "
		const body = "SELECT id,k,tag,flag,x FROM t UNION ALL SELECT id,k,tag,flag,x FROM t"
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
			unions uint64
			prefix string
		}{
			{cte + "SELECT sum(k) FROM (SELECT k FROM c UNION ALL SELECT k FROM c) u", 1, "cost "},
			{cte + "SELECT sum(k) FROM (SELECT k FROM c UNION ALL SELECT k::bigint FROM c) u", 1, "cost "},
			{cte + "SELECT sum(k) FROM (SELECT k::bigint AS k FROM c UNION ALL SELECT k FROM c) u", 1, "cost "},
			{cte + "SELECT sum(k) FROM (SELECT k FROM c UNION ALL SELECT k FROM c WHERE id<300 UNION ALL SELECT k FROM c WHERE id>700) u", 2, "cost "},
			{cte + "SELECT count(*) FROM c WHERE k IN (SELECT k FROM c UNION ALL SELECT k FROM c WHERE flag)", 1, "cost "},
			{"SELECT sum(k) FROM (SELECT k FROM t UNION ALL SELECT k FROM t OFFSET 9) d", 1, "cost "},
			{"SELECT sum(k) FROM (SELECT k FROM t UNION ALL SELECT k FROM t UNION ALL SELECT 0) d", 0, "cost "},
			{"SELECT id,k,tag,flag,x FROM (" + body + ") u ORDER BY id", 1, "cost "},
			{"SELECT count(*),sum(k),min(tag),max(x) FROM (" + body + ") u WHERE flag", 1, "cost "},
			{"WITH u AS MATERIALIZED (" + body + ") SELECT (SELECT count(*) FROM u WHERE flag),(SELECT sum(k) FROM u WHERE length(tag)>0)", 1, "cost "},
			{"SELECT sum(k) FROM (SELECT k FROM t WHERE id<257 UNION ALL SELECT k FROM t UNION ALL SELECT k+1 FROM t) d", 2, "cost "},
			{"SELECT sum(k) FROM (SELECT k FROM t WHERE id<0 UNION ALL SELECT k FROM t WHERE id>5000) d", 1, "cost "},
			{"SELECT sum(k) FROM (SELECT k FROM t UNION ALL SELECT k::bigint FROM t) d", 1, "cost "},
			{"SELECT sum(k) FROM (SELECT k FROM t UNION ALL SELECT x FROM t) d", 0, "cost "},
			{"SELECT sum(k) FROM (SELECT k FROM t UNION SELECT k FROM t) d", 0, "cost "},
			{"SELECT sum(k) FROM (SELECT k FROM t UNION ALL SELECT k FROM t ORDER BY k LIMIT 513) d", 1, "cost "},
			{body + " ORDER BY k DESC NULLS FIRST,tag,id LIMIT 521 OFFSET 257", 1, "cost "},
			{body + " ORDER BY x DESC NULLS FIRST LIMIT 27 OFFSET 2091", 1, "cost "},
			{body + " ORDER BY flag DESC,tag LIMIT 19 OFFSET 40", 1, "cost "},
			{body + " ORDER BY tag,flag DESC,x,id", 1, "cost "},
			{body + " ORDER BY tag LIMIT 0 OFFSET 500", 1, "cost "},
			{body + " ORDER BY tag OFFSET 9223372036854775807", 1, "cost "},
			{body + " LIMIT 9223372036854775807 OFFSET 1100", 1, "cost "},
			{"SELECT sum(id) FROM (" + body + " ORDER BY k LIMIT 14 OFFSET 67) u", 1, "cost "},
			{"SELECT sum(id) FROM (" + body + " ORDER BY tag DESC NULLS FIRST,tag LIMIT 0) u", 1, "cost "},
			{"SELECT id,tag FROM (" + body + " OFFSET 1097) u ORDER BY id,tag", 1, "cost "},
			{"WITH u AS MATERIALIZED (" + body + " ORDER BY tag DESC,id LIMIT 1750 OFFSET 44) SELECT (SELECT count(*) FROM u WHERE flag),(SELECT sum(k) FROM u)", 1, "cost "},
			{"SELECT sum(id) FROM (SELECT id FROM t UNION ALL (SELECT id FROM t UNION ALL SELECT id FROM t ORDER BY id DESC LIMIT 80 OFFSET 253) ORDER BY id LIMIT 1130) u", 2, "cost "},
			{"SELECT sum(id) FROM ((SELECT id FROM t UNION ALL SELECT id FROM t ORDER BY id LIMIT 13) UNION ALL SELECT id::bigint FROM t) u", 2, "cost "},
			{"SELECT k FROM t UNION ALL SELECT 1/(id-17) FROM t LIMIT 0", 0, "22012"},
			{"SELECT k FROM (SELECT k FROM t UNION ALL SELECT 1/(id-17) FROM t) d LIMIT 1", 0, "22012"},
			{"SELECT sum(k) FROM (SELECT 1/(id-555) AS k FROM t UNION ALL SELECT 2147483647+id FROM t) d", 0, "22012"},
		} {
			base := run(tc.sql, true, high)
			if !strings.HasPrefix(base.out, tc.prefix) {
				t.Fatalf("%s: %.140s", tc.sql, base.out)
			}
			for _, limit := range []int64{0, high, base.peak, base.peak - 1} {
				want := run(tc.sql, true, limit)
				got := run(tc.sql, false, limit)
				if got != want {
					t.Fatalf("%s %s limit %d: %.100s (%d, peak %d), want %.100s (%d, peak %d)", file, tc.sql, limit, got.out, got.cost, got.peak, want.out, want.cost, want.peak)
				}
				if limit == 0 && tools.typed.unionAll != tc.unions {
					t.Errorf("%s %s: want %d typed combines, got %+v", file, tc.sql, tc.unions, tools.typed)
				}
			}
		}
	}
}

func TestLeafTypedUnionSpill(t *testing.T) {
	s := distinctSession(t, "union_spill.jed")
	tools := s.engine.session.lane
	const input = "SELECT k FROM t UNION ALL SELECT k FROM t"
	for _, tc := range []struct {
		window string
		count  int64
	}{
		{"", 2 * 1103},
		{" ORDER BY k DESC LIMIT 513 OFFSET 257", 513},
		{" OFFSET 2000", 206},
	} {
		sql := "SELECT sum(k) FROM (" + input + tc.window + ") d"
		size := tc.count * (memoryRow + memoryValue)
		for _, work := range []int64{size, size - 1, 256} {
			s.setWorkMemRaw(int(work))
			tools.relationsOff = true
			want, cost := laneMeteredOutcome(s, sql)
			tools.relationsOff = false
			tools.typed = executionPaths{}
			got, spent := laneMeteredOutcome(s, sql)
			if !strings.HasPrefix(got, "cost ") || got != want || spent != cost || tools.typed.unionAll != 1 || (tools.typed.declinedBudget != 0) != (work < size) {
				t.Fatalf("work %d: %s (%d), want %s (%d), %+v", work, got, spent, want, cost, tools.typed)
			}
		}
	}
}

// A generic row spool can also bypass a redundant WHERE copy. A
// cancellable query still owes a checkpoint for each input position.
func TestLeafTypedUnionSpoolReuse(t *testing.T) {
	s := distinctSession(t, "reuse.jed")
	own := &blockingOwner{db: s.engine}
	defer own.closeAll(nil)
	m := s.engine.session.newMeter()
	original := storedRow{TextValue("untouched")}
	input := []storedRow{original}
	rows, err := s.engine.spoolMaterialized(input, []bool{false}, m)
	if err != nil {
		t.Fatal(err)
	}
	own.adopt(rows)
	if len(rows.rows) != 1 || &rows.rows[0] != &input[0] || rows.rows[0][0].kind != ValNull ||
		original[0].kind == ValNull || rows.bytes != int(memoryRow+memoryValue) {
		t.Fatalf("expected a masked row in the original header and an intact source, got %+v", rows)
	}
	if out, err := blockingFilter(rows, &selectPlan{}, nil, m, own); err != nil || out != rows || len(own.spools) != 1 {
		t.Fatalf("spool count %d, error %v", len(own.spools), err)
	}
	cancel := make(chan struct{})
	close(cancel)
	m.cancel = cancel
	if _, err := blockingFilter(rows, &selectPlan{}, nil, m, own); cancelCode(t, err) != "57014" {
		t.Fatal(err)
	}
}

// Every key is charged even when OFFSET excludes the entire input. Check
// both the arm and key phases against the ordinary meter at a cost ceiling.
func TestLeafTypedUnionOrderCost(t *testing.T) {
	s := distinctSession(t, "order_cost.jed")
	tools := s.engine.session.lane
	const body = "SELECT id,tag FROM t UNION ALL SELECT id,tag FROM t"
	tools.relationsOff = true
	_, arms := laneMeteredOutcome(s, body)
	for _, window := range []string{" LIMIT 0", " LIMIT 9 OFFSET 7", " OFFSET 3000"} {
		sql := body + " ORDER BY tag,id,tag" + window
		s.setMaxCostRaw(0)
		tools.relationsOff = true
		out, full := laneMeteredOutcome(s, sql)
		if !strings.HasPrefix(out, "cost ") || full <= arms {
			t.Fatalf("missing key costs: %.100s, %d vs %d", out, full, arms)
		}
		for _, ceiling := range []int64{1, arms / 2, arms + 1, full - 1, full, full + 1} {
			s.setMaxCostRaw(ceiling)
			tools.relationsOff = true
			want, cost := laneMeteredOutcome(s, sql)
			tools.relationsOff = false
			got, spent := laneMeteredOutcome(s, sql)
			if got != want || spent != cost {
				t.Fatalf("%s ceiling %d: %.100s (%d), want %.100s (%d)", sql, ceiling, got, spent, want, cost)
			}
		}
	}
}
