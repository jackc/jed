package jed

import (
	"math"
	"math/bits"
	"simd"
	"slices"
	"sync"
)

// Start with one window of slots. Any interval of denseKeySlots consecutive
// integer keys still fits after growth, regardless of the leaf base.
// A full-word check guards against aliases. NULL has a separate ordinal.
const denseKeySlots = 4096

// Keep both provisional and committed totals short for small dictionaries.
const shortGroupBlock = typedBatchRows / 4

type denseSlot struct {
	word uint64
	id   uint16 // group ordinal + 1, zero means vacant
}

type groupCount struct{ spec, slot int } // slot is -1 for COUNT(*)

// Grow by whole ordinal blocks without moving previously accumulated
// values. A new key block needs one matching block per reduction.
type denseVector[T any] [][]T

// A handful of dictionary keys needs only a short first block.
// Once the first block is full, append whole blocks without copying.
func (v denseVector[T]) grow(n int) denseVector[T] {
	if len(v) == 0 && n <= shortGroupBlock {
		if n <= maxLeafGroups {
			return denseVector[T]{make([]T, maxLeafGroups)}
		}
		return denseVector[T]{make([]T, shortGroupBlock)}
	}
	if len(v) == 1 && n > len(v[0]) && len(v[0]) < typedBatchRows {
		block := make([]T, typedBatchRows)
		copy(block, v[0])
		v[0] = block
	}
	for len(v)*typedBatchRows < n {
		v = append(v, make([]T, typedBatchRows))
	}
	return v
}

func (v denseVector[T]) at(i int) *T {
	return &v[uint(i)/typedBatchRows][uint(i)%typedBatchRows]
}

type denseColumn struct {
	native   *batchColumn
	index    int
	specs    []int
	floating bool
	slots    bool // read signed coefficients directly
	scale    int16
	values   bool // COUNT alone needs only the NULL bitmap
	stats16  denseVector[groupStats[uint16]]
	stats32  denseVector[groupStats[uint32]]
	stats64  denseVector[groupStats[uint64]]
	floats   *floatReductions
	decimals []denseDecimal
	width    int // width of integer statistics, zero for direct slots alone
}

type groupWord interface{ uint16 | uint32 | uint64 }

type groupStats[T groupWord] struct {
	count  int
	sum    int64
	lo, hi T
}

func (s groupStats[T]) widen() groupStats[uint64] {
	return groupStats[uint64]{count: s.count, sum: s.sum, lo: uint64(s.lo), hi: uint64(s.hi)}
}

// Both the direct and hash indexes produce dense, first-seen ordinals.
// Promotion changes only key lookup. Compact statistics stay in place.
type denseGroups struct {
	hash        *groupHash
	n           int // committed ordinals, including the imported prefix
	blocks      []*denseBlock
	committed   bool
	fusedTotal  bool          // one signed input for COUNT(*) and SUM, without extrema
	liveResults []denseResult // indexed by aggregate slot for overflow order
	growth      int64         // actual change in decimal state bytes this batch
	scratch     []*acc
	null        int
	slots       []denseSlot
	prefix      int // existing row groups at promotion
	pending     [256]Value
	ids         [256]int
	selected    [4]uint64
	stars       []groupCount
	counts      denseVector[int64]
	columns     []denseColumn
	initial     [typedBatchRows]denseSlot
}

// The fold owns the provisional keys and ordinals until it hands over
// to rows or finishes producing its output. Committed blocks and result
// columns have separate backing and can survive beyond that point.
var (
	denseGroupPool = sync.Pool{New: func() any { return new(denseGroups) }}
	denseSlotPool  = sync.Pool{New: func() any { return new([denseKeySlots]denseSlot) }}
)

func (p *groupFold) releaseDense() {
	if p == nil || p.dense == nil {
		return
	}
	d := p.dense
	p.dense = nil
	if len(d.slots) == denseKeySlots {
		clear(d.slots)
		denseSlotPool.Put((*[denseKeySlots]denseSlot)(d.slots))
	}
	// Drop every reference, including provisional values left by a
	// rejected probe. A subsequent whole-table fold needs all ids zero.
	*d = denseGroups{}
	denseGroupPool.Put(d)
}

