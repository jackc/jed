package jed

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// sumSqRow is a host aggregate summing squares of i64, stepping one row at a time.
func sumSqRow(name string) *HostAggregate {
	return NewHostAggregate(name, []string{"i64"}, "i64", "i64",
		func(_ *HostContext, state Value, args []Value) (Value, error) {
			x := args[0].num
			if x == 9999 {
				return Value{}, newError(InvalidParameterValue, "step refuses 9999")
			}
			return IntValue(state.num + x*x), nil
		}).WithInitial(IntValue(0))
}

// sumSqLane is sumSqRow with a lane step: the engine hands it one-row lanes.
func sumSqLane(name string) *HostAggregate {
	return NewHostLaneAggregate(name, []string{"i64"}, "i64", "i64",
		func(_ *HostContext, state Value, args []Lane) (Value, error) {
			if len(args[0].Int64) != 1 {
				return Value{}, fmt.Errorf("lane of %d rows", len(args[0].Int64))
			}
			x := args[0].Int64[0]
			if x == 9999 {
				return Value{}, &LaneError{Row: 0, Err: newError(InvalidParameterValue, "step refuses 9999")}
			}
			return IntValue(state.num + x*x), nil
		}).WithInitial(IntValue(0))
}

func aggEnv(t *testing.T, aggs ...*HostAggregate) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	for _, a := range aggs {
		if err := b.RegisterAggregate(a); err != nil {
			t.Fatalf("register %s: %v", a.name, err)
		}
	}
	return b.Build()
}

