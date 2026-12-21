package jed

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
	"testing"
)

// SQL cannot observe the temporary encoding, including whether sparse
// partitions restore every bit of the original source position.
func TestLeafTypedOrderKeys(t *testing.T) {
	src := &typedRelation{types: []colType{
		{Scalar: scalarInt16},
		{Scalar: scalarInt32},
		{Scalar: scalarInt64},
		{Scalar: scalarBool},
		{Scalar: scalarFloat32},
		{Scalar: scalarFloat64},
		{Scalar: scalarText},
		{Scalar: scalarInt64},
		{Scalar: scalarText},
	}}
	ints := []int64{math.MinInt64, math.MinInt64 + 1, -1, 0, 1, math.MaxInt64 - 1, math.MaxInt64}
	floats := []float64{
		math.Inf(-1), -1, math.Copysign(0, -1), 0, 1, math.Nextafter(1, 2),
		math.Inf(1), math.NaN(), math.Float64frombits(0xfff8000000000001),
	}
	texts := []string{"", "\x00", "a", "a\x00", "abcdefgh", "abcdefghB", "abcdefghA", "東京"}
	var all, sparse []int
	for i := 0; i <= 8*typedBatchRows; i++ {
		f := floats[i%len(floats)]
		row := storedRow{
			IntValue(int64(i%5 - 2)), IntValue(int64(i*7919%101 - 50)), IntValue(ints[i%len(ints)]),
			BoolValue(i%2 == 0), Float32Value(float32(f)), Float64Value(f),
			TextValue(texts[i%len(texts)]), IntValue(math.MaxInt64 - int64(i%17)), NullValue(),
		}
		if i%13 == 0 {
			clear(row)
		}
		src.appendRow(row)
		all = append(all, i)
		if i%5 == 0 || i == 8*typedBatchRows {
			sparse = append(sparse, i)
		}
	}
	unordered := slices.Clone(all)
	slices.Reverse(unordered)
	slices.Reverse(sparse)
	for col := range src.types {
		for flags := 0; flags < 8; flags++ {
			order := []orderSlot{{idx: col, descending: flags&1 != 0, nullsFirst: flags&2 != 0}}
			if flags&4 != 0 {
				order = append(order, orderSlot{idx: 1, descending: true})
			}
			compare := src.positionCompare(order)
			for _, input := range [][]int{all, unordered, sparse, sparse[:typedBatchRows], sparse[:typedBatchRows-1]} {
				want, got := slices.Clone(input), slices.Clone(input)
				slices.SortFunc(want, compare)
				src.sortPositions(got, order, compare)
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("column %d flags %d length %d at %d: got position %d, want %d", col, flags, len(input), i, got[i], want[i])
					}
				}
			}
		}
	}
}

// Shifting the first word can skip all eight bytes, including bytes
// supplied by padding alone. A missing suffix still sorts before NULs.
func TestLeafTypedCommonPrefix(t *testing.T) {
	for _, keys := range [][]string{
		{"", "\x00", "\x00\x00", "\x00\x00\x00\x00\x00\x00\x00\x00abcdefgh", "\x00\x00\x00\x00\x00\x00\x00\x00abcd"},
		{"abcdefgh", "abcdefgh\x00", "abcdefgh12345678b", "abcdefgh12345678a", "abcdefgh東京"},
		{"item-9", "item-9876", "item-987", "item-987\x00", "item-9870"},
	} {
		src := &typedRelation{types: []colType{{Scalar: scalarText}, {Scalar: scalarInt32}}}
		var input []int
		for i := range 2100 {
			v := TextValue(keys[i%len(keys)])
			if i%11 == 0 {
				v = NullValue()
			}
			src.appendRow(storedRow{v, IntValue(int64(i % 7))})
			input = append(input, i)
		}
		for flags := range 4 {
			order := []orderSlot{{idx: 0, descending: flags&1 != 0, nullsFirst: flags&2 != 0}, {idx: 1, descending: true}}
			compare := src.positionCompare(order)
			got, want := slices.Clone(input), slices.Clone(input)
			src.sortPositions(got, order, compare)
			slices.SortFunc(want, compare)
			if !slices.Equal(got, want) {
				t.Fatalf("flags %d, keys %q: prefix sort differs from full comparison", flags, keys)
			}
		}
	}
}

// Exercise both digit boundaries, including the sign bit of an item
// after it moves into the upper half. The input ordinals have holes.
func TestLeafTypedRadixPositions(t *testing.T) {
	if bits.UintSize != 64 {
		t.Skip("packed sort requires 64-bit positions")
	}
	for _, top := range []int{1, 254, 255, 256, 257, 65534, 65535} {
		width := 32 - bits.Len(uint(top))
		input := make([]int, 4096)
		for i := range input {
			rank := (i * 7919) % (top + 1)
			input[i] = rank<<width | i*16
		}
		input[len(input)-1] = top<<width | ((1 << width) - 1)
		want, got := slices.Clone(input), slices.Clone(input)
		slices.Sort(want)
		allocs := testing.AllocsPerRun(5, func() {
			copy(got, input)
			radixPositions(got, width, top)
		})
		if allocs != 0 || !slices.Equal(got, want) {
			t.Fatalf("top %d: %.1f allocations, matches integer sort %t", top, allocs, slices.Equal(got, want))
		}
	}
}

