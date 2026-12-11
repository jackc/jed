package jed

import (
	"context"
	"strconv"
	"strings"
	"testing"
)

// TestHostOperatorRankedWithReserved holds D1 items 2–3 for operators (builtin-registration.md §7
// step 6c item 3): a host operand that both a host operator (by coercing the other operand) and the
// reserved operators (through its implicit cast into a built-in type, extensibility.md §4.2.2 step
// 3) take is ranked by the coercion pass over both, the cheaper winning and a tie going to the
// reserved tier; an exact host match takes the call before any coercion.
func TestHostOperatorRankedWithReserved(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		castCost int
		sql      string
		want     string
	}{
		// dual + 2.5: the host +(dual, f64) costs decimal → f64 (4); the reserved i64 + decimal
		// costs the cast dual → i64 plus i64 → decimal (3).
		{castCost: 1, sql: "SELECT d + 2.5 FROM m", want: "9.5"},  // a tie (1 + 3 = 4): the reserved tier
		{castCost: 2, sql: "SELECT d + 2.5 FROM m", want: "host"}, // host: 4 < 2 + 3
		// dual + i32: the host costs i32 → f64 (4), the reserved the cast alone: the reserved.
		{castCost: 2, sql: "SELECT d + CAST(2 AS i32) FROM m", want: "9"},
		{castCost: 1, sql: "SELECT d + 2.5::f64 FROM m", want: "host"}, // an exact host match
	} {
		b := NewEnvironmentBuilder()
		in := func(text string) (int64, error) { return strconv.ParseInt(strings.TrimPrefix(text, "$"), 10, 64) }
		out := func(v int64) string { return "$" + strconv.FormatInt(v, 10) }
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(b.RegisterType(NewHostIntType("dual", "test/dual", HostInt64, in, out)))
		must(b.RegisterFunction(NewHostFunction("dual_i64", []string{"dual"}, "i64", func(_ *HostContext, a []Value) (Value, error) {
			n, _ := a[0].HostInt()
			return IntValue(n), nil
		}).WithVolatility(VolatilityImmutable)))
		must(b.RegisterCast(NewHostCast("dual", "i64", "dual_i64", CastImplicit).WithCost(c.castCost)))
		must(b.RegisterFunction(NewHostFunction("dual_plus_f64", []string{"dual", "f64"}, "text", func(_ *HostContext, _ []Value) (Value, error) {
			return TextValue("host"), nil
		}).WithVolatility(VolatilityImmutable)))
		must(b.RegisterOperator(NewHostOperator("+", "dual_plus_f64", "dual", "f64")))
		db := NewInMemoryWithPageSizeForTest(4096, b.Build())
		for _, sql := range []string{"CREATE TABLE m (id i32 PRIMARY KEY, d dual)", "INSERT INTO m VALUES (1, '$7')"} {
			if _, err := db.Exec(ctx, sql); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		rows, err := db.Query(ctx, c.sql)
		if err != nil {
			t.Fatalf("cast cost %d: %s: %v", c.castCost, c.sql, err)
		}
		var got []string
		for rows.Next() {
			got = append(got, rows.Row()[0].String())
		}
		rows.Close()
		if strings.Join(got, ",") != c.want {
			t.Errorf("cast cost %d: %s = %v, want %s", c.castCost, c.sql, got, c.want)
		}
	}
}

// TestJSONbDeleteRanksAtNoCost holds the cost a built-in operator chosen without the operator matcher
// reports (resolveBinary's ranking, D1 item 2): jsonb `-` is the delete operator, chosen by its
// left operand's type alone, so it costs 0 — a host `-(jsonb, decimal)` reaching `jsonb - i32` by
// coercion never takes the call. Before the fix the cost the nested `1.5::decimal + 1.0::f64` left behind
// (decimal → f64, 4) outranked the host operator's i32 → decimal.
func TestJSONbDeleteRanksAtNoCost(t *testing.T) {
	ctx := context.Background()
	b := NewEnvironmentBuilder()
	if err := b.RegisterFunction(NewHostFunction("jb_minus_dec", []string{"jsonb", "decimal"}, "text", func(_ *HostContext, _ []Value) (Value, error) {
		return TextValue("host"), nil
	}).WithVolatility(VolatilityImmutable)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterOperator(NewHostOperator("-", "jb_minus_dec", "jsonb", "decimal")); err != nil {
		t.Fatal(err)
	}
	db := NewInMemoryWithPageSizeForTest(4096, b.Build())
	for _, c := range []struct{ sql, want string }{
		{"SELECT '[1, 2, 3, 4]'::jsonb - CAST(1.5::decimal + 1.0::f64 AS i32)", "[1, 2, 3]"},
		{"SELECT '[1, 2, 3, 4]'::jsonb - 2", "[1, 2, 4]"},
		{"SELECT '[1, 2, 3, 4]'::jsonb - 2.5", "host"},
	} {
		rows, err := db.Query(ctx, c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		var got []string
		for rows.Next() {
			got = append(got, rows.Row()[0].String())
		}
		rows.Close()
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s = %v, want %s", c.sql, got, c.want)
		}
	}
}
