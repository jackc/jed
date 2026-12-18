package jed

import (
	"math"
	"testing"
)

// Compare the native reductions with per-slot arithmetic at every tail
// length. Reuse the buffers with different selections and NULL patterns.
func TestLeafMultiTypedBatch(t *testing.T) {
	schema := []colType{{Scalar: scalarInt16}, {Scalar: scalarInt32}, {Scalar: scalarInt64}, {Scalar: scalarFloat32}, {Scalar: scalarFloat64}}
	b, ok := newTypedBatch(schema)
	if !ok {
		t.Fatal("rejected numeric layouts")
	}
	if _, ok := newTypedBatch([]colType{{Scalar: scalarBool}}); ok {
		t.Fatal("accepted unsupported layout")
	}
	for j, limit := range []int64{math.MaxInt16, math.MaxInt32} {
		c := &b.columns[j]
		for rows := typedBatchRows; rows > 0; rows-- {
			for _, stride := range []int{1, 3, 19} {
				clear(c.nulls[:])
				var selected, present [32]byte
				want := leafStats32{lo: math.MaxUint32}
				for i := range rows {
					x := []int64{-limit - 1, limit, 0, -1, int64(i)}[i%5]
					if i%stride != 0 {
						continue
					}
					selected[i/8] |= 0x80 >> (i % 8)
					if stride != 1 && (i+rows)%7 == 0 {
						c.put(i, Value{kind: ValNull})
						continue
					}
					c.put(i, IntValue(x))
					want.count++
					want.sum += x
					key := uint32(x) ^ 1<<31
					want.lo, want.hi = min(want.lo, key), max(want.hi, key)
				}
				count := selectedBitmap(rows, c.nulls[:], 0, &selected, 0, &present)
				got := c.stats32(rows, &present, count, true, true)
				if got != want {
					t.Fatalf("class %v rows %d stride %d: got %+v want %+v", c.class, rows, stride, got, want)
				}
			}
		}
	}
	// Exact values including signed zero survive the evaluator bridge.
	for i, x := range []int64{math.MinInt64, -1, 0, math.MaxInt64} {
		b.columns[2].put(i, IntValue(x))
	}
	var words [4]uint64
	b.columns[2].order64(words[:])
	if words != [4]uint64{0, math.MaxInt64, 1 << 63, math.MaxUint64} {
		t.Fatal(words)
	}
	z := math.Copysign(0, -1)
	b.columns[3].put(0, Float32Value(float32(z)))
	b.columns[4].put(0, Float64Value(z))
	for _, j := range []int{3, 4} {
		var scratch [1]float64
		if !math.Signbit(b.columns[j].floats(scratch[:])[0]) {
			t.Fatalf("lost negative zero in column %d", j)
		}
	}
}
