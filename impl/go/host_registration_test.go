package jed

// Registration rules of builtin-registration.md §7 step 0 that are host-API surface (CLAUDE.md §7):
// function kinds by name and arity (D10), the reserved empty component (D5), and the volatility rule of a
// host call as a plan-time constant (§3.3 item 2). The resolution, EXPLAIN and collation halves are
// in the corpus (types/host_consistency_jed.test).

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestHostFunctionNameKind: a host scalar function may take a built-in scalar function's name (an
// overload), never an aggregate's, an ordered-set aggregate's, a window function's or a
// set-returning function's (42723), even at a different arity.
func TestHostFunctionNameKind(t *testing.T) {
	t.Parallel()
	kernel := func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }
	cases := []struct {
		name string
		code string
	}{
		{"count", "42723"},               // a built-in aggregate
		{"sum", "42723"},                 // a built-in aggregate
		{"jsonb_object_agg", "42723"},    // a hand-resolved built-in aggregate
		{"percentile_cont", "42723"},     // an ordered-set aggregate
		{"row_number", "42723"},          // a window function
		{"rank", "42723"},                // a window (and hypothetical-set) function
		{"generate_series", "42723"},     // a [[set_returning]] function
		{"json_to_recordset", "42723"},   // a hand-resolved set-returning function
		{"jsonb_path_query_tz", "42723"}, // a FROM-only set-returning function
		{"abs", ""},                      // a catalog scalar function: an overload
		{"lower", ""},                    // a dedicated resolver's name: an overload
		{"date_trunc", ""},               // a hand-resolved scalar name: an overload
		{"json_to_record", ""},           // a FROM-only record function: a scalar-kind name
		{"int4range", ""},                // a range constructor: an overload
		{"no_such_builtin", ""},          // a host-only name
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := NewEnvironmentBuilder().RegisterFunction(NewHostFunction(c.name, []string{"i64"}, "i64", kernel))
			if got := errCodeOf(err); got != c.code {
				t.Fatalf("RegisterFunction(%s): got %q (%v), want %q", c.name, got, err, c.code)
			}
		})
	}
	step := func(_ *HostContext, state Value, args []Value) (Value, error) { return state, nil }
	// A host aggregate may overload a built-in plain aggregate, never a different built-in kind.
	for _, c := range []struct {
		name string
		code string
	}{
		{"sum", ""},
		{"jsonb_object_agg", ""},
		{"no_such_builtin", ""},
		{"abs", "42723"},
		{"lower", "42723"},
		{"mode", "42723"},
		{"lag", "42723"},
		{"unnest", "42723"},
		{"json_to_record", "42723"},
		{"jsonb_populate_record", "42723"},
		{"jsonb_path_query_tz", "42723"},
	} {
		err := NewEnvironmentBuilder().RegisterAggregate(NewHostAggregate(c.name, []string{"i64"}, "i64", "i64", step))
		if got := errCodeOf(err); got != c.code {
			t.Fatalf("RegisterAggregate(%s): got %q (%v), want %q", c.name, got, err, c.code)
		}
	}
}

// Host scalar and aggregate overloads check all callable arities in either registration
// order, including across components.
func TestHostScalarAggregateArities(t *testing.T) {
	t.Parallel()
	step := func(_ *HostContext, state Value, _ []Value) (Value, error) { return state, nil }
	agg := func(args ...string) *HostAggregate {
		return NewHostAggregate("f", args, "i64", "i64", step).WithInitial(IntValue(0))
	}
	scalar := func(args ...string) *HostFunction { return NewHostFunction("f", args, "text", joinKernel) }
	for _, c := range []struct {
		name string
		f    *HostFunction
		a    *HostAggregate
		code string
	}{
		{"disjoint", scalar("i64", "i64"), agg("i64"), ""},
		{"default", scalar("i64", "i64").WithDefaults(IntValue(1)), agg("text"), "42723"},
		{"all defaults", scalar("i64").WithDefaults(IntValue(1)), agg(), "42723"},
		{"variadic spread", scalar("i64[]").WithVariadic(), agg("i64", "i64"), "42723"},
		{"variadic array", scalar("i64[]").WithVariadic(), agg("i64[]"), "42723"},
		{"below variadic", scalar("i64", "i64[]").WithVariadic(), agg("i64"), ""},
		{"ordered set", scalar(), NewHostOrderedSetAggregate("f", nil, []string{"i64"}, "i64", "i64", step), "42723"},
		{"window", NewHostWindowFunction("f", nil, "i64", func(*HostContext, *HostWindow) (Value, error) { return IntValue(0), nil }), agg("i64"), "42723"},
		{"set", NewHostSetFunction("f", nil, "i64", func(*HostContext, []Value) (HostRows, error) { return nil, nil }), agg("i64"), "42723"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, aggregateFirst := range []bool{false, true} {
				b := NewEnvironmentBuilder()
				first := func(b *EnvironmentBuilder) error { return b.RegisterFunction(c.f) }
				second := func(b *EnvironmentBuilder) error { return b.RegisterAggregate(c.a) }
				if aggregateFirst {
					first, second = second, first
				}
				if err := b.Component("one", first); err != nil {
					t.Fatal(err)
				}
				if err := b.Component("two", second); errCodeOf(err) != c.code {
					t.Fatalf("aggregate first %v: got %v, want %q", aggregateFirst, err, c.code)
				}
			}
		})
	}
}

