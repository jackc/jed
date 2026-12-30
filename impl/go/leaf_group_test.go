package jed

import (
	"encoding/binary"
	"math"
	"testing"
)

// Check first-seen order and every bit of each partition. NULL slots
// carry real key bytes, and two exceptions have placeholder offset zero.
func TestLeafGroupMasks(t *testing.T) {
	const size = 263
	for _, width := range []int{0, 1, 2, 4} {
		r := paxRegion{exc: &paxExceptions{}, width: 4, bitmap: make([]byte, (size+7)/8)}
		if width == 4 {
			r.body = make([]byte, 4*size)
		} else {
			r.isFOR, r.forBW, r.forBase = true, uint8(width), 1<<31-3
			r.packed = make([]byte, width*size)
			r.exc.rows = []byte{0, 64, 1, 0}
			r.exc.bodies = []byte{0, 0, 0, 0, 255, 255, 255, 255}
			r.exc.shift, r.exc.mask = 3, math.MaxUint64
		}
		var keys [size]int64
		const missing = 1 << 40
		for i := range keys {
			k := int64(i%7) - 3
			switch width {
			case 0:
				k = -3
			case 1:
				r.packed[i] = byte(k + 3)
			case 2:
				k = (k+3)*3000 - 3
				binary.BigEndian.PutUint16(r.packed[2*i:], uint16(k+3))
			case 4:
				k *= 600000000
				binary.BigEndian.PutUint32(r.body[4*i:], uint32(k)^1<<31)
			}
			if width != 4 && (i == 64 || i == 256) {
				clear(r.packed[i*width : (i+1)*width])
				k = math.MinInt32
				if i == 256 {
					k = math.MaxInt32
				}
			}
			if i%9 == 0 {
				r.bitmap[i/8] |= 0x80 >> (i % 8)
				k = missing
			}
			keys[i] = k
		}
		l := &paxLeaf{regions: []paxRegion{r}}
		p := groupFold{types: []colType{{Scalar: scalarInt32}}}
		for n := 1; n <= 256; n++ {
			first := size - n
			if !p.prepare(l, first, size, nil, nil, -1, newMeter()) {
				t.Fatalf("width=%d length=%d declined", width, n)
			}
			want := make(map[int64][32]byte)
			var words [256]uint32
			r.unpack32(first, size, &words)
			for i, k := range keys[first:] {
				if k != missing && int64(words[i])-1<<31 != k {
					t.Fatalf("width=%d length=%d position=%d unpacked %d want %d", width, n, i, int64(words[i])-1<<31, k)
				}
				mask, seen := want[k]
				if !seen {
					g := p.masks[len(want)]
					if g.key.IsNull() != (k == missing) || k != missing && g.key.num != k {
						t.Fatalf("width=%d length=%d position=%d key=%v want %d", width, n, i, g.key, k)
					}
				}
				mask[i/8] |= 0x80 >> (i % 8)
				want[k] = mask
			}
			if p.n != len(want) || p.added != p.n || p.kept != n {
				t.Fatalf("width=%d length=%d wrong group counts", width, n)
			}
			for _, g := range p.masks[:p.n] {
				k := g.key.num
				if g.key.IsNull() {
					k = missing
				}
				if g.match != want[k] {
					t.Fatalf("width=%d length=%d key=%d mask=%x want %x", width, n, k, g.match, want[k])
				}
			}
		}
	}
}

// The first key beyond the mask limit promotes the entire batch. An
// unsafe sum must decline before even the WHERE charge advances.
func TestLeafGroupPreflight(t *testing.T) {
	r := paxRegion{width: 4, isFOR: true, forBW: 1, forBase: 1 << 31, packed: make([]byte, maxLeafGroups+1), bitmap: make([]byte, 3)}
	for i := range r.packed {
		r.packed[i] = byte(i)
	}
	l := &paxLeaf{regions: []paxRegion{r}}
	f := rangeFold32{span: math.MaxUint32, filtered: true, charge: costs.OperatorEval, sum: true}
	p := groupFold{types: []colType{{Scalar: scalarInt32}}, leafFilter: leafFilter{selection: f, predicate: 0}}
	m := newMeter()
	if !p.prepare(l, 0, maxLeafGroups, nil, nil, -1, m) || p.dense != nil {
		t.Fatal("expected group masks at the limit")
	}
	if !p.prepare(l, 0, maxLeafGroups+1, nil, nil, -1, m) || p.dense == nil || p.added != maxLeafGroups+1 || m.Accrued != 0 {
		t.Fatal("expected a single provisional dense batch")
	}
	p.dense = nil
	a := &acc{plan: planSumInt, sumInt: math.MaxInt64, seen: true}
	groups := []laneGroup{{key: IntValue(1), accs: []*acc{a}}}
	if p.prepare(l, 0, 2, groups, map[int64]int{1: 0}, -1, m) || m.Accrued != 0 || a.sumInt != math.MaxInt64 {
		t.Fatal("advanced through possible overflow")
	}
}

func TestLeafGroupBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "group.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, v i32, w i32)",
		"INSERT INTO r SELECT g, CASE WHEN g <= 600 THEN 1 WHEN g%7 = 0 THEN NULL ELSE g%5 END, CASE WHEN g%3 = 0 THEN NULL ELSE g-1000 END, (g-1000)*1000000 FROM generate_series(1,2001) AS g",
		"UPDATE r SET v = -2000000000 WHERE id = 257",
	})
	sql := "SELECT k, count(*), count(v), sum(v), min(v), max(v) FROM r GROUP BY k ORDER BY k"
	specs := []aggSpec{{plan: planCountStar}, {plan: planCount}, {plan: planSumInt}, {plan: planMin}, {plan: planMax}}
	entry := int(laneGroupBaseBytes(specs, zoneRef{}))
	for _, budget := range []int{1, entry, 6*entry - 1, 6 * entry} {
		s.setWorkMemRaw(budget)
		before := s.engine.session.lane.handovers
		laneCheck(t, s, sql)
		if spilled := s.engine.session.lane.handovers > before; spilled != (budget < 6*entry) {
			t.Fatalf("work_mem=%d spill=%v", budget, spilled)
		}
	}
	s.setWorkMemRaw(defaultWorkMem)
	laneCheckUnderBudgets(t, s, sql)
	for _, q := range []string{
		sql,
		"SELECT k, count(*) FROM r WHERE k IS NULL GROUP BY k",
		"SELECT k, sum(k), min(v), max(w) FROM r WHERE k >= 1 GROUP BY k HAVING count(*) > 2 ORDER BY k",
		"SELECT k, sum(v), count(*), min(w), max(v) FROM r WHERE v < 30 OR k IS NULL GROUP BY k ORDER BY k",
		"SELECT v, sum(w) FROM r GROUP BY v ORDER BY v",
	} {
		laneSweepMaxCost(t, s, q, 1453)
	}
	laneSweepLifetime(t, s, "SELECT k, sum(v), count(*), max(w) FROM r WHERE v <> 0 AND w < 0 GROUP BY k ORDER BY k", 2063)
}

// Promote after several batches, then introduce the last key after the
// index already holds contributions. Rejecting just that entry must
// preserve every preceding group through the hand-over.
func TestLeafGroupDenseBudgets(t *testing.T) {
	t.Parallel()
	t.Run("direct", func(t *testing.T) { checkIndexedGroupBudgets(t, "g%64-32") })
	t.Run("hash", func(t *testing.T) { checkIndexedGroupBudgets(t, "(g%64-32)*4096") })
}