// Float32 and float64 use the same normalized 64-bit lookup words.
func (p *groupFold) wordWidth(r *paxRegion) int {
	if p.floatKeys != nil {
		return 8
	}
	return r.width
}

// Text and composite groups already have an index. Use the direct
// word table only for a single fixed-width key.
func (p *groupFold) initDense() *denseGroups {
	d := denseGroupPool.Get().(*denseGroups)
	d.null = -1
	if p.text == nil && p.tuple == nil {
		d.slots = d.initial[:]
	}
	p.dense = d
	return d
}

// A collision in the initial index can occur partway through a batch.
// Move every occupied slot, including provisional ordinals. Distinct
// low bytes remain distinct in the wider table. A collision there
// still promotes to the full hash index in the caller.
func (d *denseGroups) insertSlot(word uint64) *denseSlot {
	slot := &d.slots[word&uint64(len(d.slots)-1)]
	if slot.id == 0 || slot.word == word || len(d.slots) == denseKeySlots {
		return slot
	}
	full := denseSlotPool.Get().(*[denseKeySlots]denseSlot)
	for _, old := range d.slots {
		if old.id != 0 {
			full[old.word&(denseKeySlots-1)] = old
		}
	}
	d.slots = full[:]
	return &full[word&(denseKeySlots-1)]
}

func (p *groupFold) startDense(groups []laneGroup, regions []paxRegion) {
	// Typed batches normalize all fixed keys to full-width words,
	// including stored columns in a mixed tuple.
	width := 8
	if p.nativeKeys == nil && p.tuple == nil && p.text == nil {
		width = p.wordWidth(&regions[p.key])
		p.wordClass, p.wordKey = typedValueLayout(&p.types[p.key])
		p.wordHost = p.types[p.key].Host
	}
	d := p.initDense()
	d.prefix = len(groups)
	for i := range groups {
		key := groups[i].key
		switch {
		case p.tuple != nil:
			p.tuple.seed(groups[i].keys(), i, regions, p.nativeKeys != nil)
		case key.IsNull():
			d.null = i
			if p.text != nil {
				p.text.appendKey(i, nil)
			}
		case p.text != nil:
			p.text.seedKey(i, key.str())
		}
		p.appendDense(groups[i])
	}
	if d.slots != nil {
		for i := range groups {
			if i == d.null {
				continue
			}
			word := packedGroupWord(groups[i].key, width)
			slot := d.insertSlot(word)
			if slot.id != 0 {
				d.hash = newGroupHash(d, nil, width)
				break
			}
			*slot = denseSlot{word: word, id: uint16(i + 1)}
		}
	}
	byColumn := make(map[int]int)
	for i, spec := range p.specs {
		if p.reuse.skipFold(i) || p.extrema != nil && p.extrema.handles(i) {
			continue
		}
		if spec.plan == planCountStar || spec.plan == planCount && leafSpanKey(&p.types[spec.operand.index]) {
			slot := -1
			if spec.plan == planCount {
				slot = 0
				if p.tuple != nil {
					slot = p.tuple.slot(spec.operand.index)
				}
			}
			d.stars = append(d.stars, groupCount{spec: i, slot: slot})
			continue
		}
		index := spec.operand.index
		if narrowAverage(spec.plan, &p.types[index]) {
			// Keep ordered slots separate from the narrow integer statistics.
			d.columns = append(d.columns, denseColumn{
				index: index, native: p.operands.column(index), slots: true,
				decimals: []denseDecimal{{spec: i}},
			})
			continue
		}
		j, ok := byColumn[index]
		if !ok {
			j = len(d.columns)
			byColumn[index] = j
			t := &p.types[index]
			native := p.operands.column(index)
			// A computed group key already unpacked each of its inputs
			// for this window. Share that signed lane with the reduction.
			if native == nil && p.nativeKeys != nil && t.Scalar.IsInteger() {
				if x := p.nativeKeys.boundInput(index); x != nil {
					native = &p.nativeKeys.batch.columns[x.slot]
				}
			}
			d.columns = append(d.columns, denseColumn{
				index: index, native: native, width: t.Scalar.classBodyWidth(),
				floating: leafFloatType(t), slots: fixedDecimalColumn(t), scale: t.DecScale,
			})
		}
		c := &d.columns[j]
		if spec.plan == planSumDecimal || spec.plan == planAvg {
			c.decimals = append(c.decimals, denseDecimal{spec: i})
		} else {
			c.specs = append(c.specs, i)
		}
		c.values = c.values || spec.plan != planCount
	}
	p.bindLive(groups)
	if len(d.stars) != 0 && len(d.columns) == 1 {
		c := &d.columns[0]
		d.fusedTotal = c.native != nil && c.native.class == layoutInt32 && c.values && len(c.decimals) == 0
		for _, j := range c.specs {
			if p.specs[j].plan != planCount && p.specs[j].plan != planSumInt {
				d.fusedTotal = false
			}
		}
	}
}

