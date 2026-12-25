package jed

import (
	"math"
	"math/bits"
)

// Each column owns its accumulators in projection order. COUNT(*) belongs
// to the scan, since no column's NULL bitmap can determine its result.
type multiColumn struct {
	native                 *batchColumn
	index                  int
	ty                     *colType
	accs                   []*acc
	sum, extrema, floating bool
	slots                  bool  // read signed coefficients directly
	extra                  uint8 // additional users of the exact total, if present
}

type multiFold struct {
	operands *operandBatch
	extrema  *pendingReductions
	leafFilter
	pair        bool // two dense integer inputs sharing one comparison
	producer    *multiColumn
	inputs      []multiColumn
	stars, accs []*acc
}

// A single comparison can produce its own aggregates while making
// the selection. All other columns consume that selection.
func (f *leafPlan) multi(accs []*acc) *multiFold {
	return f.bindMulti(accs, nil)
}

func (f *leafPlan) bindMulti(accs []*acc, reuse aggregateReuse) *multiFold {
	p := &multiFold{leafFilter: f.leafFilter, operands: f.operands, extrema: f.extrema.compact(reuse), accs: accs}
	types := f.types
	byColumn := make(map[int]int)
	for i, a := range accs {
		if reuse.skipFold(i) {
			continue
		}
		if a.plan == planCountStar {
			p.stars = append(p.stars, a)
			continue
		}
		c := f.specs[i].operand.index
		if p.extrema != nil && p.extrema.handles(i) {
			continue
		}
		// Narrow run statistics discard the prefixes needed for AVG.
		// Leave any ordinary reductions eligible to produce the selection.
		if narrowAverage(a.plan, &types[c]) {
			p.inputs = append(p.inputs, multiColumn{
				index: c, native: f.operands.column(c), ty: &types[c],
				accs: accs[i : i+1], slots: true, extra: uint8(reuse.extra(i)),
			})
			continue
		}
		j, ok := byColumn[c]
		if !ok {
			j = len(p.inputs)
			byColumn[c] = j
			p.inputs = append(p.inputs, multiColumn{
				index: c, native: f.operands.column(c), ty: &types[c],
				floating: leafFloatType(&types[c]), slots: fixedDecimalColumn(&types[c]),
			})
		}
		col := &p.inputs[j]
		col.accs = append(col.accs, a)
		col.extra += uint8(reuse.extra(i))
		col.sum = col.sum || a.plan == planSumInt || a.plan == planSumDecimal || a.plan == planAvg || a.floatSum != nil
		col.extrema = col.extrema || a.plan == planMin || a.plan == planMax
	}
	// A producer would commit its totals before operand preflight.
	if p.operands != nil || p.native != nil {
		return p
	}
	producer := p.predicate
	if test := p.logic; test != nil && test.kind == reCompare && test.bytes == nil && (test.floating || types[test.column].Scalar.isClass(layoutInt64)) {
		producer = test.column
	}
	if j, ok := byColumn[producer]; ok {
		p.inputs[0], p.inputs[j] = p.inputs[j], p.inputs[0]
		p.producer, p.inputs = &p.inputs[0], p.inputs[1:]
	}
	return p
}

// Called once for a whole-table fold. A grouped fold consumes
// each group's selection separately and needs no per-group scratch.
func (p *multiFold) shareWideInput() {
	if p.logic == nil || p.logic.left == nil || p.operands != nil || p.native != nil {
		return
	}
	for i := range p.inputs {
		c := &p.inputs[i]
		if !c.slots && !c.floating && (c.sum || c.extrema) && c.ty.Scalar.isClass(layoutInt64) && p.logic.comparesInteger(c.index) {
			p.wide = &wideWindow{column: c.index}
			return
		}
	}
}

