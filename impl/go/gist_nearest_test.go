package jed

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// An instrumented nonspatial opclass distinguishes best-first pruning from sorting
// every exact distance. The upper and lower endpoints are one-byte integers.
func TestHostGistNearest(t *testing.T) {
	b := NewEnvironmentBuilder()
	input := func(text string) ([]byte, error) { n, e := strconv.ParseUint(text, 10, 8); return []byte{byte(n)}, e }
	output := func(body []byte) string { return strconv.Itoa(int(body[0])) }
	if err := b.RegisterType(NewHostType("marker", "test/marker", input, output)); err != nil {
		t.Fatal(err)
	}
	calls := 0
	exact := func(_ *HostContext, args []Value) (Value, error) {
		calls++
		marker, probe := args[0].HostBody()[0], args[1].f64()
		if probe == 7 && marker == 220 {
			return Value{}, newError(InvalidParameterValue, "incompatible markers")
		}
		return Float64Value(math.Abs(float64(marker) - probe)), nil
	}
	register := func(name, symbol string, strict bool, volatility Volatility) error {
		f := NewHostFunction(name, []string{"marker", "f64"}, "f64", exact).
			WithStrict(strict).WithVolatility(volatility)
		if err := b.RegisterFunction(f); err != nil {
			return err
		}
		return b.RegisterOperator(NewHostOperator(symbol, name, "marker", "f64"))
	}
	if err := register("apart", "<->", true, VolatilityImmutable); err != nil {
		t.Fatal(err)
	}
	if err := register("non_strict", "<#>", false, VolatilityImmutable); err != nil {
		t.Fatal(err)
	}
	if err := register("unstable", "<%>", true, VolatilityStable); err != nil {
		t.Fatal(err)
	}
	if err := b.Component("other", func(*EnvironmentBuilder) error {
		return register("other_distance", "<@>", true, VolatilityImmutable)
	}); err != nil {
		t.Fatal(err)
	}
	preparations := 0
	o := HostGistOrder{Symbol: "<->", Right: "f64", Prepare: func(q Value) func([]byte) float64 {
		preparations++
		if q.Kind() != ValFloat64 {
			t.Fatalf("expected f32 probe converted to f64, got %v", q.Kind())
		}
		v := q.f64()
		return func(bound []byte) float64 {
			if v == 7 && bound[0] <= 220 && bound[1] >= 220 {
				return math.Inf(-1)
			}
			if v == 8 && bound[0] <= 8 && bound[1] >= 8 {
				return math.NaN()
			}
			return max(0, float64(bound[0])-v, v-float64(bound[1]))
		}
	}}
	op := HostGistOpclass{
		Name: "marker_ops", LeafKey: func(body []byte) []byte { return []byte{body[0], body[0]} },
		Union:    func(a, b []byte) []byte { return []byte{min(a[0], b[0]), max(a[1], b[1])} },
		Ordering: []HostGistOrder{o},
	}
	for _, test := range []struct {
		order []HostGistOrder
		want  string
	}{
		{[]HostGistOrder{{Symbol: "<->", Right: "i64", Prepare: o.Prepare}}, "42883"},
		{[]HostGistOrder{{Symbol: "<@>", Right: "f64", Prepare: o.Prepare}}, "42501"},
		{[]HostGistOrder{{Symbol: "<#>", Right: "f64", Prepare: o.Prepare}}, "22023"},
		{[]HostGistOrder{{Symbol: "<%>", Right: "f64", Prepare: o.Prepare}}, "22023"},
		{[]HostGistOrder{{Symbol: "<->", Right: "f64"}}, "22023"},
		{[]HostGistOrder{o, o}, "22023"},
	} {
		bad := op
		bad.Ordering = test.order
		err := b.RegisterGistOpclass("marker", &bad)
		if errCodeOf(err) != test.want {
			t.Fatalf("%+v: %v", test.order, err)
		}
	}
	if err := b.RegisterGistOpclass("marker", &op); err != nil {
		t.Fatal(err)
	}
	env := b.Build().ToBuilder().Build()
	db, err := CreateMemory(MemoryOptions{Environment: env, PageSize: goldenPageSize})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		"CREATE TABLE landmarks (id i64 PRIMARY KEY,v marker)",
		"INSERT INTO landmarks SELECT i,i::text::marker FROM generate_series(1,220) i",
		"CREATE INDEX landmarks_v ON landmarks USING gist(v)",
	} {
		wantHostOK(t, db, q)
	}
	img, err := db.toImage(db.PageSize(), 1)
	if err != nil {
		t.Fatal(err)
	}
	disk, io := openCountingGistImage(t, img, db.PageSize(), env)

	for _, v := range []int{100, 201} {
		calls, preparations = 0, 0
		q := fmt.Sprintf("SELECT id FROM landmarks ORDER BY v <-> %d::f32, id LIMIT 3", v)
		if plan := bandPlan(t, db, q); !strings.Contains(plan, "GiST nearest: using landmarks_v") {
			t.Fatal(plan)
		}
		if got := geoIDs(t, db, q); !slices.Equal(got, []int64{int64(v), int64(v - 1), int64(v + 1)}) {
			t.Fatal(got)
		}
		if calls != 3 || preparations != 1 {
			t.Fatalf("%s: %d exact calls and %d preparations", q, calls, preparations)
		}
		io.reads = 0
		diskRows, err := queryOutcome(disk, q, nil)
		if err != nil || len(diskRows.Rows) != 3 {
			t.Fatalf("disk probe: %v, %v", diskRows, err)
		}
		for i, id := range []int64{int64(v), int64(v - 1), int64(v + 1)} {
			if diskRows.Rows[i][0].num != id {
				t.Fatalf("disk probe %d: %v", v, diskRows.Rows)
			}
		}
		if io.reads == 0 || io.reads >= io.pages/2 {
			t.Fatalf("nearest probe read %d of %d GiST pages", io.reads, io.pages)
		}
	}
	// An unknown lower bound must not hide the closest match or an operator error.
	if got := geoIDs(t, db, "SELECT id FROM landmarks ORDER BY v <-> 8::f32 LIMIT 1"); !slices.Equal(got, []int64{8}) {
		t.Fatal(got)
	}
	wantHostCode(t, db, "SELECT id FROM landmarks ORDER BY v <-> 7::f32 LIMIT 1", "22023")
	if got := geoIDs(t, db, "SELECT id FROM landmarks WHERE id <> 220 ORDER BY v <-> 7::f32 LIMIT 1"); !slices.Equal(got, []int64{7}) {
		t.Fatal(got)
	}
}