// The first batch exceeding the mask limit reuses its WHERE result. Only
// provisional slots change here. On any decline the caller drains previously
// committed statistics and retires the index before the first record.
func (p *groupFold) prepareDense(l *paxLeaf, first, end int, groups []laneGroup, selected [4]uint64) bool {
	if p.dense == nil {
		p.startDense(groups, l.regions)
	}
	r := &l.regions[p.key]
	p.dense.selected = selected
	if p.floatKeys != nil {
		return assignGroupIDs(p, r, first, p.floatKeys[:end-first])
	}
	if r.width == 1 {
		var keys [typedBatchRows]uint64
		r.boolWords(first, keys[:end-first])
		return assignGroupOrdinals(p, r.bitmap, first, 1, keys[:end-first], func(_ int, x uint64) (Value, error) {
			return BoolValue(x != 0), nil
		})
	}
	if r.width == 2 {
		var keys [256]uint16
		r.unpack16(first, end, &keys)
		return assignGroupIDs(p, r, first, keys[:end-first])
	}
	if r.width == 4 {
		var keys [256]uint32
		r.unpack32(first, end, &keys)
		return assignGroupIDs(p, r, first, keys[:end-first])
	}
	var keys [256]uint64
	r.unpack64(first, end, &keys)
	return assignGroupIDs(p, r, first, keys[:end-first])
}

// Probe directly from the unpacked slots at their native width. Only
// selected positions need a full index word.
func assignGroupIDs[T groupWord](p *groupFold, r *paxRegion, first int, keys []T) bool {
	width := p.wordWidth(r)
	return assignGroupOrdinals(p, r.bitmap, first, width, keys, func(i int, x uint64) (Value, error) {
		if p.floatKeys != nil {
			return r.floatKey(first + i), nil
		}
		return forValue(&p.types[p.key], width, x)
	})
}

