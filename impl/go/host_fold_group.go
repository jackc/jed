package jed

import (
	"encoding/binary"
	"math/bits"
)

// The regular group table owns the keys, first-seen ordinals and memory
// admission. Keep only the required numeric state at each ordinal instead
// of allocating a general-purpose accumulator per group and output.
type hostWindowGroups struct {
	slots   []int                        // input slot of each grouping column
	key     *batchColumn                 // optional single integer cache
	lookup  func(int) (int, bool, error) // position → ordinal, still resident, error
	resize  func(int64) bool
	cache   [typedBatchRows + 1]hostGroupKey // last slot is NULL
	ids     [typedBatchRows]int
	compact [typedBatchRows]int // group ordinals by compact callback position
	units   int64
	ops     []hostGroupOp
	ordered []*hostGroupOp
	fixed   []*hostGroupOp
	lanes   [][]*hostGroupOp // candidate transitions over one checked lane
	scratch []*acc           // one group for the record visitor, spill or finalization
}

type hostGroupKey struct {
	word int64
	id   int // ordinal + 1
}

// Exactly one vector per output is live. Even calls with the same
// argument lanes have independent results and transition histories.
type hostGroupOp struct {
	input    *batchColumn
	selected *[4]uint64 // this consumer's FILTER mask, or nil for the scan selection
	direct   *hostBatchSlot
	plan     aggPlan
	prefix   int64 // fixed work through this operand on a failed row
	values   denseVector[Value]
	counts   denseVector[int64]
	totals   denseVector[decimalTotal]
	floats   denseVector[floatSumAcc]
}

func (g *hostWindowGroups) bind(w *hostFoldWindow, outputs []hostFoldOutput, specs []aggSpec, zone zoneRef) {
	g.scratch = newAccsForSpecs(specs, zone)
	g.ops = make([]hostGroupOp, len(specs))
	lanes := make(map[*hostBatchSlot]int)
	for i, root := range w.roots {
		op := &g.ops[i]
		g.units += outputs[i].units
		op.plan, op.prefix = specs[i].plan, g.units
		if root != nil {
			op.input = &w.batch.columns[root.slot]
		} else {
			op.direct = outputs[i].direct
		}
		switch op.plan {
		case planSumDecimal, planAvg, planSumInt:
			// Payload changes affect admission of the very next row.
			// Narrow sums can trap at any intermediate prefix.
			g.ordered = append(g.ordered, op)
		default:
			if op.direct == nil {
				g.fixed = append(g.fixed, op)
				continue
			}
			src := op.direct
			if src.repeated != nil {
				src = src.repeated
			}
			if j, found := lanes[src]; found {
				g.lanes[j] = append(g.lanes[j], op)
			} else {
				lanes[src] = len(g.lanes)
				g.lanes = append(g.lanes, []*hostGroupOp{op})
			}
		}
	}
}

func (g *hostWindowGroups) add(id int) {
	for i := range g.ops {
		op := &g.ops[i]
		switch op.plan {
		case planCount, planCountStar:
			op.counts = op.counts.grow(id + 1)
		case planSumDecimal, planAvg:
			op.totals = op.totals.grow(id + 1)
		case planSumFloat32, planAvgFloat32, planSumFloat64, planAvgFloat64:
			op.floats = op.floats.grow(id + 1)
			op.floats.at(id).is32 = op.plan == planSumFloat32 || op.plan == planAvgFloat32
		default:
			op.values = op.values.grow(id + 1)
		}
	}
}

// Restore one group's exact prefix for ordinary evaluation. A floating
// accumulator can update the resident state directly until the next key.
func (g *hostWindowGroups) restore(id int) []*acc {
	for i, a := range g.scratch {
		op := &g.ops[i]
		switch op.plan {
		case planSumDecimal, planAvg:
			op.totals.at(id).restore(a)
		case planSumFloat32, planAvgFloat32, planSumFloat64, planAvgFloat64:
			a.floatSum = op.floats.at(id)
		case planCount, planCountStar:
			a.count = *op.counts.at(id)
		case planSumInt:
			v := op.values.at(id)
			a.sumInt, a.seen = v.num, !v.IsNull()
		case planMin, planMax:
			a.cur = *op.values.at(id)
			a.hasCur = !a.cur.IsNull()
		}
	}
	return g.scratch
}

