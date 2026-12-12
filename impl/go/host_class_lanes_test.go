package jed_test

// The host-API surface of host types of the float, decimal, interval and jsonb classes and of the
// stored range (spec/design/builtin-registration.md §7 step 6c item 6d; host-types.md §2.1), which the
// corpus cannot reach (CLAUDE.md §7): registration errors, value builders and readers, parameter
// binding, a typmod over a carried class and a host function's checked result. The SQL behavior is
// spec/conformance/suites/types/host_class_lanes_jed.test, the stored-range XX001
// storage/malformed_host_time_value_jed.test.

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

func degIn(s string) (float64, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "bad deg"}
	}
	return f, nil
}

func degOut(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) + "deg" }

func TestHostClassLaneRegistration(t *testing.T) {
	b := jed.NewEnvironmentBuilder()
	decIn := func(s string) (jed.Decimal, error) { return jed.ParseDecimal(s) }
	decOut := func(d jed.Decimal) string { return d.String() }
	intIn := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	intOut := func(n int64) string { return strconv.FormatInt(n, 10) }
	oneMod := func(m []int64) (int32, error) { return int32(m[0]), nil }
	parenOut := func(tm int32) string { return "(" + strconv.Itoa(int(tm)) + ")" }
	for _, c := range []struct {
		t    *jed.HostType
		want string
	}{
		// Input and output are required.
		{jed.NewHostFloatType("f1", "c", jed.HostFloat64, nil, degOut), "22023"},
		{jed.NewHostDecimalType("d1", "c", decIn, nil), "22023"},
		// No session or typmod-aware input, no class rule on these classes.
		{jed.NewHostFloatType("f2", "c", jed.HostFloat64, degIn, degOut).WithSessionInput(func(*jed.HostContext, string) ([]byte, error) { return nil, nil }), "22023"},
		{jed.NewHostFloatType("f3", "c", jed.HostFloat64, degIn, degOut).WithClassRule(func(int32) jed.HostClass { return jed.HostClass{} }), "22023"},
		{jed.NewHostCodecType("f7", "c", "float64_io").
			WithFloatTypmod(oneMod, parenOut, func(v float64, _ int32, _ bool) (float64, error) { return v, nil }).
			WithClassRule(func(int32) jed.HostClass { return jed.HostClassVarbytes() }), "22023"},
		// A typmod registered in another lane's form.
		{jed.NewHostDecimalType("d2", "c", decIn, decOut).WithIntTypmod(oneMod, parenOut, func(n int64, _ int32, _ bool) (int64, error) { return n, nil }), "22023"},
		{jed.NewHostFloatType("f4", "c", jed.HostFloat64, degIn, degOut).WithDecimalTypmod(oneMod, parenOut, func(d jed.Decimal, _ int32, _ bool) (jed.Decimal, error) { return d, nil }), "22023"},
		// typmod_in, typmod_out and typmod_apply together.
		{jed.NewHostFloatType("f5", "c", jed.HostFloat64, degIn, degOut).WithFloatTypmod(oneMod, nil, nil), "22023"},
		// A stored range is an integer class's, and a codec's own is not replaced.
		{jed.NewHostFloatType("f6", "c", jed.HostFloat64, degIn, degOut).WithStoredRange(func(int64) bool { return true }), "22023"},
		{jed.NewHostCodecType("t1", "c", "time_io").WithStoredRange(func(int64) bool { return true }), "22023"},
	} {
		if got := stateOf(b.RegisterType(c.t)); got != c.want {
			t.Errorf("RegisterType(%v): got %s, want %s", c.t, got, c.want)
		}
	}
	// The wrong-lane message names the method the class takes its typmod with.
	err := b.RegisterType(jed.NewHostDecimalType("d3", "c", decIn, decOut).WithIntTypmod(oneMod, parenOut, func(n int64, _ int32, _ bool) (int64, error) { return n, nil }))
	if err == nil || !strings.Contains(err.Error(), "a decimal class takes its typmod with WithDecimalTypmod") {
		t.Errorf("wrong-lane typmod: %v", err)
	}
	// An integer-class type takes a stored range.
	if err := b.RegisterType(jed.NewHostIntType("small", "c", jed.HostInt64, intIn, intOut).WithStoredRange(func(n int64) bool { return n >= 0 })); err != nil {
		t.Errorf("stored range on an integer class: %v", err)
	}
	// Only a bytes class takes its own GiST opclass; the float classes have the scalar `=` one.
	if err := b.RegisterType(jed.NewHostFloatType("deg", "c", jed.HostFloat64, degIn, degOut)); err != nil {
		t.Fatal(err)
	}
	op := &jed.HostGistOpclass{
		Name: "deg_ops", LeafKey: func(b []byte) []byte { return b },
		Union: func(a, _ []byte) []byte { return a }, Consistent: func([]byte, string, jed.Value) bool { return true },
	}
	if err := b.RegisterGistOpclass("deg", op); stateOf(err) != "0A000" {
		t.Errorf("RegisterGistOpclass on a float class: %v, want 0A000", err)
	}
}

