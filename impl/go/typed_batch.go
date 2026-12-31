package jed

import "math"

const typedBatchRows = 256

// A typedBlock describes dense column storage. A relation keeps one
// header per block and the resolved SQL types once for the whole result.
type typedBlock struct {
	rows    int
	columns []batchColumn
}

// A typedBatch adds private evaluation scratch. All columns share physical
// row positions and selection, even when restricted to one group. Bit 63 is first.
type typedBatch struct {
	text *textWindow
	typedBlock
	extra    int64                  // variable work in the current evaluation
	perRow   *[typedBatchRows]int64 // optional for lazy prefix charging
	selected [typedBatchRows / 64]uint64
}

// Allocate once for a resolved set of scalar output slots. Admission of
// operators and SQL types belongs to the caller, separate from storage.
func newTypedBlock(schema []colType) (typedBlock, bool) {
	b := typedBlock{columns: make([]batchColumn, len(schema))}
	if !initTypedColumns(b.columns, schema) {
		return typedBlock{}, false
	}
	return b, true
}

func initTypedColumns(cols []batchColumn, schema []colType) bool {
	return initBlockColumns(cols, schema, false, nil)
}

func initBlockColumns(cols []batchColumn, schema []colType, retained bool, storage *columnBuffers) bool {
	for j := range schema {
		if retained && schema[j].Scalar == scalarNone && schema[j].Host == nil {
			// Untouched slots keep their original ordinals but own no
			// payload. A spill sees the same NULLs as a masked row.
			for i := range cols[j].nulls {
				cols[j].nulls[i] = 0xff
			}
			continue
		}
		if retained && retainedBinary(&schema[j]) && !typedHostSpan(&schema[j]) {
			// Retain the original carrier, including the host type. A join
			// uses its own SQL key encoder, never a text comparison.
			cols[j].class = layoutBytes
			cols[j].binary = new([typedBatchRows]Value)
			continue
		}
		if fixedDecimalColumn(&schema[j]) {
			cols[j].initDecimal(&schema[j])
			continue
		}
		if variableDecimal(&schema[j]) {
			cols[j].class = layoutDecimal
			cols[j].decimals = new([typedBatchRows]Decimal)
			continue
		}
		layout, ok := schema[j].Scalar.layout()
		if ok && retained && layout.class == layoutVarbytes {
			// Choose the representation on the first present value.
			cols[j].class = layoutVarbytes
			cols[j].host = schema[j].Host
			continue
		}
		if !ok || !cols[j].initPayload(layout.class, storage) {
			return false
		}
		if layoutClasses[layout.class].integer || layout.class == layoutVarbytes {
			cols[j].host = schema[j].Host
		}
	}
	return true
}

// Exactly one payload is populated, according to the layout class. Only
// selected, non-NULL slots have defined payloads. Views expire on reuse.
type batchColumn struct {
	class    layoutClass
	decScale int16 // signed scale of layoutDecimal
	nulls    [typedBatchRows / 8]byte
	i16      []int16
	i32      []int32
	i64      []int64 // integers or decimal coefficient words (typed_decimal.go)
	f32      []float32
	f64      []float64
	decimals *[typedBatchRows]Decimal     // exact results with per-cell scales
	truth    *[typedBatchRows / 64]uint64 // TRUE bits, independent of nulls
	text     *[typedBatchRows][]byte      // text or host bodies, nil span means NULL
	spans    *textSpans                   // compact alternative for retained spans
	binary   *[typedBatchRows]Value       // retained hash join operands
	host     *hostTypeEntry               // declared type of an integer or byte slot
}

// Forward projections can share span headers. An owned result, a scan
// or a reordered reader needs its own headers.
func (c *batchColumn) resetText(rows int) {
	c.spans = nil
	if c.text == nil {
		c.text = new([typedBatchRows][]byte)
	} else {
		clear(c.text[rows:])
	}
}

func (c *batchColumn) init(class layoutClass) bool {
	return c.initPayload(class, nil)
}

