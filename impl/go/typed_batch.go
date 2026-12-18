package jed

import "math"

const typedBatchRows = 256

// A typedBatch owns reusable execution scratch. The plan retains the SQL
// types. All columns share the same physical row positions and selection,
// even when a consumer further restricts it to one group. Bit 63 is first.
type typedBatch struct {
	rows     int
	selected [typedBatchRows / 64]uint64
	columns  []batchColumn
}

// Allocate once for a resolved set of scalar output slots. Admission of
// operators and SQL types belongs to the caller, separate from storage.
func newTypedBatch(schema []colType) (typedBatch, bool) {
	b := typedBatch{columns: make([]batchColumn, len(schema))}
	for j := range schema {
		layout, ok := schema[j].Scalar.layout()
		if !ok || !b.columns[j].init(layout.class) {
			return typedBatch{}, false
		}
	}
	return b, true
}

// Exactly one payload is populated, according to the layout class. Only
// selected, non-NULL slots have defined payloads. Views expire on reuse.
type batchColumn struct {
	class layoutClass
	nulls [typedBatchRows / 8]byte
	i16   []int16
	i32   []int32
	i64   []int64
	f32   []float32
	f64   []float64
	text  *[typedBatchRows][]byte // borrowed inline spans, nil span means NULL
}

// Only the scan and its reverse-order reader need their own array of
// span headers. All subsequent projections borrow the same array.
func (c *batchColumn) resetText(rows int) {
	if c.text == nil {
		c.text = new([typedBatchRows][]byte)
	} else {
		clear(c.text[rows:])
	}
}

func (c *batchColumn) init(class layoutClass) bool {
	c.class = class
	switch class {
	case layoutInt16:
		c.i16 = make([]int16, typedBatchRows)
	case layoutInt32:
		c.i32 = make([]int32, typedBatchRows)
	case layoutInt64:
		c.i64 = make([]int64, typedBatchRows)
	case layoutFloat32:
		c.f32 = make([]float32, typedBatchRows)
	case layoutFloat64:
		c.f64 = make([]float64, typedBatchRows)
	default:
		return false
	}
	return true
}

// Bridge for ordinary expression evaluation. The caller clears the NULL
// bitmap once per batch. Typed producers write their slices directly.
func (c *batchColumn) put(i int, v Value) {
	if v.kind == ValNull {
		c.nulls[i/8] |= 0x80 >> (i % 8)
		return
	}
	switch c.class {
	case layoutInt16:
		c.i16[i] = int16(v.num)
	case layoutInt32:
		c.i32[i] = int32(v.num)
	case layoutInt64:
		c.i64[i] = v.num
	case layoutFloat32:
		c.f32[i] = math.Float32frombits(uint32(v.num))
	case layoutFloat64:
		c.f64[i] = math.Float64frombits(uint64(v.num))
	}
}
