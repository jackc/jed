package jed

import (
	"errors"
	"strconv"
	"testing"
)

// Component order (builtin-registration.md D1, §8 item 10): a host registration's precedence is its
// extension-level component's place (EnvironmentBuilder.Component), set by the component's first
// registration. Host-API surface, so unit tests (CLAUDE.md §7); the corpus's tiers extension shows
// the same rules from SQL (types/host_component_order_jed.test).

// componentFns registers fs, in order, in component comp ("" for the default component).
func componentFns(comp string, fs ...*HostFunction) func(*EnvironmentBuilder) error {
	return func(b *EnvironmentBuilder) error {
		reg := func(b *EnvironmentBuilder) error {
			for _, f := range fs {
				if err := b.RegisterFunction(f); err != nil {
					return err
				}
			}
			return nil
		}
		if comp == "" {
			return reg(b)
		}
		return b.Component(comp, reg)
	}
}

// componentEnv runs steps in order on a new builder and opens a database over the result.
func componentEnv(t *testing.T, steps ...func(*EnvironmentBuilder) error) *Session {
	t.Helper()
	b := NewEnvironmentBuilder()
	for _, step := range steps {
		if err := step(b); err != nil {
			t.Fatal(err)
		}
	}
	return componentDB(t, b.Build())
}

func componentDB(t *testing.T, env *Environment) *Session {
	t.Helper()
	return dbExt(t, env,
		"CREATE TABLE c (id i32 PRIMARY KEY, s i16, i i32, b i64, r f32)",
		"INSERT INTO c VALUES (1, 2, 3, 4, 0.5)")
}

// TestComponentCoercionTieGoesToTheEarlierComponent: (i16, i16) scores 3 against both f(i32, i64)
// and f(i64, i32). Within one component that is 42725 (TestCoercionTiedHostsAreAmbiguous); across
// two, the earlier component wins (D1 item 2).
func TestComponentCoercionTieGoesToTheEarlierComponent(t *testing.T) {
	t.Parallel()
	a := func() *HostFunction { return coercionProbe("f", []string{"i32", "i64"}, "a") }
	b := func() *HostFunction { return coercionProbe("f", []string{"i64", "i32"}, "b") }
	const q = "SELECT f(s, s) FROM c WHERE id = 1"
	wantText(t, componentEnv(t, componentFns("test/a", a()), componentFns("test/b", b())), q, "a:int,int")
	wantText(t, componentEnv(t, componentFns("test/b", b()), componentFns("test/a", a())), q, "b:int,int")
	// One component: ambiguous, as PostgreSQL's one schema is.
	wantErrP(t, componentEnv(t, componentFns("test/a", a(), b())), q, "42725")
	// A component's place is its first registration, of any function: test/b registered first,
	// and entering it again later keeps that place.
	other := pickFn("other", "i64", "x")
	wantText(t, componentEnv(t, componentFns("test/b", other), componentFns("test/a", a()), componentFns("test/b", b())), q, "b:int,int")
	// The default component is placed the same way.
	wantText(t, componentEnv(t, componentFns("", coercionProbe("f", []string{"i64", "i32"}, "d")), componentFns("test/a", a())), q, "d:int,int")
	wantText(t, componentEnv(t, componentFns("test/a", a()), componentFns("", coercionProbe("f", []string{"i64", "i32"}, "d"))), q, "a:int,int")
	// A strictly cheaper match in a later component still wins (D1 item 6).
	wantText(t, componentEnv(t, componentFns("test/a", a()), componentFns("test/c", coercionProbe("f", []string{"i32", "i32"}, "c"))), q, "c:int,int")
	// The function's own component identity is not its component: two functions of one component
	// with different identities stay ambiguous.
	wantErrP(t, componentEnv(t, componentFns("test/a", a().WithComponentID("x/1"), b().WithComponentID("x/2"))), q, "42725")
}

