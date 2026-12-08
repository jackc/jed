package jed

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
)

// Host casts between two built-in types (spec/design/layout-classes.md §13.9, host-types.md §5.2):
// what the corpus (types/host_builtin_cast_jed.test) cannot express — the registration errors and
// their order, a built-in statement unchanged by registering such casts, and the persisted index
// dependency across a reopen.

// boolToDecimal is boolean → decimal (true 1, false 0), as the layouts extension's bool_to_decimal.
func boolToDecimal(component string, version uint32) *HostFunction {
	return NewHostFunction("bool_to_decimal", []string{"bool"}, "decimal", func(a []Value) (Value, error) {
		var b bool
		_ = a[0].Scan(&b)
		d, _ := ParseDecimal(map[bool]string{true: "1", false: "0"}[b])
		return DecimalValue(d), nil
	}).WithVolatility(VolatilityImmutable).WithCrossCore(true).WithComponentID(component).WithSemanticVersion(version)
}

// i16ToBool is i16 → boolean (nonzero true), as the layouts extension's i16_to_bool.
func i16ToBool() *HostFunction {
	return NewHostFunction("i16_to_bool", []string{"i16"}, "bool", func(a []Value) (Value, error) {
		var n int64
		_ = a[0].Scan(&n)
		return BoolValue(n != 0), nil
	}).WithVolatility(VolatilityImmutable).WithCrossCore(true).WithComponentID("test/i16_to_bool")
}

// builtinCastEnv registers the two casts between built-in types: boolean → decimal explicit (when
// withBoolCast) and i16 → boolean assignment. version is bool_to_decimal's semantic version.
func builtinCastEnv(t *testing.T, withBoolCast bool, version uint32) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{boolToDecimal("test/bool_to_decimal", version), i16ToBool()} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	if withBoolCast {
		if err := b.RegisterCast("boolean", "decimal", "bool_to_decimal", CastExplicit); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.RegisterCast("i16", "boolean", "i16_to_bool", CastAssignment); err != nil {
		t.Fatal(err)
	}
	return b.Build()
}

func TestRegisterBuiltinCastErrors(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	ident := func(a []Value) (Value, error) { return a[0], nil }
	for _, f := range []*HostFunction{
		NewHostFunction("i16_i32", []string{"i16"}, "i32", ident),
		NewHostFunction("bool_dec", []string{"bool"}, "decimal", ident),
		NewHostFunction("i16_bool", []string{"i16"}, "bool", ident),
		NewHostFunction("i32_i32", []string{"i32"}, "i32", ident),
		NewHostFunction("date_i64", []string{"date"}, "i64", ident),
		NewHostFunction("uuid_i64", []string{"uuid"}, "i64", ident),
		NewHostFunction("jsonb_json", []string{"jsonb"}, "json", ident),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		src, dst, fn string
		ctx          CastContext
		want         string
	}{
		// The order is 42704, 42P17, 42883, 42710, then 0A000 (layout-classes.md §13.9 item 4).
		{"nope", "decimal", "bool_dec", CastImplicit, "42704"},
		{"boolean", "nope", "missing", CastImplicit, "42704"},
		{"i32", "int4", "missing", CastImplicit, "42P17"},
		{"i32", "i32", "i32_i32", CastExplicit, "42P17"},
		{"i16", "i32", "missing", CastImplicit, "42883"},
		{"boolean", "decimal", "missing", CastImplicit, "42883"},
		{"boolean", "decimal", "i16_bool", CastExplicit, "42883"},
		// A pair with a preloaded entry, in every context: 42710 before the implicit 0A000.
		{"i16", "i32", "i16_i32", CastImplicit, "42710"},
		{"i16", "i32", "i16_i32", CastAssignment, "42710"},
		{"smallint", "integer", "i16_i32", CastExplicit, "42710"},
		{"jsonb", "json", "jsonb_json", CastExplicit, "42710"},
		// A pair with none: implicit is 0A000, explicit and assignment are accepted.
		{"boolean", "decimal", "bool_dec", CastImplicit, "0A000"},
		{"date", "i64", "date_i64", CastImplicit, "0A000"},
		{"uuid", "i64", "uuid_i64", CastImplicit, "0A000"},
		{"boolean", "decimal", "bool_dec", CastExplicit, ""},
		{"i16", "boolean", "i16_bool", CastAssignment, ""},
		{"uuid", "i64", "uuid_i64", CastExplicit, ""},
		// A registered pair, in any context and spelling: 42710.
		{"boolean", "numeric", "bool_dec", CastAssignment, "42710"},
		{"bool", "decimal", "bool_dec", CastImplicit, "42710"},
		{"int2", "bool", "i16_bool", CastExplicit, "42710"},
	} {
		err := b.RegisterCast(c.src, c.dst, c.fn, c.ctx)
		got := ""
		if err != nil {
			got = err.(*EngineError).Code()
		}
		if got != c.want {
			t.Errorf("RegisterCast(%s, %s, %s, %d) = %v, want %q", c.src, c.dst, c.fn, c.ctx, err, c.want)
		}
	}
}