// Packed and typed inputs use the same index. Recover a SQL representative
// only when a key first appears, before float normalization loses its sign.
func assignGroupOrdinals[T groupWord](p *groupFold, nulls []byte, first, width int, keys []T, keyAt func(int, uint64) (Value, error)) bool {
	d := p.dense
	next := d.n
	// Grow only from committed entries. Overfull buckets can use the
	// overflow map until the next batch boundary.
	if h := d.hash; h != nil && len(h.ids) < maxGroupHashSlots && d.n-h.prefix > len(h.ids)*3/4 {
		d.hash = newGroupHash(d, nil, width)
	}
	for j := 0; j < len(keys); j += 64 {
		keep := d.selected[j/64]
		missing := bits.Reverse64(leafBitmapWord(nulls, first+j))
		active := bits.Reverse64(keep)
		// A populated direct index usually resolves the entire word.
		// Stop at the first miss, which may promote the remaining rows.
		if d.hash == nil && missing == 0 && active == math.MaxUint64 {
			i := j
			for ; i < j+64; i++ {
				x := uint64(keys[i])
				slot := &d.slots[x&uint64(len(d.slots)-1)]
				if slot.id == 0 || slot.word != x {
					break
				}
				d.ids[i] = int(slot.id) - 1
			}
			active <<= i - j
		} else if d.hash == nil {
			// Filtered batches usually revisit existing ordinals. Resolve
			// those directly up to the first unrecognized survivor.
			for ; active != 0; active &= active - 1 {
				b := bits.TrailingZeros64(active)
				i := j + b
				if missing>>b&1 != 0 {
					if d.null < 0 {
						break
					}
					d.ids[i] = d.null
					continue
				}
				x := uint64(keys[i])
				slot := &d.slots[x&uint64(len(d.slots)-1)]
				if slot.id == 0 || slot.word != x {
					break
				}
				d.ids[i] = int(slot.id) - 1
			}
		}
		// The on-page bitmap is MSB first. Visit its first survivor
		// first even when the group is new in the middle of a word.
		for ; active != 0; active &= active - 1 {
			b := bits.TrailingZeros64(active)
			i := j + b
			x := uint64(keys[i])
			null := missing>>b&1 != 0
			id := next
			switch {
			case null:
				if d.null < 0 {
					d.null = next
				}
				id = d.null
			case d.hash != nil && next <= denseKeySlots:
				// After promotion, reuse the old direct table as a hint
				// for strided keys. Every miss still uses the full index.
				slot := &d.slots[(x^(x>>12)^(x>>16))&(denseKeySlots-1)]
				if slot.id != 0 && slot.word == x {
					id = int(slot.id) - 1
				} else {
					id = d.hash.intern(x, next)
					*slot = denseSlot{word: x, id: uint16(id + 1)}
				}
			case d.hash != nil:
				id = d.hash.intern(x, next)
			default:
				slot := d.insertSlot(x)
				if slot.id == 0 {
					*slot = denseSlot{word: x, id: uint16(next + 1)}
				} else if slot.word == x {
					id = int(slot.id) - 1
				} else {
					d.hash = newGroupHash(d, d.pending[:next-d.n], width)
					id = d.hash.intern(x, next)
				}
			}
			if id == next {
				key := NullValue()
				if !null {
					var err error
					key, err = keyAt(i, x)
					if err != nil {
						return false
					}
				}
				d.pending[next-d.n] = key
				next++
			}
			d.ids[i] = id
		}
	}
	p.added = next - d.n
	return true
}

