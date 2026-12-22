package jed

import "testing"

// Check the physical result columns as well as comparing values and cost
// with the independent row fold. Each written copy is still addressable.
func TestLeafGroupAggregateReuse(t *testing.T) {
	s := laneSession(t, "reuse.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY,k i32,v i32,w numeric(28,3),label text,x f64)",
		"INSERT INTO r SELECT g,g%521,CASE WHEN g%521=7 OR g%13=0 THEN NULL ELSE g%99-53 END,CASE WHEN g%521=3 THEN NULL ELSE (g-700)::numeric*1234567890123456.123 END,CASE WHEN g%521=4 THEN NULL ELSE '東京/label/'||g::text END,g%7 FROM generate_series(1,2111) g",
	})
	for _, src := range []string{"r", "(SELECT k,v,w,label,x FROM r) t", "c"} {
		q := "SELECT k,avg(v) AS a,avg(v),sum(w),sum(w),min(label),min(label),max(w),max(w),sum(x),sum(x),count(*),count(*) FROM " + src + " GROUP BY k HAVING avg(v)>-100 OR avg(v) IS NULL ORDER BY a NULLS FIRST,k LIMIT 17"
		if src == "c" {
			q = "WITH c AS MATERIALIZED (SELECT k,v,w,label,x FROM r) " + q
		}
		before := s.engine.session.lane.typed.groupResults
		laneCheck(t, s, q)
		if src == "c" {
			// A WITH cursor owns only the materialized output.
			if s.engine.session.lane.typed.groupResults == before {
				t.Fatal("missing typed CTE group results")
			}
			continue
		}
		cur, err := s.queryValues(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !cur.Next() {
			t.Fatalf("%s: %v", src, cur.Err())
		}
		c := cur.cursor.(*bufferedScanCursor)
		if c.em.typed == nil {
			t.Fatalf("%s: missing typed result", src)
		}
		for _, b := range c.em.typed.source.blocks {
			cols := b.columns
			if len(cols) != 16 || cols[1].decimals == nil || cols[1].decimals != cols[2].decimals || cols[1].decimals != cols[13].decimals || cols[1].decimals != cols[14].decimals || cols[1].decimals != cols[15].decimals ||
				cols[3].decimals != cols[4].decimals || cols[5].text != cols[6].text || &cols[7].i64[0] != &cols[8].i64[0] ||
				&cols[9].f64[0] != &cols[10].f64[0] || &cols[11].i64[0] != &cols[12].i64[0] ||
				cols[1].nulls != cols[2].nulls || cols[1].decimals == cols[3].decimals {
				t.Fatalf("%s: expected shared aggregate slots across SELECT, HAVING and ORDER BY (%d columns)", src, len(cols))
			}
		}
		if err := cur.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		"SELECT k,avg(v*2),avg(v*2),avg(v+2),sum(v),sum(v),min(v),max(v) FROM r GROUP BY k ORDER BY avg(v*2) DESC,k",
		"SELECT k%7,avg(w),avg(w),min(label),min(label),count(v),count(v) FROM r GROUP BY k%7 ORDER BY 1",
		"SELECT k,sum(w),avg(w),sum(w),max(label),max(label),min(w),min(w),avg(x),avg(x) FROM r GROUP BY k ORDER BY sum(w),k LIMIT 19",
	} {
		for _, budget := range []int{1, 128 * 1024, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
	}
	const sql = "SELECT k,avg(w),avg(w),min(label),min(label) FROM r GROUP BY k HAVING avg(w)>0 ORDER BY avg(w),k LIMIT 10"
	laneCheckUnderBudgets(t, s, sql)
	laneSweepMaxCost(t, s, sql, 18571)
}

// One projected AVG and one introduced by ORDER BY both owe memory,
// including the decoration and its sort copy.
func TestLeafGroupReuseSpill(t *testing.T) {
	const n = 521
	s := laneSession(t, "reuse_spill.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32)",
		"INSERT INTO r SELECT g,g FROM generate_series(100,620) g",
	})
	checkGroupSpill(t, s, "SELECT k,avg(k) AS a FROM r GROUP BY k ORDER BY a,k,k,k,k,k LIMIT 7", n*int(memoryRow+10*memoryValue+4*5*memoryDecimalGroup))
}

