package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// Gather distinct source columns in table order. The public emitter uses
// Value lanes. A typed consumer supplies its own destination instead.
type projectionLanes struct {
	cols   [][]Value
	gather []int
	reuse  []bool
	rows   int
	owned  *ownedProjection
}

// Read each column once in table order. A repeated column needs only
// one writable lane while the producer fills its blocks.
type ownedProjection struct {
	dest       *typedRelation
	output     []int // table ordinal to gathered position
	target     *typedRelation
	projection []int // output to gathered position, only for aliases
	packedRows int
}

func (g *projectionLanes) initOwned(dest *typedRelation, projection []int, width int) {
	o := &ownedProjection{dest: dest, output: make([]int, width)}
	g.owned = o
	if len(projection) == len(g.gather) {
		for j, c := range projection {
			o.output[c] = j
		}
		return
	}
	o.target = dest
	o.dest = &typedRelation{types: make([]colType, len(g.gather)), storage: dest.storage}
	o.projection = make([]int, len(projection))
	for j, c := range g.gather {
		o.output[c] = j
	}
	for j, c := range projection {
		o.projection[j] = o.output[c]
		o.dest.types[o.output[c]] = dest.types[j]
	}
}

// Publish repeated columns only after the producer is finished. Full
// blocks share immutable payloads. A UNION arm may still fill the tail.
func (o *ownedProjection) publish() {
	if o.target != nil {
		o.target.appendDense(o.dest, o.projection)
	}
}

// The logical gather reserves distinct source values without row headers.
// Result admission later counts all output positions, including aliases.
func (g *projectionLanes) keyBytes() int64 {
	var total int64
	if g.owned == nil {
		for _, lane := range g.cols {
			total += memKeyBytes(lane)
		}
		return total
	}
	o := g.owned
	total = int64(o.dest.n) * int64(len(g.gather)) * memoryValue
	for _, c := range g.gather {
		j := o.output[c]
		if !o.dest.types[j].Scalar.IsText() && o.dest.types[j].DecSlot == 0 {
			continue
		}
		for _, b := range o.dest.blocks {
			if s := b.columns[j].spans; s != nil {
				total += s.payload
				continue
			}
			for i := range b.rows {
				total += b.columns[j].payloadBytes(i)
			}
		}
	}
	return total
}

func (g *projectionLanes) accepts(pk *packedLeaf) bool {
	for _, c := range g.gather {
		class, ok := typedValueLayout(&pk.colTypes[c])
		if !ok || !pk.dirs.acceptsTyped(c, class) {
			return false
		}
		// appendFixed decodes into the destination's physical lane.
		// A host typmod can require widening at the projection boundary.
		if o := g.owned; o != nil && pk.colTypes[c].Host != nil && o.dest.types[o.output[c]].Scalar != pk.colTypes[c].Scalar {
			return false
		}
	}
	return true
}

// Decode whole runs once per column. Unlike expression scratch, retained
// text must remain valid after we move to the next leaf.
func (g *projectionLanes) appendPackedRange(l *paxLeaf, first, end int) {
	o := g.owned
	for first < end {
		cols, at, n := o.dest.appendRun(end - first)
		for _, col := range g.gather {
			out := &cols[o.output[col]]
			r := &l.regions[col]
			if out.class != layoutVarbytes {
				out.appendFixed(l, r, first, at, n)
				continue
			}
			for i := range n {
				o.dest.text.store(out, at+i, tupleText(r, first+i, l.dw))
			}
		}
		first += n
	}
}

// The destination slots are fresh. Merge only the requested bits from
// each leaf word so later appends cannot inherit bits beyond this run.
func (c *batchColumn) appendFixed(l *paxLeaf, r *paxRegion, first, at, rows int) {
	if !r.elided {
		for i := 0; i < rows; {
			pos := at + i
			shift := pos % 64
			n := min(rows-i, 64-shift)
			mask := ^uint64(0) << (64 - n)
			dst := c.nulls[pos/64*8:]
			nulls := (leafBitmapWord(r.bitmap, first+i) & mask) >> shift
			binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(dst)|nulls)
			if r.isBits {
				c.truth[pos/64] |= (leafBitmapWord(r.packed, first+i) & mask) >> shift
			}
			i += n
		}
	}
	if !r.isBits {
		c.loadFixed(l, r, first, at, rows)
	}
}

