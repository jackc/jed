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
		// A cast parameter is bound for this execution. The same query
		// must update its broadcast and charge the cast on reached rows.
		for _, limit := range []int64{-901, 0, 101} {
			sql := cte + "SELECT min(w),max(n) FROM c WHERE n>$1::bigint"
			params := []Value{IntValue(limit)}
			tools.typed = executionPaths{}
			got, err := queryOutcome(s, sql, params)
			if err != nil || tools.typed.residualRows != 0 {
				t.Fatalf("threshold %d: %v %+v", limit, err, tools.typed)
			}
			tools.relationsOff = true
			want, err := queryOutcome(s, sql, params)
			tools.relationsOff = false
			if err != nil || got.Cost != want.Cost || laneRows(got, sql) != laneRows(want, sql) {
				t.Fatalf("threshold %d: result or cost mismatch (%v)", limit, err)
			}
		}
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
			{cte + "SELECT min(w),max(n) FROM c", 1, 0, false},
			{cte + "SELECT sum(w) FROM c WHERE w>0", 1, 0, false},
			{cte + "SELECT count(*),min(w),max(n),avg(n) FROM c WHERE w>=n AND n<123.005", 1, 0, false},
			{cte + "SELECT id,w>=n,n<id,0.00001<>w FROM c WHERE w<dup OR n<=w LIMIT 97 OFFSET 257", 1, 0, false},
			{"WITH c AS MATERIALIZED (SELECT id%7 AS k,w,n FROM t) SELECT k,count(w),min(n),max(w),sum(n),avg(w) FROM c WHERE -100.03<w GROUP BY k ORDER BY k", 1, 0, false},
			{"SELECT min(w),max(n) FROM (SELECT id,w,n FROM t ORDER BY id DESC LIMIT 900 OFFSET 37) d WHERE w>n", 0, 0, true},
			{cte + "SELECT DISTINCT w FROM c ORDER BY w", 0, 0, false},
			{cte + "SELECT n,sum(w) FROM c GROUP BY n ORDER BY n", 0, 0, false},
			{"WITH c AS MATERIALIZED (SELECT v FROM t) SELECT sum(v) FROM c", 0, 0, false},
		} {
			before, batches := tools.readers, tools.pipelineBatches
			tools.typed = executionPaths{}
			got, cost := laneMeteredOutcome(s, tc.sql)
			if int(tools.readers-before) != tc.readers || (tools.pipelineBatches > batches) != tc.pipeline || tc.readers > 0 && (tools.typed.materializedRows != tc.resultRows || tools.typed.residualRows != 0) {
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

// Check the comparison and the charge against the limb evaluator at both
// signed endpoints and across the largest possible alignment shifts.
func TestTypedDecimalComparison(t *testing.T) {
	type sample struct {
		v u128
		s int16
		d Decimal
	}
	var samples []sample
	for _, scale := range []int16{-1000, -38, -3, 0, 1, 4, 38, 1000} {
		for _, word := range []u128{{1 << 63, 0}, {1<<63 - 1, ^uint64(0)}, pow10U128[38], pow10U128[38].twosComplement(), {1, 0}, signedWords(-1000), signedWords(-1), {}, signedWords(1), signedWords(9), signedWords(1000)} {
			neg, mag := word.signedMagnitude()
			samples = append(samples, sample{word, scale, decimalFromWide(neg, mag, int32(scale))})
		}
	}
	for _, a := range samples {
		for _, b := range samples {
			order, cost := compareDecimalSlots(a.v, a.s, b.v, b.s)
			want, work := a.d.Cmp(b.d), costs.DecimalWork*(workLinear(a.d, b.d)-1)
			if order != want || cost != work {
				t.Fatalf("%v at %d vs %v at %d: got %d cost %d, want %d cost %d", a.v, a.s, b.v, b.s, order, cost, want, work)
			}
		}
	}
}

// Cross cost checkpoints and hand over partial groups with changing
// winner sizes. Include a narrow slot, a negative scale and a wide slot.
func TestLeafTypedDecimalBudgets(t *testing.T) {
	s := laneSession(t, "slots.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,a numeric(4,2),b numeric(12,-3),c numeric(38,4))",
		"INSERT INTO r SELECT g,CASE WHEN g<=330 THEN g%4 ELSE g%53 END,g%97-48,CASE WHEN g%17=0 THEN NULL ELSE (g%31-15)*1000 END,CASE WHEN g%9=0 THEN NULL WHEN g%4=0 THEN g ELSE (g%11-5)*18446744073709551616.0001 END FROM generate_series(1,817) g",
	})
	// A later filter error refunds the earlier aggregate prefixes, while
	// the comparison work on those same rows remains charged.
	const fail = " FROM r WHERE c>=a AND 900/(id-724)>0"
	laneUnmeteredMatchesRowPath(t, s, "SELECT sum(c),max(b)"+fail)
	laneUnmeteredMatchesRowPath(t, s, "SELECT k,sum(c),max(b)"+fail+" GROUP BY k")
	for _, q := range []string{
		"SELECT count(*),min(a),max(b),min(c),max(c),sum(b),avg(c) FROM r WHERE a<b OR c>=a",
		"SELECT k,count(b),min(b),max(c),sum(a),avg(b) FROM r WHERE c<>b GROUP BY k ORDER BY k",
		"SELECT k,min(c),max(b),min(a) FROM r GROUP BY k ORDER BY k",
		"SELECT id,c>=a,CASE WHEN b<0.15 THEN c>b ELSE c<a END FROM r WHERE a> -31.20 ORDER BY id LIMIT 23 OFFSET 300",
	} {
		for _, budget := range []int{1, 4096, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 2683)
	}
}