// A packed prefix can retire to ordinary rows between any two batches.
// Mutating either restored float total must leave the other one alone.
func TestLeafGroupReuseReplay(t *testing.T) {
	x := &rExpr{kind: reColumn, index: 1}
	specs := []aggSpec{
		{plan: planAvgFloat64, operand: x},
		{plan: planSumFloat64, operand: x},
		{plan: planAvgFloat64, operand: x},
	}
	reuse := sharedAggregates(specs, nil, newMeter(), true)
	if reuse.duplicate(1) || !reuse.duplicate(2) || reuse.extra(0) != 1 {
		t.Fatalf("incorrect bindings %v", reuse)
	}
	a := newAccsForSpecs(specs, zoneRef{})
	a[0].floatSum.addNumber(5)
	reuse.restore(a)
	a[2].floatSum.addNumber(3)
	if a[0].floatSum.total != 5 || a[2].floatSum.total != 8 || a[1].floatSum.total != 0 {
		t.Fatal("restored aggregates share mutable state")
	}
}

// A SUM before AVG must import the true count from the row prefix.
// Check the shared vector, separate result slots and replay state.
func TestLeafGroupReuseExactPrefix(t *testing.T) {
	x := &rExpr{kind: reColumn, index: 1}
	specs := []aggSpec{{plan: planSumDecimal, operand: x}, {plan: planSumDecimal, operand: x}, {plan: planAvg, operand: x}, {plan: planAvg, operand: x}}
	m := newMeter()
	p := groupFold{specs: specs, types: []colType{{Scalar: scalarInt32}, {Scalar: scalarInt64}}, reuse: sharedAggregates(specs, nil, m, true)}
	a := newAccsForSpecs(specs, zoneRef{})
	for _, v := range []int64{2, 7, -1} {
		for _, op := range a {
			if err := op.fold(IntValue(v), m); err != nil {
				t.Fatal(err)
			}
		}
	}
	groups := []laneGroup{{key: IntValue(1), accs: a}}
	p.startDense(groups, []paxRegion{{width: 4}, {width: 8}})
	d := p.dense
	op := d.liveResults[2].decimal
	if len(d.columns) != 1 || len(d.columns[0].decimals) != 1 || op == nil || d.liveResults[0].decimal != op || op.extra != 3 || !p.reuse.duplicate(1) || p.reuse.duplicate(0) || !p.reuse.duplicate(3) {
		t.Fatalf("expected one total and two results, got %v", p.reuse)
	}
	total := op.stats.at(0)
	if total.count != 3 {
		t.Fatalf("prefix count %d", total.count)
	}
	if err := total.sum.addSlot(signedWords(4), 0, decimalWorkCost(op.extra), m); err != nil {
		t.Fatal(err)
	}
	total.count++
	if err := p.mergeDense(0, &groups[0], a, m); err != nil {
		t.Fatal(err)
	}
	for i, acc := range a {
		if acc.sumDec.decimal().String() != "12" || (i < 2 && !acc.seen) || (i >= 2 && acc.count != 4) {
			t.Fatalf("bad restored slot %d", i)
		}
	}
	if err := a[0].fold(IntValue(1), m); err != nil {
		t.Fatal(err)
	}
	if a[2].sumDec.decimal().String() != "12" {
		t.Fatal("restored AVG changed with SUM")
	}
}

