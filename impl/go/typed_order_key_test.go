package jed

import (
	"math"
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
	slices.Reverse(sparse)
	for col := range src.types {
		for flags := 0; flags < 8; flags++ {
			order := []orderSlot{{idx: col, descending: flags&1 != 0, nullsFirst: flags&2 != 0}}
			if flags&4 != 0 {
				order = append(order, orderSlot{idx: 1, descending: true})
			}
			compare := src.positionCompare(order)
			for _, input := range [][]int{all, sparse, sparse[:typedBatchRows], sparse[:typedBatchRows-1]} {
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