// TestBuiltinCastsLeaveBuiltinStatementsUnchanged pins §13.9 item 6: with casts between built-in types
// registered (into decimal and boolean, the targets the explicit cast's probe runs for), every
// statement over built-in types gives the same rows, column types, error, EXPLAIN and cost as
// without them, apart from the statements a new cast makes succeed.
func TestBuiltinCastsLeaveBuiltinStatementsUnchanged(t *testing.T) {
	t.Parallel()
	setup := []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, i i64, s i16, x text, d decimal(6,2), b boolean, f f64, ia i32[])",
		"INSERT INTO t VALUES (1, 5, 3, '2.5', 1.25, true, 0.5, '{1,0}'), (2, -7, 0, 't', NULL, false, NULL, NULL), (3, NULL, NULL, NULL, NULL, NULL, NULL, '{}')",
	}
	stmts := []string{
		"SELECT CAST(i AS decimal), i::numeric(8,3), s::decimal, d::decimal(4,1), f::decimal FROM t ORDER BY id",
		"SELECT x::decimal FROM t WHERE id = 1",
		"SELECT x::boolean FROM t WHERE id = 2",
		"SELECT CAST(i::i32 AS boolean), (id::i32)::boolean, b::boolean FROM t ORDER BY id",
		"SELECT 5::boolean, '1.5'::decimal, 7::decimal(4,1), NULL::boolean, (1 + 2)::decimal",
		"SELECT CAST(sum(i) AS decimal), CAST(count(*) AS decimal(6,1)) FROM t",
		"SELECT (SELECT max(i) FROM t)::decimal, (SELECT max(id) FROM t)::boolean",
		"SELECT CAST(i AS decimal) OVER () FROM t",
		"SELECT sum(i)::decimal OVER (ORDER BY id) FROM t ORDER BY id",
		"SELECT ia::decimal[], ia::boolean[] FROM t ORDER BY id",
		"SELECT b::decimal FROM t",
		"SELECT s::boolean FROM t",
		"SELECT b::i16 FROM t",
		"SELECT b = s FROM t",
		"SELECT CASE WHEN id = 1 THEN s ELSE b END FROM t",
		"SELECT COALESCE(b, s) FROM t",
		"INSERT INTO t (id, b) SELECT 9, i FROM t WHERE id = 1",
		"INSERT INTO t (id, b) VALUES (9, 1)",
		"UPDATE t SET d = i WHERE id = 1",
		"UPDATE t SET d = b WHERE id = 1",
		"EXPLAIN SELECT CAST(i AS decimal), s::decimal(5,1), x::boolean FROM t WHERE id = 1",
		"EXPLAIN (VERBOSE, COSTS FALSE) SELECT CAST(i AS decimal), s::decimal(5,1), x::boolean, ia::decimal[] FROM t WHERE i::decimal > 1",
	}
	type result struct {
		rows  string
		types []string
		cost  int64
		err   string
	}
	run := func(env *Environment) []result {
		s := dbExt(t, env, setup...)
		var out []result
		for _, q := range stmts {
			o, err := queryOutcome(s, q, nil)
			if err != nil {
				out = append(out, result{err: err.Error()})
				continue
			}
			out = append(out, result{rows: fmt.Sprint(o.Rows), types: o.ColumnTypes, cost: o.Cost})
		}
		return out
	}
	base := run(NewEnvironment())
	with := run(builtinCastEnv(t, true, 1))
	// The statements a registered cast makes succeed.
	newlyOK := map[string]bool{
		"SELECT b::decimal FROM t": true,
		"SELECT s::boolean FROM t": true,
	}
	for i, q := range stmts {
		if newlyOK[q] {
			if base[i].err == "" || with[i].err != "" {
				t.Errorf("%s: without the casts %q, with them %q; want an error, then success", q, base[i].err, with[i].err)
			}
			continue
		}
		if !reflect.DeepEqual(base[i], with[i]) {
			t.Errorf("%s:\nwithout the casts %+v\nwith them        %+v", q, base[i], with[i])
		}
	}
}

