package jed

import (
	"cmp"
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestLeafTypedBlockHeader(t *testing.T) {
	var r typedRelation
	header := reflect.TypeOf(r.blocks).Elem().Size()
	if maxSize := 4 * reflect.TypeFor[int]().Size(); header > maxSize {
		t.Fatalf("retained header uses %d bytes, want at most %d for count and column slice", header, maxSize)
	}
}

// Check every SIMD tail and both masks. A skipped or NULL input sets
// neither bit, including for a comparison whose unsigned range wraps.
func TestLeafTypedIntegerComparison(t *testing.T) {
	for _, typ := range []scalarType{scalarInt16, scalarInt32, scalarInt64} {
		b, ok := newTypedBlock([]colType{{Scalar: typ}})
		if !ok {
			t.Fatal(typ)
		}
		c := &b.columns[0]
		values := []int64{typ.Min(), -42, -1, 0, 1, 42, typ.Max()}
		for i := range typedBatchRows {
			if i%13 == 0 {
				c.put(i, NullValue())
			} else {
				c.put(i, IntValue(values[i%len(values)]))
			}
		}
		for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
			for _, bound := range values {
				f, ok := integerPredicate(op, bound, typ.classBodyWidth())
				if !ok {
					continue
				}
				var active [4]uint64
				var want leafTruth
				for i := range typedBatchRows {
					bit := uint64(1) << (63 - i%64)
					if i%5 != 0 {
						active[i/64] |= bit
						if !c.missing(i) {
							if typedMatch(op, cmp.Compare(c.integer(i), bound)) {
								want.yes[i/64] |= bit
							} else {
								want.no[i/64] |= bit
							}
						}
					}
					if got := c.matchInteger(f, i+1, &active); got != want {
						t.Fatalf("%v %v %d at %d rows: got %+v want %+v", typ, op, bound, i+1, got, want)
					}
				}
			}
		}
	}
}

// Each concatenation produces half a window. Fill both roots, force
// growth across their boundary, then reuse the scratch after a decline.
func TestLeafTypedTextScratch(t *testing.T) {
	b := typedBatch{text: new(textWindow)}
	var src, suffix, a, z batchColumn
	for _, c := range []*batchColumn{&src, &suffix, &a, &z} {
		c.init(layoutVarbytes)
	}
	const rows = 16
	var active [4]uint64
	for i := range rows {
		src.text[i] = []byte(strings.Repeat(string(rune('a'+i)), textScratchLimit/(4*rows)))
		suffix.text[i] = []byte(strings.Repeat("!", len(src.text[i])))
		active[0] |= uint64(1) << (63 - i)
	}
	op := typedTextOp{expr: &rExpr{kind: reScalarFunc, sfunc: sfTextConcat}, growth: true}
	run := func() {
		b.text.reset(nil, 0)
		b.extra = 0
		if op.eval(&b, &active, &a, &src, &src) == nil ||
			op.eval(&b, &active, &z, &src, &suffix) == nil ||
			b.text.left != 0 || b.extra != textScratchLimit*costs.ScalarByte {
			t.Fatal("exactly full window declined or charged incorrectly")
		}
	}
	run()
	for i := range rows {
		want := strings.Repeat(string(src.text[i]), 2)
		if string(a.text[i]) != want || string(z.text[i]) != string(src.text[i])+string(suffix.text[i]) || cap(a.text[i]) != len(want) {
			t.Fatalf("growth corrupted position %d", i)
		}
	}
	if op.eval(&b, &active, &z, &src, &src) != nil || b.extra != textScratchLimit*costs.ScalarByte {
		t.Fatal("accepted or charged excess payload")
	}
	if allocs := testing.AllocsPerRun(20, run); allocs != 0 {
		t.Fatalf("warmed window allocated %v times", allocs)
	}
}

