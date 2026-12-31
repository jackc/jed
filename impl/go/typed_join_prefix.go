package jed

import (
	"math"
	"slices"
)

// A hash step only needs random access to a few columns of the probe.
// Keep one position per source, in physical order, and the logical row
// size. Copy the coordinates forward, never a link to an older set of
// matches. Thus even a long chain only owns the adjacent position runs.
// The original sources stay available for a spill or an ordered ON.
type joinPrefix struct {
	columns []prefixColumn
	stride  int
	blocks  []prefixBlock
	payload []int // variable columns added by this step, in right-local order
}

type prefixBlock struct {
	positions []int32
	extra     []int64 // absent for blocks without variable payloads
}

type prefixColumn struct {
	source        *typedRelation
	ordinal, slot int
}

func newJoinPrefix(left, right *typedRelation, offset int) *joinPrefix {
	// Leave larger individual sources in ordinary typed blocks. A
	// match count can exceed this bound without widening its sources.
	if (left.prefix == nil && left.n > math.MaxInt32) || right.n > math.MaxInt32 {
		return nil
	}
	p := &joinPrefix{}
	if old := left.prefix; old != nil {
		p.columns = slices.Clone(old.columns)
		p.stride = old.stride + 1
	} else {
		p.columns = make([]prefixColumn, len(left.types))
		for j := range p.columns {
			p.columns[j] = prefixColumn{left, 0, j}
		}
		p.stride = 2
	}
	for j, t := range right.types {
		p.columns[offset+j] = prefixColumn{right, p.stride - 1, j}
		if t.DecSlot != 0 || t.Scalar.IsDecimal() || t.Scalar.IsText() || retainedBinary(&t) {
			p.payload = append(p.payload, j)
		}
	}
	return p
}

func (p *joinPrefix) positions(i int) []int32 {
	start := (i % typedBatchRows) * p.stride
	return p.blocks[i/typedBatchRows].positions[start : start+p.stride]
}

// A padded relation is indistinguishable from an all-NULL column.
var missingJoinColumn = func() batchColumn {
	var c batchColumn
	for i := range c.nulls {
		c.nulls[i] = 0xff
	}
	return c
}()

func (c prefixColumn) at(positions []int32) (*batchColumn, int) {
	if i := positions[c.ordinal]; i >= 0 {
		return c.source.slot(int(i), c.slot)
	}
	return &missingJoinColumn, 0
}

func (r *typedRelation) joinSlot(i, j int) (*batchColumn, int) {
	if p := r.prefix; p != nil {
		return p.columns[j].at(p.positions(i))
	}
	return r.slot(i, j)
}

func (r *typedRelation) joinSize(pos int) int64 {
	if p := r.prefix; p != nil {
		if extra := p.blocks[pos/typedBatchRows].extra; extra != nil {
			return r.rowBytes() + extra[pos%typedBatchRows]
		}
		return r.rowBytes()
	}
	return r.sizeAt(pos, nil)
}

// The padded driver already includes the fixed width of every slot.
// An unvisited relation contributes no variable bytes.
func (s *rowSpool) pushPrefix(left *typedRelation, probe int, right *typedRelation, hit, offset int) error {
	r := s.native.source
	p := r.prefix
	size := left.joinSize(probe)
	if hit >= 0 {
		for _, j := range p.payload {
			c, i := right.slot(hit, j)
			size += c.payloadBytes(i)
		}
	}
	if ok, err := s.admitTyped(size); err != nil {
		return err
	} else if !ok {
		row := make(storedRow, len(left.types))
		left.readInto(probe, row)
		if hit >= 0 {
			right.readInto(hit, row[offset:])
		}
		return s.push(row)
	}
	if r.n%typedBatchRows == 0 {
		b := prefixBlock{positions: make([]int32, p.stride*typedBatchRows)}
		p.blocks = append(p.blocks, b)
	}
	dst := p.positions(r.n)
	if old := left.prefix; old != nil {
		copy(dst, old.positions(probe))
	} else {
		dst[0] = int32(probe)
	}
	dst[p.stride-1] = int32(hit)
	if extra := size - r.rowBytes(); extra != 0 {
		b := &p.blocks[r.n/typedBatchRows]
		if b.extra == nil {
			b.extra = make([]int64, typedBatchRows)
		}
		b.extra[r.n%typedBatchRows] = extra
	}
	r.n++
	return nil
}

// Discard ON-only values once no full-row handover is possible. A
// post-filter or computed grouping key can still spill original rows.
func (s *rowSpool) finishPrefix(plan *selectPlan, m *costMeter) error {
	r := s.native.source
	p := r.prefix
	mask := plan.joinMask()
	if plan.postJoinFilter() == nil && len(plan.groupExprs) == 0 && membershipInput(plan) == nil &&
		(!m.queryMemoryActive() || s.native.retained <= m.query.limit-*m.query.used) {
		mask = make([]bool, len(r.types))
		plan.collectResultReads(&columnReads{body: mask})
	}
	schema := slices.Clone(r.types)
	var live []int
	for j := range schema {
		if mask[j] {
			live = append(live, j)
		} else {
			schema[j] = colType{Scalar: scalarNone}
		}
	}
	for start := 0; start < r.n; start += typedBatchRows {
		if err := m.Poll(); err != nil {
			return err
		}
		b := typedBlock{rows: min(typedBatchRows, r.n-start), columns: make([]batchColumn, len(schema))}
		initBlockColumns(b.columns, schema, true, nil)
		for _, j := range live {
			c := p.columns[j]
			for i := range b.rows {
				src, at := c.at(p.positions(start + i))
				b.columns[j].copySlot(i, src, at)
			}
		}
		r.blocks = append(r.blocks, b)
	}
	r.prefix = nil
	return nil
}