// Scatter in scan order. Multiple lanes may address the same group.
func (d *denseGroups) accumulate(regions []paxRegion, first, end int, m *costMeter) error {
	d.committed = true
	d.growth = 0
	n := end - first
	if d.fusedTotal && d.n <= typedBatchRows {
		d.scatterTotal(n)
		return nil
	}
	if len(d.stars) != 0 {
		d.counts = d.counts.grow(d.n)
		for j := 0; j < n; j += 64 {
			keep := d.selected[j/64]
			if keep == math.MaxUint64 {
				if len(d.counts) == 1 {
					counts := d.counts[0]
					for _, id := range d.ids[j : j+64] {
						counts[id]++
					}
				} else {
					for _, id := range d.ids[j : j+64] {
						*d.counts.at(id)++
					}
				}
				continue
			}
			if len(d.counts) == 1 {
				counts := d.counts[0]
				for ; keep != 0; keep &= keep - 1 {
					counts[d.ids[j+63-bits.TrailingZeros64(keep)]]++
				}
			} else {
				for ; keep != 0; keep &= keep - 1 {
					*d.counts.at(d.ids[j+63-bits.TrailingZeros64(keep)])++
				}
			}
		}
	}
	for k := range d.columns {
		c := &d.columns[k]
		var r *paxRegion
		native := c.native
		var nulls []byte
		at := first
		if native == nil {
			r = &regions[c.index]
			nulls = r.bitmap
		} else {
			nulls, at = native.nulls[:], 0
		}
		if c.floats != nil {
			var scratch [256]float64
			values := scratch[:n]
			if native != nil {
				values = native.floats(values)
			} else {
				r.unpackFloats(first, values)
			}
			d.scatterFloat(c, values, nulls, at)
			continue
		}
		if c.width == 2 {
			if native != nil {
				c.stats16 = scatterInteger(d, c.stats16, c.values, nulls, at, native.i16[:n])
			} else {
				var values [256]uint16
				if c.values {
					r.unpack16(first, end, &values)
				}
				c.stats16 = scatterInteger(d, c.stats16, c.values, nulls, at, values[:n])
			}
			continue
		}
		if c.width == 4 {
			if native != nil && c.values {
				c.stats32 = scatterInteger(d, c.stats32, true, nulls, at, native.i32[:n])
			} else {
				var values [256]uint32
				if c.values {
					r.unpack32(first, end, &values)
				}
				c.stats32 = scatterInteger(d, c.stats32, c.values, nulls, at, values[:n])
			}
			continue
		}
		var values [256]uint64
		if c.values && !c.slots {
			if native != nil {
				native.order64(values[:n])
			} else {
				r.unpack64(first, end, &values)
			}
		}
		if len(c.specs) != 0 {
			c.stats64 = scatterInteger(d, c.stats64, c.values, nulls, at, values[:n])
		}
		for k := range c.decimals {
			op := &c.decimals[k]
			op.stats = op.stats.grow(d.n)
			growth := d.growth
			unitCost := decimalWorkCost(op.extra)
			if !c.slots {
				if err := d.scatterExactIntegers(op, values[:n], nulls, at, m); err != nil {
					return err
				}
				continue
			}
			for j := 0; j < n; j += 64 {
				present := d.selected[j/64] &^ leafBitmapWord(nulls, at+j)
				for active := bits.Reverse64(present); active != 0; active &= active - 1 {
					i := j + bits.TrailingZeros64(active)
					a := op.stats.at(d.ids[i])
					before := a.sum.groupBytes()
					var v u128
					if native != nil {
						v = native.words(i)
					} else {
						v = r.decimalWords(first + i)
					}
					if err := a.sum.addSlot(v, c.scale, unitCost, m); err != nil {
						return err
					}
					a.count++
					d.growth += a.sum.groupBytes() - before
				}
			}
			// All copies have exactly the same sequence of decimal prefixes.
			if op.extra != 0 {
				d.growth += op.extra * (d.growth - growth)
			}
		}
	}
	return nil
}

// A single block needs one ordinal lookup per row for both accumulators.
// Keep the ordinary states so crossing the first block or handing over to
// spill needs no conversion. The caller bounds all integer SUM prefixes.
func (d *denseGroups) scatterTotal(n int) {
	c := &d.columns[0]
	d.counts = d.counts.grow(d.n)
	c.stats32 = c.stats32.grow(d.n)
	counts, totals := d.counts[0], c.stats32[0]
	values := c.native.i32[:n]
	for j := 0; j < n; j += 64 {
		keep := d.selected[j/64]
		missing := leafBitmapWord(c.native.nulls[:], j)
		if keep == math.MaxUint64 && missing == 0 {
			for i, v := range values[j : j+64] {
				id := d.ids[j+i]
				counts[id]++
				s := &totals[id]
				s.count++
				s.sum += int64(v)
			}
			continue
		}
		for ; keep != 0; keep &= keep - 1 {
			bit := bits.TrailingZeros64(keep)
			i := j + 63 - bit
			id := d.ids[i]
			counts[id]++
			if missing>>bit&1 == 0 {
				s := &totals[id]
				s.count++
				s.sum += int64(values[i])
			}
		}
	}
}

