package jed

import (
	"bytes"
	"strings"
	"testing"
)

// Every physical bit pattern is readable, even the signed endpoints
// beyond the declared precision. Compare every prefix with the limb fold.
func TestTypedDecimalSlots(t *testing.T) {
	b := hostBatch{outputs: []hostFoldOutput{{fixed: true}}}
	specs := []aggSpec{{plan: planAvg, operand: &rExpr{kind: reColumn}}}
	for _, width := range []int{2, 4, 8, 16} {
		for _, scale := range []int16{-1000, -38, -2, 0, 4, 1000} {
			ct := colType{Scalar: scalarDecimal, DecSlot: uint8(width), DecScale: scale}
			bound := b.foldBound(specs, []colType{ct}, nil, false)
			var col batchColumn
			col.initDecimal(&ct)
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
				before := m.Accrued
				if err := a.addSlot(col.words(i), scale, costs.DecimalWork, m); err != nil {
					t.Fatal(err)
				}
				// A projected callback can rely on this bound before
				// submitting its first row, even for extreme scales.
				if delta := m.Accrued - before; delta > bound {
					t.Fatalf("width %d scale %d row %d: prefix cost %d exceeds bound %d", width, scale, i, delta, bound)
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

// Hash charges and spill thresholds depend on the exact key bytes.
func TestTypedDecimalJoinKey(t *testing.T) {
	samples := []u128{{}, {1 << 63, 0}, {1<<63 - 1, ^uint64(0)}, {1, 0}, {1, 1}, {0, 10100}}
	for _, v := range pow10U128 {
		samples = append(samples, v, v.twosComplement())
	}
	var buf decimalKeyBuffer
	for _, scale := range []int16{-1000, -999, -4, -1, 0, 1, 2, 3, 38, 39, 999, 1000, maxScale} {
		for _, v := range samples {
			neg, mag := v.signedMagnitude()
			want := decimalFromWide(neg, mag, int32(scale)).encodeKey()
			if got := buf.encode(v, scale); !bytes.Equal(got, want) {
				t.Fatalf("slot %v scale %d: %x, want %x", v, scale, got, want)
			}
		}
	}
}

// The checkpoint must run before expanding a very large negative scale.
func TestTypedDecimalSlotLimit(t *testing.T) {
	m := newMeter()
	m.Limit = costs.DecimalWork
	a := newAcc(planAvg)
	err := a.addSlot(signedWords(-1), -1000, costs.DecimalWork, m)
	if cancelCode(t, err) != "54P01" || a.count != 0 || a.sumDec != (decimalSum{}) || m.Accrued != m.Limit {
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
			{cte + "SELECT sum(w*id),avg(w*n),min(-(w+n)),max(w-n) FROM c WHERE w*n>0", 1, 0, false},
			{cte + "SELECT w*id,n*(-0.123),dup+1.23456,abs(n) FROM c WHERE w*id>=n ORDER BY id LIMIT 33 OFFSET 266", 1, 0, false},
			{"WITH c AS MATERIALIZED (SELECT id%7 AS k,w,n FROM t) SELECT k,min(w*n),max(w+1.0),avg(n-w),count(w*n),sum(w*n) FROM c GROUP BY k ORDER BY k", 1, 0, false},
			{"SELECT sum(w*id),max(w*n) FROM (SELECT id,w,n FROM t ORDER BY id DESC LIMIT 900 OFFSET 37) d WHERE w*n>0", 0, 0, true},
			{cte + "SELECT sum(w) FROM c WHERE w>0", 1, 0, false},
			{cte + "SELECT count(*),min(w),max(n),avg(n) FROM c WHERE w>=n AND n<123.005", 1, 0, false},
			// The direct LIMIT now pulls from the base scan. Ordering the
			// consumer still exercises the buffered decimal reader.
			{cte + "SELECT id,w>=n,n<id,0.00001<>w FROM c WHERE w<dup OR n<=w LIMIT 97 OFFSET 257", 0, 0, false},
			{cte + "SELECT id,w>=n,n<id,0.00001<>w FROM c WHERE w<dup OR n<=w ORDER BY id LIMIT 97 OFFSET 257", 1, 0, false},
			{"WITH c AS MATERIALIZED (SELECT id%7 AS k,w,n FROM t) SELECT k,count(w),min(n),max(w),sum(n),avg(w) FROM c WHERE -100.03<w GROUP BY k ORDER BY k", 1, 0, false},
			{"SELECT min(w),max(n) FROM (SELECT id,w,n FROM t ORDER BY id DESC LIMIT 900 OFFSET 37) d WHERE w>n", 0, 0, true},
			{"SELECT sum(v),min(v),max(v) FROM (SELECT w*id AS v FROM t ORDER BY id DESC LIMIT 897 OFFSET 9) d WHERE v>0", 0, 0, true},
			{"WITH c AS NOT MATERIALIZED (SELECT w*id AS v FROM t) SELECT sum(a) FROM (SELECT v+1.02 AS a FROM c WHERE v>0) d WHERE a>17", 0, 0, true},
			{"WITH c AS MATERIALIZED (SELECT id,n*id AS v,-n AS a,n+0.123 AS b FROM t) SELECT sum(v),max(a),min(b) FROM c WHERE v<=0", 1, 0, false},
			{"WITH c AS MATERIALIZED (SELECT id,n*id AS v FROM t), d AS MATERIALIZED (SELECT v AS price FROM c WHERE id>3) SELECT (SELECT min(price) FROM d),(SELECT sum(price) FROM d)", 3, 2, false},
			{"WITH c AS MATERIALIZED (SELECT id,n*id AS v FROM t ORDER BY n,id LIMIT 600) SELECT sum(v) FROM c", 1, 0, false},
			{"WITH c AS MATERIALIZED (SELECT id,n*id AS v FROM t UNION ALL SELECT id::bigint,id*n AS v FROM t) SELECT sum(v),max(id) FROM c", 1, 0, false},
			{"WITH c AS MATERIALIZED (SELECT n*id AS v FROM t UNION ALL SELECT id*n AS v FROM t) SELECT sum(v) FROM c", 1, 0, false},
			{cte + "SELECT DISTINCT w FROM c ORDER BY w", 1, 0, false},
			{cte + "SELECT n,sum(w) FROM c GROUP BY n ORDER BY n", 1, 0, false},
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
		"SELECT count(a*b),sum(a*b),avg(a*b),min(a*b),max(a*b),sum(c*id-a) FROM r WHERE c*id>=a OR b IS NULL",
		"SELECT k,min(c*id),max(c*id),sum(c*id),avg(a-b),count(c*id) FROM r WHERE b+1.02<0 GROUP BY k ORDER BY k",
		"SELECT id,c*id,a*b-a,c*-2.00,c*id>=b FROM r WHERE c*id>=a ORDER BY id LIMIT 25 OFFSET 258",
		"SELECT id,-a,c*id,b+0.02 FROM r WHERE c+id>0 LIMIT 19 OFFSET 267",
		"SELECT k,count(b),min(b),max(c),sum(a),avg(b) FROM r WHERE c<>b GROUP BY k ORDER BY k",
		"SELECT k,min(c),max(b),min(a) FROM r GROUP BY k ORDER BY k",
		"SELECT id%263,max(c),min(c),min(a),max(a),max(b),min(b) FROM r GROUP BY id%263 ORDER BY min(c),id%263",
		"SELECT id%263,min(c*id),max(c*id),count(c*id) FROM r GROUP BY id%263 ORDER BY max(c*id),id%263 LIMIT 11",
		"WITH d AS MATERIALIZED (SELECT id%263 AS k,c,b FROM r) SELECT k,max(c),min(c),min(b),max(b) FROM d GROUP BY k ORDER BY k",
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

// The first block cannot fit a product. Subsequent blocks can, so MIN
// and MAX must compare them with the exact winners left by row replay.
func TestLeafTypedDecimalReplay(t *testing.T) {
	s := laneSession(t, "replay.jed", []string{
		"CREATE TABLE items(id i32 PRIMARY KEY,price numeric(38,2),quantity i32)",
		"INSERT INTO items SELECT g,CASE WHEN g=7 OR g=23 THEN 999999999999999999999999999999999999.99 ELSE g-500 END,CASE WHEN g=7 THEN -10 ELSE 10 END FROM generate_series(1,1049) g",
	})
	for _, q := range []string{
		"SELECT min(price*quantity),max(price*quantity),sum(price*quantity),avg(price*quantity) FROM items",
		"SELECT min(price*quantity),max(price*quantity),sum(price*quantity) FROM items WHERE id<>23",
		"SELECT sum(price*quantity-price*quantity),max(price*quantity) FROM items WHERE id<>7",
		"SELECT count(*) FROM items WHERE price*quantity>0",
	} {
		laneCheck(t, s, q)
		sql := "WITH c AS MATERIALIZED (SELECT id,price,quantity FROM items) " + strings.Replace(q, "FROM items", "FROM c", 1)
		for _, budget := range []int{256, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			tools := s.engine.session.lane
			before := tools.readers
			got, cost := laneMeteredOutcome(s, sql)
			if budget == defaultWorkMem && tools.readers == before {
				t.Fatal("expected a typed reader", sql)
			}
			tools.relationsOff = true
			want, wcost := laneMeteredOutcome(s, sql)
			tools.relationsOff = false
			if got != want || cost != wcost || !strings.HasPrefix(got, "cost ") {
				t.Fatalf("%s: %s (%d), want %s (%d)", sql, got, cost, want, wcost)
			}
		}
	}
}

// Check actual plan binding. All five uses must share one product, pay
// five operator charges, and leave the replay plan untouched.
func TestLeafTypedDecimalOperand(t *testing.T) {
	s := laneSession(t, "", []string{"CREATE TABLE items(price numeric(12,2),quantity i32)"})
	db := s.engine
	stmt, err := db.parse("SELECT count(price*quantity),sum(price*quantity),avg(price*quantity),min(price*quantity),max(price*quantity) FROM items")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := db.planSelect(stmt.Select, nil, nil, &paramTypes{})
	if err != nil {
		t.Fatal(err)
	}
	types := []colType{{Scalar: scalarDecimal, DecSlot: 8, DecScale: 2}, {Scalar: scalarInt32}}
	fold, ok := compileRangeFold(plan, types, nil, &evalEnv{exec: db})
	if !ok || fold.operands == nil || len(fold.operands.roots) != 1 || fold.operands.roots[0].copies != 5 || plan.aggSpecs[0].operand.kind != reArith {
		t.Fatal("expected a single shared decimal product")
	}
	col := fold.operands.roots[0].out
	if col.class != layoutDecimal || col.decScale != 2 || len(col.i64) != 2*typedBatchRows {
		t.Fatal("missing wide coefficient column")
	}
}

// The signed slot limit is independent of SQL's numeric limits. Check
// exact products, cancellation, alignment and work against the limb path.
func TestTypedDecimalArithmetic(t *testing.T) {
	values := []u128{{}, {1 << 63, 0}, {1<<63 - 1, ^uint64(0)}, signedWords(-1), signedWords(2), {1, 0}, pow10U128[38]}
	for _, xs := range []int16{-1000, -2, 0, 7, 1000} {
		for _, ys := range []int16{-2, 0, 4} {
			for _, a := range values {
				na, ma := a.signedMagnitude()
				da := decimalFromWide(na, ma, int32(xs))
				for _, b := range values {
					nb, mb := b.signedMagnitude()
					db := decimalFromWide(nb, mb, int32(ys))
					for _, op := range []binaryOp{opAdd, opSub, opMul} {
						v, err := evalDecimalArith(op, da, db)
						if err != nil {
							t.Fatal(err)
						}
						want := v.decimal()
						scale := int16(want.scale)
						got, cost, ok := decimalSlotOp(op, a, xs, b, ys, scale)
						if !ok {
							// An alignment can itself exceed the temporary
							// width even if later cancellation would fit.
							if _, fits := want.signedCoefficient(int32(scale)); fits && op == opMul {
								t.Fatalf("declined fitting product at %d and %d", xs, ys)
							}
							continue
						}
						neg, mag := got.signedMagnitude()
						sameDecimal(t, "slot arithmetic", decimalFromWide(neg, mag, int32(scale)), *want)
						if cost != costs.DecimalWork*(decimalArithWork(op, da, db)-1) {
							t.Fatal("wrong decimal work", xs, ys, op)
						}
					}
				}
			}
		}
	}
}

// A late outlier must replay only the uncommitted pipeline suffix. An
// owned producer must choose a representation before seeing the outlier.
func TestTypedDecimalCarry(t *testing.T) {
	s := laneSession(t, "carry.jed", []string{
		"CREATE TABLE items(id i32 PRIMARY KEY,price numeric(12,2),quantity i32,w numeric(38,2))",
		"INSERT INTO items SELECT g,CASE WHEN g%13=0 THEN NULL ELSE (g-509)/100.0 END,g%5+2,CASE WHEN g=903 THEN 999999999999999999999999999999999999.99 ELSE g END FROM generate_series(1,1117) g",
	})
	tools := s.engine.session.lane
	for _, tc := range []struct {
		sql                      string
		blocks, pipeline, replay bool
	}{
		{"SELECT sum(total) FROM (SELECT price*quantity AS total FROM items) d", false, true, false},
		{"WITH c AS MATERIALIZED (SELECT price*quantity AS total FROM items) SELECT sum(total) FROM c", true, false, false},
		{"WITH c AS MATERIALIZED (SELECT price*quantity AS v FROM (SELECT price,quantity FROM items WHERE id>5) d LIMIT 1087) SELECT sum(v) FROM c", true, true, false},
		{"WITH c AS MATERIALIZED (SELECT total FROM (SELECT price*quantity AS total FROM items) d WHERE total>0 LIMIT 513) SELECT sum(total) FROM c", true, true, false},
		{"WITH c AS MATERIALIZED (SELECT price*price AS v FROM items) SELECT sum(v) FROM c", true, false, false},
		{"WITH c AS MATERIALIZED (SELECT price*price*quantity AS v FROM items) SELECT sum(v) FROM c", false, false, false},
		{"WITH c AS MATERIALIZED (SELECT price*quantity-0.0001 AS v FROM items) SELECT sum(v) FROM c", true, false, false},
		{"SELECT quantity,count(*),sum(v),min(v),max(v) FROM (SELECT quantity,price*quantity AS v FROM items) d WHERE v>0 GROUP BY quantity ORDER BY quantity", false, true, false},
		{"SELECT sum(v),min(v),max(v) FROM (SELECT w*quantity AS v FROM items OFFSET 17) d WHERE v>80", false, true, true},
		{"WITH c AS MATERIALIZED (SELECT w*quantity AS v FROM items) SELECT sum(v),min(v),max(v) FROM c", false, false, false},
	} {
		laneCheckUnderBudgets(t, s, tc.sql)
		before := tools.pipelineBatches
		tools.typed = executionPaths{}
		got, cost := laneMeteredOutcome(s, tc.sql)
		if (tools.typed.materializedBlocks > 0) != tc.blocks || (tools.pipelineBatches > before) != tc.pipeline || tc.replay && tools.typed.replayed == 0 {
			t.Errorf("%s: %d batches, paths %+v", tc.sql, tools.pipelineBatches-before, tools.typed)
		}
		tools.relationsOff = true
		want, wcost := laneMeteredOutcome(s, tc.sql)
		tools.relationsOff = false
		if got != want || cost != wcost || !strings.HasPrefix(got, "cost ") {
			t.Fatalf("%s: %s (%d), want %s (%d)", tc.sql, got, cost, want, wcost)
		}
	}
}

// Coefficients separated by multiples of 2^64 have the same low word.
// Exercise both the packed scan and retained blocks, then force ordinary
// spool and membership spill. Compare costs as well as representatives.
func TestTypedDecimalKeys(t *testing.T) {
	for _, file := range []string{"", "keys.jed"} {
		s := laneSession(t, file, []string{
			"CREATE TABLE t(id i32 PRIMARY KEY, w numeric(38,2), n numeric(8,-2), x numeric(4,2), tag text)",
			"INSERT INTO t SELECT g,CASE WHEN g%13=0 THEN NULL ELSE (g%5-2)*184467440737095516.16 END,CASE WHEN g%7=0 THEN NULL ELSE (g%11-5)*100 END,(g%31-15)/100.0,CASE WHEN g%17=0 THEN NULL WHEN g%2=0 THEN '' ELSE 'x' END FROM generate_series(1,1103) g",
		})
		tools := s.engine.session.lane
		// Direct decimal groups now use the streaming lane. Check the
		// ordered replay path and force hand-over on a file database.
		for _, sql := range []string{
			"SELECT w,count(*),sum(id),min(n),max(n) FROM t GROUP BY w ORDER BY w",
			"SELECT w,n,tag,count(*),sum(x) FROM t WHERE id>11 GROUP BY w,n,tag ORDER BY w,n,tag",
			"SELECT w*x,count(*),min(id) FROM t GROUP BY w*x ORDER BY 1",
		} {
			s.setWorkMemRaw(defaultWorkMem)
			laneCheck(t, s, sql)
			laneCheckUnderBudgets(t, s, sql)
			if file != "" {
				s.setWorkMemRaw(256)
				before := tools.handovers
				laneCheck(t, s, sql)
				if tools.handovers == before {
					t.Errorf("expected decimal group hand-over for %s", sql)
				}
			}
		}
		const cte = "WITH c AS MATERIALIZED (SELECT id,w,n,x,tag FROM t) "
		for _, sql := range []string{
			"SELECT DISTINCT w FROM t ORDER BY w",
			"SELECT DISTINCT w,n,tag,w FROM t WHERE id>13 ORDER BY n,tag,w LIMIT 111 OFFSET 38",
			"SELECT count(DISTINCT w) FROM t",
			"SELECT count(DISTINCT x) FROM t WHERE n<0",
			cte + "SELECT count(DISTINCT n) FROM c WHERE x<=0",
			cte + "SELECT DISTINCT n,w FROM c ORDER BY w,n",
			cte + "SELECT n,count(*),sum(w) FROM c GROUP BY n ORDER BY n",
			"WITH c AS MATERIALIZED (SELECT x*id AS v FROM t) SELECT count(DISTINCT v) FROM c",
			"WITH c AS MATERIALIZED (SELECT x*id AS v FROM t) SELECT v,count(*) FROM c GROUP BY v ORDER BY v",
		} {
			for _, budget := range []int{defaultWorkMem, 65536, 256} {
				s.setWorkMemRaw(budget)
				tools.typed = executionPaths{}
				got, cost := laneMeteredOutcome(s, sql)
				paths := tools.typed
				tools.relationsOff = true
				want, wcost := laneMeteredOutcome(s, sql)
				tools.relationsOff = false
				if got != want || cost != wcost || !strings.HasPrefix(got, "cost ") {
					t.Fatalf("%s budget %d %s: %.120s (%d), want %.120s (%d), paths %+v", file, budget, sql, got, cost, want, wcost, paths)
				}
				used := paths.grouped + paths.distinct + paths.countDistinct
				if budget == defaultWorkMem && used != 1 || file != "" && budget == 256 && used != 0 {
					t.Errorf("%s %s: paths %+v", file, sql, paths)
				}
			}
		}
	}
}

// Separate input headers force the independent folds over the same
// coefficients. Compare their live reservation peaks before each commit.
func TestTypedDecimalExtremaAdmission(t *testing.T) {
	for _, scale := range []int16{-7, 0, 5} {
		var col batchColumn
		col.initDecimal(&colType{DecSlot: 16, DecScale: scale})
		alias := col
		bind := func(second *batchColumn) *pendingReductions {
			return &pendingReductions{ops: []pendingReduction{
				{spec: 0, plan: planMax, computed: &col, extra: 1},
				{spec: 1, plan: planMin, computed: second, extra: 2},
			}}
		}
		pair, independent := bind(&col), bind(&alias)
		// One imported NULL group keeps the ordinary Value path live.
		ordinary := bind(&alias)
		for k := range ordinary.ops {
			ordinary.ops[k].committed = ordinary.ops[k].committed.grow(1)
		}
		d := new(denseGroups)
		m := newMeter()
		for batch := range 4 {
			clear(col.nulls[:])
			for i := range typedBatchRows {
				d.ids[i] = i % 7
				if i%7 == 0 || (i+batch)%13 == 0 {
					col.put(i, NullValue())
					continue
				}
				x := signedWords(int64((i*37+batch)%67 - 33))
				if i%7 == 1 {
					x = signedWords(0)
				}
				if batch == 1 && i == 2 {
					x = u128{hi: 1 << 63}
				}
				if batch == 2 && i == 3 {
					x = u128{hi: 1<<63 - 1, lo: ^uint64(0)}
				}
				col.putWords(i, x)
			}
			alias.nulls = col.nulls
			active := [4]uint64{^uint64(0), 0xf007, 0, 1}
			pair.prepare(active, nil, d)
			independent.prepare(active, nil, d)
			d.n = max(d.n, 1)
			ordinary.prepare(active, nil, d)
			if pair.ops[0].decimal == nil || pair.ops[1].decimal != pair.ops[0].decimal {
				t.Fatal("expected paired extrema")
			}
			for k := range independent.ops {
				if single := independent.ops[k].decimal; single == nil || single.second != nil || ordinary.ops[k].decimal != nil {
					t.Fatal("unexpected decimal binding")
				}
			}
			for _, got := range []*pendingReductions{pair, independent} {
				if got.delta != ordinary.delta || got.peak != ordinary.peak || got.rowPeak != ordinary.rowPeak {
					t.Fatalf("scale %d batch %d: delta/peak/row peak %d/%d/%d, want %d/%d/%d", scale, batch, got.delta, got.peak, got.rowPeak, ordinary.delta, ordinary.peak, ordinary.rowPeak)
				}
			}
			if batch == 3 {
				break
			} // a rejected probe must leave all committed winners intact
			d.n = 7
			pair.commit(nil, d, m)
			independent.commit(nil, d, m)
			ordinary.commit(nil, d, m)
		}
		for _, result := range []*pendingReductions{pair, independent} {
			for k := range result.ops {
				if result.ops[k].committed != nil {
					t.Fatal("typed extrema allocated a generic winner vector")
				}
				for i := range d.n {
					got, want := result.ops[k].groupValue(i), ordinary.ops[k].groupValue(i)
					if got.IsNull() != want.IsNull() || !got.IsNull() && got.decimal().String() != want.decimal().String() {
						t.Fatalf("scale %d group %d winner %d: %v, want %v", scale, i, k, got, want)
					}
				}
			}
		}
	}
}

// The first logical addition fits. The second reaches the ceiling,
// so the attempt must stop before expanding the shared coefficient.
func TestTypedDecimalSharedSlotLimit(t *testing.T) {
	m := newMeter()
	m.Limit = 500 * costs.DecimalWork
	a := newAcc(planAvg)
	err := a.addSlot(signedWords(-1), -1000, decimalWorkCost(1), m)
	if cancelCode(t, err) != "54P01" || a.count != 0 || a.sumDec != (decimalSum{}) || m.Accrued != m.Limit {
		t.Fatalf("shared addition: %v, count %d, cost %d", err, a.count, m.Accrued)
	}
}
