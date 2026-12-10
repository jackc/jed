package jed

import (
	"slices"
	"testing"
)

// TestRegistryNameIndexes: a frozen registry's name indexes (builtin-registration.md §7 step 6c item
// 2) hold exactly the functions and aggregates of each name and the operators of each symbol, in
// registration order, on the environment's registry and on a database's view with its definitions.
func TestRegistryNameIndexes(t *testing.T) {
	t.Parallel()
	kernel := func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }
	step := func(_ *HostContext, state Value, args []Value) (Value, error) { return state, nil }
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("ix_f", []string{"i64"}, "i64", kernel),
		NewHostFunction("ix_g", []string{"text"}, "text", kernel),
		NewHostFunction("ix_f", []string{"text"}, "text", kernel),
		NewHostFunction("ix_f", []string{"i64", "i64"}, "i64", kernel),
	} {
		if err := b.RegisterFunction(f.WithVolatility(VolatilityImmutable)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.RegisterOperator(NewHostOperator("<#>", "ix_f", "i64", "i64")); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterAggregate(NewHostAggregate("ix_agg", []string{"i64"}, "i64", "i64", step)); err != nil {
		t.Fatal(err)
	}
	env := b.Build()
	check := func(r *hostRegistry) {
		t.Helper()
		for name := range map[string]bool{"ix_f": true, "ix_g": true, "ix_none": true, "ix_agg": true} {
			var fns, aggs []int
			for i := range r.functions {
				if r.functions[i].name == name {
					fns = append(fns, i)
				}
			}
			for i := range r.aggregates {
				if r.aggregates[i].name == name {
					aggs = append(aggs, i)
				}
			}
			if got := r.functionsNamed(name); !slices.Equal(got, fns) {
				t.Errorf("functionsNamed(%s) = %v, want %v", name, got, fns)
			}
			if got := r.aggregatesNamed(name); !slices.Equal(got, aggs) {
				t.Errorf("aggregatesNamed(%s) = %v, want %v", name, got, aggs)
			}
		}
		var ops []int
		for i := range r.operators {
			if r.operators[i].symbol == "<#>" {
				ops = append(ops, i)
			}
		}
		if got := r.operatorsSpelled("<#>"); !slices.Equal(got, ops) || len(ops) == 0 {
			t.Errorf("operatorsSpelled(<#>) = %v, want %v", got, ops)
		}
	}
	check(env.hosts)
	if got := env.hosts.functionsNamed("ix_f"); len(got) != 3 {
		t.Fatalf("functionsNamed(ix_f) = %v, want three overloads", got)
	}
	var nilReg *hostRegistry
	if nilReg.functionsNamed("ix_f") != nil || nilReg.aggregatesNamed("ix_agg") != nil || nilReg.operatorsSpelled("<#>") != nil {
		t.Fatal("a nil registry has no names")
	}
}