func (g *hostWindowGroups) save(id int) {
	for i, a := range g.scratch {
		op := &g.ops[i]
		switch op.plan {
		case planSumDecimal, planAvg:
			op.totals.at(id).importAcc(a)
		case planCount, planCountStar:
			*op.counts.at(id) = a.count
		case planSumInt:
			if a.seen {
				*op.values.at(id) = IntValue(a.sumInt)
			}
		case planMin, planMax:
			*op.values.at(id) = a.cur
		}
	}
}

// Use the high bits of a multiplicative hash so a stride of 2^k
// doesn't map every group to one slot. Always verify the whole word.
func (g *hostWindowGroups) bucket(x int64) *hostGroupKey {
	const shift = 64 - 8 // 256 slots
	return &g.cache[(uint64(x)*0x9e3779b97f4a7c15)>>shift]
}

func (g *hostWindowGroups) groupAt(i int) (int, bool, error) {
	if g.key == nil {
		return g.lookup(i)
	}
	entry := &g.cache[typedBatchRows]
	var x int64
	if !g.key.missing(i) {
		x = g.key.integer(i)
		entry = g.bucket(x)
	}
	if entry.id > 0 && entry.word == x {
		return entry.id - 1, true, nil
	}
	id, resident, err := g.lookup(i)
	if err == nil {
		*entry = hostGroupKey{word: x, id: id + 1}
	}
	return id, resident, err
}

// Checked operand evaluation has finished. Resolve selected keys once,
// applying only transitions that can affect errors or spill in row order.
// Fixed states can then use independent columns over the consumed prefix.
func (g *hostWindowGroups) fold(b *typedBatch, rows, selected int, filter *typedScan, filterCost int64, run *hostFoldRun) (read, kept int, err error) {
	read = rows
	for i := range rows {
		if selected != rows && b.selected[i/64]&(1<<(63-i%64)) == 0 {
			continue
		}
		kept++
		var id int
		var resident bool
		id, resident, err = g.groupAt(i)
		if err != nil {
			read = i + 1
			break
		}
		g.ids[i] = id
		for _, op := range g.ordered {
			if op.selected != nil && op.selected[i/64]&(1<<(63-i%64)) == 0 {
				continue
			}
			var x int64
			if s := op.direct; s != nil {
				pos := s.member[i]
				if pos < 0 {
					continue
				}
				x = s.integer(int(pos))
			} else {
				if op.input.missing(i) {
					continue
				}
				x = op.input.integer(i)
			}
			if op.plan == planSumInt {
				v := op.values.at(id)
				sum, overflow := checkedAddInt64(v.num, x)
				if overflow {
					run.fold += op.prefix
					err = overflowErr(scalarInt64)
					break
				}
				*v = IntValue(sum)
				continue
			}
			t := op.totals.at(id)
			work, before := t.sum.addInteger(x)
			t.count++
			run.fold += costs.DecimalWork * work
			if g.resize != nil {
				if delta := integerSumGroups(t.sum.mag) - before; delta != 0 {
					resident = g.resize(memoryDecimalGroup * delta)
				}
			}
		}
		if !resident || err != nil {
			read = i + 1
			break
		}
	}
	run.filter = filterCost
	if filter != nil {
		for _, units := range filter.charges[read:rows] {
			run.filter -= units
		}
	}
	if err != nil {
		run.fold += int64(kept-1) * g.units
		return read, kept, err
	}
	run.fold += int64(kept) * g.units
	for _, op := range g.fixed {
		op.scatter(&g.ids, &b.selected, read)
	}
	for _, ops := range g.lanes {
		for len(ops) != 0 {
			// Verify actual reuse before sharing a traversal. An
			// independent gather may have different positions.
			s := ops[0].direct.windowResult()
			var lane hostLaneTransitions
			for len(ops) != 0 && ops[0].direct.windowResult() == s && lane.bind(ops[0]) {
				ops = ops[1:]
			}
			lane.apply(s, g.laneIDs(s, read))
		}
	}
	return read, kept, nil
}

// Answers occupy consecutive positions in input order. A spill can cut
// the window anywhere, including on a row omitted from this particular
// lane. Never modify the original row map needed by the spill consumer.
func (g *hostWindowGroups) laneIDs(s *hostBatchSlot, read int) []int {
	if s.answered == len(s.member) {
		return g.ids[:read]
	}
	n := 0
	for i, pos := range s.member[:read] {
		if pos >= 0 {
			g.compact[pos] = g.ids[i]
			n++
		}
	}
	return g.compact[:n]
}