// A database can have been created before its environment gained the overloaded name.
// The file's binary aggregate must not change how the preloaded binary scalar is classified.
func TestHostScalarAggregateReopen(t *testing.T) {
	t.Parallel()
	db := dbExt(t, goldenEnv(), "CREATE AGGREGATE mix(text, text) (KERNEL = 'text_string_agg')")
	image, err := db.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	b := aggEnv(t, sumSqRow("mix"), NewEngineKernelAggregate("mix", nil, "i64", "star_count")).ToBuilder()
	if err := b.RegisterFunction(NewHostFunction("mix", []string{"text", "text", "text"}, "text", joinKernel).
		WithParamNames("x", "y", "z").WithDefaults(TextValue("z"))); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(NewHostFunction("mix", []string{"i64", "i64[]"}, "text", joinKernel).WithVariadic()); err != nil {
		t.Fatal(err)
	}
	e, err := loadEngine(image, b.Build())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT mix('a'::text, 'b'::text), mix(2), mix(*)", "a|b|z|4|1"},
		{"SELECT mix(y => 'b', x => 'a'), mix(1, 2, 3, 4)", "a|b|z|1|{2,3,4}"},
	} {
		if got := queryJoinedInternal(t, e, c.sql); got != c.want {
			t.Errorf("%s: got %q, want %q", c.sql, got, c.want)
		}
	}
	for _, sql := range []string{"SELECT mix(VARIADIC 2)", "SELECT mix(VARIADIC 2) OVER ()", "SELECT mix(x => 2) OVER ()"} {
		if code := paramErrCode(t, e, sql); code != "42883" {
			t.Errorf("%s: got %s, want 42883", sql, code)
		}
	}
}

// TestBuiltinFuncKindsDisjoint: jed's own catalog gives no name two kinds (D10), and every name a
// built-in data list holds has a kind.
func TestBuiltinFuncKindsDisjoint(t *testing.T) {
	t.Parallel()
	names := map[string]bool{}
	for i := range builtinTier().aggregates {
		names[strings.ToLower(builtinTier().aggregates[i].Surface)] = true
	}
	for i := range builtinTier().windows {
		names[strings.ToLower(builtinTier().windows[i].Surface)] = true
	}
	for i := range builtinTier().setReturning {
		names[builtinTier().setReturning[i].Name] = true
	}
	for i := range builtinTier().operators {
		if builtinTier().operators[i].Kind == "function" {
			names[builtinTier().operators[i].Name] = true
		}
	}
	for _, n := range builtinTier().handResolved {
		names[n] = true
	}
	for n := range names {
		kinds := 0
		for _, is := range []bool{builtinTier().isWindowOnlyName(n), builtinTier().isAggregateName(n), builtinTier().isSetReturningName(n), builtinTier().isScalarFunc(n)} {
			if is {
				kinds++
			}
		}
		if kinds > 1 {
			t.Errorf("built-in name %s has %d kinds", n, kinds)
		}
		if builtinTier().kind(n) == funcKindNone {
			t.Errorf("built-in name %s has no kind", n)
		}
	}
	for _, n := range handResolvedSetNames() {
		if builtinTier().kind(n) != funcKindSetReturning {
			t.Errorf("%s: kind %v, want set-returning", n, builtinTier().kind(n))
		}
	}
}