// Called only after validating the whole leaf. Each slot is filled once,
// so the new block's zeroed NULL bitmap already denotes present values.
func (g *projectionLanes) appendPacked(l *paxLeaf, i int) {
	o := g.owned
	cols, at := o.dest.appendSlot()
	for _, c := range g.gather {
		out := &cols[o.output[c]]
		r := &l.regions[c]
		if out.class == layoutVarbytes {
			o.dest.text.store(out, at, tupleText(r, i, l.dw))
			continue
		}
		if !l.isNull(c, i) {
			if out.class == layoutDecimal {
				out.putWords(at, r.decimalWords(i))
				continue
			}
			word := l.fixedU64(r, i)
			switch out.class {
			case layoutBool:
				out.putBool(at, word != 0)
			case layoutInt16:
				out.i16[at] = int16(word) ^ math.MinInt16
			case layoutInt32:
				out.i32[at] = int32(word) ^ math.MinInt32
			case layoutInt64:
				out.i64[at] = int64(word) ^ math.MinInt64
			case layoutFloat32:
				out.f32[at] = math.Float32frombits(uint32(word))
			case layoutFloat64:
				out.f64[at] = math.Float64frombits(word)
			}
			continue
		}
		out.nulls[at/8] |= 0x80 >> (at % 8)
	}
}

// Only the record filter can have decoded a projected value into scratch.
// Bitmap selection works on stored bytes and leaves the scratch row stale.
func (g *projectionLanes) appendRow(n *pnode, i int, scratch *scratchRow) error {
	var cols []batchColumn
	var at int
	if g.owned != nil {
		cols, at = g.owned.dest.appendSlot()
	}
	for _, c := range g.gather {
		var v Value
		var err error
		if scratch != nil && g.reuse[c] {
			v, err = scratch.read(n, i, c)
		} else {
			v, err = readLeafColumn(n, i, c)
		}
		if err != nil {
			return err
		}
		if g.owned != nil {
			g.owned.dest.put(&cols[g.owned.output[c]], at, v)
		} else {
			g.cols[c] = append(g.cols[c], v)
		}
	}
	g.rows++
	return nil
}

type leafProjection struct {
	leafFilter
	checkInline []int
	direct      bool // this leaf can write all projected slots without record decoding
}

func compileLeafProjection(plan *selectPlan, types []colType, unitCols []int, env *evalEnv) *leafProjection {
	filter, ok := compileLeafFilter(plan, types, env)
	if !ok {
		return nil
	}
	return filter.withInlineChecks(unitCols)
}

func (filter leafFilter) withInlineChecks(unitCols []int) *leafProjection {
	p := &leafProjection{leafFilter: filter}
	for _, c := range unitCols {
		if !filter.coversBytes(c) {
			p.checkInline = append(p.checkInline, c)
		}
	}
	return p
}

func (p *leafProjection) bind(pk *packedLeaf) bool {
	if pk == nil || !p.bindFilter(pk.dirs) {
		return false
	}
	// Even rejected rows owe any storage units for output columns.
	// Leave that accounting to the record callback when needed.
	for _, c := range p.checkInline {
		if !pk.inlineColumn(c) {
			return false
		}
	}
	return true
}

// Consume a single checkpoint window. Decline before changing the
// meter or lanes if a predicate could reach a cost ceiling.
func (p *leafProjection) gatherBatch(n *pnode, first, end int, g *projectionLanes, m *costMeter) (int, error) {
	rows := end - first
	if !p.selection.canFold(rows, nil, m) {
		return 0, nil
	}
	l := n.packed.dirs
	if !p.selection.filtered {
		g.appendPackedRange(l, first, end)
		g.owned.packedRows += rows
		g.rows += rows
		return rows, nil
	}
	var match [32]byte
	kept, charge, ok := p.selectRows(l, first, rows, &match)
	if !ok {
		return 0, nil
	}
	if p.direct {
		g.owned.packedRows += kept
		g.rows += kept
		if kept == rows {
			g.appendPackedRange(l, first, end)
			m.Charge(charge)
			return rows, nil
		}
	}
	for j := 0; kept > 0; j += 64 {
		word := binary.BigEndian.Uint64(match[j/8:])
		for word != 0 {
			k := bits.LeadingZeros64(word)
			i := first + j + k
			if p.direct {
				// A run amortizes the unpacker and destination lookup.
				// Keep sparse hits on the single-position decoder.
				if count := bits.LeadingZeros64(^(word << k)); count >= 8 {
					g.appendPackedRange(l, i, i+count)
					kept -= count
					word &= math.MaxUint64 >> (k + count)
					continue
				}
				g.appendPacked(l, i)
			} else if err := g.appendRow(n, i, nil); err != nil {
				// The ordinary walk stops at the failing value. Recompute
				// only that prefix's filter cost without reading outputs again.
				done := i - first + 1
				_, cost, _ := p.selectRows(l, first, done, &[32]byte{})
				m.Charge(cost)
				return done, err
			}
			word &^= uint64(1) << 63 >> k
			kept--
		}
	}
	m.Charge(charge)
	return rows, nil
}
