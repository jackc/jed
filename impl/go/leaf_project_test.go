package jed

import (
	"encoding/binary"
	"testing"
)

// Reusing a page after a gather must leave both copies of each text
// column intact. Dictionary entries include NULL and present empty text.
func TestLeafTypedBareOwnership(t *testing.T) {
	text := colType{Scalar: scalarText}
	r := paxRegion{
		packed: []byte{0, 0, 0, 1, 0, 3},
		body:   []byte{tagInlineBare, tagInlineBare, 'x'},
		codes:  []byte{2, 0, 1, 2},
	}
	pk := &packedLeaf{colTypes: []colType{text}, dirs: &paxLeaf{dw: 2, regions: []paxRegion{r}}}
	dest := &typedRelation{types: []colType{text, text}}
	g := projectionLanes{gather: []int{0}}
	g.initOwned(dest, []int{0, 0}, 1)
	if !g.accepts(pk) {
		t.Fatal("declined inline dictionary")
	}
	g.appendPacked(pk.dirs, 0)
	g.appendPackedRange(pk.dirs, 1, len(r.codes))
	g.owned.publish()
	clear(r.body)
	for _, c := range dest.blocks[0].columns {
		if string(c.textAt(0)) != "x" || !c.missing(1) || c.missing(2) || c.textAt(2) == nil || len(c.textAt(2)) != 0 || string(c.textAt(3)) != "x" {
			t.Fatalf("lost owned spans %q, NULL mask %x", [][]byte{c.textAt(0), c.textAt(1), c.textAt(2), c.textAt(3)}, c.nulls)
		}
	}
	cols := dest.blocks[0].columns
	if &cols[0].textAt(0)[0] != &cols[1].textAt(0)[0] || &cols[0].textAt(3)[0] != &cols[1].textAt(3)[0] {
		t.Fatal("aliases copied their payload twice")
	}
	if got := g.keyBytes(); got != 4*memoryValue+2 {
		t.Fatalf("distinct gather charged %d bytes", got)
	}
}

// Mix individual matches with unrelated runs. A full-word read at either
// end must not leak into the next append, even across a block boundary.
func TestLeafTypedPackedRanges(t *testing.T) {
	flag := colType{Scalar: scalarBool}
	r := paxRegion{width: 1, isBits: true, packed: make([]byte, 37), bitmap: make([]byte, 37)}
	for i := range r.packed {
		r.packed[i] = byte(197*i + 57)
		r.bitmap[i] = byte(13*i + 111)
	}
	l := &paxLeaf{regions: []paxRegion{r}}
	dest := &typedRelation{types: []colType{flag, flag}}
	g := projectionLanes{gather: []int{0}}
	g.initOwned(dest, []int{0, 0}, 1)
	var want []int
	for offset := range 64 {
		g.appendPacked(l, offset)
		want = append(want, offset)
		first, n := 39-offset%40, 2*offset+1
		g.appendPackedRange(l, first, first+n)
		for i := range n {
			want = append(want, first+i)
		}
	}
	g.owned.publish()
	if dest.n != len(want) {
		t.Fatalf("got %d rows, want %d", dest.n, len(want))
	}
	for _, b := range dest.blocks {
		shared := b.columns[0].truth == b.columns[1].truth
		if shared != (b.rows == typedBatchRows) {
			t.Fatalf("block with %d rows shares alias payload: %t", b.rows, shared)
		}
	}
	for i, src := range want {
		at := i % typedBatchRows
		for j, c := range dest.blocks[i/typedBatchRows].columns {
			if c.missing(at) != l.isNull(0, src) || !c.missing(at) && c.bit(at) != uint64(r.bit(src)) {
				t.Fatalf("row %d, alias %d differs from source %d", i, j, src)
			}
		}
	}
}

