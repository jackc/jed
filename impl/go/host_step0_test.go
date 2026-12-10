package jed

// Host seams of layout-classes step 0 the corpus cannot express (spec/design/layout-classes.md §13,
// CLAUDE.md §7): the inet extension registers no cast to a modified built-in type, only immutable
// functions, and casts that keep the body, so these use toy host types and functions.

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// stepEnv registers the toy types and functions of these tests: money2 (body = its text) with an
// assignment cast to numeric and an explicit cast to timestamp; up (body = its text) and lo (body =
// its text lowercased) with the implicit cast up → lo, which changes the body.
func stepEnv(t *testing.T, funcs ...*HostFunction) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	ident := func(s string) ([]byte, error) { return []byte(s), nil }
	lower := func(s string) ([]byte, error) { return []byte(strings.ToLower(s)), nil }
	out := func(b []byte) string { return string(b) }
	for _, ht := range []*HostType{
		NewHostType("money2", "test/money2", ident, out),
		NewHostType("up", "test/up", ident, out),
		NewHostType("lo", "test/lo", lower, out),
	} {
		if err := b.RegisterType(ht); err != nil {
			t.Fatal(err)
		}
	}
	all := append([]*HostFunction{
		NewHostFunction("m2_num", []string{"money2"}, "numeric", func(_ *HostContext, a []Value) (Value, error) {
			d, err := ParseDecimal(string(a[0].HostBody()))
			return DecimalValue(d), err
		}).WithVolatility(VolatilityImmutable),
		// 1.5 seconds after the timestamp epoch, whatever the body.
		NewHostFunction("m2_ts", []string{"money2"}, "timestamp", func(_ *HostContext, a []Value) (Value, error) {
			return TimestampValue(1_500_000), nil
		}).WithVolatility(VolatilityImmutable),
		NewHostFunction("to_lo", []string{"up"}, "lo", func(_ *HostContext, a []Value) (Value, error) {
			return HostValue("lo", []byte(strings.ToLower(string(a[0].HostBody())))), nil
		}).WithVolatility(VolatilityImmutable),
	}, funcs...)
	for _, f := range all {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		src, dst, fn string
		ctx          CastContext
	}{
		{"money2", "numeric", "m2_num", CastAssignment},
		{"money2", "timestamp", "m2_ts", CastExplicit},
		{"up", "lo", "to_lo", CastImplicit},
	} {
		if err := b.RegisterCast(NewHostCast(c.src, c.dst, c.fn, c.ctx)); err != nil {
			t.Fatal(err)
		}
	}
	return b.Build()
}

func stepText(t *testing.T, s *Session, sql string) string {
	t.Helper()
	v := oneVal(t, s, sql)
	if v.IsNull() {
		return "NULL"
	}
	return v.String()
}

// TestHostCastTypmod: a registered cast to a built-in type written with a modifier coerces the cast
// function's result to it, as the built-in cast does (host-types.md §5.2) — over a constant (folded)
// and over a column.
func TestHostCastTypmod(t *testing.T) {
	t.Parallel()
	s := dbExt(t, stepEnv(t),
		"CREATE TABLE m (id i32 PRIMARY KEY, v money2)",
		"INSERT INTO m VALUES (1, '123.456')",
		"CREATE TABLE n (id i32 PRIMARY KEY, d numeric(6,2))")
	for _, c := range []struct{ sql, want string }{
		{"SELECT CAST('123.456'::money2 AS numeric(6,2))::text", "123.46"},
		{"SELECT CAST(v AS numeric(6,2))::text FROM m", "123.46"},
		{"SELECT CAST(v AS numeric)::text FROM m", "123.456"},
		{"SELECT v::numeric(5,0)::text FROM m", "123"},
		{"SELECT CAST('x'::money2 AS timestamp(0)) = CAST(CAST('x'::money2 AS timestamp) AS timestamp(0))", "true"},
		{"SELECT CAST(v AS timestamp(0)) <> CAST(v AS timestamp) FROM m", "true"},
		{"SELECT CAST(v AS timestamp(1)) = CAST(v AS timestamp) FROM m", "true"},
	} {
		if got := stepText(t, s, c.sql); got != c.want {
			t.Errorf("%s = %s, want %s", c.sql, got, c.want)
		}
	}
	wantErr(t, s, "SELECT CAST('123.456'::money2 AS numeric(4,2))", "22003")
	wantErr(t, s, "SELECT CAST(v AS numeric(4,2)) FROM m", "22003")
	// The explicit cast stores into a column declared with a modifier, which it already fits.
	run(t, s, "INSERT INTO n SELECT id, v::numeric(6,2) FROM m")
	if got := stepText(t, s, "SELECT d::text FROM n"); got != "123.46" {
		t.Errorf("stored = %s, want 123.46", got)
	}
}

// countingFn is h(i64) -> i64 = a + 1 with the given name and volatility, counting its kernel calls.
func countingFn(name string, v Volatility, calls *atomic.Int64) *HostFunction {
	return NewHostFunction(name, []string{"i64"}, "i64", func(_ *HostContext, a []Value) (Value, error) {
		calls.Add(1)
		return IntValue(a[0].num + 1), nil
	}).WithVolatility(v)
}