// TestComponentDecidesAnUnknownArgument: the earliest component with a candidate decides a call
// with unknown arguments alone, 42725 included (D1 item 3).
func TestComponentDecidesAnUnknownArgument(t *testing.T) {
	t.Parallel()
	// One overload per component: the earlier decides (two in one component are 42725,
	// TestUnknownArgumentAmbiguousAmongHostOverloads).
	s := componentEnv(t, componentFns("test/a", pickFn("pick", "i32", "i32")), componentFns("test/b", pickFn("pick", "i64", "i64")))
	if v := oneVal(t, s, "SELECT pick(NULL)"); !v.IsNull() {
		t.Fatalf("pick(NULL) = %v, want NULL (strict)", v)
	}
	if v := oneValP(t, s, "SELECT pick($1)", IntValue(1)); v.str() != "i32" {
		t.Fatalf("pick($1) = %v, want i32", v)
	}
	wantErrP(t, s, "SELECT pick($1)", "22003", IntValue(3_000_000_000))
	// A later text overload does not capture an earlier component's call with an unknown argument,
	// though PostgreSQL's preference for the string category would pick it among both. A bare
	// string literal is text first (functions.md §9.1), so pick('5') is an exact match of the later
	// pick(text), as beside a built-in.
	s = componentEnv(t, componentFns("test/a", pickFn("pick", "i64", "i64")), componentFns("test/b", pickFn("pick", "text", "text")))
	if v := oneValP(t, s, "SELECT pick($1)", IntValue(5)); v.str() != "i64" {
		t.Fatalf("pick($1) = %v, want i64", v)
	}
	if v := oneVal(t, s, "SELECT pick(NULL)"); !v.IsNull() {
		t.Fatalf("pick(NULL) = %v, want NULL (strict)", v)
	}
	wantText(t, s, "SELECT pick('5')", "text")
	// In one component the string category's preference picks pick(text) for an unknown argument.
	s = componentEnv(t, componentFns("test/a", pickFn("pick", "i64", "i64"), pickFn("pick", "text", "text")))
	if v := oneValP(t, s, "SELECT pick($1)", TextValue("5")); v.str() != "text" {
		t.Fatalf("pick($1) = %v, want text", v)
	}
	// The earlier component's tie is 42725 even though the later one's text overload would be
	// preferred among all three.
	s = componentEnv(t,
		componentFns("test/a", pickFn("pick", "i32", "i32"), pickFn("pick", "i64", "i64")),
		componentFns("test/b", pickFn("pick", "text", "text")))
	wantErr(t, s, "SELECT pick(NULL)", "42725")
}

// TestComponentOrderSurvivesToBuilder: ToBuilder keeps each component's place.
func TestComponentOrderSurvivesToBuilder(t *testing.T) {
	t.Parallel()
	b0 := NewEnvironmentBuilder()
	if err := componentFns("test/a", coercionProbe("f", []string{"i32", "i64"}, "a"))(b0); err != nil {
		t.Fatal(err)
	}
	b := b0.Build().ToBuilder()
	if err := componentFns("test/b", coercionProbe("f", []string{"i64", "i32"}, "b"))(b); err != nil {
		t.Fatal(err)
	}
	wantText(t, componentDB(t, b.Build()), "SELECT f(s, s) FROM c WHERE id = 1", "a:int,int")
}

// TestComponentAggregateTieGoesToTheEarlierComponent: the aggregates are tiered the same way.
func TestComponentAggregateTieGoesToTheEarlierComponent(t *testing.T) {
	t.Parallel()
	agg := func(args []string, tag string) *HostAggregate {
		return NewHostAggregate("pickagg", args, "text", "text",
			func(_ *HostContext, _ Value, _ []Value) (Value, error) { return TextValue(tag), nil }).
			WithInitial(TextValue(""))
	}
	for _, c := range []struct {
		first, second string
	}{{"a", "b"}, {"b", "a"}} {
		mk := map[string]*HostAggregate{
			"a": agg([]string{"i32", "i64"}, "a"),
			"b": agg([]string{"i64", "i32"}, "b"),
		}
		bld := NewEnvironmentBuilder()
		for _, k := range []string{c.first, c.second} {
			if err := bld.Component("test/"+k, func(b *EnvironmentBuilder) error { return b.RegisterAggregate(mk[k]) }); err != nil {
				t.Fatal(err)
			}
		}
		s := dbExt(t, bld.Build(), "CREATE TABLE c (id i32 PRIMARY KEY, s i16)", "INSERT INTO c VALUES (1, 2)")
		wantText(t, s, "SELECT pickagg(s, s) FROM c", c.first)
	}
}

