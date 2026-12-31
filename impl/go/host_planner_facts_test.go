package jed

// Declared planner facts on host functions (spec/design/builtin-registration.md §3.3 item 1, D2;
// planner.md §3.2, §3.5): the registration API's defaults and setters, the class the planner reads,
// and a volatile function that never moves — host-API surface the corpus cannot express (its test
// extensions register only immutable functions; types/host_planner_facts_jed.test covers the rest).

import (
	"strings"
	"testing"
)

func TestHostPlannerFactsDefaultsAndSetters(t *testing.T) {
	t.Parallel()
	row := func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }
	batch := func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
		return append(out, args[0]...), nil
	}
	lane := func(_ *HostContext, args []Lane, out *LaneOut) error { copy(out.Int64, args[0].Int64); return nil }
	for name, f := range map[string]*HostFunction{
		"row":   NewHostFunction("f", []string{"i64"}, "i64", row),
		"batch": NewHostBatchFunction("f", []string{"i64"}, "i64", batch),
		"lane":  NewHostLaneFunction("f", []string{"i64"}, "i64", lane),
	} {
		if !f.traps || f.preservesEquality {
			t.Fatalf("%s: defaults traps=%v preservesEquality=%v, want true/false", name, f.traps, f.preservesEquality)
		}
		if got := f.WithTraps(false); got != f || f.traps {
			t.Fatalf("%s: WithTraps(false) must set the field and return f", name)
		}
		if got := f.WithPreservesEquality(true); got != f || !f.preservesEquality {
			t.Fatalf("%s: WithPreservesEquality(true) must set the field and return f", name)
		}
		f.WithTraps(true).WithPreservesEquality(false)
		if !f.traps || f.preservesEquality {
			t.Fatalf("%s: the setters must restore the defaults", name)
		}
		b := NewEnvironmentBuilder()
		if err := b.RegisterFunction(f.WithTraps(false).WithPreservesEquality(true)); err != nil {
			t.Fatalf("%s: register: %v", name, err)
		}
		e := b.functions[len(b.functions)-1]
		if e.traps || !e.preservesEquality {
			t.Fatalf("%s: the registered entry must carry the declarations", name)
		}
	}
}

func TestHostTrapClass(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		traps, preserves bool
		vol              Volatility
		want             trapClass
	}{
		{true, false, VolatilityImmutable, trapMay},
		{true, true, VolatilityImmutable, trapMay}, // preserves_equality is read only with traps = false
		{false, false, VolatilityImmutable, trapNoneLossy},
		{false, true, VolatilityImmutable, trapNone},
		{false, true, VolatilityStable, trapNone},
		{false, true, VolatilityVolatile, trapMay}, // a volatile function never moves
	} {
		f := &hostFuncEntry{traps: c.traps, preservesEquality: c.preserves, volatility: c.vol}
		if got := hostTrapClass(f); got != c.want {
			t.Errorf("traps=%v preserves=%v volatility=%v: class %v, want %v", c.traps, c.preserves, c.vol, got, c.want)
		}
	}
}

func TestHostPredicateOnWideJoinProjection(t *testing.T) {
	t.Parallel()
	calls := 0
	f := NewHostFunction("tracked", []string{"i64"}, "i64", func(_ *HostContext, args []Value) (Value, error) {
		calls++
		return args[0], nil
	}).WithVolatility(VolatilityImmutable).WithTraps(false)
	s := dbExt(t, envWith(t, f),
		"CREATE TABLE a (id i64 PRIMARY KEY, k i64)",
		"CREATE TABLE b (id i64 PRIMARY KEY, k i64)",
		"INSERT INTO a SELECT x, x%2 FROM generate_series(1,32) AS s(x)",
		"INSERT INTO b VALUES (100, 1), (101, 0)",
		"ANALYZE a",
		"ANALYZE b",
	)
	if err := s.SetMaxCost(1_000_000); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLifetimeMaxCost(10_000_000); err != nil {
		t.Fatal(err)
	}
	sql := `SELECT SUM(v) FROM (
		SELECT a.id + 9007199254740992 AS v FROM a
		WHERE EXISTS (SELECT 1 FROM b WHERE a.k=b.k AND a.id<>b.id AND tracked(b.id)>0)
	) AS t`
	hostRows(t, s, sql)
	if calls != 2 {
		t.Fatalf("got %d calls, want one per hash build row", calls)
	}
}

// scanFilterHas reports whether EXPLAIN (VERBOSE) of sql shows a scan of rel whose pushed filter
// contains call.
func scanFilterHas(t *testing.T, s *Session, sql, rel, call string) bool {
	t.Helper()
	for _, r := range hostRows(t, s, "EXPLAIN (VERBOSE) "+sql) {
		if len(r) < 3 || r[1].kind != ValText || r[1].str() != "Scan "+rel {
			continue
		}
		if r[2].kind == ValText && strings.Contains(r[2].str(), "filter=") && strings.Contains(r[2].str(), call) {
			return true
		}
	}
	return false
}

func TestHostDeclaredTrapsMovesAConjunct(t *testing.T) {
	t.Parallel()
	id := func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }
	fn := func(name string, v Volatility) *HostFunction {
		return NewHostFunction(name, []string{"i64"}, "i64", id).WithVolatility(v)
	}
	env := envWith(t,
		fn("nt_imm", VolatilityImmutable).WithTraps(false),
		fn("nt_stable", VolatilityStable).WithTraps(false),
		fn("nt_vol", VolatilityVolatile).WithTraps(false),
		fn("may_trap", VolatilityImmutable),
	)
	s := dbExt(t, env,
		"CREATE TABLE a (id i32 PRIMARY KEY, x i64)",
		"CREATE TABLE b (id i32 PRIMARY KEY, aid i32)",
		"INSERT INTO a VALUES (1, 1), (2, 2), (3, 3)",
		"INSERT INTO b VALUES (10, 1), (11, 2), (12, 3)",
	)
	for _, c := range []struct {
		fn    string
		moves bool
	}{{"nt_imm", true}, {"nt_stable", true}, {"nt_vol", false}, {"may_trap", false}} {
		sql := "SELECT a.id FROM a JOIN b ON a.id = b.aid WHERE " + c.fn + "(a.x) > 1"
		if got := scanFilterHas(t, s, sql, "a", c.fn+"("); got != c.moves {
			t.Errorf("%s: moved onto a's scan = %v, want %v", c.fn, got, c.moves)
		}
		rows := hostRows(t, s, sql+" ORDER BY a.id")
		if len(rows) != 2 {
			t.Errorf("%s: %d rows, want 2", c.fn, len(rows))
		}
	}
}
