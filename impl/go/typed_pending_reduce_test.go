package jed

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPendingGroupPositions(t *testing.T) {
	const stride = 2 * typedBatchRows
	all := [4]uint64{^uint64(0), ^uint64(0), ^uint64(0), ^uint64(0)}
	// Every ordinal starts in the same bucket. Exercise all 256
	// positions, including the last one, without allocating group state.
	d := &denseGroups{n: math.MaxInt}
	for row := range typedBatchRows {
		d.ids[row] = math.MaxInt - (row+1)*stride
	}
	var probe pendingReductions
	if allocs := testing.AllocsPerRun(10, func() {
		probe.prepare(all, nil, d)
	}); allocs != 0 {
		t.Fatalf("temporary ordinal index allocated %v times", allocs)
	}
	if probe.n != typedBatchRows || probe.ids != d.ids {
		t.Fatal("colliding ordinals lost their first-seen positions")
	}

	// Revisit both old and provisional groups through collisions.
	// Only the first appearance of each new group charges its entry.
	d.n = 8 * stride
	var input batchColumn
	input.init(layoutVarbytes)
	probe.add(0, 0, planCount)
	op := &probe.ops[0]
	op.computed = &input
	op.committed = op.committed.grow(d.n)
	probe.entries[0], probe.entries[1] = 11, 19
	ids := [...]int{0, d.n, stride, d.n + 1, 1, 2 * stride}
	want := make(map[int]int64)
	for batch := range 2 {
		active := all
		for row := range typedBatchRows {
			id := ids[(row+batch)%len(ids)]
			d.ids[row] = id
			if row%7 == 0 {
				active[row/64] &^= 1 << (63 - row%64)
			} else {
				want[id]++
			}
		}
		probe.prepare(active, nil, d)
		charge := int64(0)
		if batch == 0 {
			charge = 30
			d.n += 2
		}
		if probe.n != len(ids) || probe.delta != charge || probe.peak != charge || probe.rowPeak != charge {
			t.Fatalf("batch %d: got %d groups, delta/peaks %d/%d/%d, want %d groups and %d", batch, probe.n, probe.delta, probe.peak, probe.rowPeak, len(ids), charge)
		}
		probe.commit(nil, d, newMeter())
		for _, id := range ids {
			if got := op.committed.at(id).num; got != want[id] {
				t.Fatalf("batch %d group %d: got count %d, want %d", batch, id, got, want[id])
			}
		}
	}
}

// A winner has to survive both reused input scratch and rejected probes.
// Publishing the finished block may borrow the winner, but must not let
// appending to a span overwrite adjacent data.
func TestPendingTextWinnerOwnership(t *testing.T) {
	var input batchColumn
	input.init(layoutVarbytes)
	r := &pendingReductions{ops: []pendingReduction{{plan: planMax, computed: &input}}}
	f := groupFold{extrema: r, dense: &denseGroups{n: 1}}
	f.bindLive([]laneGroup{{accs: []*acc{{plan: planMax, hasCur: true, cur: TextValue("first")}}}})
	op := &r.ops[0]
	if op.committed != nil || op.groupValue(0).str() != "first" {
		t.Fatal("missing native prefix")
	}

	d := f.dense
	m := newMeter()
	for i, s := range []string{"long enough to require an owned buffer", "middle-sized text value", "東京東京東a", "東京東京東b", "鳥"} {
		scratch := []byte(s)
		input.text[0] = scratch
		previous := op.groupValue(0)
		old := op.text.at(0).large
		r.prepare([4]uint64{1 << 63}, nil, d)
		if op.groupValue(0).str() != previous.str() || r.delta != int64(len(s)-len(previous.str())) {
			t.Fatalf("probe %d changed the committed bytes or miscounted the replacement", i)
		}
		r.commit(nil, d, m)
		clear(scratch)
		w := op.text.at(0)
		if got := w.span(); string(got) != s || cap(got) != len(got) || cap(w.large) > 2*len(s) {
			t.Fatalf("winner %d: got %q with capacity %d, retained %d", i, got, cap(got), cap(w.large))
		}
		if i == 1 && &old[0] != &w.large[0] {
			t.Fatal("replacement discarded a suitable buffer")
		}
	}
	if op.text.at(0).large != nil {
		t.Fatal("short winner retained the old buffer")
	}

	// A rejected replacement cannot leak into row replay or typed output.
	input.text[0] = []byte("龍")
	r.prepare([4]uint64{1 << 63}, nil, d)
	cols := make([]batchColumn, 1)
	cols[0].init(layoutVarbytes)
	if err := f.writeDense(0, &laneGroup{}, cols, 0, nil); err != nil {
		t.Fatal(err)
	}
	if got := cols[0].text[0]; string(got) != "鳥" || &got[0] != &op.text.at(0).span()[0] || op.groupValue(0).str() != "鳥" {
		t.Fatal("typed output and row replay must use the committed winner")
	}
}

