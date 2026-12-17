package jed

import (
	"math"
	"math/bits"
	"simd"
)

// Any interval of this many consecutive int32 keys has distinct low bits,
// regardless of the leaf base. A full-word check guards against aliases
// outside that interval. The last slot belongs exclusively to NULL.
const denseKeySlots32 = 4096

type denseSlot32 struct {
	word uint32
	id   uint16 // group ordinal + 1, zero means vacant
}

type denseColumn32 struct {
	index  int
	specs  []int
	values bool // COUNT alone needs only the NULL bitmap
	stats  []leafStats32
}

type denseGroups32 struct {
	committed bool
	scratch   []*acc
	slots     [denseKeySlots32 + 1]denseSlot32
	pending   [256]Value
	ids       [256]uint16
	selected  [4]uint64
	stars     []int
	counts    []int64
	columns   []denseColumn32
}

func (p *groupFold32) startDense(groups []laneGroup) bool {
	d := new(denseGroups32)
	p.dense = d
	for i, g := range groups {
		word := uint32(g.key.num) ^ 1<<31
		slot := &d.slots[word&(denseKeySlots32-1)]
		if g.key.IsNull() {
			slot = &d.slots[denseKeySlots32]
			word = 0
		}
		if slot.id != 0 {
			return false
		}
		*slot = denseSlot32{word: word, id: uint16(i + 1)}
	}
	byColumn := make(map[int]int)
	for i, spec := range p.specs {
		if spec.plan == planCountStar {
			d.stars = append(d.stars, i)
			continue
		}
		index := spec.operand.index
		j, ok := byColumn[index]
		if !ok {
			j = len(d.columns)
			byColumn[index] = j
			d.columns = append(d.columns, denseColumn32{index: index})
		}
		c := &d.columns[j]
		c.specs = append(c.specs, i)
		c.values = c.values || spec.plan != planCount
	}
	return true
}

// The first batch exceeding the mask limit reuses its WHERE result. Only
// provisional slots change here. On any decline the caller drains previously
// committed statistics and retires the index before the first record.
func (p *groupFold32) prepareDense(l *paxLeaf, first, end int, groups []laneGroup, selected [4]uint64) bool {
	if p.dense == nil && !p.startDense(groups) {
		return false
	}
	d := p.dense
	p.added = 0
	r := &l.regions[p.key]
	var keys [256]uint32
	r.unpack32(first, end, &keys)
	d.selected = selected
	for j := 0; j < end-first; j += 64 {
		keep := selected[j/64]
		missing := bits.Reverse64(leafBitmapWord(r.bitmap, first+j))
		// The on-page bitmap is MSB first. Visit its first survivor
		// first even when the group is new in the middle of a word.
		for active := bits.Reverse64(keep); active != 0; active &= active - 1 {
			b := bits.TrailingZeros64(active)
			i := j + b
			x := keys[i]
			slot := &d.slots[x&(denseKeySlots32-1)]
			null := missing>>b&1 != 0
			if null {
				slot = &d.slots[denseKeySlots32]
				x = 0
			}
			if slot.id == 0 {
				key := NullValue()
				if !null {
					var err error
					key, err = forValue(&p.types[p.key], 4, uint64(x))
					if err != nil {
						return false
					}
				}
				d.pending[p.added] = key
				p.added++
				*slot = denseSlot32{word: x, id: uint16(len(groups) + p.added)}
			} else if slot.word != x {
				return false
			}
			d.ids[i] = slot.id - 1
		}
	}
	return true
}

// Scatter in scan order. SIMD lanes may address the same group, so a
// gather/add/scatter of a whole vector could lose updates.
func (d *denseGroups32) accumulate(regions []paxRegion, first, end, groups int) {
	d.committed = true
	n := end - first
	if len(d.stars) != 0 {
		for len(d.counts) < groups {
			d.counts = append(d.counts, 0)
		}
		for j := 0; j < n; j += 64 {
			for keep := d.selected[j/64]; keep != 0; keep &= keep - 1 {
				d.counts[d.ids[j+63-bits.TrailingZeros64(keep)]]++
			}
		}
	}
	for k := range d.columns {
		c := &d.columns[k]
		for len(c.stats) < groups {
			c.stats = append(c.stats, leafStats32{lo: math.MaxUint32})
		}
		r := &regions[c.index]
		var values [256]uint32
		if c.values {
			r.unpack32(first, end, &values)
		}
		for j := 0; j < n; j += 64 {
			present := d.selected[j/64] &^ leafBitmapWord(r.bitmap, first+j)
			for active := bits.Reverse64(present); active != 0; active &= active - 1 {
				i := j + bits.TrailingZeros64(active)
				s := &c.stats[d.ids[i]]
				s.count++
				if c.values {
					x := values[i]
					s.sum += int64(x) - 1<<31
					s.lo, s.hi = min(s.lo, x), max(s.hi, x)
				}
			}
		}
	}
}

// Before returning to the record callback only committed groups need
// materializing. A rejected batch may have additional provisional slots.
func (p *groupFold32) materializeDense(groups []laneGroup, register func(int), m *costMeter) error {
	if !p.dense.committed {
		return nil
	}
	for i := range groups {
		g := &groups[i]
		if g.accs == nil {
			register(i)
		}
		if err := p.mergeDense(i, g.accs, m); err != nil {
			return err
		}
	}
	return nil
}

// Groups created during the dense fold only need full accumulators while
// emitting one row. Earlier groups retain their ordinary prefix state.
func (p *groupFold32) finalizeDense(i int, g *laneGroup, zone zoneRef, m *costMeter) (storedRow, error) {
	a := g.accs
	if a == nil {
		if p.dense.scratch == nil {
			p.dense.scratch = newAccsForSpecs(p.specs, zone)
		}
		a = p.dense.scratch
		for _, x := range a {
			*x = acc{plan: x.plan, collation: x.collation}
		}
	}
	if err := p.mergeDense(i, a, m); err != nil {
		return nil, err
	}
	return finalizeGroup([]Value{g.key}, a)
}

func (p *groupFold32) mergeDense(i int, accs []*acc, m *costMeter) error {
	d := p.dense
	for _, j := range d.stars {
		accs[j].count += d.counts[i]
	}
	for k := range d.columns {
		c := &d.columns[k]
		s := c.stats[i]
		if s.count == 0 {
			continue
		}
		for _, j := range c.specs {
			switch accs[j].plan {
			case planMin, planMax:
				if err := mergeExtrema32(&p.types[c.index], accs[j:j+1], s.lo, s.hi, m); err != nil {
					return err
				}
			default:
				addCountsAndSum(accs[j:j+1], s.count, s.count, s.sum)
			}
		}
	}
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