func checkIndexedGroupBudgets(t *testing.T, key string) {
	s := laneSession(t, "dense.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, v i32, w i32)",
		"INSERT INTO r SELECT g, CASE WHEN g%11 = 0 THEN NULL WHEN g <= 600 THEN 0 WHEN g > 1800 THEN 100 ELSE " + key + " END, CASE WHEN g%3 = 0 OR g%64 = 1 THEN NULL ELSE g-1000 END, (g-1000)*1000000 FROM generate_series(1,2001) AS g",
	})
	sql := "SELECT k, count(*), count(v), sum(v), min(v), max(v) FROM r GROUP BY k ORDER BY k"
	specs := []aggSpec{{plan: planCountStar}, {plan: planCount}, {plan: planSumInt}, {plan: planMin}, {plan: planMax}}
	entry := int(laneGroupBaseBytes(specs, zoneRef{}))
	for _, budget := range []int{16 * entry, 66*entry - 1, 66 * entry} {
		s.setWorkMemRaw(budget)
		before := s.engine.session.lane.handovers
		laneCheck(t, s, sql)
		if spilled := s.engine.session.lane.handovers > before; spilled != (budget < 66*entry) {
			t.Fatalf("work_mem=%d spill=%v", budget, spilled)
		}
	}
	s.setWorkMemRaw(defaultWorkMem)
	laneCheckUnderBudgets(t, s, sql)
	laneCheck(t, s, "SELECT k, count(*) FROM r GROUP BY k ORDER BY k")
	laneCheck(t, s, "SELECT k, count(k), sum(k), min(k), max(k), count(v), sum(w) FROM r WHERE k >= -30 GROUP BY k ORDER BY k")
	filtered := "SELECT k, sum(v), count(*), min(w), max(v) FROM r WHERE v < 30 OR k IS NULL OR w > 0 GROUP BY k ORDER BY k"
	laneSweepMaxCost(t, s, filtered, 1453)
	laneSweepLifetime(t, s, filtered, 2063)
}

// A late low-byte collision grows the small table, then a low-twelve-bit
// collision promotes it to a hash index. Both changes happen between
// provisional keys in a batch and must preserve earlier ordinals.
func TestLeafGroupIndexGrowth(t *testing.T) {
	p := groupFold{wordKey: true, wordClass: layoutInt64}
	d := p.initDense()
	check := func(keys []uint64, ids []int, size int, hashed bool) {
		t.Helper()
		selectionWords(&d.selected, nil, len(keys), false)
		if !assignGroupOrdinals(&p, nil, 0, 8, keys, func(_ int, word uint64) (Value, error) {
			return IntValue(int64(word ^ (1 << 63))), nil
		}) {
			t.Fatal("unexpected ordinal decline")
		}
		for j, want := range ids {
			if d.ids[j] != want {
				t.Fatalf("key %d got ordinal %d, want %d", keys[j], d.ids[j], want)
			}
		}
		if len(d.slots) != size || (d.hash != nil) != hashed {
			t.Fatalf("unexpected index: slots %d, hash %t", len(d.slots), d.hash != nil)
		}
		p.commitGroups()
	}
	check([]uint64{0, 3, 7, 0}, []int{0, 1, 2, 0}, typedBatchRows, false)
	check([]uint64{7, 9, 265, 3, 9, 0, 265}, []int{2, 3, 4, 1, 3, 0, 4}, denseKeySlots, false)
	check([]uint64{9, 17, 4113, 0, 265, 17, 4113}, []int{3, 5, 6, 0, 4, 5, 6}, denseKeySlots, true)
}

// A reader can keep a committed key block after its group scratch has
// gone away. Include a declined window with incomplete provisional state.
func TestLeafGroupScratchOwnership(t *testing.T) {
	p := groupFold{wordKey: true, wordClass: layoutInt64}
	p.initDense()
	p.appendDense(laneGroup{key: IntValue(42)})
	result := p.dense.blocks[0].key
	p.releaseDense()
	for pass := range 4 {
		d := p.initDense()
		if d.n != 0 || d.null != -1 || d.blocks != nil || d.ids[0] != 0 || d.pending[0].ref != nil {
			t.Fatal("fold inherited scratch from a previous input")
		}
		*d.insertSlot(1) = denseSlot{word: 1, id: 1}
		collision := d.insertSlot(257)
		if collision.id != 0 || len(d.slots) != denseKeySlots {
			t.Fatal("stale ordinal after index growth")
		}
		*collision = denseSlot{word: 257, id: 2}
		p.appendDense(laneGroup{key: IntValue(int64(pass))})
		d.pending[0] = TextValue("not admitted")
		d.ids[0] = 1
		p.releaseDense()
		if p.dense != nil || result.value(0).num != 42 {
			t.Fatal("retiring the fold invalidated the published key")
		}
	}
}