// Place each UTF-8 sequence across every possible word boundary.
// The shorter span in bytes can be the longer one in code points.
func TestPendingTextWidths(t *testing.T) {
	samples := []string{"", "x", "é", "東", "🦊", "e\u0301", "abcd", "abcde", "🦊🦊", strings.Repeat("a", 128), strings.Repeat("東京🦊", 100)}
	for pad := range 16 {
		for tail := range 8 {
			samples = append(samples, strings.Repeat("x", pad)+"é東🦊"+strings.Repeat("a", tail))
		}
	}
	for _, cur := range samples {
		cached := -1
		count := utf8.RuneCountInString(cur)
		if got := textCodePoints([]byte(cur)); got != count {
			t.Fatalf("width of %.32q = %d, want %d", cur, got, count)
		}
		for _, v := range samples {
			want := min(count, utf8.RuneCountInString(v))
			for _, cache := range []*int{nil, &cached} {
				if got := textCompareWidth([]byte(cur), []byte(v), cache); got != want || cached != -1 && cached != count {
					t.Fatalf("width of %.32q and %.32q = %d, want %d, cached %d", cur, v, got, want, cached)
				}
			}
		}
	}
}

// Compare each probe's exact charge with ordinary row execution. A
// replacement, a tie and a skipped row all affect the next comparison.
func TestPendingTextWidthCharges(t *testing.T) {
	var input batchColumn
	input.init(layoutVarbytes)
	values := []Value{TextValue("東京"), TextValue("abcdefgh"), NullValue(), TextValue("🐈🐈🐈"), TextValue("café"), TextValue("café"), TextValue(""), TextValue("zzzzzzzzzz"), TextValue("🦊"), TextValue("ab"), TextValue("東")}
	for _, plan := range []aggPlan{planMin, planMax} {
		probe := pendingReductions{ops: []pendingReduction{{plan: plan, computed: &input}}}
		got, want := &acc{plan: plan}, &acc{plan: plan}
		m, rows := newMeter(), newMeter()
		for batch := range 3 {
			clear(input.nulls[:])
			var active [4]uint64
			for i := range typedBatchRows {
				v := values[(i+batch)%len(values)]
				input.put(i, v)
				if i%5 == 1 && batch == 0 || i%13 == 7 {
					continue
				}
				active[i/64] |= uint64(1) << (63 - i%64)
				if err := want.fold(v, rows); err != nil {
					t.Fatal(err)
				}
			}
			accs := []*acc{got}
			probe.prepare(active, accs, nil)
			probe.commit(accs, nil, m)
			if got.cur.str() != want.cur.str() || m.Accrued != rows.Accrued {
				t.Fatalf("plan %v batch %d: got %q cost %d, want %q cost %d", plan, batch, got.cur.str(), m.Accrued, want.cur.str(), rows.Accrued)
			}
		}
	}
}

// A four-character tie costs three units per copy. The next candidate
// would replace it, but must not reach the byte comparison at the limit.
func TestPendingTextCeiling(t *testing.T) {
	var input batchColumn
	input.init(layoutVarbytes)
	for i, v := range []string{"東京駅東", "東京駅東", "aaaa", ""} {
		input.put(i, TextValue(v))
	}
	active := [4]uint64{15 << 60}
	for _, grouped := range []bool{false, true} {
		for _, margin := range []int64{0, 1} {
			var groups *groupFold
			accs := []*acc{newAcc(planMin)}
			var pending, extra int64
			if grouped {
				groups = &groupFold{dense: &denseGroups{}}
				pending, extra = 7, 1
			}
			r := pendingReductions{ops: []pendingReduction{{computed: &input, plan: planMin, extra: extra}}}
			want := 6 * costs.VarlenCompare * (1 + extra)
			limit := 11 + pending + want + margin
			m := newMeterWithLimit(limit)
			if grouped {
				// Only the lifetime ceiling blocks the grouped comparison.
				m.Limit += 100
				lifetime := int64(137)
				m.lifetimeTotal, m.lifetimeLimit = &lifetime, lifetime+limit
			}
			m.Charge(11)
			err := r.preparePacked(active, accs, groups, m, pending)
			wantDebit := int64(11)
			if margin == 0 {
				wantDebit = limit
			}
			if m.Accrued != wantDebit || r.cost != want || accs[0].hasCur || r.ops[0].text != nil {
				t.Fatalf("probe changed state or mischarged comparisons: %d, %d", m.Accrued, r.cost)
			}
			if margin == 0 {
				if err == nil || r.ops[0].pending[0] != 1 {
					t.Fatalf("probe passed the first disallowed comparison: %v, winner %d", err, r.ops[0].pending[0])
				}
				continue
			}
			if err != nil || r.ops[0].pending[0] != 4 {
				t.Fatalf("expected empty text to win: %v, winner %d", err, r.ops[0].pending[0])
			}
			var d *denseGroups
			if groups != nil {
				d = groups.dense
				d.n = 1
			}
			r.commit(accs, d, m)
			m.Charge(pending)
			if m.Accrued != limit-1 {
				t.Fatalf("expected one unit left, got %d", limit-m.Accrued)
			}
		}
	}
}

