package jed_test

import (
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// Registration and callback contracts the shared SQL corpus cannot observe.
func TestHostGistPredicate(t *testing.T) {
	b := jed.NewEnvironmentBuilder()
	if err := b.RegisterType(blobType(1)); err != nil {
		t.Fatal(err)
	}
	sig := []string{"f64", "blob", "decimal"}
	kernel := func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
		return jed.BoolValue(a[0].Kind() == jed.ValFloat64 && a[2].Kind() == jed.ValDecimal), nil
	}
	function := func(name string) *jed.HostFunction {
		return jed.NewHostFunction(name, sig, "bool", kernel).WithVolatility(jed.VolatilityImmutable)
	}
	for _, f := range []*jed.HostFunction{
		function("eligible"),
		function("nullable").WithStrict(false),
		function("stable_probe").WithVolatility(jed.VolatilityStable),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Component("other", func(b *jed.EnvironmentBuilder) error {
		return b.RegisterFunction(function("other_probe"))
	}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	p := jed.HostGistPredicate{
		Name: "eligible", Args: sig, IndexedArgs: []int{1},
		Prepare: func(index int, args []jed.Value) func([]byte) bool {
			calls++
			if index != 1 || len(args) != 2 || args[0].Kind() != jed.ValFloat64 || args[1].Kind() != jed.ValDecimal {
				t.Fatalf("unexpected probe %d, %v", index, args)
			}
			return nil // admit every bound
		},
	}
	register := func(predicates ...jed.HostGistPredicate) error {
		return b.RegisterGistOpclass("blob", &jed.HostGistOpclass{
			Name: "blob_ops", PredicateBounds: predicates,
			Union: func(_, _ []byte) []byte { return nil },
			Consistent: func([]byte, string, jed.Value) bool {
				t.Fatal("operator called")
				return false
			},
		})
	}
	for _, tc := range []struct{ name, state string }{
		{"no_such_probe", "42883"}, {"nullable", "22023"}, {"stable_probe", "22023"}, {"other_probe", "42501"},
	} {
		bad := p
		bad.Name = tc.name
		if err := register(bad); stateOf(err) != tc.state {
			t.Fatalf("%s: %v, want %s", tc.name, err, tc.state)
		}
	}
	for _, positions := range [][]int{nil, {-1}, {0}, {3}, {1, 1}} {
		bad := p
		bad.IndexedArgs = positions
		if err := register(bad); stateOf(err) != "22023" {
			t.Fatalf("indexed positions %v: %v", positions, err)
		}
	}
	if err := register(p, p); stateOf(err) != "22023" {
		t.Fatalf("duplicate strategy: %v", err)
	}
	bad := p
	bad.Prepare = nil
	if err := register(bad); stateOf(err) != "22023" {
		t.Fatalf("missing prepare: %v", err)
	}
	if err := register(p); err != nil {
		t.Fatal(err)
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: b.Build().ToBuilder().Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{
		"CREATE TABLE blobs (id i32 PRIMARY KEY, v blob)",
		"INSERT INTO blobs SELECT i,i::text::blob FROM generate_series(1,600) i",
		"CREATE INDEX blobs_v ON blobs USING gist (v)",
	} {
		if _, err := db.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	if got := queryJoined(t, db, "SELECT count(*) FROM blobs WHERE eligible(1::f32, v, 5::i32)"); got != "600" || calls != 1 {
		t.Fatalf("got %s rows, %d preparations", got, calls)
	}
}