// One read of each compact input feeds independent accumulator states.
// A second instance of the same transition starts another traversal.
type hostLaneTransitions struct {
	count, sum, avg, low, high *hostGroupOp
}

func (l *hostLaneTransitions) bind(op *hostGroupOp) bool {
	dest := &l.avg
	switch op.plan {
	case planCount, planCountStar:
		dest = &l.count
	case planMin:
		dest = &l.low
	case planMax:
		dest = &l.high
	case planSumFloat32, planSumFloat64:
		dest = &l.sum
	}
	if *dest != nil {
		return false
	}
	*dest = op
	return true
}

func (l *hostLaneTransitions) apply(s *hostBatchSlot, ids []int) {
	count, sum, avg, low, high := l.count, l.sum, l.avg, l.low, l.high
	if sum == nil && avg == nil && low == nil && high == nil {
		for _, id := range ids {
			*count.counts.at(id)++
		}
		return
	}
	class := s.typed.laneResult.class
	if layoutClasses[class].integer {
		// Integer results have independent invocations. Retain the
		// registered type of the winning slot, including host types.
		for pos, id := range ids {
			x := s.integer(pos)
			if count != nil {
				*count.counts.at(id)++
			}
			if low != nil {
				if v := low.values.at(id); v.IsNull() || x < v.num {
					*v = s.typed.laneResultValue(&s.lanes.out, pos)
				}
			}
			if high != nil {
				if v := high.values.at(id); v.IsNull() || x > v.num {
					*v = s.typed.laneResultValue(&s.lanes.out, pos)
				}
			}
		}
		return
	}
	for pos, id := range ids {
		var x float64
		if class == layoutFloat64 {
			x = s.lanes.out.Float64[pos]
		} else {
			x = float64(s.lanes.out.Float32[pos])
		}
		if count != nil {
			*count.counts.at(id)++
		}
		if sum != nil && avg != nil {
			addFloatPair(sum.floats.at(id), avg.floats.at(id), x)
		} else if sum != nil {
			sum.floats.at(id).addNumber(x)
		} else if avg != nil {
			avg.floats.at(id).addNumber(x)
		}
		if low != nil {
			v := low.values.at(id)
			if v.IsNull() || floatLess(x, v.asF64()) {
				*v = s.typed.laneResultValue(&s.lanes.out, pos)
			}
		}
		if high != nil {
			v := high.values.at(id)
			if v.IsNull() || floatLess(v.asF64(), x) {
				*v = s.typed.laneResultValue(&s.lanes.out, pos)
			}
		}
	}
}

func (op *hostGroupOp) scatter(ids *[typedBatchRows]int, selected *[4]uint64, rows int) {
	c := op.input
	if op.selected != nil {
		selected = op.selected
	}
	for j := 0; j < rows; j += 64 {
		present := selected[j/64]
		if c != nil {
			present &^= binary.BigEndian.Uint64(c.nulls[j/8:])
		}
		// A spill can trim the last word of an otherwise full selection.
		active := bits.Reverse64(present) & (^uint64(0) >> (64 - min(64, rows-j)))
		switch op.plan {
		case planCount, planCountStar:
			for ; active != 0; active &= active - 1 {
				*op.counts.at(ids[j+bits.TrailingZeros64(active)])++
			}
		case planMin, planMax:
			for ; active != 0; active &= active - 1 {
				i := j + bits.TrailingZeros64(active)
				v := op.values.at(ids[i])
				if v.IsNull() || op.better(c, i, v) {
					*v = c.value(i)
				}
			}
		default:
			for ; active != 0; active &= active - 1 {
				i := j + bits.TrailingZeros64(active)
				op.floats.at(ids[i]).addNumber(c.number(i))
			}
		}
	}
}

func (op *hostGroupOp) better(c *batchColumn, i int, v *Value) bool {
	if c.class == layoutFloat32 || c.class == layoutFloat64 {
		order := floatTotalCmp(c.number(i), v.asF64())
		return op.plan == planMin && order < 0 || op.plan == planMax && order > 0
	}
	x := c.integer(i)
	return op.plan == planMin && x < v.num || op.plan == planMax && x > v.num
}
