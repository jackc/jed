package jed

// What the corpus cannot express for the bitwise operators (spec/design/functions.md §2.1): the EXPLAIN
// form, and agreement of a folded constant with the same operator over columns. Results are in
// expr/bitwise.test.

import (
	"fmt"
	"testing"
)

func TestBitwiseExplain(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	rows := query(t, db, "EXPLAIN (VERBOSE, COSTS OFF) SELECT v & 6, v | 1, v # 2, ~v, v << 3, v >> id, 6 & 3 FROM t")
	want := "Full scan; touched=2; output=[(#1 & 6), (#1 | 1), (#1 # 2), (~#1), (#1 << 3), (#1 >> #0), 2]"
	if got := rows[0][2].str(); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// TestBitwiseFoldAgrees: a constant expression folds to the value the operator gives over columns, for
// every width, operator and boundary operand.
func TestBitwiseFoldAgrees(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a16 i16, b16 i16, a32 i32, b32 i32, a64 i64, b64 i64, n i32)")
	operands := map[string][][2]string{
		"16": {{"-32768", "32767"}, {"-1", "5"}, {"21845", "-2"}},
		"32": {{"-2147483648", "2147483647"}, {"-1", "5"}, {"1431655765", "-2"}},
		"64": {{"-9223372036854775808", "9223372036854775807"}, {"-1", "5"}, {"6148914691236517205", "-2"}},
	}
	for i := range 3 {
		for _, n := range []string{"0", "1", "15", "31", "32", "63", "64", "-1"} {
			run(t, db, "DELETE FROM t")
			run(t, db, fmt.Sprintf("INSERT INTO t VALUES (1, %s, %s, %s, %s, %s, %s, %s)",
				operands["16"][i][0], operands["16"][i][1], operands["32"][i][0], operands["32"][i][1],
				operands["64"][i][0], operands["64"][i][1], n))
			for _, w := range []string{"16", "32", "64"} {
				a, b := "a"+w, "b"+w
				ca, cb := "("+operands[w][i][0]+")::i"+w, "("+operands[w][i][1]+")::i"+w
				for _, e := range [][2]string{
					{a + " & " + b, ca + " & " + cb},
					{a + " | " + b, ca + " | " + cb},
					{a + " # " + b, ca + " # " + cb},
					{"~" + a, "~" + ca},
					{a + " << n", ca + " << (" + n + ")"},
					{a + " >> n", ca + " >> (" + n + ")"},
				} {
					got := query(t, db, "SELECT "+e[0]+" FROM t")[0][0]
					want := query(t, db, "SELECT "+e[1])[0][0]
					if got.String() != want.String() {
						t.Errorf("%s = %s over columns, %s folded (%s)", e[0], got, want, e[1])
					}
				}
			}
		}
	}
}