func TestLeafTypedOrderKeyHeap(t *testing.T) {
	db := memDB()
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	src := &typedRelation{types: []colType{{Scalar: scalarText}, {Scalar: scalarInt32}}}
	order := []orderSlot{{idx: 0}, {idx: 1, descending: true}}
	r := &typedReader{source: src, plan: &selectPlan{order: order}, env: &evalEnv{exec: s.engine}}
	var want []int
	var size int64
	keys := []string{"abcdefghB", "z", "abcdefghA", "a"}
	for i := 0; i < 4*typedBatchRows; i++ {
		key := keys[i%len(keys)]
		size += int64(len(key))
		src.appendRow(storedRow{TextValue(key), IntValue(int64(i % 29))})
		want = append(want, i)
	}
	slices.SortFunc(want, src.positionCompare(order))
	r.count = src.n
	if err := r.selectRows(newMeter()); err != nil {
		t.Fatal(err)
	}
	for _, keep := range []int64{0, 10, 400, int64(src.n)} {
		r.plan.phys.topK = &keep
		m := newMeter()
		got, err := r.orderPositions(m)
		if err != nil || !slices.Equal(got, want[:keep]) || m.Accrued != costs.SortKey*size {
			t.Fatalf("keep %d: err %v, got %d positions, charge %d, want %d", keep, err, len(got), m.Accrued, costs.SortKey*size)
		}
	}
}

// Exercise buffer reuse, buckets larger than scratch even after several
// splits, holes in source positions and ties crossing the split boundary.
func TestLeafTypedWideRadix(t *testing.T) {
	if bits.UintSize != 64 {
		t.Skip("packed sort requires 64-bit positions")
	}
	const capacity = len(wideRadixScratch{})
	for _, n := range []int{2048, capacity - 1, capacity, capacity + 1, 4*capacity + 3} {
		width := bits.Len(uint(3 * n))
		for _, spread := range []int{7, 257, 100003} {
			input := make([]int, n)
			for i := range input {
				rank := (i * 7919) % spread
				input[i] = rank<<(width+16) | i*3
			}
			// Force a distant outlier, leaving constant middle bytes.
			input[1] |= 1 << (bits.UintSize - 2)
			want, got := slices.Clone(input), slices.Clone(input)
			slices.Sort(want)
			allocs := testing.AllocsPerRun(3, func() {
				copy(got, input)
				wideRadixPositions(got, width, bits.UintSize-1)
			})
			if allocs != 0 || !slices.Equal(got, want) {
				t.Fatalf("length %d spread %d: %.1f warm allocations, matches integer sort %t", n, spread, allocs, slices.Equal(got, want))
			}
		}
	}
	// Take exclusive ownership before inspecting the cached buffer.
	b := idleRadixScratch.Swap(nil)
	if b == nil || *b != (wideRadixScratch{}) {
		t.Fatal("scratch not returned and cleared")
	}
}

func TestLeafTypedWideRadixConcurrent(t *testing.T) {
	if bits.UintSize != 64 {
		t.Skip("packed sort requires 64-bit positions")
	}
	for seed := range 4 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			for j := range 6 {
				items := make([]int, 12000+seed*2000+j)
				for i := range items {
					items[i] = ((i*7919+seed)%10007)<<32 | i
				}
				want := slices.Clone(items)
				slices.Sort(want)
				wideRadixPositions(items, 15, 46)
				if !slices.Equal(items, want) {
					t.Fatalf("corrupt sort on iteration %d", j)
				}
			}
		})
	}
}

// Isolate scratch allocation from the input vector, CTE and result rows.
func BenchmarkWideRadixScratch(b *testing.B) {
	if bits.UintSize != 64 {
		b.Skip("packed sort requires 64-bit positions")
	}
	for _, n := range []int{2048, 10000, 16384, 16385, 60000} {
		width := bits.Len(uint(n - 1))
		data := make([]int, n)
		for i := range data {
			// Spread ranks across 62 bits and preserve the source ordinal.
			data[i] = int(uint64(i)*0x5ff541239db47b00>>2)&^((1<<width)-1) | i
		}
		for _, mode := range []string{"cold", "warm"} {
			b.Run(fmt.Sprintf("%d/%s", n, mode), func(b *testing.B) {
				items := slices.Clone(data)
				wideRadixPositions(items, width, 62)
				b.ReportAllocs()
				for b.Loop() {
					copy(items, data)
					if mode == "cold" {
						idleRadixScratch.Store(nil)
					}
					wideRadixPositions(items, width, 62)
				}
				if !slices.IsSorted(items) {
					b.Fatal("out of order")
				}
			})
		}
	}
}
