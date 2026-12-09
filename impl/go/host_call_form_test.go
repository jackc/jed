package jed

import (
	"strings"
	"testing"
)

// A host function's call notation (builtin-registration.md §3.1 items 4–5; extensibility.md §4.2.7):
// what the corpus (types/host_call_notation_jed.test) cannot express — the registration's rejections,
// the values a kernel receives through a default or a variadic spread, and resolutions over function
// sets the layouts extension does not register.

// joinKernel renders its arguments joined by '|', NULL as "∅".
func joinKernel(_ *HostContext, args []Value) (Value, error) {
	parts := make([]string, len(args))
	for i, a := range args {
		if a.IsNull() {
			parts[i] = "∅"
		} else {
			parts[i] = a.String()
		}
	}
	return TextValue(strings.Join(parts, "|")), nil
}

// Names, defaults and VARIADIC are checked at registration as PostgreSQL's CREATE FUNCTION checks
// them.
func TestCallNotationRegistrationErrors(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		f       *HostFunction
		code    string
		message string
	}{
		{NewHostFunction("f", []string{"i64", "i64"}, "text", joinKernel).WithParamNames("a"), "42P13", "1 parameter names for 2 parameters"},
		{NewHostFunction("f", []string{"i64", "i64"}, "text", joinKernel).WithParamNames("a", "a"), "42P13", `parameter name "a" used more than once`},
		{NewHostFunction("f", []string{"i64"}, "text", joinKernel).WithDefaults(IntValue(1), IntValue(2)), "42P13", "2 defaults for 1 parameters"},
		{NewHostFunction("f", []string{"i64"}, "text", joinKernel).WithDefaults(TextValue("x")), "42804", "not a value of type i64"},
		{NewHostFunction("f", []string{"i32"}, "text", joinKernel).WithDefaults(IntValue(1 << 40)), "22003", "out of range"},
		{NewHostFunction("f", []string{"i64[]"}, "text", joinKernel).WithDefaults(IntValue(1)), "42804", "not a value of type i64[]"},
		{NewHostFunction("f", []string{"anyelement"}, "text", joinKernel).WithDefaults(IntValue(1)), "0A000", "parameter 1 of type anyelement"},
		{NewHostFunction("f", []string{"family:integer"}, "text", joinKernel).WithDefaults(IntValue(1)), "0A000", "family:integer"},
		{NewHostFunction("f", []string{"i64"}, "text", joinKernel).WithVariadic(), "42P13", "VARIADIC parameter must be an array"},
		{NewHostFunction("f", []string{"i64[]", "i64"}, "text", joinKernel).WithVariadic(), "42P13", "VARIADIC parameter must be an array"},
		{NewHostFunction("f", []string{"anyelement"}, "text", joinKernel).WithVariadic(), "42P13", "VARIADIC parameter must be an array"},
		{NewHostFunction("f", nil, "text", joinKernel).WithVariadic(), "42P13", "needs a parameter"},
	} {
		err := NewEnvironmentBuilder().RegisterFunction(c.f)
		wantCode(t, err, c.code)
		if !strings.Contains(err.Error(), c.message) {
			t.Fatalf("%s%v: message %q, want it to contain %q", c.f.name, c.f.argTypeNames, err.Error(), c.message)
		}
	}
	// What PostgreSQL accepts is accepted: unnamed parameters among named ones, a NULL default, an
	// array default, and a VARIADIC T[], anyarray, anycompatiblearray or array-of-range parameter.
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("ok", []string{"i64", "text"}, "text", joinKernel).WithParamNames("", "b").WithDefaults(NullValue()),
		NewHostFunction("ok", []string{"i64[]"}, "text", joinKernel).WithVariadic().WithDefaults(ArrayValue([]Value{IntValue(1)})),
		NewHostFunction("ok", []string{"text", "anyarray"}, "text", joinKernel).WithVariadic(),
		NewHostFunction("ok", []string{"anycompatiblearray"}, "anycompatible", joinKernel).WithVariadic(),
		NewHostFunction("ok", []string{"int4range[]"}, "text", joinKernel).WithVariadic(),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatalf("%s%v: %v", f.name, f.argTypeNames, err)
		}
	}
	// VARIADIC is no part of a signature's identity, as in PostgreSQL: f(i64[]) is f(VARIADIC i64[]).
	wantCode(t, b.RegisterFunction(NewHostFunction("ok", []string{"i64[]"}, "text", joinKernel)), "42723")
}