// TestHostEmptyComponentRejected: the empty component identity is reserved for jed's own
// registrations, so a host function or aggregate naming it is 22023, as a host type is.
func TestHostEmptyComponentRejected(t *testing.T) {
	t.Parallel()
	kernel := func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }
	err := NewEnvironmentBuilder().RegisterFunction(NewHostFunction("f", []string{"i64"}, "i64", kernel).WithComponentID(""))
	if errCodeOf(err) != "22023" {
		t.Fatalf("function: got %v, want 22023", err)
	}
	step := func(_ *HostContext, state Value, args []Value) (Value, error) { return state, nil }
	err = NewEnvironmentBuilder().RegisterAggregate(NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithComponentID(""))
	if errCodeOf(err) != "22023" {
		t.Fatalf("aggregate: got %v, want 22023", err)
	}
	// A named component, or none, is accepted.
	if err := NewEnvironmentBuilder().RegisterFunction(NewHostFunction("f", []string{"i64"}, "i64", kernel).WithComponentID("test/f")); err != nil {
		t.Fatal(err)
	}
	if err := NewEnvironmentBuilder().RegisterFunction(NewHostFunction("f", []string{"i64"}, "i64", kernel)); err != nil {
		t.Fatal(err)
	}
}

// TestHostCallPlanTimeConstantByVolatility: a host call of constant arguments is a plan-time
// constant unless declared volatile — the built-in rule (only a volatile built-in is excluded), so a
// stable host call is one too (builtin-registration.md §3.3 item 2).
func TestHostCallPlanTimeConstantByVolatility(t *testing.T) {
	t.Parallel()
	kernel := func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }
	for _, c := range []struct {
		v    Volatility
		want bool
	}{{VolatilityImmutable, true}, {VolatilityStable, true}, {VolatilityVolatile, false}} {
		b := NewEnvironmentBuilder()
		if err := b.RegisterFunction(NewHostFunction("hf", []string{"i64"}, "i64", kernel).WithVolatility(c.v)); err != nil {
			t.Fatal(err)
		}
		reg := b.Build().hosts
		param := &rExpr{kind: reParam, index: 0}
		call, _ := hostCallNode(reg, 0, "hf", []*rExpr{param}, false)
		if got := rexprIsConstant(call); got != c.want {
			t.Errorf("volatility %d over a parameter: constant = %v, want %v", c.v, got, c.want)
		}
		col, _ := hostCallNode(reg, 0, "hf", []*rExpr{{kind: reColumn, index: 0}}, false)
		if rexprIsConstant(col) {
			t.Errorf("volatility %d over a column: constant, want not", c.v)
		}
	}
}

// Independent builds of a snapshot's function registry copy the entries but
// preserve ids. The chosen index must be independent of which copy a reader got.
func TestIndexCallAcrossRegistryCopies(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	kernel := func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }
	fn := NewHostFunction("hf", []string{"i64"}, "i64", kernel)
	if err := b.RegisterFunction(fn.WithVolatility(VolatilityImmutable).WithComponentID("test/hf")); err != nil {
		t.Fatal(err)
	}
	reg := b.Build().hosts
	other := *reg
	other.functions = slices.Clone(reg.functions)
	key, _ := hostCallNode(reg, 0, "hf", []*rExpr{{kind: reColumn, index: 0}}, false)
	operand, _ := hostCallNode(&other, 0, "hf", []*rExpr{{kind: reColumn, index: 2}}, false)
	if !exprMatch(key, 2).matches(operand) {
		t.Fatal("same function and column did not match across registry copies")
	}
}

// TestCatalogRowsReadOnlyThroughRegistry: the generated catalog rows are registerCatalogRows's input
// alone; every other reader asks a registry's reserved tier (builtin-registration.md §7 step 6a).
func TestCatalogRowsReadOnlyThroughRegistry(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f == "operators.go" || strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"catalogOperatorRows", "catalogAggregateRows", "catalogSetReturningRows", "catalogWindowRows"} {
			if bytes.Contains(src, []byte(name)) {
				t.Errorf("%s reads %s; resolution reads the registry's reserved tier", f, name)
			}
		}
	}
	// Every environment registers the one process-wide tier.
	if NewEnvironment().hosts.reservedTier() != builtinTier() {
		t.Error("an environment's reserved tier is not the process-wide one")
	}
}

// handResolvedSetNames is the reserved tier's hand-resolved names that return a set.
func handResolvedSetNames() []string {
	var out []string
	for _, n := range builtinTier().handResolved {
		if builtinTier().names[n].handSet {
			out = append(out, n)
		}
	}
	return out
}
