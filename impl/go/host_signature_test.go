package jed

import (
	"strings"
	"testing"
)

// Host functions with family, polymorphic and container signatures (builtin-registration.md §3.1
// items 1–2; extensibility.md §4.2.6): what the corpus (types/host_signature_jed.test) cannot express —
// the registration's rejections, the values a kernel receives, the checked result, and the
// candidate tie rule.

func identityKernel(_ *HostContext, args []Value) (Value, error) { return args[0], nil }

// A signature the slots cannot decide, or a name no type or family spells, is rejected at
// registration.
func TestGenericSignatureRegistrationErrors(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args    []string
		result  string
		code    string
		message string
	}{
		{[]string{"family:nope"}, "i64", "42704", "unknown argument type family:nope"},
		{[]string{"nope[]"}, "i64", "42704", "unknown argument type nope[]"},
		{[]string{"i64"}, "nope[]", "42704", "unknown result type nope[]"},
		{[]string{"i32"}, "anyelement", "42P13", "requires at least one input of type anyelement, anyarray, anyenum or anyrange"},
		{[]string{"anycompatible"}, "anyarray", "42P13", "requires at least one input of type anyelement"},
		{[]string{"anyelement"}, "anyrange", "42P13", "requires at least one input of type anyrange"},
		{[]string{"anyarray"}, "anycompatible", "42P13", "requires at least one input of type anycompatible"},
		{[]string{"i32"}, "promoted", "42P13", "requires at least one family slot"},
		{[]string{"family:integer", "family:float"}, "promoted", "42P13", "from one family"},
		{[]string{"i32"}, "same_as_input:2", "42P13", "names argument 2 of 1"},
		{[]string{"i32"}, "same_as_input:0", "42P13", "names argument 0 of 1"},
		{[]string{"i32"}, "same_as_input:x", "42P13", "names no argument"},
		{[]string{"family:integer"}, "family:integer", "42P13", "a family is not a result type"},
	} {
		b := NewEnvironmentBuilder()
		err := b.RegisterFunction(NewHostFunction("f", c.args, c.result, identityKernel))
		wantCode(t, err, c.code)
		if !strings.Contains(err.Error(), c.message) {
			t.Fatalf("%v → %s: message %q, want it to contain %q", c.args, c.result, err.Error(), c.message)
		}
	}
	// The signatures PostgreSQL's CREATE FUNCTION accepts are accepted.
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("ok", []string{"anyelement"}, "anyarray", identityKernel),
		NewHostFunction("ok", []string{"anyarray"}, "anyelement", identityKernel),
		NewHostFunction("ok", []string{"anyrange"}, "anyelement", identityKernel),
		NewHostFunction("ok", []string{"anyenum"}, "anyelement", identityKernel),
		NewHostFunction("ok", []string{"anycompatiblearray"}, "anycompatible", identityKernel),
		NewHostFunction("ok", []string{"family:integer", "family:integer"}, "promoted", identityKernel),
		NewHostFunction("ok", []string{"i32", "text"}, "same_as_input:2", identityKernel),
		NewHostFunction("ok", []string{"i32[][]"}, "i32range", identityKernel),
		NewHostFunction("ok", []string{"family:float"}, "text", identityKernel),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatalf("%s%v: %v", f.name, f.argTypeNames, err)
		}
	}
	// One signature per name: a one-member family is its type, and T[][] is T[].
	wantCode(t, b.RegisterFunction(NewHostFunction("ok", []string{"anyelement"}, "anyelement", identityKernel)), "42723")
	wantCode(t, b.RegisterFunction(NewHostFunction("ok", []string{"i32[]"}, "i64", identityKernel)), "42723")
	if err := b.RegisterFunction(NewHostFunction("one", []string{"text"}, "text", identityKernel)); err != nil {
		t.Fatal(err)
	}
	wantCode(t, b.RegisterFunction(NewHostFunction("one", []string{"family:text"}, "text", identityKernel)), "42723")
	// A lane kernel and an engine kernel take concrete scalar types only.
	lane := func(*HostContext, []Lane, *LaneOut) error { return nil }
	wantCode(t, b.RegisterFunction(NewHostLaneFunction("l", []string{"family:integer"}, "i64", lane)), "22023")
	wantCode(t, b.RegisterFunction(NewHostLaneFunction("l", []string{"i64"}, "i64[]", lane)), "22023")
	wantCode(t, b.RegisterFunction(NewEngineKernelFunction("k", []string{"anyelement", "anyelement"}, "anyelement", "int64_add")), "22023")
	// A polymorphic pseudo-type name is no host type's.
	wantCode(t, b.RegisterType(NewHostIntType("anyelement", "test/anyelement", HostInt64, nil, nil)), "42710")
	// A cast or operator binds a concrete function only.
	if err := b.RegisterFunction(NewHostFunction("to_text", []string{"anyelement"}, "text", identityKernel)); err != nil {
		t.Fatal(err)
	}
	wantCode(t, b.RegisterOperator(NewHostOperator("+", "ok", "i32", "i32")), "42883")
}