// Named and mixed notation place each argument at its parameter, the omitted ones taking their
// defaults; a name no candidate has, a parameter given twice, or a required one omitted leaves no
// candidate (42883), and a name repeated or a positional argument after a named one is 42601.
func TestNamedArgumentsAndDefaults(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("nf", []string{"i64", "text", "i64"}, "text", joinKernel).
			WithParamNames("a", "b", "c").WithDefaults(TextValue("x"), IntValue(0)),
		NewHostFunction("pos", []string{"i64"}, "text", joinKernel).WithParamNames("x"),
		NewHostFunction("pos", []string{"text"}, "text", joinKernel).WithParamNames("y"),
		NewHostFunction("make_interval", []string{"text"}, "text", joinKernel).WithParamNames("label"),
		NewHostFunction("amb", []string{"i64"}, "text", joinKernel),
		NewHostFunction("amb", []string{"i64", "i64"}, "text", joinKernel).WithDefaults(IntValue(7)),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build())
	for _, c := range []struct{ sql, want string }{
		{"SELECT nf(1)", "1|x|0"},
		{"SELECT nf(1, 'y')", "1|y|0"},
		{"SELECT nf(1, 'y', 2)", "1|y|2"},
		{"SELECT nf(c => 5, a => 2)", "2|x|5"},
		{"SELECT nf(1, c => 3)", "1|x|3"},
		{"SELECT nf(b => 'q', a => CAST(4 AS i32))", "4|q|0"},
		{"SELECT pos(x => 1)", "1"},
		{"SELECT pos(y => 'a')", "a"},
		// A name a dedicated resolver owns: make_interval's resolver declines the name, and the host
		// function takes the call (extensibility.md §4.2 "A name a dedicated resolver owns").
		{"SELECT make_interval(label => 'x')", "x"},
		{"SELECT make_interval(days => 2)::text", "2 days"},
		{"SELECT amb(1, 2)", "1|2"},
	} {
		if v := oneVal(t, s, c.sql); v.String() != c.want {
			t.Fatalf("%s: %v, want %s", c.sql, v, c.want)
		}
	}
	for _, c := range []struct{ sql, code, message string }{
		{"SELECT nf(b => 'q')", "42883", ""},
		{"SELECT nf(1, a => 2)", "42883", ""},
		{"SELECT nf(1, d => 2)", "42883", `has no parameter named "d"`},
		{"SELECT nf(a => 1, a => 2)", "42601", "used more than once"},
		{"SELECT nf(a => 1, 2)", "42601", "positional argument cannot follow named argument"},
		{"SELECT nf()", "42883", ""},
		{"SELECT nf(1, 'y', 2, 3)", "42883", ""},
		// Both amb(i64) and amb(i64, i64 DEFAULT 7) take amb(1): ambiguous, as in PostgreSQL.
		{"SELECT amb(1)", "42725", ""},
		{"SELECT amb(CAST(1 AS i32))", "42725", ""},
		// amb has no parameter names.
		{"SELECT amb(a => 1)", "42883", `has no parameter named "a"`},
	} {
		_, err := queryOutcome(s, c.sql, nil)
		wantCode(t, err, c.code)
		if c.message != "" && !strings.Contains(err.Error(), c.message) {
			t.Fatalf("%s: message %q, want it to contain %q", c.sql, err.Error(), c.message)
		}
	}
}