// TestBuiltinCastIndexDependency: a cast between built-in types in a persisted index expression
// records its function as a dependency (extensibility.md §8.1), exactly as a call does. On reopen
// with the same registration the index is used and maintained; with the function at another version
// a write is refused (XX002); with the cast no longer registered the expression no longer resolves,
// so a write that would maintain the index is refused with the cast's 42804, while a read that does not
// name it works.
func TestBuiltinCastIndexDependency(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "builtin_cast_index.jed")
	createGeoFile(t, path, builtinCastEnv(t, true, 1),
		"CREATE TABLE t (id i64 PRIMARY KEY, b boolean)",
		"INSERT INTO t VALUES (1, true), (2, false)",
		"CREATE INDEX t_bd ON t ((b::decimal))")

	db := openGeoFile(t, path, builtinCastEnv(t, true, 1))
	if got := geoIDs(t, db, "SELECT id FROM t WHERE b::decimal = 1"); !reflect.DeepEqual(got, []int64{1}) {
		t.Fatalf("matching reopen read = %v, want [1]", got)
	}
	if _, err := queryOutcome(db, "INSERT INTO t VALUES (3, true)", nil); err != nil {
		t.Fatalf("a write maintaining the index: %v", err)
	}
	if got := geoIDs(t, db, "SELECT id FROM t WHERE b::decimal = 1 ORDER BY id"); !reflect.DeepEqual(got, []int64{1, 3}) {
		t.Fatalf("after insert = %v, want [1 3]", got)
	}
	db.Close()

	// The dependency is the function's identity: another version makes the index stale.
	db = openGeoFile(t, path, builtinCastEnv(t, true, 2))
	if got := geoIDs(t, db, "SELECT id FROM t WHERE b::decimal = 1 ORDER BY id"); !reflect.DeepEqual(got, []int64{1, 3}) {
		t.Fatalf("version-bumped read = %v, want [1 3]", got)
	}
	if _, err := queryOutcome(db, "INSERT INTO t VALUES (4, true)", nil); errCodeOf(err) != "XX002" {
		t.Fatalf("write over a version-bumped cast dependency = %v, want XX002", err)
	}
	db.Close()

	// The function still registered but not the cast, and then no extension at all.
	for _, env := range []*Environment{builtinCastEnv(t, false, 1), NewEnvironment()} {
		db = openGeoFile(t, path, env)
		if got := geoIDs(t, db, "SELECT id FROM t ORDER BY id"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Fatalf("plain read without the cast = %v, want [1 2 3]", got)
		}
		if _, err := queryOutcome(db, "INSERT INTO t VALUES (4, true)", nil); errCodeOf(err) != "42804" {
			t.Fatalf("write needing the unregistered cast = %v, want 42804", err)
		}
		db.Close()
	}
}

// TestBuiltinCastLiteralStores: a bare literal in a store is typed as that store types it without
// the cast (layout-classes.md §13.9 item 5). With an i64 → boolean assignment cast registered, an
// integer literal in an INSERT … VALUES slot or a DEFAULT still adapts to the boolean column (42804),
// while in UPDATE … SET, ON CONFLICT DO UPDATE, MERGE … UPDATE and an INSERT … SELECT list it is an
// i64 expression and stores through the cast. Without the cast every one is 42804.
func TestBuiltinCastLiteralStores(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	f := NewHostFunction("i64_to_bool", []string{"i64"}, "bool", func(a []Value) (Value, error) {
		var n int64
		_ = a[0].Scan(&n)
		return BoolValue(n != 0), nil
	}).WithVolatility(VolatilityImmutable).WithCrossCore(true).WithComponentID("test/i64_to_bool")
	if err := b.RegisterFunction(f); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterCast("i64", "boolean", "i64_to_bool", CastAssignment); err != nil {
		t.Fatal(err)
	}
	withCast := b.Build()
	stmts := []struct {
		sql        string
		storesWith bool
	}{
		{"INSERT INTO t (id, b) VALUES (9, 0)", false},
		{"CREATE TABLE u (id i32, b boolean DEFAULT 0)", false},
		{"ALTER TABLE t ADD COLUMN c boolean DEFAULT 0", false},
		{"INSERT INTO t (id, b) VALUES (10, 0 + 0)", true},
		{"INSERT INTO t (id, b) SELECT 11, 0", true},
		{"UPDATE t SET b = 0 WHERE id = 1", true},
		{"INSERT INTO t (id, b) VALUES (1, true) ON CONFLICT (id) DO UPDATE SET b = 0", true},
		{"MERGE INTO t USING (SELECT 1 AS k) s ON t.id = s.k WHEN MATCHED THEN UPDATE SET b = 0", true},
	}
	for _, env := range []*Environment{NewEnvironment(), withCast} {
		for _, st := range stmts {
			s := dbExt(t, env, "CREATE TABLE t (id i32 PRIMARY KEY, b boolean)", "INSERT INTO t VALUES (1, true)")
			_, err := queryOutcome(s, st.sql, nil)
			if env == withCast && st.storesWith {
				if err != nil {
					t.Errorf("%s with the cast: %v, want success", st.sql, err)
				}
				continue
			}
			if ee, ok := err.(*EngineError); !ok || ee.Code() != "42804" {
				t.Errorf("%s (cast registered: %v): %v, want 42804", st.sql, env == withCast, err)
			}
		}
	}
}