// TestComponentOperatorTierIsTheOperators: an operator's tier is the component that registered the
// operator, not its function's.
func TestComponentOperatorTierIsTheOperators(t *testing.T) {
	t.Parallel()
	fa := coercionProbe("op_a", []string{"i32", "i64"}, "a")
	fb := coercionProbe("op_b", []string{"i64", "i32"}, "b")
	op := func(fn, l, r string) func(*EnvironmentBuilder) error {
		return func(b *EnvironmentBuilder) error { return b.RegisterOperator(NewHostOperator("<#>", fn, l, r)) }
	}
	// Both functions in the default component, registered a then b; the operators in test/b
	// first, then test/a.
	s := componentEnv(t, componentFns("", fa, fb),
		func(b *EnvironmentBuilder) error { return b.Component("test/b", op("op_b", "i64", "i32")) },
		func(b *EnvironmentBuilder) error { return b.Component("test/a", op("op_a", "i32", "i64")) })
	wantText(t, s, "SELECT s <#> s FROM c WHERE id = 1", "b:int,int")
	// Unknown operands: the earliest component with a candidate decides.
	if v := oneValP(t, s, "SELECT $1 <#> $2", IntValue(1), IntValue(2)); v.str() != "b:int,int" {
		t.Fatalf("$1 <#> $2 = %v, want b:int,int", v)
	}
	// One component: ambiguous.
	s = componentEnv(t, componentFns("", coercionProbe("op_a", []string{"i32", "i64"}, "a"), coercionProbe("op_b", []string{"i64", "i32"}, "b")),
		func(b *EnvironmentBuilder) error {
			return b.Component("test/a", func(b *EnvironmentBuilder) error {
				if err := op("op_a", "i32", "i64")(b); err != nil {
					return err
				}
				return op("op_b", "i64", "i32")(b)
			})
		})
	wantErrP(t, s, "SELECT s <#> s FROM c WHERE id = 1", "42725")
}

// TestComponentScope: the scope's validation, nesting and error handling.
func TestComponentScope(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	called := false
	wantCode(t, b.Component("", func(*EnvironmentBuilder) error { called = true; return nil }), "22023")
	if called {
		t.Fatal("Component(\"\") ran its function")
	}
	// The register function's error is returned, and the scope ends with it.
	boom := errors.New("boom")
	if err := b.Component("test/a", func(*EnvironmentBuilder) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("Component error = %v, want boom", err)
	}
	if b.scope != defaultComponent {
		t.Fatalf("scope after a failed Component = %q", b.scope)
	}
	// A nested scope holds its own registrations and restores the outer one.
	err := b.Component("test/outer", func(b *EnvironmentBuilder) error {
		if err := b.RegisterFunction(pickFn("n1", "i64", "outer")); err != nil {
			return err
		}
		if err := b.Component("test/inner", func(b *EnvironmentBuilder) error {
			return b.RegisterFunction(pickFn("n2", "i64", "inner"))
		}); err != nil {
			return err
		}
		return b.RegisterFunction(pickFn("n3", "i64", "outer"))
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range b.functions {
		got[f.name] = f.component
	}
	if got["n1"] != "test/outer" || got["n2"] != "test/inner" || got["n3"] != "test/outer" {
		t.Fatalf("components = %v", got)
	}
	// A scope that registers nothing (test/a above) is not placed.
	if len(b.componentOrder) != 2 || b.componentOrder[0] != "test/outer" || b.componentOrder[1] != "test/inner" {
		t.Fatalf("component order = %q", b.componentOrder)
	}
}

// TestComponentOwnsItsTypesCasts: a cast is registered by the component that registered its source or
// target type (D1 item 5), so one extension cannot add a cast over another's type.
func TestComponentOwnsItsTypesCasts(t *testing.T) {
	t.Parallel()
	in := func(text string) (int64, error) { return strconv.ParseInt(text, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	b := NewEnvironmentBuilder()
	if err := b.Component("test/a", func(b *EnvironmentBuilder) error {
		if err := b.RegisterType(NewHostIntType("money", "test/money", HostInt64, in, out)); err != nil {
			return err
		}
		return b.RegisterFunction(NewHostFunction("money", []string{"i64"}, "money", func(_ *HostContext, args []Value) (Value, error) {
			return HostIntValue("money", args[0].num), nil
		}))
	}); err != nil {
		t.Fatal(err)
	}
	cast := func() *HostCast { return NewHostCast("i64", "money", "money", CastAssignment) }
	// Another component, and the default one, do not own money.
	wantCode(t, b.Component("test/b", func(b *EnvironmentBuilder) error { return b.RegisterCast(cast()) }), "42501")
	wantCode(t, b.RegisterCast(cast()), "42501")
	// Its own component does, entered again.
	if err := b.Component("test/a", func(b *EnvironmentBuilder) error { return b.RegisterCast(cast()) }); err != nil {
		t.Fatal(err)
	}
}
