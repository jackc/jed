package jed

import (
	"encoding/binary"
	"math"
	"math/rand"
	"testing"
)

// Two different unaligned columns catch accidental reuse of the predicate
// words as summands. Check every tail, including an empty match set.
func TestLeafCross32(t *testing.T) {
	rng := rand.New(rand.NewSource(414))
	keys, values := make([]byte, 1025)[1:], make([]byte, 1027)[3:]
	var input [256][2]int32
	for i := range input {
		input[i] = [2]int32{int32(rng.Uint32()), int32(rng.Uint32())}
	}
	input[0] = [2]int32{0, math.MinInt32}
	input[1] = [2]int32{-1, math.MaxInt32}
	input[31] = [2]int32{0, 37}
	for i, row := range input {
		binary.BigEndian.PutUint32(keys[i*4:], uint32(row[0])^1<<31)
		binary.BigEndian.PutUint32(values[i*4:], uint32(row[1])^1<<31)
	}
	for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
		f, ok := rangePredicate32(op, 1<<31)
		if !ok {
			t.Fatalf("rejected comparison %v", op)
		}
		var count int
		var sum int64
		for i, row := range input {
			x := row[0]
			if op == opEq && x == 0 || op == opNe && x != 0 ||
				op == opLt && x < 0 || op == opLe && x <= 0 ||
				op == opGt && x > 0 || op == opGe && x >= 0 {
				count++
				sum += int64(row[1])
			}
			end := 4 * (i + 1)
			n, total := leafCrossSum32(keys[:end:end], values[:end:end], f)
			if n != count || total != sum {
				t.Fatalf("op %v, n=%d: got %d/%d, want %d/%d", op, i+1, n, total, count, sum)
			}
		}
	}
}

func TestLeafCross32Ceilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "cross.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, v i32, wide i32)",
		"INSERT INTO r SELECT g, CASE WHEN g%7 = 0 THEN NULL ELSE g%97 END, CASE WHEN g%3 = 0 THEN NULL ELSE g-2000 END, (g-2000)*1000000 FROM generate_series(1, 4001) AS g",
		"UPDATE r SET k = 2000000000 WHERE id = 256",
		"UPDATE r SET v = -2000000000 WHERE id = 257",
	})
	for _, sql := range []string{
		"SELECT count(*), count(v), sum(v) FROM r WHERE k > 50",
		"SELECT count(v) FROM r WHERE 1000 >= wide",
		"SELECT sum(wide) FROM r WHERE k <> 0",
		"SELECT count(*), sum(k) FROM r WHERE v <= 2147483647",
		"SELECT sum(v), sum(wide) FROM r WHERE k = 3",
		"SELECT min(v), max(v) FROM r WHERE k > 50",
		"SELECT max(wide), min(wide) FROM r WHERE k <> 0",
		"SELECT min(k) FROM r WHERE wide < 0",
		"SELECT min(k), max(v) FROM r WHERE wide >= 0",
	} {
		laneSweepMaxCost(t, s, sql, 1351)
	}
	laneSweepLifetime(t, s, "SELECT count(*), sum(v) FROM r WHERE k >= 40", 2053)
	laneSweepLifetime(t, s, "SELECT min(v), max(v) FROM r WHERE k >= 40", 2053)
}