// Fill every direct slot from different leaf bases, in first-seen order
// across zero. NULL gets a separate ordinal even when all slots are full.
func TestLeafGroupDenseOrdinals(t *testing.T) {
	m := newMeter()
	r := paxRegion{width: 4, isFOR: true, forBW: 1, packed: make([]byte, 256), bitmap: make([]byte, 32)}
	for i := range r.packed {
		r.packed[i] = byte(i)
	}
	l := &paxLeaf{regions: []paxRegion{r}}
	p := groupFold{types: []colType{{Scalar: scalarInt32}}, specs: []aggSpec{{plan: planCountStar}}}
	groups := []laneGroup{{key: NullValue(), accs: []*acc{{plan: planCountStar, count: 1}}}}
	const base = 1<<31 - denseKeySlots/2
	for start := 0; start < denseKeySlots; start += 256 {
		l.regions[0].forBase = base + uint64(start)
		if !p.prepare(l, 0, 256, groups, nil, 0, m) || p.dense == nil || p.added != 256 {
			t.Fatalf("dense batch at %d", start)
		}
		for i, key := range p.dense.pending {
			if key.num != int64(start+i-denseKeySlots/2) || p.dense.ids[i] != p.dense.n+i {
				t.Fatalf("wrong key or ordinal at %d", start+i)
			}
		}
		p.commitGroups()
		if err := p.accumulate(l, 0, 256, groups, m); err != nil {
			t.Fatal(err)
		}
	}
	r.bitmap[0] = 0x80
	if !p.prepare(l, 0, 256, groups, nil, 0, m) || p.added != 0 || p.dense.ids[0] != 0 || p.dense.hash != nil {
		t.Fatal("NULL did not reuse its ordinal")
	}
	if err := p.accumulate(l, 0, 256, groups, m); err != nil {
		t.Fatal(err)
	}
	l.regions[0].forBase = base + denseKeySlots
	if !p.prepare(l, 0, 256, groups, nil, 0, m) || p.added != 255 || p.dense.hash == nil {
		t.Fatal("expected promotion after filling every direct slot")
	}
	dst := &typedRelation{types: p.types}
	if !dst.initGroupBlocks(p.dense, p.dense.n, 1, nil) || dst.n != denseKeySlots+1 || &dst.blocks[1].columns[0].i32[0] != &p.dense.blocks[1].key.i32[0] {
		t.Fatal("committed integer keys were not transferred directly")
	}
	// Simulate a rejected reservation. No provisional group can have
	// changed the counts or become visible to the record callback.
	if err := p.materializeDense(&groups, func(i int) { groups[i].accs = []*acc{{plan: planCountStar}} }, m); err != nil {
		t.Fatal(err)
	}
	if len(groups) != denseKeySlots+1 || !groups[0].key.IsNull() || groups[1].key.num != -denseKeySlots/2 || groups[denseKeySlots].key.num != denseKeySlots/2-1 {
		t.Fatal("replay lost committed keys or included rejected keys")
	}
	for i, g := range groups {
		want := int64(1)
		if i == 0 || i > denseKeySlots-255 {
			want = 2
		}
		if got := g.accs[0].count; got != want {
			t.Fatalf("group %d count %d want %d", i, got, want)
		}
	}
}

// Fill the direct table partway through a batch and continue the run
// after promotion. A gap freezes the run even when the missing key
// arrives immediately afterwards. Rebuilds must preserve both sets.
func TestLeafGroupHashConsecutiveKeys(t *testing.T) {
	const n, gap = 3 * denseKeySlots, denseKeySlots + 71
	m := newMeter()
	r := paxRegion{width: 4, bitmap: make([]byte, 32), body: make([]byte, 1024)}
	l := &paxLeaf{regions: []paxRegion{r}}
	p := groupFold{types: []colType{{Scalar: scalarInt32}}, specs: []aggSpec{{plan: planCountStar}}}
	for pass := range 2 {
		for start := 0; start < n; start += 251 {
			rows := min(251, n-start)
			clear(r.bitmap)
			for j := range rows {
				i := start + j
				if pass == 1 {
					i = n - 1 - i
				}
				word := uint32(123 + i)
				switch i {
				case gap:
					word++
				case gap + 1:
					word--
				case gap + 2:
					r.bitmap[j/8] |= 0x80 >> (j % 8)
				case n - 1:
					word = 122 // just below the run
				}
				binary.BigEndian.PutUint32(r.body[4*j:], word)
			}
			if !p.prepare(l, 0, rows, nil, nil, -1, m) || p.added != rows*(1-pass) {
				t.Fatalf("pass %d start %d added %d", pass, start, p.added)
			}
			for j, id := range p.dense.ids[:rows] {
				want := start + j
				if pass == 1 {
					want = n - 1 - want
				}
				if id != want {
					t.Fatalf("pass %d ordinal %d want %d", pass, id, want)
				}
			}
			p.commitGroups()
		}
		if p.dense.hash.prefix != gap {
			t.Fatalf("prefix %d want %d", p.dense.hash.prefix, gap)
		}
	}
}