// Exact signed integer operands include computed batch columns. At most
// MaxInt64 rows of magnitude <= 2^63 fit in 127 bits. Account for each
// prefix in scan order and charge the bounded window once.
func (d *denseGroups) scatterExactIntegers(op *denseDecimal, words []uint64, nulls []byte, first int, m *costMeter) error {
	var units, growth int64
	var seen int
	for j := 0; j < len(words); j += 64 {
		present := d.selected[j/64] &^ leafBitmapWord(nulls, first+j)
		for active := bits.Reverse64(present); active != 0; active &= active - 1 {
			i := j + bits.TrailingZeros64(active)
			row := op.stats.at(d.ids[i])
			work, before := row.sum.addInteger(int64(words[i] ^ 1<<63))
			units += work
			growth += integerSumGroups(row.sum.mag) - before
			row.count++
			seen++
		}
	}
	d.growth += growth * memoryDecimalGroup * (op.extra + 1)
	if seen == 0 {
		return nil
	}
	m.Charge(units * decimalWorkCost(op.extra))
	if err := m.pollBatch(seen); err != nil {
		return err
	}
	return m.Guard()
}

// Keep decimal addition outside the fixed-size reduction. The word
// width is a compile-time constant for each loop.
// Stored input is already in unsigned key order. Flip the sign bit of
// native signed input only for the slots that actually reach a group.
func scatterInteger[T groupWord, V groupWord | int16 | int32](d *denseGroups, stats denseVector[groupStats[T]], needValues bool, nulls []byte, first int, values []V) denseVector[groupStats[T]] {
	var sign T
	if ^V(0) < 0 {
		sign = (^T(0) >> 1) + 1
	}
	stats = stats.grow(d.n)
	for j := 0; j < len(values); j += 64 {
		present := d.selected[j/64] &^ leafBitmapWord(nulls, first+j)
		if present == math.MaxUint64 {
			// Every row contributes. Read adjacent values and group
			// ordinals directly, without enumerating set bits.
			ids, xs := d.ids[j:j+64], values[j:j+64]
			if len(stats) == 1 {
				block := stats[0]
				for i, id := range ids {
					block[id].add(T(xs[i])^sign, needValues)
				}
			} else {
				for i, id := range ids {
					stats.at(id).add(T(xs[i])^sign, needValues)
				}
			}
			continue
		}
		// Counts, extrema and bounded integer subtotals can consume
		// this MSB-first bitmap from either end. Avoid a bit reversal.
		active := present
		if len(stats) == 1 {
			block := stats[0]
			for ; active != 0; active &= active - 1 {
				i := j + 63 - bits.TrailingZeros64(active)
				block[d.ids[i]].add(T(values[i])^sign, needValues)
			}
		} else {
			for ; active != 0; active &= active - 1 {
				i := j + 63 - bits.TrailingZeros64(active)
				stats.at(d.ids[i]).add(T(values[i])^sign, needValues)
			}
		}
	}
	return stats
}

func (s *groupStats[T]) add(x T, needValues bool) {
	s.count++
	if !needValues {
		return
	}
	switch uint64(^T(0)) {
	case math.MaxUint16:
		s.sum += int64(x) - 1<<15
	case math.MaxUint32:
		s.sum += int64(x) - 1<<31
	}
	if s.count == 1 {
		s.lo = x
	}
	s.lo, s.hi = min(s.lo, x), max(s.hi, x)
}

// Before returning to the record callback only committed groups need
// materializing. A rejected batch may have additional provisional slots.
func (p *groupFold) materializeDense(groups *[]laneGroup, register func(int), m *costMeter) error {
	d := p.dense
	if !d.committed {
		return nil
	}
	*groups = slices.Grow(*groups, d.n-d.prefix)
	for i := range d.n {
		if i >= d.prefix {
			*groups = append(*groups, d.groupAt(i))
			register(i)
		}
		g := &(*groups)[i]
		if err := p.mergeDense(i, g, g.accs, m); err != nil {
			return err
		}
	}
	return nil
}

