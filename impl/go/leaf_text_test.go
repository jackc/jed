package jed

import (
	"encoding/binary"
	"strconv"
	"sync"
	"testing"
)

func TestLeafTextValidation(t *testing.T) {
	for _, dict := range []bool{false, true} {
		types := []colType{{Scalar: scalarText}}
		rows := make([]storedRow, 120)
		keys := make([][]byte, len(rows))
		for i := range rows {
			keys[i] = []byte{byte(i)}
			v := TextValue("東京駅")
			switch {
			case i%11 == 0:
				v = NullValue()
			case i%7 == 0:
				v = TextValue("")
			case !dict && i > 1:
				v = TextValue(strconv.Itoa(i))
			}
			rows[i] = storedRow{v}
		}
		const ps = 8192
		var ovf []dirtyPage
		payload, err := encodeLeafPAX(types, 0, keys, rows, plainSealer(ps), func() uint32 { panic("overflow") }, &ovf, &chainSource{}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		load := func() *paxLeaf {
			node, err := decodeLeafNode(makePage(ps, pageLeaf, uint32(len(rows)), 0, payload), plainRef(2), types, nil, sharedLeafBlock)
			if err != nil {
				t.Fatal(err)
			}
			return node.packed.dirs
		}
		leaf := load()
		r := &leaf.regions[0]
		if (r.codes != nil) != dict || r.textState != textUnchecked {
			t.Fatalf("wanted dict=%t and unchecked state", dict)
		}
		null := leafBytes{atom: &spanAtom{kind: atomNullTest}}
		if !null.bind(r, leaf.dw) || r.textState != textUnchecked {
			t.Fatal("NULL test established text validity")
		}
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Go(func() {
				k := []byte("東京駅")
				if i%2 != 0 {
					k = []byte("東京")
				}
				p := leafBytes{atom: &spanAtom{kind: atomBytesEq, text: true, k: k}}
				if !p.bind(r, leaf.dw) || !inlineTextRegion(r, leaf.dw) {
					t.Error("valid text declined")
					return
				}
				var match byteTestResult
				if dict {
					match = p.dict[r.codes[1]]
				} else {
					match = p.at(r, 1)
				}
				if match.yes != (i%2 == 0) {
					t.Error("predicate reused another reader's matches")
				}
			})
		}
		wg.Wait()
		if r.textState != textInlineValid || load().regions[0].textState != textUnchecked {
			t.Fatal("text validation must belong to one resident region")
		}
	}

	// Joining these payloads would yield valid UTF-8. Neither value is valid.
	r := paxRegion{textState: textUnchecked, packed: []byte{0, 2, 0, 4}, body: []byte{tagInlineBare, 0xc3, tagInlineBare, 0xa9}}
	raw := leafBytes{atom: &spanAtom{kind: atomBytesEq}}
	if !raw.bind(&r, 2) || r.textState != textUnchecked || inlineTextRegion(&r, 2) || r.textState != textNeedsRecords {
		t.Fatal("text validity must be checked per value, independently of raw bytes")
	}
	if inlineTextRegion(&r, 2) || !raw.bind(&r, 2) {
		t.Fatal("only text readers should decline malformed UTF-8")
	}
}

func TestLeafTextBinding(t *testing.T) {
	types := []colType{{Scalar: scalarText}, {Scalar: scalarInt32}}
	filter := &rExpr{kind: reCompare, op: opEq, lhs: &rExpr{kind: reConstText, cText: "hi"}, rhs: &rExpr{kind: reColumn}}
	plan := &selectPlan{filter: filter, relMasks: [][]bool{{true, true}}, aggSpecs: []aggSpec{{plan: planSumInt, operand: &rExpr{kind: reColumn, index: 1}}}}
	fold, ok := compileRangeFold(plan, types, []int{0}, nil)
	if !ok || fold.selection.mode != leafMulti || fold.logic == nil {
		t.Fatal("text predicate did not feed the shared selection")
	}
	l := &paxLeaf{dw: 4, regions: make([]paxRegion, 2)}
	r := &l.regions[0]
	// Same codes, different dictionaries on successive pages.
	r.codes = []byte{0, 1, 0, 1}
	r.packed = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 3), 3)
	for i, s := range []string{"hi", "ho"} {
		r.body = append([]byte{tagInlineBare}, s...)
		if !fold.bindFilter(l) {
			t.Fatal("ordinary dictionary declined")
		}
		var match [32]byte
		n, _, ok := fold.selectRows(l, 0, 4, &match)
		if !ok || n != 2-2*i {
			t.Fatalf("stale dictionary, got %d matches", n)
		}
	}
	for _, span := range [][]byte{
		{0},
		{0, 0},
		{0, 2, 'h', 'i'},
		{tagInlineBare, 0xff},
		{1},
		{2},
		{3},
	} {
		r.body = span
		r.packed = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, uint32(len(span))), uint32(len(span)))
		if fold.bindFilter(l) {
			t.Fatalf("accepted unsupported span %x", span)
		}
	}
	r.lazy = &lazyRegion{}
	if fold.bindFilter(l) {
		t.Fatal("accepted lazy region")
	}
}

func TestLeafTextCeilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "text.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, s text, k i32, v i32)",
		"INSERT INTO r SELECT g, CASE WHEN g%7 = 0 THEN NULL WHEN g%3 = 0 THEN '東京' ELSE 'café' END, (g%67)*4096, CASE WHEN g%5=0 THEN NULL ELSE g-1000 END FROM generate_series(1,2001) AS g",
	})
	sql := "SELECT count(*), sum(v), min(v), max(k) FROM r WHERE s = '東京' AND (v > 10 OR v IS NULL)"
	laneSweepMaxCost(t, s, sql, 653)
	laneSweepLifetime(t, s, sql, 1231)
	bounds := "SELECT count(*), sum(v) FROM r WHERE 'café' <= s AND s < '東京'"
	laneSweepMaxCost(t, s, bounds, 857)
	laneSweepLifetime(t, s, bounds, 1327)
	laneSweepMaxCost(t, s, "SELECT sum(v), min(k), max(v) FROM r WHERE s >= 'café' AND (s NOT LIKE '東%' OR v < 0)", 967)
	laneSweepLifetime(t, s, "SELECT count(*), sum(v) FROM r WHERE s LIKE 'caf%' OR '東京' <= s", 1231)
	grouped := "SELECT k, count(v), sum(v), min(v), max(v) FROM r WHERE NOT (s <> 'café' AND v >= 0) OR s IS NULL GROUP BY k ORDER BY k"
	laneSweepMaxCost(t, s, grouped, 1373)
	laneCheckUnderBudgets(t, s, grouped)
}

// Compare compiled literal fragments against the ordinary matcher, including
// literal wildcards and the boundary between escapes and the suffix.
func TestLeafTextPrefix(t *testing.T) {
	col := &rExpr{kind: reColumn}
	types := []colType{{Scalar: scalarText}}
	bind := func(e *rExpr) *leafPredicate {
		var bound int64
		return new(typedExpressions).predicate(e, types, []bool{true}, nil, true, &bound)
	}
	like := func(pattern string) *rExpr {
		return &rExpr{kind: reLike, lhs: col, rhs: &rExpr{kind: reConstText, cText: pattern}}
	}
	for _, pattern := range []string{
		"%", "abc%%", `a\%%`, `a\_%`, `a\\%`, `\東%`, `東\%\_%%`, "😀%",
		"%b%", "%%京%%", `%\%%`, `%\_%`, `%\\%`, "%😀%", "%%",
	} {
		e := like(pattern)
		for _, e.negated = range []bool{false, true} {
			p := bind(e)
			wantKind := atomLikePrefix
			if len(pattern) > 1 && pattern[0] == '%' {
				wantKind = atomLikeContains
			}
			if p == nil || p.bytes == nil || p.bytes.atom.kind != wantKind {
				t.Fatalf("declined fragment %q", pattern)
			}
			for _, s := range []string{"", "a", "abc", "abcd", "a%z", "a_", `a\b`, "東京", "東%_", "😀x"} {
				want, err := likeMatch(s, pattern)
				got := p.bytes.compare([]byte(s), false)
				if err != nil || got.yes != (want != e.negated) || got.no == got.yes || got.extra != 0 {
					t.Fatalf("prefix %q, subject %q, negated %v: got %+v, matcher %v, %v", pattern, s, e.negated, got, want, err)
				}
			}
		}
	}
	for _, pattern := range []string{"", "literal", `a\%`, `a\`, `%\%`, "a_b%", "a%b%", "%_", "a%_%"} {
		if bind(like(pattern)) != nil {
			t.Fatalf("accepted non-prefix %q", pattern)
		}
	}
	e := like("A%")
	e.insensitive = true
	if bind(e) != nil {
		t.Fatal("ILIKE requires case folding")
	}
	e = &rExpr{kind: reCompare, op: opLt, lhs: col, rhs: &rExpr{kind: reConstText, cText: "z"}, collation: &compiledCollation{}}
	if bind(e) != nil || compileSpanAtom(e, types, []bool{true}, nil) != nil {
		t.Fatal("collated ordering requires a sort key")
	}
}

// Both extrema and COUNT borrow a single dictionary column. Winning
// strings must outlive the page and retain the scan-order comparison cost.
func TestLeafTextExtremaBinding(t *testing.T) {
	types := []colType{{Scalar: scalarText}}
	col := &rExpr{kind: reColumn}
	plan := &selectPlan{aggSpecs: []aggSpec{
		{plan: planMin, operand: col}, {plan: planMax, operand: col}, {plan: planCount, operand: col},
	}}
	f, ok := compileRangeFold(plan, types, []int{0}, nil)
	if !ok || f.extrema == nil || len(f.extrema.source.inputs) != 1 {
		t.Fatal("missing shared text input")
	}
	r := paxRegion{packed: binary.BigEndian.AppendUint32(nil, 0), codes: []byte{1, 2, 0, 3, 2, 4}}
	for _, s := range []string{"café", "東京", "apple", ""} {
		r.body = append(r.body, tagInlineBare)
		r.body = append(r.body, s...)
		r.packed = binary.BigEndian.AppendUint32(r.packed, uint32(len(r.body)))
	}
	l := paxLeaf{dw: 4, n: len(r.codes), regions: []paxRegion{r}}
	accs := newAccsForSpecs(plan.aggSpecs, zoneRef{})
	fold := f.multi(accs)
	m := newMeter()
	if !fold.eligible(&l) {
		t.Fatal("dictionary leaf declined")
	}
	if n, kept, err := fold.fold(&l, 0, l.n, m); err != nil || n != l.n || kept != l.n {
		t.Fatalf("folded %d rows, kept %d: %v", n, kept, err)
	}
	clear(r.body)
	if !accs[0].hasCur || accs[0].cur.str() != "" || accs[1].cur.str() != "東京" || accs[2].count != 5 || m.Accrued != 8*costs.VarlenCompare {
		t.Fatalf("min %v max %v count %d cost %d", accs[0].cur, accs[1].cur, accs[2].count, m.Accrued)
	}
	plan.aggSpecs[0].collation = &compiledCollation{}
	if _, ok := compileRangeFold(plan, types, []int{0}, nil); ok {
		t.Fatal("collated minimum requires a sort key")
	}
}
