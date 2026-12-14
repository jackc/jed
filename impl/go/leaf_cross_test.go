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
	} {
		laneSweepMaxCost(t, s, sql, 1351)
	}
	laneSweepLifetime(t, s, "SELECT count(*), sum(v) FROM r WHERE k >= 40", 2053)
}