// A single scratch set serves the entire suffix. Keep the float pointers
// across resets. Each running total is overwritten before finalization.
func (p *groupFold) finalAccs(i int, g *laneGroup, zone zoneRef, m *costMeter) ([]*acc, error) {
	a := g.accs
	if a == nil {
		if p.dense.scratch == nil {
			p.dense.scratch = newAccsForSpecs(p.specs, zone)
		}
		a = p.dense.scratch
		for _, x := range a {
			*x = acc{plan: x.plan, collation: x.collation, floatSum: x.floatSum}
		}
	}
	if err := p.mergeDense(i, g, a, m); err != nil {
		return nil, err
	}
	return a, nil
}

func (c *denseColumn) statsAt(i int) groupStats[uint64] {
	switch c.width {
	case 2:
		return c.stats16.at(i).widen()
	case 4:
		return c.stats32.at(i).widen()
	default:
		return *c.stats64.at(i)
	}
}

// COUNT(*) always counts. A single native text key keeps its NULL
// ordinal separately until a consumer actually needs row values.
func (p *groupFold) countsKey(i int, g *laneGroup, slot int) bool {
	if slot < 0 {
		return true
	}
	if p.text != nil {
		return i != p.dense.null
	}
	return !g.keys()[slot].IsNull()
}

func (p *groupFold) mergeDense(i int, g *laneGroup, accs []*acc, m *costMeter) error {
	d := p.dense
	for _, j := range d.stars {
		if p.countsKey(i, g, j.slot) {
			accs[j.spec].count += *d.counts.at(i)
		}
	}
	if t := p.extrema; t != nil {
		for k := range t.ops {
			op := &t.ops[k]
			a := accs[op.spec]
			if op.total != nil {
				op.total.stats.at(i).restore(a)
				continue
			}
			v := op.groupValue(i)
			if op.plan == planCount {
				a.count = v.num
			} else {
				a.cur, a.hasCur = v, !v.IsNull()
			}
		}
	}
	for k := range d.columns {
		c := &d.columns[k]
		for j := range c.decimals {
			op := &c.decimals[j]
			op.stats.at(i).restore(accs[op.spec])
		}
		if c.floats != nil {
			s := c.floats.stats.at(i)
			for _, j := range c.specs {
				s.restore(accs[j], c.width)
			}
			continue
		}
		if len(c.specs) == 0 {
			continue
		}
		s := c.statsAt(i)
		if s.count == 0 {
			continue
		}
		for _, j := range c.specs {
			switch accs[j].plan {
			case planMin, planMax:
				if err := mergeIntegerExtrema(&p.types[c.index], accs[j:j+1], c.width, s.lo, s.hi, m); err != nil {
					return err
				}
			default:
				addCountsAndSum(accs[j:j+1], s.count, s.count, s.sum)
			}
		}
	}
	p.reuse.restore(accs)
	return nil
}

// Restore sign-flipped words, including each exception as a constant run.
// Narrow loads only consume the low lanes after extension. Stop while a
// complete vector can still be read from this run.
func (r *paxRegion) unpack32(first, end int, dst *[256]uint32) {
	for at := first; at < end; {
		run := r.run32(at, end)
		out := dst[at-first : at-first+run.n]
		base := simd.BroadcastUint32s(run.base)
		n := base.Len()
		i := 0
		switch run.width {
		case 0:
			for i+n <= run.n {
				base.Store(out[i:])
				i += n
			}
			for ; i < run.n; i++ {
				out[i] = run.base
			}
		case 1:
			for i+4*n <= run.n {
				x := simd.LoadUint8s(run.body[i:]).ExtendToUint16().ExtendToUint32()
				x.Add(base).Store(out[i:])
				i += n
			}
		case 2:
			for i+2*n <= run.n {
				x := simd.LoadUint8s(run.body[2*i:]).ReshapeToUint16s().RotateAllLeft(8).ExtendToUint32()
				x.Add(base).Store(out[i:])
				i += n
			}
		case 4:
			for i+n <= run.n {
				loadLeaf32(run.body[4*i:]).Store(out[i:])
				i += n
			}
		}
		for ; i < run.n; i++ {
			out[i] = run.base + run.slot(i)
		}
		at += run.n
	}
}