func (p *multiFold) eligible(l *paxLeaf) bool {
	regions := l.regions
	for i := range p.inputs {
		c := p.inputs[i].index
		if p.inputs[i].native != nil {
			continue
		}
		if fixedDecimalColumn(p.inputs[i].ty) {
			if !l.acceptsTyped(c, layoutDecimal) {
				return false
			}
		} else if c < len(regions) && !regions[c].canFoldInteger() && !regions[c].boolRegion() {
			return false
		}
	}
	p.pair = false
	if p.producer != nil && p.logic == nil && len(p.inputs) == 1 && p.extrema == nil {
		a, b := p.producer, &p.inputs[0]
		if (a.sum || a.extrema) && (b.sum || b.extrema) && !b.floating && !b.slots {
			x, y := &regions[a.index], &regions[b.index]
			p.pair = x.width == 4 && y.width == 4 && !x.isFOR && !y.isFOR &&
				zeroBytes(x.bitmap) && zeroBytes(y.bitmap)
		}
	}
	return p.bindFilter(l) && (p.operands == nil || p.operands.bind(l)) && (p.extrema == nil || p.extrema.source.accepts(l))
}

func (r *paxRegion) run32(first, end int) leafRun32 {
	if r.isFOR {
		return r.offsetRun32(first, end)
	}
	w := r.width
	return leafRun32{body: r.body[first*w : end*w], base: r.bias32(), width: w, n: end - first}
}

// A zero row count asks the record callback to resume at first. Preflight
// every sum before charging the comparison or touching even the first input.
func (p *multiFold) fold(l *paxLeaf, first, end int, m *costMeter) (int, int, error) {
	regions := l.regions
	f := p.selection
	if !f.canFold(end-first, p.accs, m) {
		return 0, 0, nil
	}
	if p.pair {
		a, b := p.producer, &p.inputs[0]
		x := regions[a.index].body[first*4 : end*4]
		y := regions[b.index].body[first*4 : end*4]
		left, right := leafPair32(x, y, f, a.sum, b.sum)
		p.filterCost = int64(end-first) * f.charge
		m.Charge(p.filterCost)
		for _, star := range p.stars {
			star.count += int64(left.count)
		}
		if err := a.merge(left, m); err != nil {
			return 0, 0, err
		}
		return end - first, left.count, b.merge(right, m)
	}
	var match [32]byte
	var kept int
	var charge int64
	switch col := p.producer; {
	case col != nil && col.floating:
		kept = col.foldFloat(&regions[col.index], first, end, nil, &p.logic.test, &match)
		charge = int64(end-first) * f.charge
	case col != nil && p.logic != nil:
		// Reuse the restored words for the comparison and all reductions.
		var values [256]uint64
		var raw [32]byte
		r := &regions[col.index]
		r.unpack64(first, end, &values)
		matchWide(values[:end-first], p.logic.test, &raw)
		kept = selectedBitmap(end-first, r.bitmap, first, &raw, 0, &match)
		charge = int64(end-first) * f.charge
		if err := col.reduce64(values[:end-first], &match, kept, m); err != nil {
			return 0, 0, err
		}
	case col != nil && (col.sum || col.extrema):
		// Only the producer's exceptions split the shared selection.
		r := &regions[p.predicate]
		run := r.run32(first, end)
		end = first + run.n
		f.sum = col.sum
		stats := run.sharedStats(r.bitmap, first, f, &match)
		kept, charge = stats.count, int64(run.n)*f.charge
		if err := col.merge(stats, m); err != nil {
			return 0, 0, err
		}
	default:
		var ok bool
		kept, charge, ok = p.selectRows(l, first, end-first, &match)
		if !ok {
			return 0, 0, nil
		}
		if col != nil {
			// COUNT(predicate) equals COUNT(*) after a comparison.
			addCountsAndSum(col.accs, kept, kept, 0)
		}
	}
	p.filterCost = charge
	if p.operands != nil && kept != 0 {
		var selected [4]uint64
		selectionWords(&selected, &match, end-first, f.filtered)
		cost, ok := p.operands.prepare(l, first, end, selected, kept, m)
		charge += cost
		if !ok || m.pendingTrips(charge) {
			return 0, 0, nil
		}
	}
	m.Charge(charge)
	rows := end - first
	if kept == 0 {
		return rows, 0, nil
	}
	if t := p.extrema; t != nil {
		var active [4]uint64
		selectionWords(&active, &match, rows, f.filtered)
		t.source.load(l, first, rows)
		if err := t.preparePacked(active, p.accs, nil, m, 0); err != nil {
			return 0, 0, err
		}
		t.commit(p.accs, nil, m)
	}
	err := p.accumulate(regions, first, end, &match, kept, m)
	return rows, kept, err
}