func TestLeafReuseExactTotals(t *testing.T) {
	s := laneSession(t, "total.jed", []string{
		"CREATE TABLE totals(id i32 PRIMARY KEY,k i32,v i64,d numeric(32,4),n i32)",
		"INSERT INTO totals SELECT g,g%271,CASE WHEN g%271=0 THEN NULL ELSE (g-450)::i64*1000000000000000 END,CASE WHEN g%271=17 OR g%23=0 THEN NULL ELSE (g-700)::numeric*1234567890123456789.4321 END,g-501 FROM generate_series(1,2121) g",
	})
	for _, src := range []string{"totals", "(SELECT k,v,d,n FROM totals) r", "c"} {
		with := ""
		if src == "c" {
			with = "WITH c AS MATERIALIZED (SELECT k,v,d,n FROM totals) "
		}
		for _, projection := range []string{
			"sum(d),sum(d),avg(d),avg(d),avg(v),sum(v),sum(n),avg(n)",
			"sum(d*n),avg(d*n),sum(v),max(v),avg(v),min(d),sum(d),avg(d)",
			"count(d),avg(d),count(*),count(v),avg(v),count(n),avg(n),count(d)",
			"avg(d*n),count(d*n),min(d),sum(d),count(d),avg(d)",
		} {
			s.setWorkMemRaw(defaultWorkMem)
			laneCheck(t, s, with+"SELECT "+projection+" FROM "+src)
			q := with + "SELECT k," + projection + " FROM " + src + " GROUP BY k HAVING avg(v)>0 OR avg(v) IS NULL ORDER BY sum(d),k LIMIT 21"
			for _, budget := range []int{defaultWorkMem, 96 * 1024, 1} {
				s.setWorkMemRaw(budget)
				laneCheck(t, s, q)
			}
		}
	}
	s.setWorkMemRaw(defaultWorkMem)
	for _, q := range []string{
		"SELECT sum(v),avg(v),min(v),max(v) FROM totals WHERE v>0",
		"SELECT count(d),avg(d) FROM totals",
		"SELECT k,count(d),avg(d),count(*) FROM totals GROUP BY k HAVING count(d)>0 ORDER BY count(d),k LIMIT 7",
		"SELECT k,avg(d),sum(d),avg(d) FROM totals GROUP BY k ORDER BY sum(d),k LIMIT 7",
	} {
		laneCheck(t, s, q)
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 13001)
	}
}

// A decimal COUNT normally requires a second input reader and pending
// map. Its AVG supplies the count without another prefix charge.
func TestLeafGroupReuseAverageCount(t *testing.T) {
	x := &rExpr{kind: reColumn, index: 1}
	types := []colType{{Scalar: scalarInt32}, {Scalar: scalarDecimal, DecSlot: 16, DecScale: 4}}
	specs := []aggSpec{
		{plan: planCount, operand: x},
		{plan: planCountStar},
		{plan: planSumDecimal, operand: x},
		{plan: planAvg, operand: x},
		{plan: planCount, operand: x},
		{plan: planAvg, operand: x},
		{plan: planCount, operand: &rExpr{kind: reColumn}},
	}
	plan := &selectPlan{aggSpecs: specs, relMasks: [][]bool{{true, true}}}
	for _, grouped := range []bool{false, true} {
		fold, ok := compileRangeFold(plan, types, nil, nil)
		if !ok || fold.extrema == nil {
			t.Fatal("expected pending decimal counts")
		}
		m := newMeter()
		m.Limit = 1 << 40
		reuse := sharedAggregates(specs, nil, m, grouped)
		if !reuse.skipFold(0) || !reuse.skipFold(4) || reuse.skipFold(1) || reuse.skipFold(6) || reuse.extra(3) != 2 {
			t.Fatalf("unexpected sharing %v", reuse)
		}
		a := newAccsForSpecs(specs, zoneRef{})
		if grouped {
			p := groupFold{specs: specs, types: types, reuse: reuse, extrema: fold.extrema}
			p.startDense(nil, []paxRegion{{width: 4}, {width: 16}})
			results := p.dense.liveResults
			if p.extrema != nil || results[0].decimal == nil || results[0].decimal != results[3].decimal || !reuse.duplicate(4) {
				t.Fatal("grouped COUNT retained a separate reduction")
			}
		} else if fold.bindMulti(a, reuse).extrema != nil {
			t.Fatal("whole-table COUNT retained a separate reduction")
		}
		a[3].count = 7
		a[1].count = 11
		reuse.restore(a)
		if a[0].count != 7 || a[4].count != 7 || a[1].count != 11 || a[6].count != 0 {
			t.Fatal("wrong count after replay")
		}
	}
}