func TestHostClassLaneValues(t *testing.T) {
	b := jed.NewEnvironmentBuilder()
	deg := jed.NewHostFloatType("deg", "test/c", jed.HostFloat64, degIn, degOut)
	deg32 := jed.NewHostFloatType("deg32", "test/c", jed.HostFloat32, degIn, degOut)
	amt := jed.NewHostCodecType("amt", "test/c", "decimal_io")
	dur := jed.NewHostCodecType("dur", "test/c", "interval_io")
	blob := jed.NewHostCodecType("blobj", "test/c", "jsonb_io")
	// rdeg(n) rounds to n decimals: a typmod over a float class.
	rdeg := jed.NewHostFloatType("rdeg", "test/c", jed.HostFloat64, degIn, degOut).WithFloatTypmod(
		func(m []int64) (int32, error) { return int32(m[0]), nil },
		func(tm int32) string { return "(" + strconv.Itoa(int(tm)) + ")" },
		func(f float64, tm int32, _ bool) (float64, error) {
			p := math.Pow(10, float64(tm))
			return math.Round(f*p) / p, nil
		})
	for _, ty := range []*jed.HostType{deg, deg32, amt, dur, blob, rdeg} {
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
	}
	// A host function returning a deg built by its HostType, and one returning a value of another
	// type's name (42804 at the call, the kernel's checked result).
	if err := b.RegisterFunction(jed.NewHostFunction("warm", []string{"deg"}, "deg", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
		f, _ := a[0].HostFloat()
		return deg.FloatValue(f + 10), nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(jed.NewHostFunction("bad_deg", []string{"deg"}, "deg", func(_ *jed.HostContext, a []jed.Value) (jed.Value, error) {
		return jed.HostDecimalValue("deg", jed.Decimal{}), nil
	})); err != nil {
		t.Fatal(err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(1024, b.Build())
	defer db.Close()
	ctx := context.Background()
	if _, err := db.Exec(ctx, "CREATE TABLE t (id i32 PRIMARY KEY, f deg, g deg32, a amt, d dur, j blobj, r rdeg(1))"); err != nil {
		t.Fatal(err)
	}
	one, _ := jed.ParseDecimal("1.50")
	// A bound parameter: a value built by the type or by name, or text the input reads; a value in
	// another class's form is 22000; a value of another type 42804.
	for i, c := range []struct {
		col  string
		v    jed.Value
		want string
	}{
		{"f", deg.FloatValue(21.5), ""},
		{"f", jed.HostFloatValue("deg", -3), ""},
		{"f", jed.TextValue("7.25"), ""},
		{"f", jed.HostIntValue("deg", 1), "22000"},
		{"f", jed.HostFloatValue("deg32", 1), "42804"},
		{"f", jed.Float64Value(1), "42804"},
		{"g", jed.HostFloatValue("deg32", 0.1), ""},
		{"a", amt.DecimalValue(one), ""},
		{"a", jed.HostDecimalValue("amt", one), ""},
		{"a", jed.HostFloatValue("amt", 1), "22000"},
		{"d", jed.HostIntervalValue("dur", jed.Interval{Days: 2}), ""},
		{"j", jed.HostJSONBValue("blobj", jed.JSONNode{Kind: jed.JBool, B: true}), ""},
		{"r", jed.HostFloatValue("rdeg", 1.26), ""},
	} {
		_, err := db.Exec(ctx, "INSERT INTO t (id, "+c.col+") VALUES ($1, $2)", jed.IntValue(int64(i)), c.v)
		if stateOf(err) != c.want {
			t.Errorf("bind %d (%s %v): %v, want %q", i, c.col, c.v, err, c.want)
		}
	}
	rows, err := db.Query(ctx, "SELECT f, g, a, d, j, r FROM t ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		row := rows.Row()
		for i, v := range row {
			if v.IsNull() {
				continue
			}
			var s string
			switch i {
			case 0, 1, 5:
				f, ok := v.HostFloat()
				if !ok {
					t.Fatalf("column %d: %v is no float", i, v)
				}
				s = strconv.FormatFloat(f, 'g', -1, 64)
			case 2:
				d, ok := v.HostDecimal()
				if !ok {
					t.Fatalf("%v is no decimal", v)
				}
				s = d.String()
			case 3:
				iv, ok := v.HostInterval()
				if !ok {
					t.Fatalf("%v is no interval", v)
				}
				s = strconv.Itoa(int(iv.Days)) + "d"
			case 4:
				n, ok := v.HostJSONB()
				if !ok || n.Kind != jed.JBool {
					t.Fatalf("%v is no jsonb bool", v)
				}
				s = "jsonb"
			}
			if _, isInt := v.HostInt(); isInt || v.HostBody() != nil {
				t.Fatalf("%v answers another lane's reader", v)
			}
			got = append(got, v.HostTypeName()+"="+s+"/"+v.String())
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	want := "deg=21.5/21.5deg deg=-3/-3deg deg=7.25/7.25deg deg32=0.10000000149011612/0.10000000149011612deg " +
		"amt=1.50/1.50 amt=1.50/1.50 dur=2d/2 days blobj=jsonb/true rdeg=1.3/1.3deg"
	if strings.Join(got, " ") != want {
		t.Fatalf("rows\n got: %s\nwant: %s", strings.Join(got, " "), want)
	}
	if _, ok := jed.Float64Value(1).HostFloat(); ok {
		t.Fatal("an f64 answers HostFloat")
	}
	if _, ok := jed.DecimalValue(one).HostDecimal(); ok {
		t.Fatal("a decimal answers HostDecimal")
	}
	// A host function's result built by its HostType is bound to the declared type.
	if got := queryJoined(t, db, "SELECT warm(f) FROM t WHERE id = 0"); got != "31.5deg" {
		t.Fatalf("warm = %s", got)
	}
	rows, err = db.Query(ctx, "SELECT bad_deg(f) FROM t WHERE id = 0")
	if err == nil {
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
	}
	if stateOf(err) != "22000" {
		t.Fatalf("a decimal built for deg: %v, want 22000", err)
	}
}