// Compare both plain and compressed bitmaps with a row-by-row selection.
// Vary the start bit and tail length, with exceptions inside and outside
// the window and with unrelated NULLs in the two columns.
func TestLeafCrossOffsetBitmap(t *testing.T) {
	const size = 263
	rng := rand.New(rand.NewSource(72))
	for _, w := range []int{0, 1, 2} {
		limit := uint32(1)<<(8*w) - 1
		for _, base := range []uint32{0, 1<<31 - limit/2, math.MaxUint32 - limit} {
			bitmap, nulls := make([]byte, (size+7)/8), make([]byte, (size+7)/8)
			plain := paxRegion{width: 4, body: make([]byte, size*4), bitmap: bitmap}
			r := paxRegion{exc: &paxExceptions{}, width: 4, bitmap: bitmap, isFOR: true, forBW: uint8(w), forBase: uint64(base), packed: make([]byte, 1+size*w)[1:]}
			for i := range size {
				off := rng.Uint32() & limit
				x := base + off
				switch i {
				case 0, 7, 31, 32, 255, 256, 262:
					x = ^base
					r.exc.rows = binary.BigEndian.AppendUint16(r.exc.rows, uint16(i))
					r.exc.bodies = binary.BigEndian.AppendUint32(r.exc.bodies, x)
				default:
					if i%5 == 0 {
						bitmap[i/8] |= 0x80 >> (i % 8)
					}
					putBEUint(r.packed[i*w:(i+1)*w], uint64(off))
				}
				if i%7 == 0 {
					nulls[i/8] |= 0x80 >> (i % 8)
				}
				binary.BigEndian.PutUint32(plain.body[4*i:], x)
			}
			for n := 1; n <= 256; n++ {
				first := size - n
				var missing []byte
				if n%3 != 0 {
					missing = nulls
				}
				for _, k := range []uint32{0, base - 1, base, base + limit/2, base + limit, base + limit + 1, math.MaxUint32} {
					for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
						f, ok := rangePredicate32(op, k)
						if !ok {
							continue
						}
						var want [32]byte
						rows, present := 0, 0
						for j := range n {
							i := first + j
							bit := byte(0x80 >> (i % 8))
							if bitmap[i/8]&bit == 0 && binary.BigEndian.Uint32(plain.body[4*i:])-f.start <= f.span {
								rows++
								if missing == nil || missing[i/8]&bit == 0 {
									present++
									want[j/8] |= 0x80 >> (j % 8)
								}
							}
						}
						for _, region := range []*paxRegion{&r, &plain} {
							var got [32]byte
							kept, count := (crossLeaf32{filter: region}).selectRows(first, n, f, missing, &got)
							if kept != rows || count != present || got != want {
								t.Fatalf("compressed=%t w=%d base=%d first=%d n=%d filter=%+v: got %d/%d/%x, want %d/%d/%x", region.isFOR, w, base, first, n, f, kept, count, got, rows, present, want)
							}
						}
					}
				}
			}
		}
	}
}

// Leave arbitrary data in unselected slots. Neither those bytes nor any
// bytes beyond the slice may affect the result. Check every bitmap byte
// in every lane, including sparse and dense tails on unaligned input.
func TestLeafCrossSelectedSum(t *testing.T) {
	rng := rand.New(rand.NewSource(204))
	for _, w := range []int{0, 1, 2, 4} {
		body := make([]byte, 1+256*w)[1:]
		rng.Read(body)
		base := uint32(math.MaxUint32) - (uint32(1)<<(8*w) - 1)
		var values [256]int64
		for i := range values {
			slot := body[i*w : (i+1)*w]
			if i%17 == 0 {
				clear(slot)
			} else if i%19 == 0 {
				putBEUint(slot, math.MaxUint32)
			}
			values[i] = int64(base) + int64(beUint(slot)) - 1<<31
		}
		for pattern := range 258 {
			var match [32]byte
			count := 0
			var want int64
			for i, x := range values {
				selected := byte(pattern+37*(i/8))&(0x80>>(i%8)) != 0
				switch pattern {
				case 256:
					selected = i%61 == 0
				case 257:
					selected = i%61 != 0
				}
				if selected {
					match[i/8] |= 0x80 >> (i % 8)
					want += x
					count++
				}
				n := i + 1
				run := leafRun32{n: n, width: w, base: base, body: body[: w*n : w*n]}
				if got := run.selectedSum(&match, count); got != want {
					t.Fatalf("width %d, n %d, bitmap %x: got %d, want %d", w, n, match, got, want)
				}
			}
		}
	}
}
