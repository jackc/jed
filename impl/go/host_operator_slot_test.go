package jed

import (
	"context"
	"strconv"
	"strings"
	"testing"
)

// A host operand of a built-in operator and a host argument of a built-in aggregate converted
// through an implicit cast into the operand's (argument's) family (spec/design/host-types.md §5.2,
// extensibility.md §4.2.2 step 3): what the corpus (types/host_operator_slot_jed.test, over the
// layouts extension's label → text) cannot reach — a cast into a numeric family (the arithmetic,
// unary minus, sum), the family choosing among two casts, two casts into one family admitting
// neither, and a string literal the host type's input rejects.

// operatorSlotEnv registers three int64-class host types: amt with an implicit cast to i64, dual
// with implicit casts to i64 and text, and twin with implicit casts to i32 and i64.
func operatorSlotEnv(t *testing.T) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	in := func(text string) (int64, error) { return strconv.ParseInt(strings.TrimPrefix(text, "$"), 10, 64) }
	out := func(v int64) string { return "$" + strconv.FormatInt(v, 10) }
	for _, name := range []string{"amt", "dual", "twin"} {
		if err := b.RegisterType(NewHostIntType(name, "test/"+name, HostInt64, in, out)); err != nil {
			t.Fatal(err)
		}
	}
	toInt := func(fn, src, dst string) *HostFunction {
		return NewHostFunction(fn, []string{src}, dst, func(_ *HostContext, a []Value) (Value, error) {
			n, _ := a[0].HostInt()
			if dst == "text" {
				return TextValue(strconv.FormatInt(n, 10)), nil
			}
			return IntValue(n), nil
		}).WithVolatility(VolatilityImmutable).WithComponentID("test/" + fn)
	}
	casts := []struct{ fn, src, dst string }{
		{"amt_i64", "amt", "i64"},
		{"dual_i64", "dual", "i64"},
		{"dual_text", "dual", "text"},
		{"twin_i32", "twin", "i32"},
		{"twin_i64", "twin", "i64"},
	}
	for _, c := range casts {
		if err := b.RegisterFunction(toInt(c.fn, c.src, c.dst)); err != nil {
			t.Fatal(err)
		}
		if err := b.RegisterCast(NewHostCast(c.src, c.dst, c.fn, CastImplicit)); err != nil {
			t.Fatal(err)
		}
	}
	return b.Build()
}

func TestHostOperandConversion(t *testing.T) {
	db := NewInMemoryWithPageSizeForTest(4096, operatorSlotEnv(t))
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE m (id i32 PRIMARY KEY, a amt, d dual, w twin)",
		"INSERT INTO m VALUES (1, '$5', '$7', '$9'), (2, NULL, NULL, NULL), (3, '$-2', '$3', '$1')",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	cases := []struct {
		sql, want, state string
	}{
		// amt → i64 reaches the arithmetic families: + - * / %, unary minus, and the integer
		// aggregates convert.
		{sql: "SELECT a + 1, a * a, -a, 10 - a FROM m WHERE id = 1", want: "6|25|-5|5"},
		{sql: "SELECT sum(a), max(a), count(DISTINCT a) FROM m", want: "3|$5|2"},
		{sql: "SELECT string_agg(a, ',') FROM m", state: "42883"},
		// dual reaches i64 and text: + takes the integer family's, || the text family's.
		{sql: "SELECT d + 1, d || d FROM m WHERE id = 1", want: "8|77"},
		// A string literal dual's input rejects is read as text once d converts.
		{sql: "SELECT d LIKE '7%', d ~ '^7' FROM m WHERE id = 1", want: "true|true"},
		{sql: "SELECT string_agg(d, ',' ORDER BY id), sum(d) FROM m", want: "7,3|10"},
		// twin reaches i32 and i64, two types of the integer family: neither is chosen.
		{sql: "SELECT w + 1 FROM m", state: "42883"},
		{sql: "SELECT -w FROM m", state: "42883"},
		// An aggregate registered per type, as abs: twin reaches sum(i32) and sum(i64) alike,
		// 42725 (builtin-registration.md §8 item 20 (a)).
		{sql: "SELECT sum(w) FROM m", state: "42725"},
		// One implicit cast to a statistics aggregate's (f64, f64), as sin(amt) is: amt → i64 does
		// not reach f64 (§8 items 15 and 20).
		{sql: "SELECT corr(a, 1.5) FROM m", state: "42883"},
		{sql: "SELECT sin(a) FROM m", state: "42883"},
		// Each argument one implicit cast to text: bpchar → text, dual → text.
		{sql: "SELECT string_agg(CAST(d AS text)::char(2), d ORDER BY id) FROM m", want: "733"},
		// With no cast into text, the literal's input error stands.
		{sql: "SELECT w LIKE '1%' FROM m", state: "22P02"},
		// A comparison keeps its own rule: amt and i64 reconcile through amt → i64.
		{sql: "SELECT a = 5 FROM m WHERE id = 1", want: "true"},
		// A resolver-routed function (host-types.md §5.2 "A resolver-routed function's argument")
		// retries with amt → i64 once the call as written declines.
		{sql: "SELECT gcd(a, 15), lcm(a, 3), mod(a, 3), width_bucket(a, 0, 10, 5) FROM m WHERE id = 1", want: "5|15|2|3"},
		// div's rows register as signatures (builtin-registration.md §7 step 6c item 4): a host
		// argument reaches its decimal slot by one implicit cast or not at all, as for any function
		// (and PostgreSQL's can_coerce_type); amt → i64 → decimal is two.
		{sql: "SELECT div(a, 2) FROM m WHERE id = 1", state: "42883"},
		{sql: "SELECT gcd(a, 15) FROM m WHERE id = 2", want: "NULL"},
		{sql: "SELECT count(*) FROM m, LATERAL generate_series(1, m.a) g WHERE m.id = 1", want: "5"},
		// With no catalog rows every built-in type is gcd's family, so dual's two casts admit
		// neither; generate_series's rows name the integer family, which only dual → i64 reaches.
		{sql: "SELECT gcd(d, 14) FROM m", state: "42883"},
		{sql: "SELECT count(*) FROM m, LATERAL generate_series(1, m.d) g WHERE m.id = 1", want: "7"},
		{sql: "SELECT gcd(w, 3) FROM m", state: "42883"},
	}
	for _, c := range cases {
		rows, err := db.Query(ctx, c.sql)
		var got []string
		if err == nil {
			for rows.Next() {
				var cells []string
				for _, v := range rows.Row() {
					cells = append(cells, v.String())
				}
				got = append(got, strings.Join(cells, "|"))
			}
			err = rows.Err()
			rows.Close()
		}
		if c.state != "" {
			ee, ok := err.(*EngineError)
			if !ok || ee.State.Code() != c.state {
				t.Errorf("%s: err = %v, want %s", c.sql, err, c.state)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if g := strings.Join(got, ";"); g != c.want {
			t.Errorf("%s = %q, want %q", c.sql, g, c.want)
		}
	}
}
