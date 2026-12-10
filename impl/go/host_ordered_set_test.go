package jed

// Go-only tests for host ordered-set and hypothetical-set aggregates (builtin-registration.md §3.4
// item 4, extensibility.md §4.2.11) that the corpus cannot express: registration errors, what the
// step and final functions see through the API, and a file whose ordered-set definition's kernel is
// missing. Behavior is the corpus's (query/host_ordered_set_jed.test,
// ddl/create_aggregate_ordered_set_jed.test and the resource query-memory files).

import (
	"strconv"
	"strings"
	"testing"
)

func TestHostOrderedSetRegistrationErrors(t *testing.T) {
	t.Parallel()
	step := func(_ *HostContext, state Value, _ []Value) (Value, error) { return state, nil }
	final := func(_ *HostContext, state Value) (Value, error) { return state, nil }
	osFinal := func(_ *HostContext, state Value, _ []Value) (Value, error) { return state, nil }
	laneStep := func(_ *HostContext, state Value, _ []Lane) (Value, error) { return state, nil }
	osa := func(name string, direct, aggregated []string) *HostAggregate {
		return NewHostOrderedSetAggregate(name, direct, aggregated, "i64", "i64", step)
	}
	cases := []struct {
		name string
		agg  *HostAggregate
		code string
	}{
		{"no aggregated argument", osa("a", []string{"i64"}, nil).WithInitial(IntValue(0)), "22023"},
		{"WithFinal", osa("a", nil, []string{"i64"}).WithFinal(final), "22023"},
		{"moving implementation", osa("a", nil, []string{"i64"}).WithMoving("i64", step, step), "22023"},
		{"WithOrderedSetFinal on a plain aggregate", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithOrderedSetFinal(osFinal), "22023"},
		{"lane step", NewHostLaneAggregate("a", []string{"i64"}, "i64", "i64", laneStep).WithOrderedSetFinal(osFinal), "22023"},
		{"strict, no initial, first aggregated argument not the state", osa("a", []string{"i64"}, []string{"i32"}), "22023"},
		{"Hypothetical on a plain aggregate", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).Hypothetical(), "42P13"},
		{"hypothetical, mismatched direct type", osa("a", []string{"text"}, []string{"i64"}).Hypothetical(), "42P13"},
		{"hypothetical, too few direct arguments", osa("a", []string{"i64"}, []string{"i64", "i64"}).WithInitial(IntValue(0)).Hypothetical(), "42P13"},
		{"built-in plain aggregate name", osa("sum", nil, []string{"i64"}), "42723"},
		{"built-in hypothetical-set (window) name", osa("rank", []string{"i64"}, []string{"i64"}), "42723"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := NewEnvironmentBuilder().RegisterAggregate(c.agg)
			if got := errCodeOf(err); got != c.code {
				t.Fatalf("got %s (%v), want %s", got, err, c.code)
			}
		})
	}

	// What registers: no direct argument, a hypothetical one, a polymorphic one, one with an array
	// state, and one over a built-in ordered-set aggregate's name (the same kind, D10).
	for _, a := range []*HostAggregate{
		osa("plain_osa", nil, []string{"i64"}),
		osa("hypo", []string{"text", "i64"}, []string{"i64"}).WithInitial(IntValue(0)).Hypothetical().WithOrderedSetFinal(osFinal),
		NewHostOrderedSetAggregate("poly", []string{"i64"}, []string{"anyelement"}, "anyelement", "anyelement", step),
		NewHostOrderedSetAggregate("arr", nil, []string{"i64"}, "i64[]", "i64", step).WithInitial(ArrayValue(nil)).WithOrderedSetFinal(osFinal),
		osa("mode", nil, []string{"i64"}),
	} {
		if err := NewEnvironmentBuilder().RegisterAggregate(a); err != nil {
			t.Fatalf("%s: %v", a.name, err)
		}
	}

	// One kind per name between host aggregates, both ways.
	b := NewEnvironmentBuilder()
	if err := b.RegisterAggregate(osa("both", nil, []string{"i64"})); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterAggregate(NewHostAggregate("both", []string{"text"}, "text", "text", step)); errCodeOf(err) != "42723" {
		t.Fatalf("plain over ordered-set: got %v, want 42723", err)
	}
	if err := b.RegisterAggregate(osa("both", nil, []string{"text"}).WithInitial(IntValue(0))); err != nil {
		t.Fatalf("ordered-set overload: %v", err)
	}
	b = NewEnvironmentBuilder()
	if err := b.RegisterAggregate(NewHostAggregate("both", []string{"text"}, "text", "text", step)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterAggregate(osa("both", nil, []string{"i64"})); errCodeOf(err) != "42723" {
		t.Fatalf("ordered-set over plain: got %v, want 42723", err)
	}
}