func TestHostAggregateRegistrationErrors(t *testing.T) {
	t.Parallel()
	step := func(_ *HostContext, state Value, args []Value) (Value, error) { return state, nil }
	laneStep := func(_ *HostContext, state Value, args []Lane) (Value, error) { return state, nil }
	final := func(_ *HostContext, state Value) (Value, error) { return state, nil }
	cases := []struct {
		name string
		agg  *HostAggregate
		code string
	}{
		{"unknown arg type", NewHostAggregate("a", []string{"nope"}, "i64", "i64", step), "42704"},
		{"unknown state type", NewHostAggregate("a", []string{"i64"}, "nope", "i64", step), "42704"},
		{"unknown result type", NewHostAggregate("a", []string{"i64"}, "i64", "nope", step).WithFinal(final), "42704"},
		{"negative cost", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithCost(-1), "22023"},
		{"no args, strict, no initial", NewHostAggregate("a", nil, "i64", "i64", step), "22023"},
		{"unknown volatility", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithVolatility(Volatility(9)), "22023"},
		{"family argument", NewHostAggregate("a", []string{"family:integer"}, "i64", "i64", step).WithInitial(IntValue(0)), "22023"},
		{"polymorphic result, no polymorphic argument", NewHostAggregate("a", []string{"i64"}, "i64", "anyelement", step).WithFinal(final), "42P13"},
		{"polymorphic state, no polymorphic argument", NewHostAggregate("a", []string{"i64"}, "anyarray", "i64", step).WithFinal(final), "42P13"},
		{"moving without an inverse", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithMoving("i64", step, nil), "22023"},
		{"unknown moving state type", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithMoving("nope", step, step), "42704"},
		{"moving state is not result, no moving final", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithMoving("text", step, step).WithMovingInitial(TextValue("")), "22023"},
		{"moving, strict, no moving initial, first arg is not the moving state", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithMoving("i32", step, step).WithMovingFinal(final), "22023"},
		{"NULL moving initial", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithMoving("i64", step, step).WithMovingInitial(NullValue()), "22023"},
		{"moving initial of another type", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithMoving("i64", step, step).WithMovingInitial(TextValue("x")), "22023"},
		{"lane step without lane form", NewHostLaneAggregate("a", []string{"interval"}, "interval", "interval", laneStep), "22023"},
		{"no final, state is not result", NewHostAggregate("a", []string{"i64"}, "i64", "text", step), "22023"},
		{"no initial, first arg is not state", NewHostAggregate("a", []string{"i32"}, "i64", "i64", step), "22023"},
		{"NULL initial", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithInitial(NullValue()), "22023"},
		{"initial of another type", NewHostAggregate("a", []string{"i64"}, "i64", "i64", step).WithInitial(TextValue("x")), "22023"},
		{"built-in scalar name", NewHostAggregate("abs", []string{"i64"}, "i64", "i64", step), "42723"},
		{"hand-resolved built-in name", NewHostAggregate("timezone", []string{"i64"}, "i64", "i64", step), "42723"},
		{"window function name", NewHostAggregate("row_number", []string{"i64"}, "i64", "i64", step), "42723"},
		{"ordered-set name", NewHostAggregate("percentile_cont", []string{"i64"}, "i64", "i64", step), "42723"},
		{"set-returning name", NewHostAggregate("generate_series", []string{"i64"}, "i64", "i64", step), "42723"},
		{"grouping", NewHostAggregate("grouping", []string{"i64"}, "i64", "i64", step), "42723"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := NewEnvironmentBuilder().RegisterAggregate(c.agg)
			if got := errCodeOf(err); got != c.code {
				t.Fatalf("got %s (%v), want %s", got, err, c.code)
			}
		})
	}

	// The extras that register: name(*) with an initial state, a non-strict aggregate without one
	// (its state starts NULL), a polymorphic one and a moving one.
	for _, a := range []*HostAggregate{
		NewHostAggregate("star", nil, "i64", "i64", step).WithInitial(IntValue(0)),
		NewHostAggregate("loose", []string{"i32"}, "i64", "i64", step).WithStrict(false),
		NewHostAggregate("poly", []string{"anycompatible"}, "anycompatiblearray", "anycompatiblearray", step).WithStrict(false),
		NewHostAggregate("mov", []string{"i64"}, "i64", "i64", step).WithMoving("i64", step, step).KeepsInputs().WithVolatility(VolatilityStable),
	} {
		if err := NewEnvironmentBuilder().RegisterAggregate(a); err != nil {
			t.Fatalf("%s: %v", a.name, err)
		}
	}

	// A built-in plain aggregate's name is overloadable.
	if err := NewEnvironmentBuilder().RegisterAggregate(NewHostAggregate("sum", []string{"text"}, "text", "text", step)); err != nil {
		t.Fatalf("sum(text): %v", err)
	}

	// Duplicate signature; a distinct signature overloads.
	b := NewEnvironmentBuilder()
	if err := b.RegisterAggregate(NewHostAggregate("agg", []string{"i64"}, "i64", "i64", step)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterAggregate(NewHostAggregate("agg", []string{"i64"}, "i64", "i64", step)); errCodeOf(err) != "42723" {
		t.Fatalf("duplicate: got %v, want 42723", err)
	}
	if err := b.RegisterAggregate(NewHostAggregate("agg", []string{"text"}, "text", "text", step)); err != nil {
		t.Fatalf("overload: %v", err)
	}

	// 42723 both ways between host functions and host aggregates.
	fn := NewHostFunction("both", []string{"i64"}, "i64", func(_ *HostContext, args []Value) (Value, error) { return args[0], nil })
	b = NewEnvironmentBuilder()
	if err := b.RegisterFunction(fn); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterAggregate(NewHostAggregate("both", []string{"text"}, "text", "text", step)); errCodeOf(err) != "42723" {
		t.Fatalf("aggregate over a function: got %v, want 42723", err)
	}
	b = NewEnvironmentBuilder()
	if err := b.RegisterAggregate(NewHostAggregate("both", []string{"text"}, "text", "text", step)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(fn); errCodeOf(err) != "42723" {
		t.Fatalf("function over an aggregate: got %v, want 42723", err)
	}
}

func TestHostAggregateOrderDependentRecorded(t *testing.T) {
	t.Parallel()
	step := func(_ *HostContext, state Value, args []Value) (Value, error) { return state, nil }
	env := aggEnv(t,
		NewHostAggregate("plain_agg", []string{"i64"}, "i64", "i64", step),
		NewHostAggregate("ordered_agg", []string{"i64"}, "i64", "i64", step).OrderDependent().WithCost(7))
	got := map[string]bool{}
	for _, a := range env.hosts.aggregates {
		got[a.name] = a.orderDependent
		if a.name == "ordered_agg" && a.cost != 7 {
			t.Fatalf("ordered_agg cost %d, want 7", a.cost)
		}
	}
	if !reflect.DeepEqual(got, map[string]bool{"plain_agg": false, "ordered_agg": true}) {
		t.Fatalf("order_dependent: %v", got)
	}
}

func TestHostLaneAggregateMatchesRowAggregate(t *testing.T) {
	t.Parallel()
	s := dbExt(t, aggEnv(t, sumSqRow("sq_row"), sumSqLane("sq_lane")),
		"CREATE TABLE t (id i64 PRIMARY KEY, g i64, a i64)",
		"INSERT INTO t SELECT x, x % 7, CASE WHEN x % 10 = 0 THEN NULL ELSE x % 50 END FROM generate_series(1, 2500) AS x")
	queries := []string{
		"SELECT %s(a) FROM t",
		"SELECT g, %s(a) FROM t GROUP BY g ORDER BY g",
		"SELECT g, %s(DISTINCT a) FILTER (WHERE id % 3 = 0) FROM t GROUP BY ROLLUP (g) ORDER BY g",
		"SELECT id, %s(a) OVER (ORDER BY id ROWS BETWEEN 2 PRECEDING AND CURRENT ROW) FROM t WHERE id < 200 ORDER BY id",
		"SELECT %s(a) FROM t WHERE id > 5000",
		// The step refuses 9999 at the second row: the same error either way.
		"SELECT %s(x) FROM (VALUES (1::i64), (9999::i64)) AS v(x)",
	}
	for _, q := range queries {
		row := batchRun(s, fmt.Sprintf(q, "sq_row"))
		lane := batchRun(s, fmt.Sprintf(q, "sq_lane"))
		if row != lane {
			t.Fatalf("%s:\nrow  %s\nlane %s", q, row, lane)
		}
		if strings.Contains(q, "9999") != strings.HasPrefix(row, "error 22023") {
			t.Fatalf("%s: got %s", q, row)
		}
	}
}

// TestHostAggregateSpillMatchesResident mirrors TestBlockingSpillMatchesResidentAndCleansUp: a
// grouped host aggregate, with and without a state that starts NULL, gives the same rows and cost
// when its group table spills under a tiny work_mem.
func TestHostAggregateSpillMatchesResident(t *testing.T) {
	t.Parallel()
	step := func(_ *HostContext, state Value, args []Value) (Value, error) {
		if args[0].num < 0 {
			return NullValue(), nil
		}
		return TextValue(state.str() + fmt.Sprintf(",%d", args[0].num)), nil
	}
	joinAgg := NewHostAggregate("join_agg", []string{"i64"}, "text", "text", step).WithInitial(TextValue("")).
		WithFinal(func(_ *HostContext, state Value) (Value, error) { return TextValue("[" + state.str() + "]"), nil }).OrderDependent()
	firstAgg := NewHostAggregate("first_sum", []string{"i64"}, "i64", "i64",
		func(_ *HostContext, state Value, args []Value) (Value, error) {
			if args[0].num < 0 {
				return NullValue(), nil
			}
			return IntValue(state.num + args[0].num), nil
		})
	dir := t.TempDir()
	db, err := create(filepath.Join(dir, "host_agg.jed"), databaseOptions{PageSize: DefaultPageSize, noSync: true, env: aggEnv(t, joinAgg, firstAgg, sumSqRow("sq_row"))})
	if err != nil {
		t.Fatal(err)
	}
	db.spill = osSpillHost{dir: dir}
	mustExec(t, db, "CREATE TABLE a(id i32 PRIMARY KEY, k i32, v i64)")
	for i := 0; i < 120; i++ {
		k := fmt.Sprint(i % 17)
		if i%13 == 0 {
			k = "NULL"
		}
		v := fmt.Sprint(i)
		switch {
		case i%11 == 0:
			v = "NULL"
		case i == 50 || i == 77:
			v = "-1"
		}
		mustExec(t, db, fmt.Sprintf("INSERT INTO a VALUES (%d,%s,%s)", i, k, v))
	}
	queries := []string{
		"SELECT k, first_sum(v), sq_row(v), join_agg(v ORDER BY id) FROM a GROUP BY k",
		"SELECT k, first_sum(v), count(*) FROM a GROUP BY GROUPING SETS ((k),()) HAVING count(*)>0",
		"SELECT k, first_sum(DISTINCT v) FROM a GROUP BY k ORDER BY k",
		"SELECT first_sum(v), join_agg(v ORDER BY v DESC) FROM a",
	}
	for _, q := range queries {
		t.Run(q, func(t *testing.T) {
			db.SetWorkMem(0)
			want, wc := runQuery(t, db, q)
			for _, budget := range []int{1 << 20, 128} {
				db.SetWorkMem(budget)
				got, gc := runQuery(t, db, q)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("budget %d rows differ\ngot %v\nwant %v", budget, got, want)
				}
				if gc != wc {
					t.Fatalf("budget %d cost got %d want %d", budget, gc, wc)
				}
				assertNoBlockingScratch(t, dir)
			}
		})
	}
}