// TestHostFoldVolatility: an immutable host call over constants folds — called once, at plan time,
// and charged nothing per row; a stable or volatile one never folds (planner.md §3.7).
func TestHostFoldVolatility(t *testing.T) {
	t.Parallel()
	var imm, stable, vol atomic.Int64
	s := dbExt(t, stepEnv(t,
		countingFn("h_imm", VolatilityImmutable, &imm),
		countingFn("h_stable", VolatilityStable, &stable),
		countingFn("h_vol", VolatilityVolatile, &vol)),
		"CREATE TABLE t (id i32 PRIMARY KEY)",
		"INSERT INTO t VALUES (1), (2), (3)")
	costOf := func(sql string) int64 {
		t.Helper()
		out, err := queryOutcome(s, sql, nil)
		if err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
		return out.Cost
	}
	base := costOf("SELECT 6 FROM t")
	for _, c := range []struct {
		fn       string
		calls    *atomic.Int64
		want     int64
		perRow   bool
		explains string
	}{
		{"h_imm", &imm, 1, false, "output=[6]"},
		{"h_stable", &stable, 3, true, "output=[h_stable(5)]"},
		{"h_vol", &vol, 3, true, "output=[h_vol(5)]"},
	} {
		before := c.calls.Load()
		cost := costOf("SELECT " + c.fn + "(5) FROM t")
		if got := c.calls.Load() - before; got != c.want {
			t.Errorf("%s: %d kernel calls, want %d", c.fn, got, c.want)
		}
		if (cost != base) == !c.perRow {
			t.Errorf("%s: cost %d against the constant's %d (per-row charge expected: %v)", c.fn, cost, base, c.perRow)
		}
		out, err := queryOutcome(s, "EXPLAIN (VERBOSE, COSTS FALSE) SELECT "+c.fn+"(5) FROM t", nil)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range out.Rows {
			for _, v := range r {
				found = found || (!v.IsNull() && strings.Contains(v.String(), c.explains))
			}
		}
		if !found {
			t.Errorf("%s: EXPLAIN VERBOSE lacks %q: %v", c.fn, c.explains, out.Rows)
		}
	}
}

// immGeo is geo_hash(i64) -> i64 = a * factor, IMMUTABLE, under the given component and version.
func immGeo(version uint32, factor int64) *HostFunction {
	return scaledGeo("com.example/geo_hash", version, factor).WithVolatility(VolatilityImmutable)
}

// TestHostFoldedCallStaysDependency: a persisted CHECK, partial-index predicate and index key whose
// host call folds still record and verify that dependency (planner.md §3.7, extensibility.md §8.1):
// a file reopened with a bumped semantic version refuses the writes that evaluate them (XX002).
func TestHostFoldedCallStaysDependency(t *testing.T) {
	t.Parallel()
	for name, stmts := range map[string][]string{
		"check":     {"CREATE TABLE t (id i64 PRIMARY KEY, a i64, CHECK (a < geo_hash(10)))"},
		"predicate": {"CREATE TABLE t (id i64 PRIMARY KEY, a i64)", "CREATE INDEX t_a ON t (a) WHERE a < geo_hash(10)"},
		"key":       {"CREATE TABLE t (id i64 PRIMARY KEY, a i64)", "CREATE INDEX t_a ON t ((a + geo_hash(1)))"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "folded_dep.jed")
			createGeoFile(t, path, envWith(t, immGeo(1, 10)), append(stmts, "INSERT INTO t VALUES (1, 9)")...)
			db := openGeoFile(t, path, envWith(t, immGeo(1, 10)))
			wantHostOK(t, db, "INSERT INTO t VALUES (2, 5)")
			db.Close()
			db = openGeoFile(t, path, envWith(t, immGeo(2, 10)))
			defer db.Close()
			wantHostCode(t, db, "INSERT INTO t VALUES (3, 1)", "XX002")
		})
	}
}

// TestHostComparisonConvertsValues: the implicit cast reconciling two host types runs in every
// comparison form (host-types.md §5.2) — up → lo lowercases the body, so a match below is found only
// when the up side is converted.
func TestHostComparisonConvertsValues(t *testing.T) {
	t.Parallel()
	s := dbExt(t, stepEnv(t),
		"CREATE TABLE ups (id i32 PRIMARY KEY, v up)",
		"CREATE TABLE los (id i32 PRIMARY KEY, v lo)",
		"INSERT INTO ups VALUES (1, 'ABC'), (2, 'Xy'), (3, NULL)",
		"INSERT INTO los VALUES (1, 'abc'), (2, 'zz'), (3, 'xy')")
	for _, c := range []struct{ sql, want string }{
		{"SELECT 'ABC'::up = 'abc'::lo", "true"},
		{"SELECT 'ABC'::up IS NOT DISTINCT FROM 'abc'::lo", "true"},
		{"SELECT 'abc'::lo IS DISTINCT FROM 'ABC'::up", "false"},
		{"SELECT NULLIF('ABC'::up, 'abc'::lo)", "NULL"},
		{"SELECT NULLIF('ABC'::up, 'x'::lo)::text", "abc"},
		{"SELECT 'abc'::lo = ANY (ARRAY['ABC'::up, 'Q'::up])", "true"},
		{"SELECT 'ABC'::up = ANY (ARRAY['abc'::lo])", "true"},
		{"SELECT 'xy'::lo <> ALL (ARRAY['XY'::up])", "false"},
		{"SELECT count(*) FROM los WHERE v IN (SELECT v FROM ups)", "2"},
		{"SELECT count(*) FROM los WHERE v = ANY (SELECT v FROM ups)", "2"},
		{"SELECT count(*) FROM los WHERE v NOT IN (SELECT v FROM ups WHERE v IS NOT NULL)", "1"},
		{"SELECT count(*) FROM ups WHERE v IN (SELECT v FROM los)", "2"},
		{"SELECT count(*) FROM los l WHERE l.v IN (SELECT u.v FROM ups u WHERE u.id = l.id)", "1"},
		{"SELECT count(*) FROM los l WHERE l.v = ANY (SELECT u.v FROM ups u WHERE u.id <= l.id)", "2"},
	} {
		if got := stepText(t, s, c.sql); got != c.want {
			t.Errorf("%s = %s, want %s", c.sql, got, c.want)
		}
	}
}