// A variadic parameter collects its trailing arguments into an array of the bound element type — the
// kernel sees them converted as arguments are — or, with the VARIADIC keyword, takes an array as it is.
func TestVariadicArguments(t *testing.T) {
	t.Parallel()
	var seen []ValueKind
	record := func(_ *HostContext, args []Value) (Value, error) {
		seen = seen[:0]
		var a ArrayVal
		if err := args[len(args)-1].Scan(&a); err != nil {
			return Value{}, err
		}
		for _, e := range a.Elements {
			seen = append(seen, e.Kind())
		}
		return joinKernel(nil, args)
	}
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		// Immutable, so a call of constants folds: the folded constructor converts as the evaluated one.
		NewHostFunction("vdec", []string{"decimal[]"}, "text", record).WithVariadic().WithVolatility(VolatilityImmutable),
		NewHostFunction("vf", []string{"f64[]"}, "text", record).WithVariadic(),
		NewHostFunction("vcat", []string{"text", "anyarray"}, "text", record).WithVariadic(),
		NewHostFunction("vpick", []string{"anycompatiblearray"}, "anycompatiblearray", identityKernel).WithVariadic(),
		// A function taking the arguments as declared masks a variadic one's spread (PostgreSQL).
		NewHostFunction("vm", []string{"i64"}, "text", func(*HostContext, []Value) (Value, error) { return TextValue("plain"), nil }),
		NewHostFunction("vm", []string{"i64[]"}, "text", func(*HostContext, []Value) (Value, error) { return TextValue("variadic"), nil }).WithVariadic(),
		// A variadic parameter with a default takes a call that omits it.
		NewHostFunction("vd", []string{"text", "i64[]"}, "text", joinKernel).WithVariadic().WithDefaults(ArrayValue([]Value{})),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build())
	for _, c := range []struct {
		sql, want string
		kinds     []ValueKind
	}{
		{"SELECT vdec(1, CAST(2 AS i16), 2.5)", "{1,2,2.5}", []ValueKind{ValDecimal, ValDecimal, ValDecimal}},
		{"SELECT vf(CAST(1 AS f32), 2.5)", "{1,2.5}", []ValueKind{ValFloat64, ValFloat64}},
		{"SELECT vcat('-', 1, 2)", "-|{1,2}", []ValueKind{ValInt, ValInt}},
		{"SELECT vcat('-', VARIADIC ARRAY['a', 'b'])", "-|{a,b}", []ValueKind{ValText, ValText}},
		{"SELECT vdec(VARIADIC '{3,4}')", "{3,4}", []ValueKind{ValDecimal, ValDecimal}},
	} {
		if v := oneVal(t, s, c.sql); v.String() != c.want {
			t.Fatalf("%s: %v, want %s", c.sql, v, c.want)
		}
		if len(seen) != len(c.kinds) {
			t.Fatalf("%s: kernel saw %v, want %v", c.sql, seen, c.kinds)
		}
		for i := range seen {
			if seen[i] != c.kinds[i] {
				t.Fatalf("%s: kernel saw %v, want %v", c.sql, seen, c.kinds)
			}
		}
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT vpick(1, 2.5)", "{1,2.5}"},
		{"SELECT vm(CAST(1 AS i32))", "plain"},
		{"SELECT vm(1, 2)", "variadic"},
		{"SELECT vm(VARIADIC ARRAY[1])", "variadic"},
		{"SELECT vd('a')", "a|{}"},
		{"SELECT vd('a', 1)", "a|{1}"},
	} {
		if v := oneVal(t, s, c.sql); v.String() != c.want {
			t.Fatalf("%s: %v, want %s", c.sql, v, c.want)
		}
	}
	for _, c := range []struct{ sql, code string }{
		{"SELECT vdec()", "42883"},
		{"SELECT vdec(VARIADIC 5)", "42883"},
		{"SELECT vcat('-', 1, 'x'::text)", "42883"},
		{"SELECT vcat(VARIADIC ARRAY['a'])", "42883"},
		// Named notation does not reach a variadic function.
		{"SELECT vd(a => 'x')", "42883"},
		// The VARIADIC keyword reaches only a variadic function.
		{"SELECT vm(VARIADIC 1)", "42883"},
	} {
		_, err := queryOutcome(s, c.sql, nil)
		wantCode(t, err, c.code)
	}
}

