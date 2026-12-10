package jed

// Registration rules of builtin-registration.md §7 step 0 that are host-API surface (CLAUDE.md §7):
// one kind per function name (D10), the reserved empty component (D5), and the volatility rule of a
// host call as a plan-time constant (§3.3 item 2). The resolution, EXPLAIN and collation halves are
// in the corpus (types/host_consistency_jed.test).

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestHostFunctionNameKind: a host scalar function may take a built-in scalar function's name (an
// overload), never an aggregate's, an ordered-set aggregate's, a window function's or a
// set-returning function's (42723); and one kind per name holds between host registrations too.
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
	// A host aggregate may overload a built-in plain aggregate, never take another kind's name.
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
	// Between host registrations: the first fixes the kind, so a host function under a host
	// aggregate's name is 42723 (and the other way, TestHostAggregateRegistrationErrors).
	b := NewEnvironmentBuilder()
	if err := b.RegisterAggregate(NewHostAggregate("acc", []string{"i64"}, "i64", "i64", step)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(NewHostFunction("acc", []string{"text"}, "text", kernel)); errCodeOf(err) != "42723" {
		t.Fatalf("function over a host aggregate: got %v, want 42723", err)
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