// The same fused reductions accept either all WHERE survivors or the
// subset belonging to one group. COUNT(*) includes NULL operands.
func (p *multiFold) accumulate(regions []paxRegion, first, end int, match *[32]byte, kept int, m *costMeter) error {
	for _, a := range p.stars {
		a.count += int64(kept)
	}
	var selected *[32]byte
	if kept != end-first {
		selected = match
	}
	for i := range p.inputs {
		col := &p.inputs[i]
		if col.native != nil {
			if err := col.foldBatch(col.native, p.operands.batch.rows, selected, m); err != nil {
				return err
			}
			continue
		}
		if w := p.wide; w != nil && w.loaded && w.column == col.index {
			var present [32]byte
			count := selectedBitmap(end-first, regions[col.index].bitmap, first, selected, 0, &present)
			if err := col.reduce64(w.values[:end-first], &present, count, m); err != nil {
				return err
			}
			continue
		}
		if err := col.fold(&regions[col.index], first, end, selected, m); err != nil {
			return err
		}
	}
	return nil
}

// A constant predicate run either selects every present row or none.
// For other widths emit the selection while accumulating the same slots.
func (r *leafRun32) sharedStats(nulls []byte, first int, f rangeFold32, match *[32]byte) leafStats32 {
	var stats leafStats32
	var present [32]byte
	if n := r.presentBitmap(nulls, first, &present); n != 0 {
		f.start -= r.base
		if r.width != 0 {
			stats = leafShared32(r, &present, match, f)
		} else if -f.start <= f.span {
			stats.count = n
			*match = present
		}
		stats.restoreBase(r.base, f.sum)
	}
	return stats
}

// Slice the shared selection at this column's exceptions. The next
// column starts with the original bits, including this column's NULLs.
func (c *multiColumn) fold(r *paxRegion, first, end int, selected *[32]byte, m *costMeter) error {
	if c.slots {
		unitCost := decimalWorkCost(int64(c.extra))
		var active [4]uint64
		selectionWords(&active, selected, end-first, selected != nil)
		scale := c.ty.DecScale
		for j, w := range active {
			if w == 0 {
				continue
			}
			present := bits.Reverse64(w &^ leafBitmapWord(r.bitmap, first+j*64))
			for _, a := range c.accs {
				for live := present; live != 0; live &= live - 1 {
					v := r.decimalWords(first + j*64 + bits.TrailingZeros64(live))
					if err := a.addSlot(v, scale, unitCost, m); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if c.floating {
		var present [32]byte
		c.foldFloat(r, first, end, selected, nil, &present)
		return nil
	}
	if r.width == 8 {
		return c.fold64(r, first, end, selected, m)
	}
	for i := first; i < end; {
		run := leafRun32{n: end - i}
		if c.sum || c.extrema {
			run = r.run32(i, end)
		}
		var present [32]byte
		count := selectedBitmap(run.n, r.bitmap, i, selected, i-first, &present)
		if count != 0 {
			stats := leafStats32{count: count}
			switch {
			case run.width == 0:
				stats.restoreBase(run.base, c.sum)
			// Unpacking several offsets per word costs extra shifts
			// and masks for every group. Visit just the selected slots
			// sooner for narrow values than for plain words.
			case c.sum && c.extrema && (count*8 <= run.n || run.width < 4 && count*3 <= run.n):
				stats = run.sparseStats(&present, count)
			case c.sum && c.extrema:
				var mask *[32]byte
				if count != run.n {
					mask = &present
				}
				stats = leafMixed32(&run, nil, mask, rangeFold32{span: math.MaxUint32, sum: true})
				stats.restoreBase(run.base, true)
			case c.extrema:
				stats.lo, stats.hi, _ = run.selectedMinMax(&present, count)
			case c.sum:
				stats.sum = run.selectedSum(&present, count)
			}
			if err := c.merge(stats, m); err != nil {
				return err
			}
		}
		i += run.n
	}
	return nil
}

func (c *multiColumn) merge(s leafStats32, m *costMeter) error {
	if s.count == 0 {
		return nil
	}
	addCountsAndSum(c.accs, s.count, s.count, s.sum)
	if c.extrema {
		return mergeExtrema32(c.ty, c.accs, s.lo, s.hi, m)
	}
	return nil
}