// A bare string literal adapts to an array or range slot by the type's input, as PostgreSQL coerces
// an unknown literal (builtin-registration.md §3.1 item 5), and a bind parameter takes the slot's type.
func TestLiteralIntoContainerSlot(t *testing.T) {
	t.Parallel()
	emptyObject, err := jsonbIn("{}")
	if err != nil {
		t.Fatal(err)
	}
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("alen", []string{"text[]"}, "i64", func(_ *HostContext, a []Value) (Value, error) {
			var arr ArrayVal
			if err := a[0].Scan(&arr); err != nil {
				return Value{}, err
			}
			return IntValue(int64(len(arr.Elements))), nil
		}),
		NewHostFunction("rshow", []string{"int8range"}, "text", joinKernel),
		// The jsonpath query functions' shape: a jsonb constant default, a bare literal as a path.
		NewHostFunction("jp", []string{"jsonb", "jsonpath", "jsonb", "boolean"}, "text", joinKernel).
			WithParamNames("target", "path", "vars", "silent").
			WithDefaults(JSONBValue(emptyObject), BoolValue(false)),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build())
	if v := oneVal(t, s, "SELECT alen('{a,b,c}')"); v.String() != "3" {
		t.Fatalf("alen: %v", v)
	}
	if v := oneVal(t, s, "SELECT rshow('[1,5)')"); v.String() != "[1,5)" {
		t.Fatalf("rshow: %v", v)
	}
	if v := oneValP(t, s, "SELECT alen($1)", ArrayValue([]Value{TextValue("x")})); v.String() != "1" {
		t.Fatalf("alen($1): %v", v)
	}
	wantErrP(t, s, "SELECT alen('{a,b')", "22P02")
	if v := oneVal(t, s, `SELECT jp('{"a":1}', '$.a', silent => true)`); v.String() != `{"a": 1}|$."a"|{}|true` {
		t.Fatalf("jp: %v", v)
	}
}

// The call node is the declared-order call: EXPLAIN prints a default as its constant and a spread as
// its ARRAY constructor; a defaulted or named call of a concrete function backs an index as the
// function does.
func TestCallNotationNodeAndIndex(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("dz", []string{"i64", "i64"}, "text", joinKernel).WithParamNames("a", "b").
			WithDefaults(IntValue(9)).WithVolatility(VolatilityImmutable).WithComponentID("test/dz"),
		NewHostFunction("vs", []string{"i64[]"}, "text", joinKernel).WithVariadic(),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build(), "CREATE TABLE t (id i32 PRIMARY KEY, x i64)", "INSERT INTO t VALUES (1, 4), (2, 5)")
	for _, c := range []struct{ sql, explains string }{
		{"EXPLAIN (VERBOSE, COSTS FALSE) SELECT dz(x) FROM t", "dz(#1, 9)"},
		{"EXPLAIN (VERBOSE, COSTS FALSE) SELECT dz(b => 1, a => x) FROM t", "dz(#1, 1)"},
		{"EXPLAIN (VERBOSE, COSTS FALSE) SELECT vs(x, 2) FROM t", "vs(array[#1, 2])"},
	} {
		out, err := queryOutcome(s, c.sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range out.Rows {
			for _, v := range r {
				found = found || (!v.IsNull() && strings.Contains(v.String(), c.explains))
			}
		}
		if !found {
			t.Errorf("%s: EXPLAIN lacks %q: %v", c.sql, c.explains, out.Rows)
		}
	}
	if _, err := queryOutcome(s, "CREATE INDEX t_dz ON t (dz(x))", nil); err != nil {
		t.Fatal(err)
	}
	if v := oneVal(t, s, "SELECT id FROM t WHERE dz(x) = '5|9'"); v.String() != "2" {
		t.Fatalf("dz index: %v", v)
	}
	if v := oneVal(t, s, "SELECT id FROM t WHERE dz(a => x) = '4|9'"); v.String() != "1" {
		t.Fatalf("dz named: %v", v)
	}
}