func (c *batchColumn) initPayload(class layoutClass, storage *columnBuffers) bool {
	c.class = class
	switch class {
	case layoutBool:
		c.truth = new([typedBatchRows / 64]uint64)
	case layoutVarbytes:
		if storage != nil {
			c.text = storage.textHeaders()
		} else {
			c.resetText(0)
		}
	case layoutInt16:
		c.i16 = numericColumn[int16](storage)
	case layoutInt32:
		c.i32 = numericColumn[int32](storage)
	case layoutInt64:
		c.i64 = numericColumn[int64](storage)
	case layoutFloat32:
		c.f32 = numericColumn[float32](storage)
	case layoutFloat64:
		c.f64 = numericColumn[float64](storage)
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
		if c.text != nil {
			c.text[i] = nil // a reused span also supplies the logical payload size
		}
		return
	}
	switch c.class {
	case layoutBytes:
		c.binary[i] = v
	case layoutDecimal:
		c.putDecimal(i, v.decimal())
	case layoutBool:
		c.putBool(i, v.boolVal())
	case layoutVarbytes:
		c.text[i] = []byte(v.str())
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

func (c *batchColumn) putBool(i int, value bool) {
	mask := uint64(1) << (63 - i%64)
	if value {
		c.truth[i/64] |= mask
	} else {
		c.truth[i/64] &^= mask
	}
}

func (c *batchColumn) bit(i int) uint64 {
	return c.truth[i/64] >> (63 - i%64) & 1
}

// Host carriers can share the storage bits without sharing Boolean semantics.
func leafBool(t *colType) bool {
	return t.Host == nil && t.Enum == nil && !t.Composite && t.Elem == nil && t.RangeElem == nil && t.Scalar.isClass(layoutBool)
}

// This is the common boundary for SQL expression inputs. A class may
// support a raw storage operation without supporting built-in arithmetic.
func typedLayout(t *colType) (layoutClass, bool) {
	if fixedDecimalColumn(t) {
		return layoutDecimal, true
	}
	if leafBool(t) {
		return layoutBool, true
	}
	if leafTextKey(t) {
		return layoutVarbytes, true
	}
	if t.Host != nil || !(leafFloatType(t) || t.Scalar.IsInteger() && leafIntegerLayout(t)) {
		return 0, false
	}
	l, _ := t.Scalar.layout()
	return l.class, true
}

// Storing or counting a byte body does not require class equality.
// Specialized codecs and fixed-width typmods keep their own decoders.
func typedHostSpan(t *colType) bool {
	return t.Host != nil && !t.Composite && t.Elem == nil && t.RangeElem == nil && t.Enum == nil &&
		t.Scalar.isClass(layoutVarbytes) && t.Host.class() == layoutVarbytes && t.Host.stringInput == nil &&
		t.Host.valueKind == 0 && t.Host.storedValid == nil
}

// Native key operators compare complete spans. An opaque body or one
// with a custom key can travel beside a key but cannot supply one.
func needsHostKey(t *colType) bool {
	return retainedBinary(t) && !leafBinaryKey(t)
}

// These slots preserve a host value's tag. A column typmod can narrow
// the physical width, so read its layout rather than the registry default.
func typedValueLayout(t *colType) (layoutClass, bool) {
	if typedHostSpan(t) {
		return layoutVarbytes, true
	}
	if t.Host != nil && t.Host.isIntClass() && leafIntegerLayout(t) {
		l, _ := t.Scalar.layout()
		return l.class, true
	}
	return typedLayout(t)
}

// An expression has the registered value width even when its stored
// source used a narrower typmod. Preserve the SQL tag across projections
// and grouped output, then check the operation's layout separately.
func batchExpressionType(t resolvedType) (colType, bool) {
	if t.kind == rtHost {
		slot := colType{Scalar: t.host.carrier(), Host: t.host}
		return slot, t.host.isIntClass() || typedHostSpan(&slot)
	}
	st, ok := resolvedToScalar(t)
	return colType{Scalar: st}, ok
}

type executionPaths struct {
	packedProjectionRows, mixedProjectionRows, residualRows, joinCTEInputs   uint64
	ordered, grouped, joined, conditional, distinct, countDistinct, unionAll uint64
	joinAggregate                                                            uint64
	groupResults, membership, rowNumber, reusedWindowOrder                   uint64
	declinedShape, declinedLayout, declinedExpression, declinedBudget        uint64
	replayed, materializedRows, materializedBlocks, multiWindowProbes        uint64
	forwardedBlocks                                                          uint64
}

func (c *batchColumn) missing(i int) bool { return c.nulls[i/8]&(0x80>>(i%8)) != 0 }