// The kernel receives each argument converted to the type its call's binding decided: an integer
// family member as itself, anycompatible arguments as their common type, an array whose elements
// widen with them widened.
func TestGenericKernelReceivesCallTypes(t *testing.T) {
	t.Parallel()
	var seen []ValueKind
	record := func(_ *HostContext, args []Value) (Value, error) {
		seen = seen[:0]
		for _, a := range args {
			seen = append(seen, a.Kind())
		}
		return args[len(args)-1], nil
	}
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("pick", []string{"anycompatible", "anycompatible"}, "anycompatible", record),
		NewHostFunction("fl", []string{"family:float"}, "same_as_input", record),
		NewHostFunction("dec", []string{"family:decimal", "anyelement"}, "same_as_input:2", record),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build())
	for _, c := range []struct {
		sql  string
		want []ValueKind
	}{
		{"SELECT pick(CAST(1 AS i32), 2.5)", []ValueKind{ValDecimal, ValDecimal}},
		{"SELECT pick(2.5, CAST(1 AS i16))", []ValueKind{ValDecimal, ValDecimal}},
		{"SELECT pick(CAST(1 AS f32), CAST(2 AS f64))", []ValueKind{ValFloat64, ValFloat64}},
		{"SELECT fl(CAST(1 AS f32))", []ValueKind{ValFloat32}},
		{"SELECT fl(CAST(1 AS f64))", []ValueKind{ValFloat64}},
		// An integer fills a decimal (one-member family) slot converted to decimal.
		{"SELECT dec(CAST(3 AS i32), 'x'::text)", []ValueKind{ValDecimal, ValText}},
	} {
		if _, err := queryOutcome(s, c.sql, nil); err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if len(seen) != len(c.want) {
			t.Fatalf("%s: kernel saw %v, want %v", c.sql, seen, c.want)
		}
		for i := range seen {
			if seen[i] != c.want[i] {
				t.Fatalf("%s: kernel saw %v, want %v", c.sql, seen, c.want)
			}
		}
	}
}

// A generic call's result is checked against the type its rule decided for the call: another kind
// is 22000, an integer outside the decided width 22003, an array element or enum label not of the
// type 22000.
func TestGenericResultChecked(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("as_text", []string{"anyelement"}, "anyelement", func(*HostContext, []Value) (Value, error) {
			return TextValue("x"), nil
		}),
		NewHostFunction("big", []string{"family:integer"}, "same_as_input", func(*HostContext, []Value) (Value, error) {
			return IntValue(40000), nil
		}),
		NewHostFunction("mixed", []string{"anyelement"}, "anyarray", func(*HostContext, []Value) (Value, error) {
			return ArrayValue([]Value{IntValue(1), TextValue("y")}), nil
		}),
		NewHostFunction("fixed_arr", []string{"i32"}, "i64[]", func(*HostContext, []Value) (Value, error) {
			return ArrayValue([]Value{IntValue(1), NullValue()}), nil
		}),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build())
	for _, c := range []struct{ sql, code string }{
		{"SELECT as_text(CAST(1 AS i32))", "22000"},
		{"SELECT big(CAST(1 AS i16))", "22003"},
		{"SELECT mixed(CAST(1 AS i64))", "22000"},
	} {
		_, err := queryOutcome(s, c.sql, nil)
		wantCode(t, err, c.code)
	}
	if v := oneVal(t, s, "SELECT as_text('a'::text)"); v.String() != "x" {
		t.Fatalf("as_text: %v", v)
	}
	if v := oneVal(t, s, "SELECT big(CAST(1 AS i32))"); v.String() != "40000" {
		t.Fatalf("big: %v", v)
	}
	if v := oneVal(t, s, "SELECT fixed_arr(1)"); v.String() != "{1,NULL}" {
		t.Fatalf("fixed_arr: %v", v)
	}
}

// Among host candidates tied on cost, the one whose slots more arguments fill with their own type
// wins, a polymorphic slot never counting (PostgreSQL's func_select_candidate).
func TestGenericTieMostExact(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("tie", []string{"i64", "i64"}, "text", func(*HostContext, []Value) (Value, error) {
			return TextValue("concrete"), nil
		}).WithStrict(false),
		NewHostFunction("tie", []string{"anyelement", "anyelement"}, "text", func(*HostContext, []Value) (Value, error) {
			return TextValue("generic"), nil
		}).WithStrict(false),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build())
	for _, c := range []struct{ sql, want string }{
		{"SELECT tie(CAST(1 AS i64), NULL)", "concrete"},
		{"SELECT tie(CAST(1 AS i32), CAST(2 AS i32))", "generic"},
		{"SELECT tie('a'::text, NULL)", "generic"},
	} {
		if v := oneVal(t, s, c.sql); v.String() != c.want {
			t.Fatalf("%s: %v, want %s", c.sql, v, c.want)
		}
	}
	// Two NULLs: both admit them at no cost, neither counts an exact argument, and the unknown
	// positions' categories (N against P) leave both: ambiguous (42725).
	_, err := queryOutcome(s, "SELECT tie(NULL, NULL)", nil)
	wantCode(t, err, "42725")
}

// A bind parameter in a polymorphic slot takes the type the other arguments bind (PostgreSQL's rule
// for an unknown argument); alone in the anyelement family it cannot be typed (42804).
func TestGenericParameters(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("pick", []string{"anycompatible", "anycompatible"}, "anycompatible", identityKernel),
		NewHostFunction("same", []string{"anyelement"}, "anyelement", identityKernel),
		NewHostFunction("twice", []string{"family:integer"}, "same_as_input", func(_ *HostContext, a []Value) (Value, error) {
			return IntValue(2 * a[0].num), nil
		}),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build())
	if v := oneValP(t, s, "SELECT pick($1, CAST(2 AS i64))", IntValue(7)); v.String() != "7" {
		t.Fatalf("pick($1, i64): %v", v)
	}
	if v := oneValP(t, s, "SELECT twice($1)", IntValue(21)); v.String() != "42" {
		t.Fatalf("twice($1): %v", v)
	}
	wantErrP(t, s, "SELECT same($1)", "42804", IntValue(1))
	if v := oneValP(t, s, "SELECT same(CAST($1 AS i32))", IntValue(5)); v.String() != "5" {
		t.Fatalf("same($1::i32): %v", v)
	}
}