// Use more groups than the SIMD index has lanes. The first word is
// MinInt32 (encoded zero), the last is MaxInt32, and the second pass
// must find every key, including the overflow map and a late NULL.
func TestLeafGroupHashOrdinals(t *testing.T) {
	const size = maxGroupHashSlots + 256
	m := newMeter()
	r := paxRegion{width: 4, bitmap: make([]byte, 32), body: make([]byte, 1024)}
	l := &paxLeaf{regions: []paxRegion{r}}
	p := groupFold{types: []colType{{Scalar: scalarInt32}}, specs: []aggSpec{{plan: planCountStar}}}
	var groups []laneGroup
	for pass := 0; pass < 2; pass++ {
		for start := 0; start < size; start += 256 {
			clear(r.bitmap)
			for j := range 256 {
				i := start + j
				if pass == 1 {
					i = size - 1 - i
				}
				// Repeated low bits force a collision partway through the
				// first batch, before any of its ordinals are committed.
				word := uint32(i%31) + uint32(i/31)*4096
				if i == size-2 {
					r.bitmap[j/8] |= 0x80 >> (j % 8)
				}
				if i == size-1 {
					word = math.MaxUint32
				}
				binary.BigEndian.PutUint32(r.body[4*j:], word)
			}
			if !p.prepare(l, 0, 256, groups, nil, -1, m) || p.dense == nil || p.dense.hash == nil || p.added != 256*(1-pass) {
				t.Fatalf("pass=%d start=%d added=%d", pass, start, p.added)
			}
			for j, id := range p.dense.ids {
				i := start + j
				if pass == 1 {
					i = size - 1 - i
				}
				if id != i {
					t.Fatalf("pass=%d ordinal=%d want %d", pass, id, i)
				}
			}
			p.commitGroups()
			if err := p.accumulate(l, 0, 256, groups, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(groups) != 0 || p.dense.n != size {
		t.Fatalf("unexpected row records %d for %d ordinals", len(groups), p.dense.n)
	}
	for _, b := range p.dense.blocks {
		if b.values != nil || b.tuples != nil || b.key.i32 == nil {
			t.Fatal("fixed key block retained row state")
		}
	}
	if h := p.dense.hash; len(h.ids) != maxGroupHashSlots || len(h.overflow) == 0 {
		t.Fatal("expected a bounded vector index with overflow")
	}
	for i := range p.dense.n {
		count := *p.dense.counts.at(i)
		if count != 2 {
			t.Fatalf("ordinal=%d count=%d", i, count)
		}
	}
}

// A direct alias can already exist among groups from an unpacked leaf.
// Include a NULL after the alias and mix existing and new keys.
func TestLeafGroupHashPrefix(t *testing.T) {
	groups := make([]laneGroup, 20)
	for i := range groups {
		groups[i].key = IntValue(int64(i) * 4096)
	}
	groups[19].key = NullValue()
	r := paxRegion{width: 4, bitmap: []byte{0x40}, body: make([]byte, 20)}
	for i, x := range []int32{4096, 0, -4096, 0, -4096} {
		binary.BigEndian.PutUint32(r.body[4*i:], uint32(x)^1<<31)
	}
	p := groupFold{types: []colType{{Scalar: scalarInt32}}}
	l := &paxLeaf{regions: []paxRegion{r}}
	if !p.prepare(l, 0, 5, groups, nil, 19, newMeter()) || p.added != 1 || p.dense.hash == nil {
		t.Fatal("failed to import existing groups")
	}
	if got := [5]int(p.dense.ids[:5]); got != [5]int{1, 19, 20, 0, 20} {
		t.Fatalf("unexpected ordinals %v", got)
	}
}