// A successful row replay would hide a disabled native fold. Check the
// shared physical columns as well as comparing errors and exact spend.
func TestLeafTypedExtremaCeiling(t *testing.T) {
	s := laneSession(t, "metered_extrema.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,s text,d numeric(12,2))",
		"INSERT INTO r SELECT g,g%257,CASE WHEN g%257=2 OR g%13=0 THEN NULL WHEN g%17=0 THEN '' WHEN g<800 THEN 'café' WHEN g%3=0 THEN '🍎🍎🍎🍎🍎' ELSE '東京駅東' END,CASE WHEN g%257=3 OR g%19=0 THEN NULL ELSE (g-830)/100.0 END FROM generate_series(1,1750) g",
	})
	const grouped = "SELECT k,min(s),max(s),min(s),max(d),min(d),max(d),sum(d),avg(d),count(d) FROM r GROUP BY k ORDER BY min(s),max(d),k LIMIT 11"
	top := laneRowPathSpend(s, grouped)
	s.setMaxCostRaw(top + 1)
	tools := s.engine.session.lane
	before := tools.fallbacks
	cur, err := s.queryValues(grouped, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cur.Next() {
		t.Fatalf("missing extrema: %v", cur.Err())
	}
	em := cur.cursor.(*bufferedScanCursor).em
	if em.typed == nil || tools.fallbacks != before {
		t.Fatal("expected typed grouped extrema")
	}
	for _, b := range em.typed.source.blocks {
		c := b.columns
		if c[1].text == nil || c[1].text != c[3].text || len(c[4].i64) == 0 || &c[4].i64[0] != &c[6].i64[0] {
			t.Fatal("expected shared text and fixed decimal winners")
		}
	}
	if err := cur.Close(); err != nil {
		t.Fatal(err)
	}
	s.setMaxCostRaw(0)
	const whole = "SELECT min(s),max(s),min(s),min(d),max(d),sum(d) FROM r WHERE k>5"
	for _, q := range []string{
		grouped, whole,
		"SELECT k,min(s||'🍎'),max(s||'🍎'),min(d*k),max(d*k) FROM r WHERE k>9 GROUP BY k HAVING max(s)>'a' ORDER BY min(s||'🍎'),k LIMIT 13",
		"SELECT min(s),max(s) FROM r WHERE 1/(id-1450)=0",
	} {
		laneSweepMaxCost(t, s, q, laneRowPathSpend(s, q)/13+1)
	}
	laneSweepLifetime(t, s, grouped, top/7+1)
	laneSweepLifetime(t, s, whole, laneRowPathSpend(s, whole)/6+1)
	for _, budget := range []int{96 * 1024, 1} {
		s.setWorkMemRaw(budget)
		s.setMaxCostRaw(laneRowPathSpend(s, grouped) + 1)
		laneMatchesRowPath(t, s, grouped, "metered extrema spill")
		s.setMaxCostRaw(0)
	}
}