// The predicate loop compares a pair at one position directly. Check it
// against the general key comparator with sparse masks and a partial tail.
func TestLeafTypedComparison(t *testing.T) {
	wide := TextValue(strings.Repeat("東京🦊", 10))
	for _, tc := range []struct {
		left, right scalarType
		a, b        []Value
	}{
		{
			scalarBool, scalarBool,
			[]Value{BoolValue(true), BoolValue(false), BoolValue(true)},
			[]Value{BoolValue(true), BoolValue(true), BoolValue(false)},
		},
		{
			scalarInt16, scalarInt64,
			[]Value{IntValue(math.MinInt16), IntValue(1), IntValue(0)},
			[]Value{IntValue(math.MinInt64), IntValue(1), IntValue(math.MaxInt64)},
		},
		{
			scalarInt64, scalarInt32,
			[]Value{IntValue(-1), IntValue(math.MaxInt64), IntValue(math.MinInt64)},
			[]Value{IntValue(-1), IntValue(math.MaxInt32), IntValue(0)},
		},
		{
			scalarFloat32, scalarFloat64,
			[]Value{Float32Value(0), Float32Value(float32(math.NaN())), Float32Value(1)},
			[]Value{Float64Value(math.Copysign(0, -1)), Float64Value(math.Inf(1)), Float64Value(math.NaN())},
		},
		{
			scalarText, scalarText,
			[]Value{TextValue(""), TextValue("東京"), TextValue("café")},
			[]Value{TextValue(""), TextValue("大阪"), TextValue("cat")},
		},
		{
			scalarText, scalarText,
			[]Value{wide, TextValue("abcde"), TextValue("🦊🦊")},
			[]Value{wide, TextValue("🦊🦊"), wide},
		},
	} {
		block, ok := newTypedBlock([]colType{{Scalar: tc.left}, {Scalar: tc.right}})
		if !ok {
			t.Fatal(tc.left, tc.right)
		}
		block.rows = typedBatchRows - 11
		a, b := &block.columns[0], &block.columns[1]
		var active [4]uint64
		var charge int64
		var perRow [typedBatchRows]int64
		for i := range block.rows {
			l, r := tc.a[i%3], tc.b[i%3]
			if i%7 == 0 {
				l = NullValue()
			}
			if i%11 == 0 {
				r = NullValue()
			}
			a.put(i, l)
			b.put(i, r)
			if i%5 != 0 {
				active[i/64] |= 1 << (63 - i%64)
				if tc.left == scalarText && !a.missing(i) && !b.missing(i) {
					perRow[i] = (varlenCompareWork(l, r) - 1) * costs.VarlenCompare
					charge += perRow[i]
				}
			}
		}
		for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
			var want leafTruth
			for i := range block.rows {
				bit := uint64(1) << (63 - i%64)
				if active[i/64]&bit == 0 || a.missing(i) || b.missing(i) {
					continue
				}
				if typedMatch(op, a.compare(i, b, i)) {
					want.yes[i/64] |= bit
				} else {
					want.no[i/64] |= bit
				}
			}
			p := predicateBatch{native: &typedBatch{typedBlock: block}, perRow: new([typedBatchRows]int64)}
			x := typedComparison{left: &typedExpr{slot: 0}, right: &typedExpr{slot: 1}, op: op}
			if got := x.eval(&p, &active, false); p.failed || got != want || p.charge != charge {
				t.Fatalf("%v %v %v: got %+v charge %d failed %v, want %+v charge %d", tc.left, op, tc.right, got, p.charge, p.failed, want, charge)
			}
			if *p.perRow != perRow {
				t.Fatalf("%v %v %v: incorrect per-row charges", tc.left, op, tc.right)
			}
		}
	}
}

// Compare the native reductions with per-slot arithmetic at every tail
// length. Reuse the buffers with different selections and NULL patterns.
func TestLeafMultiTypedBatch(t *testing.T) {
	schema := []colType{{Scalar: scalarInt16}, {Scalar: scalarInt32}, {Scalar: scalarInt64}, {Scalar: scalarFloat32}, {Scalar: scalarFloat64}}
	b, ok := newTypedBlock(schema)
	if !ok {
		t.Fatal("rejected numeric layouts")
	}
	decimal := colType{Scalar: scalarDecimal}
	if b, ok := newTypedBlock([]colType{decimal}); !ok || b.columns[0].decimals == nil {
		t.Fatal("missing variable-scale result storage")
	}
	if _, ok := typedLayout(&decimal); ok {
		t.Fatal("variable-scale result admitted to fixed-slot evaluation")
	}
	if _, ok := newTypedBlock([]colType{{Scalar: carrierInterval}}); ok {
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
