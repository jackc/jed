package jed

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// An aggregate naming an engine aggregate kernel (NewEngineKernelAggregate, builtin-registration.md
// §8 item 12 (a), §7 step 6c item 3) computes exactly what the built-in aggregate the kernel
// implements does — grouped, as a window aggregate, over a host type of the kernel's class — and
// its registration is checked against the kernel's contract and facts.
func TestEngineKernelAggregate(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	for _, a := range []*HostAggregate{
		NewEngineKernelAggregate("total", []string{"i32"}, "i64", "int32_sum"),
		NewEngineKernelAggregate("total", []string{"money"}, "decimal", "int64_sum"),
		NewEngineKernelAggregate("spread", []string{"money"}, "decimal", "integer_var_pop"),
		NewEngineKernelAggregate("tally", nil, "i64", "star_count"),
		NewEngineKernelAggregate("tally", []string{"any"}, "i64", "any_count"),
		NewEngineKernelAggregate("least_of", []string{"anyelement"}, "anyelement", "any_min"),
		NewEngineKernelAggregate("gather", []string{"anyelement"}, "anyarray", "any_array_agg"),
		NewEngineKernelAggregate("glue", []string{"text", "text"}, "text", "text_string_agg"),
		NewEngineKernelAggregate("as_json", []string{"anyelement"}, "jsonb", "any_jsonb_agg").WithStrict(false),
	} {
		if err := b.RegisterAggregate(a); err != nil {
			t.Fatal(err)
		}
	}
	db, err := CreateMemory(MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE t (g i32, x i32, m money, mi i64, s text)",
		"INSERT INTO t VALUES (1, 10, '$5', 5, 'a'), (1, 2147483647, '$7', 7, 'b'), (2, NULL, NULL, NULL, NULL), (2, -3, '$-2', -2, 'c')",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	same := func(mine, builtin string) {
		t.Helper()
		got := fmt.Sprint(queryRows(t, db, mine))
		want := fmt.Sprint(queryRows(t, db, builtin))
		if got != want {
			t.Errorf("%s\n got %s\nwant %s (%s)", mine, got, want, builtin)
		}
	}
	same("SELECT g, total(x), tally(*), tally(x), least_of(s), gather(x ORDER BY x), glue(s, ',' ORDER BY s), as_json(s ORDER BY s) FROM t GROUP BY g ORDER BY g",
		"SELECT g, sum(x), count(*), count(x), min(s), array_agg(x ORDER BY x), string_agg(s, ',' ORDER BY s), jsonb_agg(s ORDER BY s) FROM t GROUP BY g ORDER BY g")
	same("SELECT total(m), spread(m) FROM t", "SELECT sum(mi), var_pop(mi) FROM t")
	same("SELECT g, x, total(x) OVER (ORDER BY x), tally(*) OVER (), least_of(x) OVER (PARTITION BY g) FROM t ORDER BY g, x",
		"SELECT g, x, sum(x) OVER (ORDER BY x), count(*) OVER (), min(x) OVER (PARTITION BY g) FROM t ORDER BY g, x")
	same("SELECT gather(DISTINCT g ORDER BY g), total(x) FILTER (WHERE g = 1) FROM t",
		"SELECT array_agg(DISTINCT g ORDER BY g), sum(x) FILTER (WHERE g = 1) FROM t")
	// The kernel decides a polymorphic result: an array argument stacks one dimension deeper.
	same("SELECT gather(ARRAY[x, g] ORDER BY x) FROM t", "SELECT array_agg(ARRAY[x, g] ORDER BY x) FROM t")
	// min's missing order is the built-in's.
	if got, want := codeOf(db, "SELECT least_of(j) FROM (SELECT '{}'::json AS j) s"), codeOf(db, "SELECT min(j) FROM (SELECT '{}'::json AS j) s"); got != want || got != "42883" {
		t.Errorf("least_of(json): %s, min(json): %s", got, want)
	}
	for _, c := range [][2]string{
		{"SELECT gather(DISTINCT j) FROM (SELECT '{}'::json AS j) s", "SELECT array_agg(DISTINCT j) FROM (SELECT '{}'::json AS j) s"},
		{"SELECT gather(DISTINCT j) OVER () FROM (SELECT '{}'::json AS j) s", "SELECT array_agg(DISTINCT j) OVER () FROM (SELECT '{}'::json AS j) s"},
		{"SELECT as_json(DISTINCT j) FROM (SELECT '{}'::json AS j) s", "SELECT jsonb_agg(DISTINCT j) FROM (SELECT '{}'::json AS j) s"},
		{"SELECT least_of(x ORDER BY x) OVER () FROM t", "SELECT min(x ORDER BY x) OVER () FROM t"},
		{"SELECT tally(*) FILTER (WHERE x) FROM t", "SELECT count(*) FILTER (WHERE x) FROM t"},
	} {
		if got, want := codeOf(db, c[0]), codeOf(db, c[1]); got != want {
			t.Errorf("%s: %q, built-in %q", c[0], got, want)
		}
	}
}

// Registration errors of an aggregate naming an engine kernel.
func TestEngineKernelAggregateRegistration(t *testing.T) {
	t.Parallel()
	cases := []struct {
		agg  *HostAggregate
		code string
		msg  string
	}{
		{NewEngineKernelAggregate("a", []string{"i32"}, "i64", "int32_summ"), "42883", `engine kernel "int32_summ" does not exist`},
		{NewEngineKernelAggregate("a", []string{"anyelement"}, "anyelement", "any_mode"), "0A000", "engine kernel any_mode is not offered to a registration"},
		{NewEngineKernelAggregate("a", []string{"i64", "i64"}, "i64", "int64_add"), "22023", "is not an aggregate kernel"},
		{NewEngineKernelAggregate("a", []string{"i32", "i32"}, "i64", "int32_sum"), "22023", "takes 1 arguments, not 2"},
		{NewEngineKernelAggregate("a", []string{"text"}, "i64", "int32_sum"), "22023", "does not accept text as argument 1"},
		{NewEngineKernelAggregate("a", []string{"i32"}, "decimal", "int32_sum"), "22023", "does not return decimal"},
		{NewEngineKernelAggregate("a", []string{"i32"}, "i64", "any_min"), "22023", "does not accept i32 as argument 1"},
		{NewEngineKernelAggregate("a", []string{"small"}, "small", "int16_bit_and"), "0A000", "cannot return host type small"},
		{NewEngineKernelAggregate("a", []string{"i32"}, "i64", "int32_sum").WithCost(2), "22023", "charges its own cost"},
		{NewEngineKernelAggregate("a", []string{"i32"}, "i64", "int32_sum").WithStrict(true), "22023", "has strict = false"},
		{NewEngineKernelAggregate("a", []string{"i32"}, "i64", "int32_sum").WithVolatility(VolatilityStable), "22023", "has volatility = immutable"},
		{NewEngineKernelAggregate("a", []string{"i32"}, "i64", "int32_sum").WithInitial(IntValue(0)), "22023", "declares no step"},
		{NewEngineKernelAggregate("a", []string{"i32"}, "i64", "int32_sum").WithComponentID(""), "22023", "component identity must not be empty"},
		{NewEngineKernelAggregate("abs", []string{"i32"}, "i64", "int32_sum"), "42723", "a built-in function has this name"},
		{NewEngineKernelAggregate("a", []string{"no_type"}, "i64", "int32_sum"), "42704", "unknown argument type"},
	}
	for _, c := range cases {
		b := kernelTypesBuilder(t)
		err := b.RegisterAggregate(c.agg)
		wantCode(t, err, c.code)
		if !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%s: message %q lacks %q", c.agg.engineKernel, err.Error(), c.msg)
		}
	}
	// A function, a cast or a function definition naming an aggregate kernel.
	b := kernelTypesBuilder(t)
	wantCode(t, b.RegisterFunction(NewEngineKernelFunction("f", []string{"i32"}, "i64", "int32_sum")), "22023")
	wantCode(t, b.RegisterCast(NewEngineKernelCast("money", "decimal", "int64_sum", CastExplicit)), "22023")
	db, err := CreateMemory(MemoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(context.Background(), "CREATE FUNCTION f(i32) RETURNS i64 LANGUAGE internal AS 'int32_sum'")
	wantCode(t, err, "42883")
}

// TestEngineKernelAggregateBitsOverHostType: a bit aggregate over an integer-class host type
// declared to return its carrier folds the host value as that carrier — in a one-row group too,
// where the accumulator's first value is the input itself — so its result is the carrier's value,
// usable as one (the Rust and TypeScript cores keep a host integer apart from its carrier).
func TestEngineKernelAggregateBitsOverHostType(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	for _, a := range []*HostAggregate{
		NewEngineKernelAggregate("bits_or", []string{"small"}, "i16", "int16_bit_or"),
		NewEngineKernelAggregate("bits_and", []string{"small"}, "i16", "int16_bit_and"),
	} {
		if err := b.RegisterAggregate(a); err != nil {
			t.Fatal(err)
		}
	}
	db, err := CreateMemory(MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE t (g i32, sm small, si i16)",
		"INSERT INTO t VALUES (1, '$5', 5), (2, '$5', 5), (2, '$3', 3), (3, NULL, NULL)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range [][2]string{
		{
			"SELECT g, bits_or(sm), bits_and(sm), bits_or(sm) + 1::i16 FROM t GROUP BY g ORDER BY g",
			"SELECT g, bit_or(si), bit_and(si), bit_or(si) + 1::i16 FROM t GROUP BY g ORDER BY g",
		},
		{
			"SELECT g, bits_or(sm) OVER (PARTITION BY g) FROM t ORDER BY g",
			"SELECT g, bit_or(si) OVER (PARTITION BY g) FROM t ORDER BY g",
		},
	} {
		got := fmt.Sprint(queryRows(t, db, c[0]))
		want := fmt.Sprint(queryRows(t, db, c[1]))
		if got != want {
			t.Errorf("%s\n got %s\nwant %s", c[0], got, want)
		}
	}
}

// A host aggregate's argument may be a family slot (extensibility.md §4.2.5): it takes every member
// at no cost and any type that converts into the family implicitly; an engine kernel's contract
// slot must admit every member. A callback aggregate may take a family or an "any" slot.
func TestHostAggregateFamilySlot(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	for _, a := range []*HostAggregate{
		NewEngineKernelAggregate("mean", []string{"family:integer"}, "decimal", "integer_avg"),
		NewHostAggregate("countish", []string{"family:float"}, "i64", "i64", func(ctx *HostContext, state Value, args []Value) (Value, error) {
			return IntValue(state.num + 1), nil
		}).WithInitial(IntValue(0)),
		NewHostAggregate("countany", []string{"any"}, "i64", "i64", func(ctx *HostContext, state Value, args []Value) (Value, error) {
			return IntValue(state.num + 1), nil
		}).WithInitial(IntValue(0)),
	} {
		if err := b.RegisterAggregate(a); err != nil {
			t.Fatal(err)
		}
	}
	wantCode(t, b.RegisterAggregate(NewEngineKernelAggregate("bad", []string{"family:float"}, "decimal", "integer_avg")), "22023")
	db, err := CreateMemory(MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE t (a i16, b i32, c i64, f f32, d f64)",
		"INSERT INTO t VALUES (1, 10, 100, 1.5, 2.5), (2, 20, 200, NULL, 3.5), (NULL, NULL, NULL, 2.5, NULL)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	got := fmt.Sprint(queryRows(t, db, "SELECT mean(a), mean(b), mean(c), countish(f), countish(d), countany(a), countany(f) FROM t"))
	want := fmt.Sprint(queryRows(t, db, "SELECT avg(a), avg(b), avg(c), count(f), count(d), count(a), count(f) FROM t"))
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if code := codeOf(db, "SELECT mean(f) FROM t"); code != "42883" {
		t.Errorf("mean(f32): %q, want 42883", code)
	}
}

// CREATE AGGREGATE … (KERNEL = 'k') checks what NewEngineKernelAggregate checks, with its codes and
// its messages, the aggregate named "aggregate a" where the registration's is "host aggregate a"
// (the corpus, ddl/create_aggregate_kernel_jed.test, matches codes only).
func TestCreateKernelAggregateMatchesRegistration(t *testing.T) {
	t.Parallel()
	db, err := CreateMemory(MemoryOptions{Environment: kernelTypesBuilder(t).Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, c := range []struct {
		sql  string
		api  *HostAggregate
		code string
	}{
		{"CREATE AGGREGATE a(i32) (KERNEL = 'int32_summ')", NewEngineKernelAggregate("a", []string{"i32"}, "i64", "int32_summ"), "42883"},
		{"CREATE AGGREGATE a(anyelement) (KERNEL = 'any_mode')", NewEngineKernelAggregate("a", []string{"anyelement"}, "anyelement", "any_mode"), "0A000"},
		{"CREATE AGGREGATE a(i64, i64) (KERNEL = 'int64_add')", NewEngineKernelAggregate("a", []string{"i64", "i64"}, "i64", "int64_add"), "22023"},
		{"CREATE AGGREGATE a(i32, i32) (KERNEL = 'int32_sum')", NewEngineKernelAggregate("a", []string{"i32", "i32"}, "i64", "int32_sum"), "22023"},
		{"CREATE AGGREGATE a(text) (KERNEL = 'int32_sum')", NewEngineKernelAggregate("a", []string{"text"}, "i64", "int32_sum"), "22023"},
		{"CREATE AGGREGATE a(i32) (KERNEL = 'any_min')", NewEngineKernelAggregate("a", []string{"i32"}, "i64", "any_min"), "22023"},
		{"CREATE AGGREGATE a(*) (KERNEL = 'any_count')", NewEngineKernelAggregate("a", nil, "i64", "any_count"), "22023"},
	} {
		apiErr := kernelTypesBuilder(t).RegisterAggregate(c.api)
		_, sqlErr := db.Exec(ctx, c.sql)
		wantCode(t, apiErr, c.code)
		wantCode(t, sqlErr, c.code)
		if want := strings.Replace(apiErr.Error(), "host aggregate a", "aggregate a", 1); sqlErr.Error() != want {
			t.Errorf("%s:\n got %s\nwant %s", c.sql, sqlErr, want)
		}
	}
	// The registration and the definition compute the same aggregate over a host type of the
	// kernel's class.
	b := kernelTypesBuilder(t)
	if err := b.RegisterAggregate(NewEngineKernelAggregate("api_total", []string{"money"}, "decimal", "int64_sum")); err != nil {
		t.Fatal(err)
	}
	db2, err := CreateMemory(MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	for _, sql := range []string{
		"CREATE AGGREGATE sql_total(money) (KERNEL = 'int64_sum')",
		"CREATE TABLE t (m money)",
		"INSERT INTO t VALUES ('$5'), ('$9223372036854775807'), (NULL)",
	} {
		if _, err := db2.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := fmt.Sprint(queryRows(t, db2, "SELECT sql_total(m) FROM t")), fmt.Sprint(queryRows(t, db2, "SELECT api_total(m) FROM t")); got != want {
		t.Errorf("sql_total %s, api_total %s", got, want)
	}
}