// SUM grows first, then AVG cancels. Only the query account sees both
// coefficients live at once. Rejecting that probe must preserve the prefix.
func TestPendingDecimalMemory(t *testing.T) {
	var x, y batchColumn
	for _, c := range []*batchColumn{&x, &y} {
		c.initDecimal(&colType{DecSlot: 16})
	}
	const v = 10000000000000000
	x.putWords(0, signedWords(v))
	y.putWords(0, signedWords(-v))
	avg := &acc{plan: planAvg, count: 1}
	m := newMeter()
	if err := avg.sumDec.addSlot(signedWords(v), 0, costs.DecimalWork, m); err != nil {
		t.Fatal(err)
	}
	size := avg.sumDec.groupBytes()
	r := &pendingReductions{}
	r.add(1, 0, planAvg).computed = &y
	r.add(0, 0, planSumDecimal).computed = &x
	d := &denseGroups{n: 1}
	f := groupFold{dense: d, extrema: r, specs: []aggSpec{{plan: planSumDecimal}, {plan: planAvg}}}
	f.bindLive([]laneGroup{{accs: []*acc{{plan: planSumDecimal}, avg}}})
	active := [4]uint64{1 << 63}
	r.prepare(active, nil, d)
	if r.peak != size || r.rowPeak != 0 || r.delta != 0 || r.cost != 2*m.Accrued {
		t.Fatalf("peak %d, row peak %d, delta %d, cost %d", r.peak, r.rowPeak, r.delta, r.cost)
	}
	c := newStateCharge(queryAccount{used: new(int64), limit: size - 1})
	if _, ok := reserveGroupBatch(r, c, true, 0, 0); ok || c.held != 0 {
		t.Fatal("accepted an intermediate overshoot")
	}
	if r.ops[0].total.stats.at(0).count != 0 || r.ops[1].total.stats.at(0).sum != avg.sumDec {
		t.Fatal("rejected batch changed the prefix")
	}
	c.acct.limit = size
	if _, ok := reserveGroupBatch(r, c, true, 0, 0); !ok || c.held != 0 {
		t.Fatal("rejected an exact fit or retained temporary bytes")
	}
	r.commit(nil, d, m)
	if a := r.ops[1].total.stats.at(0); a.count != 2 || a.sum.groupBytes() != 0 {
		t.Fatal("lost cancellation")
	}
	// A newly discovered group reuses the batch-local slot from group zero.
	d.ids[0] = 1
	y.nulls[0] = 0x80
	r.prepare(active, nil, d)
	d.n++
	r.commit(nil, d, m)
	if a := r.ops[0].total.stats.at(1); a.count != 1 || a.sum != avg.sumDec || r.ops[1].total.stats.at(1).count != 0 {
		t.Fatal("scratch leaked across groups")
	}
}

// A negative scale can expand one small coefficient into a wide value.
// Reject at the prefix checkpoint, before allocating its digits.
func TestPendingDecimalMemoryCost(t *testing.T) {
	var x batchColumn
	x.initDecimal(&colType{DecSlot: 8, DecScale: -1000})
	x.putWords(0, signedWords(1))
	r := &pendingReductions{}
	op := r.add(0, 0, planSumDecimal)
	op.computed = &x
	m := newMeterWithLimit(250 * costs.DecimalWork)
	err := r.preparePacked([4]uint64{1 << 63}, nil, &groupFold{dense: &denseGroups{}}, m, 0)
	if err == nil || m.Accrued != m.Limit || op.total.scratch[0].sum.wide != nil {
		t.Fatal("exhausted probe missed the debit or expanded the coefficient")
	}
}

func TestLeafDecimalMemory(t *testing.T) {
	s := laneSession(t, "decimal_memory.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,d numeric(38,0),e numeric(38,0))",
		"INSERT INTO r SELECT g,1,CASE WHEN g=750 THEN 99999999999999999999999999999999999999 END,CASE WHEN g=620 THEN 99999999999999999999999999999999999999 WHEN g=750 THEN -99999999999999999999999999999999999999 END FROM generate_series(1,1100) g",
	})
	const chain = "SELECT k,sum(d),avg(e) FROM (SELECT k,d,e FROM r ORDER BY id) a GROUP BY k"
	const direct = "SELECT k,sum(d),avg(e) FROM r GROUP BY k"
	check := checkPipelineBatches(t, s)
	base := int(laneGroupBaseBytes([]aggSpec{{plan: planSumDecimal}, {plan: planAvg}}, zoneRef{}))
	size := int(10 * memoryDecimalGroup)
	for _, tc := range []struct {
		work, query int
		spill       bool
	}{
		{base + size, 1 << 20, false},
		{base + size - 1, 1 << 20, true},
		{defaultWorkMem, base + 2*size, false},
		{defaultWorkMem, base + 2*size - 1, true},
	} {
		s.setWorkMemRaw(tc.work)
		s.setMaxQueryMemoryBytesRaw(int64(tc.query))
		check(chain, "cost", tc.spill)
		tools := s.engine.session.lane
		h := tools.handovers
		got, _ := laneMeteredOutcome(s, direct)
		if !strings.HasPrefix(got, "cost") || (tools.handovers > h) != tc.spill {
			t.Errorf("direct scan %+v: %s, %d handovers", tc, got, tools.handovers-h)
		}
	}
	const mixed = "SELECT k,sum(d),min(d),avg(id),avg(e),sum(id::i64),max(e),count(d) FROM r GROUP BY k"
	s.setMaxQueryMemoryBytesRaw(0)
	laneCheckUnderBudgets(t, s, mixed)
	s.setMaxQueryMemoryBytesRaw(1 << 20)
	laneSweepMaxCost(t, s, mixed, 3001)
	laneSweepLifetime(t, s, mixed, 10007)
}