// The step sees the aggregated arguments in the WITHIN GROUP order, ties in input order; the final
// sees the state and the direct arguments converted to their declared types, once per group; a
// strict final is not called for a NULL direct argument.
func TestHostOrderedSetAPI(t *testing.T) {
	t.Parallel()
	var finals int
	trace := NewHostOrderedSetAggregate("trace", []string{"text", "i64"}, []string{"i64", "text"}, "text", "text",
		func(_ *HostContext, state Value, args []Value) (Value, error) {
			if len(args) != 2 {
				return Value{}, newError(InvalidParameterValue, "step got "+strconv.Itoa(len(args))+" arguments")
			}
			s := state.String()
			if s != "" {
				s += ","
			}
			return TextValue(s + args[0].String() + args[1].String()), nil
		}).WithInitial(TextValue("")).
		WithOrderedSetFinal(func(_ *HostContext, state Value, direct []Value) (Value, error) {
			finals++
			if len(direct) != 2 || direct[1].kind != ValInt {
				return Value{}, newError(InvalidParameterValue, "final got bad direct arguments")
			}
			return TextValue(direct[0].String() + strconv.FormatInt(direct[1].num, 10) + ":" + state.String()), nil
		})
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, aggEnv(t, trace)), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, g i32, x i64, s text)")
	run(t, db, "INSERT INTO t VALUES (1, 1, 2, 'a'), (2, 1, 1, 'b'), (3, 1, 2, 'c'), (4, 2, 7, 'd')")
	got := queryJoinedInternal(t, db, "SELECT g, trace('p', g) WITHIN GROUP (ORDER BY x DESC, s DESC) FROM t GROUP BY g ORDER BY g")
	if got != "1|p1:2c,2a,1b; 2|p2:7d" {
		t.Fatalf("got %s", got)
	}
	if finals != 2 {
		t.Fatalf("the final ran %d times, want once per group", finals)
	}
	got = queryJoinedInternal(t, db, "SELECT trace('p', 0) WITHIN GROUP (ORDER BY x, id::text) FROM t")
	if got != "p0:12,21,23,74" {
		t.Fatalf("got %s", got)
	}
	finals = 0
	if got := queryJoinedInternal(t, db, "SELECT trace(NULL, 1) WITHIN GROUP (ORDER BY x, s) FROM t"); got != "NULL" || finals != 0 {
		t.Fatalf("a NULL direct argument: got %s with %d final calls", got, finals)
	}
}

// A file opens without the kernel of an ordered-set definition's final function: a call is XX002 when
// it runs, and the definition can be dropped.
func TestOrderedSetDefinitionKernelMissingOnReopen(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	k := NewKernel("jed.test/k.plus", []KernelSlot{KernelType("i64"), KernelType("i64")}, KernelType("i64"),
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num + args[1].num), nil }).
		WithVolatility(VolatilityImmutable)
	if err := b.RegisterKernel(k); err != nil {
		t.Fatal(err)
	}
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, b.Build()), SessionOptions{})
	run(t, db, "CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'")
	run(t, db, "CREATE FUNCTION plus(i64, i64) RETURNS i64 LANGUAGE internal AS 'jed.test/k.plus'")
	run(t, db, "CREATE AGGREGATE o(i64 ORDER BY i64) (SFUNC = add8, STYPE = i64, FINALFUNC = plus, INITCOND = '0')")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)")
	run(t, db, "INSERT INTO t VALUES (1, 2), (2, 3)")
	if got := queryJoinedInternal(t, db, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t"); got != "15" {
		t.Fatalf("before reopen: got %s", got)
	}
	image, err := db.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	e, err := loadEngine(image, goldenEnv())
	if err != nil {
		t.Fatalf("the file must open: %v", err)
	}
	if code := paramErrCode(t, e, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t"); code != "XX002" {
		t.Fatalf("call: got %s, want XX002", code)
	}
	if got := queryJoinedInternal(t, e, "SELECT arguments FROM jed_aggregates"); !strings.Contains(got, "i64 ORDER BY i64") {
		t.Fatalf("jed_aggregates: got %s", got)
	}
	run(t, e, "DROP AGGREGATE o(i64 ORDER BY i64)")
	if code := paramErrCode(t, e, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t"); code != "42883" {
		t.Fatalf("after DROP: got %s, want 42883", code)
	}
}