// The corpus sorts unordered SELECT results. Here check physical order,
// a declined batch and an output error partway through a selection.
func TestLeafProjectGather(t *testing.T) {
	const first, end = 7, 263
	types := []colType{{Scalar: scalarInt32}, {Scalar: scalarText}}
	filter := &rExpr{kind: reCompare, op: opGe, lhs: &rExpr{kind: reColumn}, rhs: &rExpr{kind: reConstInt, cInt: 11}}
	plan := &selectPlan{filter: filter, relMasks: [][]bool{{true, true}}}
	p := compileLeafProjection(plan, types, []int{1}, nil)
	k := paxRegion{width: 4, bitmap: make([]byte, (end+7)/8)}
	var s paxRegion
	for i := range end {
		k.body = binary.BigEndian.AppendUint32(k.body, uint32(i)^1<<31)
		if i%8 == 0 {
			k.bitmap[i/8] |= 0x80
		}
		s.body = append(s.body, tagInlineBare, byte('a'+i%26))
		s.packed = binary.BigEndian.AppendUint16(s.packed, uint16(len(s.body)))
	}
	n := &pnode{packed: &packedLeaf{colTypes: types, dirs: &paxLeaf{dw: 2, regions: []paxRegion{k, s}}}}
	if p == nil || p.bind(nil) || !p.bind(n.packed) {
		t.Fatal("expected only the packed leaf to bind")
	}
	// An overflow tag on a rejected row must still decline the leaf.
	s.body[2*8] = tagExternal
	if p.bind(n.packed) {
		t.Fatal("ignored storage units on a rejected row")
	}
	s.body[2*8] = tagInlineBare
	s.body[2*8+1] = 0xff // a non-survivor must never be decoded
	if !p.bind(n.packed) {
		t.Fatal("declined an inline output column")
	}
	g := projectionLanes{cols: make([][]Value, 2), gather: []int{0, 1}}
	m := newMeterWithLimit(256 * p.selection.charge)
	if done, err := p.gatherBatch(n, first, end, &g, m); err != nil || done != 0 || m.Accrued != 0 || g.rows != 0 {
		t.Fatalf("decline advanced the batch: %d rows, %d cost, %v", done, m.Accrued, err)
	}
	m = newMeter()
	if done, err := p.gatherBatch(n, first, end, &g, m); err != nil || done != 256 || m.Accrued != 256*p.selection.charge {
		t.Fatalf("gather: %d rows, %d cost, %v", done, m.Accrued, err)
	}
	j := 0
	for i := 11; i < end; i++ {
		if i%8 == 0 {
			continue
		}
		if j >= g.rows || g.cols[0][j].num != int64(i) || g.cols[1][j].str() != string(s.body[2*i+1:2*i+2]) {
			t.Fatalf("row %d out of order at %d", i, j)
		}
		j++
	}
	if j != g.rows {
		t.Fatalf("got %d survivors, want %d", g.rows, j)
	}
	const bad = 129
	s.body[2*bad+1] = 0xff
	m = newMeter()
	done, err := p.gatherBatch(n, first, end, &g, m)
	if err == nil || done != bad-first+1 || m.Accrued != int64(done)*p.selection.charge {
		t.Fatalf("failed output: %d rows, %d cost, %v", done, m.Accrued, err)
	}
}

func TestLeafProjectBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "projection.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, s text, v i32, note text)",
		"INSERT INTO r SELECT g, CASE WHEN g%7=0 THEN NULL ELSE g%101 END, CASE WHEN g%11=0 THEN NULL WHEN g%3=0 THEN '東京' ELSE 'café' END, CASE WHEN g%5=0 THEN NULL ELSE g-500 END, 'v' || (g%19)::text FROM generate_series(1,1301) g",
		"UPDATE r SET k = 2000000000 WHERE id = 256",
		"UPDATE r SET note = repeat('x',30000) WHERE id = 1022",
	})
	for _, sql := range []string{
		"SELECT note, k, v, note FROM r WHERE k >= 90",
		"SELECT id, s, v, s FROM r WHERE (s LIKE '東%' OR k IS NULL) AND v > 0",
		"SELECT note, id, s FROM r WHERE id >= 31 AND id < 1211 AND NOT (s < '東京' AND k = 9)",
		"SELECT k, note FROM r WHERE k = 0 OR 100 / k > 1",
	} {
		laneCheck(t, s, sql)
		laneSweepMaxCost(t, s, sql, 499)
		laneCheckUnderBudgets(t, s, sql)
	}
	// A completed empty gather has no projection left to guard. An
	// earlier checkpoint still stops a scan with a small budget.
	const empty = "SELECT s FROM r WHERE k < 0"
	laneCheck(t, s, empty)
	laneCheckUnderBudgets(t, s, empty)
	s.setMaxCostRaw(laneRowPathSpend(s, empty) - 1)
	if out, err := queryOutcome(s, empty, nil); err != nil || len(out.Rows) != 0 {
		t.Fatalf("empty gather: %v, %v", out.Rows, err)
	}
	s.setMaxCostRaw(100)
	if _, err := queryOutcome(s, empty, nil); !executionStopped(err) {
		t.Fatalf("expected cost exhaustion, got %v", err)
	}
	s.setMaxCostRaw(0)
	laneSweepLifetime(t, s, "SELECT id, note, v FROM r WHERE k >= 10 AND (s <> '東京' OR k > 90)", 911)
}

