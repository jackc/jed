package jed

import (
	"strings"
	"testing"
)

// Every physical bit pattern is readable, even the signed endpoints
// beyond the declared precision. Compare every prefix with the limb fold.
func TestTypedDecimalSlots(t *testing.T) {
	for _, width := range []int{2, 4, 8, 16} {
		for _, scale := range []int16{-1000, -38, -2, 0, 4, 1000} {
			var col batchColumn
			col.initDecimal(&colType{DecSlot: uint8(width), DecScale: scale})
			r := paxRegion{width: width, body: make([]byte, width*6)}
			for i := range width {
				r.body[width+i] = 255
				r.body[2*width+i] = 255
				r.body[3*width+i] = 255
			}
			r.body[3*width] = 127 // -1
			r.body[4*width] = 128 // 0
			r.body[5*width] = 128
			r.body[6*width-1] = 1
			a, ref := newAcc(planAvg), newAcc(planAvg)
			m, rm := newMeter(), newMeter()
			for i := range 6 {
				v := fixedDecimalValue(r.body[i*width:(i+1)*width], scale)
				col.putWords(i, r.decimalWords(i))
				col.put(i+6, v)
				if col.words(i) != col.words(i+6) || col.payloadBytes(i) != memPayloadBytes(v) {
					t.Fatalf("width %d scale %d row %d: slot or charge mismatch", width, scale, i)
				}
				sameDecimal(t, "expanded slot", *col.value(i).decimal(), *v.decimal())
				if err := a.addSlot(col.words(i), scale, m); err != nil {
					t.Fatal(err)
				}
				if err := ref.addDecimal(*v.decimal(), rm); err != nil {
					t.Fatal(err)
				}
				sameDecimal(t, "prefix", a.sumDec.decimal(), ref.sumDec.decimal())
				if m.Accrued != rm.Accrued || a.count != ref.count {
					t.Fatalf("width %d scale %d prefix %d: charge %d, want %d", width, scale, i, m.Accrued, rm.Accrued)
				}
			}
		}
	}
}

// The checkpoint must run before expanding a very large negative scale.
func TestTypedDecimalSlotLimit(t *testing.T) {
	m := newMeter()
	m.Limit = costs.DecimalWork
	a := newAcc(planAvg)
	err := a.addSlot(signedWords(-1), -1000, m)
	if cancelCode(t, err) != "54P01" || a.count != 0 || a.sumDec != (decimalSum{}) || m.Accrued != 250*costs.DecimalWork {
		t.Fatalf("expected a charged but uncommitted addition, got %v, count %d, cost %d", err, a.count, m.Accrued)
	}
}

// A row result alone cannot tell whether the decimal slot stayed typed
// through a shared CTE or a reverse, filtered pipeline.
func TestTypedDecimalReaders(t *testing.T) {
	for _, file := range []string{"", "dec.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE t(id i32 PRIMARY KEY,w numeric(38,4),n numeric(8,-2),v numeric)",
			"INSERT INTO t SELECT g,CASE WHEN g%13=0 THEN NULL ELSE (g%7-3)*18446744073709551616.0001 END,(g%23-11)*100,g/3.0 FROM generate_series(1,1103) g",
		})
		tools := s.engine.session.lane
		const cte = "WITH c AS MATERIALIZED (SELECT id,w,n,w AS dup FROM t) "
		for _, tc := range []struct {
			sql        string
			readers    int
			resultRows uint64 // the scalar subqueries each publish one final row
			pipeline   bool
		}{
			{cte + "SELECT sum(w),count(dup),avg(n) FROM c WHERE id>31", 1, 0, false},
			{cte + "SELECT id,n,w FROM c ORDER BY w DESC NULLS LAST,id LIMIT 537 OFFSET 255", 1, 0, false},
			{cte + ", d AS MATERIALIZED (SELECT w,n FROM c WHERE id>73) SELECT (SELECT sum(w) FROM d WHERE n IS NULL),(SELECT avg(n) FROM d WHERE w IS NOT NULL)", 3, 2, false},
			{"SELECT sum(w),avg(n) FROM (SELECT id,w,n FROM t ORDER BY id DESC LIMIT 900 OFFSET 37) d WHERE id>65", 0, 0, true},
			{"SELECT sum(w),avg(n) FROM (SELECT w,n FROM t UNION ALL SELECT w,n FROM t) d", 1, 0, false},
			{"SELECT sum(w),avg(n) FROM (SELECT w,n FROM t UNION ALL SELECT w,n FROM t ORDER BY w DESC,n LIMIT 317 OFFSET 76) d", 1, 0, false},
			{"SELECT sum(w) FROM (SELECT w FROM t UNION ALL SELECT n FROM t) d", 0, 0, false},
			{cte + "SELECT min(w),max(n) FROM c", 0, 0, false},
			// The comparison uses ordered evaluation. SUM reads the selected coefficients.
			{cte + "SELECT sum(w) FROM c WHERE w>0", 1, 0, false},
			{cte + "SELECT DISTINCT w FROM c ORDER BY w", 0, 0, false},
			{cte + "SELECT n,sum(w) FROM c GROUP BY n ORDER BY n", 0, 0, false},
			{"WITH c AS MATERIALIZED (SELECT v FROM t) SELECT sum(v) FROM c", 0, 0, false},
		} {
			before, batches := tools.readers, tools.pipelineBatches
			tools.typed = executionPaths{}
			got, cost := laneMeteredOutcome(s, tc.sql)
			if int(tools.readers-before) != tc.readers || (tools.pipelineBatches > batches) != tc.pipeline || tc.readers > 0 && tools.typed.materializedRows != tc.resultRows {
				t.Errorf("%s: %d readers, %d batches, paths %+v", tc.sql, tools.readers-before, tools.pipelineBatches-batches, tools.typed)
			}
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, tc.sql)
			tools.relationsOff = false
			if got != want || cost != wcost || !strings.HasPrefix(got, "cost ") {
				t.Fatalf("%s: %.150s (%d), want %.150s (%d)", tc.sql, got, cost, want, wcost)
			}
		}
	}
}