// Check the accepted attempt itself. Matching the row outcome alone
// would also pass if every metered fold silently fell back to rows.
func TestLeafDecimalReuseCeiling(t *testing.T) {
	s := laneSession(t, "metered.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,d numeric(38,0),v i64,n i32)",
		"INSERT INTO r SELECT g,g%257,CASE WHEN g%257=7 OR g%17=0 THEN NULL WHEN g<1300 THEN 99999999999999999999999999999999999999 ELSE -99999999999999999999999999999999999999 END,(g-700)::i64*1000000000000000,g%23 FROM generate_series(1,1750) g",
	})
	const grouped = "SELECT k,count(d),sum(d),avg(d),sum(d),avg(d) FROM r GROUP BY k HAVING avg(d)>0 OR count(d)=0 ORDER BY avg(d) NULLS FIRST,k LIMIT 13"
	tools := s.engine.session.lane
	top := laneRowPathSpend(s, grouped)
	for _, lifetime := range []bool{false, true} {
		if lifetime {
			s.setLifetimeMaxCostRaw(s.LifetimeCost() + top + 1)
		} else {
			s.setMaxCostRaw(top + 1)
		}
		before := tools.fallbacks
		cur, err := s.queryValues(grouped, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !cur.Next() {
			t.Fatalf("missing group: %v", cur.Err())
		}
		em := cur.cursor.(*bufferedScanCursor).em
		if em.typed == nil || tools.fallbacks != before {
			t.Fatal("expected accepted typed group results")
		}
		for _, b := range em.typed.source.blocks {
			c := b.columns
			if c[2].decimals == nil || c[3].decimals == nil || c[2].decimals == c[3].decimals || c[2].decimals != c[4].decimals || c[3].decimals != c[5].decimals {
				t.Fatal("expected distinct shared SUM and AVG columns")
			}
		}
		for cur.Next() {
		}
		if err := cur.Err(); err != nil {
			t.Fatal(err)
		}
		if err := cur.Close(); err != nil {
			t.Fatal(err)
		}
		s.setMaxCostRaw(0)
		s.setLifetimeMaxCostRaw(0)
	}

	// Cross the 128-bit boundary in both directions. Include a computed
	// operand, a widened total, and a checked narrow sum alongside AVG.
	for _, q := range []string{
		grouped,
		"SELECT count(d),avg(d),sum(d),sum(d),avg(d),count(n),avg(n),sum(n) FROM r WHERE n>1",
		"SELECT sum(v),count(v),avg(v),sum(v),avg(v) FROM r WHERE v>0",
		"SELECT k,sum(n*1.012345),avg(n*1.012345),count(n*1.012345),avg(v),sum(v) FROM r GROUP BY k ORDER BY sum(v),k LIMIT 9",
	} {
		laneSweepMaxCost(t, s, q, laneRowPathSpend(s, q)/11+1)
	}
	laneSweepLifetime(t, s, grouped, top/7+1)
	for _, budget := range []int{96 * 1024, 1} {
		s.setWorkMemRaw(budget)
		s.setMaxCostRaw(laneRowPathSpend(s, grouped) + 1)
		laneMatchesRowPath(t, s, grouped, "metered spill")
		s.setMaxCostRaw(0)
	}
}