// Compare each split of a composite key with the scalar reader, including
// a whole member in the prefix and a member starting inside the suffix.
func TestLeafTypedKeySplits(t *testing.T) {
	for _, class := range []layoutClass{layoutInt16, layoutInt32, layoutInt64} {
		width := int(layoutClasses[class].bodyWidth)
		r := paxRegion{elided: true, keyAt: 1, width: width}
		for split := 0; split <= width+1; split++ {
			l := paxLeaf{n: 6, keyLen: width + 2}
			for i := range l.n {
				key := []byte{1, 0x79, 0x81, 3, 4, 5, 6, 7, 8, 0}
				l.keyPrefix = key[:split]
				for j := split; j < l.keyLen; j++ {
					key[j] += byte(i * 43)
				}
				l.keyBlob = append(l.keyBlob, key[split:l.keyLen]...)
			}
			col := batchColumn{class: class, i16: make([]int16, 6), i32: make([]int32, 6), i64: make([]int64, 6)}
			col.loadFixed(&l, &r, 1, 2, 4)
			for i := range 4 {
				want := int64(l.fixedU64(&r, i+1) - uint64(1)<<(8*width-1))
				if got := col.integer(i + 2); got != want {
					t.Fatalf("width %d split %d row %d: got %d, want %d", width, split, i, got, want)
				}
			}
		}
	}
}

// A composite key may repeat the leading word across a bitmap boundary.
// Store the first two bytes in the prefix and the rest in each suffix.
func TestLeafProjectLeadingKey(t *testing.T) {
	const first, rows = 13, 256
	types := []colType{{Scalar: scalarInt32, keyAt: 1}}
	l := &paxLeaf{n: 300, keyLen: 6, keyPrefix: []byte{0x80, 0}, regions: []paxRegion{{width: 4, elided: true}}}
	for i := range l.n {
		l.keyBlob = binary.BigEndian.AppendUint16(l.keyBlob, uint16(i/3))
		l.keyBlob = binary.BigEndian.AppendUint16(l.keyBlob, uint16(i))
	}
	for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
		for _, k := range []int64{-1, 0, 4, 25, 26, 47, 68, 89, 100} {
			e := &rExpr{kind: reCompare, lhs: &rExpr{kind: reColumn}, op: op, rhs: &rExpr{kind: reConstInt, cInt: k}}
			plan := &selectPlan{filter: e, relMasks: [][]bool{{true}}}
			p := compileLeafProjection(plan, types, nil, nil)
			if p == nil || !p.bind(&packedLeaf{dirs: l, colTypes: types}) {
				t.Fatalf("leading key declined for %v %d", op, k)
			}
			var match, want [32]byte
			count, charge, ok := p.selectRows(l, first, rows, &match)
			if !ok {
				t.Fatal("declined leading key predicate")
			}
			m := newMeter()
			n := 0
			for i := range rows {
				keep, err := e.evalFilter(storedRow{IntValue(int64((first + i) / 3))}, nil, m)
				if err != nil {
					t.Fatal(err)
				}
				if keep {
					want[i/8] |= 0x80 >> (i % 8)
					n++
				}
			}
			if match != want || count != n || charge != m.Accrued {
				t.Fatalf("leading key %v %d: got %d/%x cost %d, want %d/%x cost %d", op, k, count, match, charge, n, want, m.Accrued)
			}
		}
	}
}
