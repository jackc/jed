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
	return NewHostFunction("bool_to_decimal", []string{"bool"}, "decimal", func(_ *HostContext, a []Value) (Value, error) {
		var b bool
		_ = a[0].Scan(&b)
		d, _ := ParseDecimal(map[bool]string{true: "1", false: "0"}[b])
		return DecimalValue(d), nil
	}).WithVolatility(VolatilityImmutable).WithComponentID(component).WithSemanticVersion(version)
}

// i16ToBool is i16 → boolean (nonzero true), as the layouts extension's i16_to_bool.
func i16ToBool() *HostFunction {
	return NewHostFunction("i16_to_bool", []string{"i16"}, "bool", func(_ *HostContext, a []Value) (Value, error) {
		var n int64
		_ = a[0].Scan(&n)
		return BoolValue(n != 0), nil
	}).WithVolatility(VolatilityImmutable).WithComponentID("test/i16_to_bool")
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
	ident := func(_ *HostContext, a []Value) (Value, error) { return a[0], nil }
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
	f := NewHostFunction("i64_to_bool", []string{"i64"}, "bool", func(_ *HostContext, a []Value) (Value, error) {
		var n int64
		_ = a[0].Scan(&n)
		return BoolValue(n != 0), nil
	}).WithVolatility(VolatilityImmutable).WithComponentID("test/i64_to_bool")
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

// TestBuiltinCastArrayElementDependency: an element-wise array cast through a registered cast's
// function calls the function on every element, so a persisted index expression or CHECK holding one
// records the function as a dependency, as a call does (host-types.md §5.2), the scalar form's
// TestBuiltinCastIndexDependency over boolean[] → decimal[]. On reopen with the same registration the
// index and the check are used and maintained; with the function at another version a write is
// refused (XX002); with the cast no longer registered the expression no longer resolves, so a write
// that needs it is refused with the array cast's 42804, while a read that does not name it works.
func TestBuiltinCastArrayElementDependency(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, ddl string
	}{
		{"index", "CREATE INDEX t_bd ON t ((ba::decimal[]))"},
		{"check", "ALTER TABLE t ADD CONSTRAINT first_true CHECK ((ba::decimal[])[1] = 1)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "builtin_cast_array_"+c.name+".jed")
			createGeoFile(t, path, builtinCastEnv(t, true, 1),
				"CREATE TABLE t (id i64 PRIMARY KEY, ba boolean[])",
				"INSERT INTO t VALUES (1, '{t,f}'), (2, '{t}')",
				c.ddl)

			db := openGeoFile(t, path, builtinCastEnv(t, true, 1))
			wantHostOK(t, db, "INSERT INTO t VALUES (3, '{t,t}')")
			if got := geoIDs(t, db, "SELECT id FROM t WHERE ba::decimal[] = '{1,1}'"); !reflect.DeepEqual(got, []int64{3}) {
				t.Fatalf("matching reopen read = %v, want [3]", got)
			}
			db.Close()

			// The dependency is the function's identity: another version makes the index or the
			// check stale.
			db = openGeoFile(t, path, builtinCastEnv(t, true, 2))
			wantHostCode(t, db, "INSERT INTO t VALUES (4, '{t}')", "XX002")
			if got := geoIDs(t, db, "SELECT id FROM t ORDER BY id"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
				t.Fatalf("version-bumped read = %v, want [1 2 3]", got)
			}
			db.Close()

			// The function still registered but not the cast, and then no extension at all.
			for _, env := range []*Environment{builtinCastEnv(t, false, 1), NewEnvironment()} {
				db = openGeoFile(t, path, env)
				if got := geoIDs(t, db, "SELECT id FROM t ORDER BY id"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Fatalf("plain read without the cast = %v, want [1 2 3]", got)
				}
				wantHostCode(t, db, "INSERT INTO t VALUES (4, '{t}')", "42804")
				db.Close()
			}
		})
	}
}

// TestBuiltinCastArrayElementAdmission: the admission rules a call meets apply to an element-wise
// array cast's function (host-types.md §5.2): an index expression needs it IMMUTABLE (42P17), a
// CHECK or an index needs its component identity (42P17), and a stored generated column refuses it
// as it refuses a host call (0A000).
func TestBuiltinCastArrayElementAdmission(t *testing.T) {
	t.Parallel()
	env := func(fn *HostFunction) *Environment {
		b := NewEnvironmentBuilder()
		if err := b.RegisterFunction(fn); err != nil {
			t.Fatal(err)
		}
		if err := b.RegisterCast("boolean", "decimal", "bool_to_decimal", CastExplicit); err != nil {
			t.Fatal(err)
		}
		return b.Build()
	}
	kernel := func(_ *HostContext, a []Value) (Value, error) {
		var b bool
		_ = a[0].Scan(&b)
		d, _ := ParseDecimal(map[bool]string{true: "1", false: "0"}[b])
		return DecimalValue(d), nil
	}
	volatile := env(NewHostFunction("bool_to_decimal", []string{"bool"}, "decimal", kernel).
		WithComponentID("test/bool_to_decimal"))
	unversioned := env(NewHostFunction("bool_to_decimal", []string{"bool"}, "decimal", kernel).
		WithVolatility(VolatilityImmutable))
	setup := "CREATE TABLE t (id i64 PRIMARY KEY, b boolean, ba boolean[])"

	s := dbExt(t, volatile, setup)
	wantErr(t, s, "CREATE INDEX t_bd ON t ((ba::decimal[]))", "42P17")
	wantErr(t, s, "CREATE INDEX t_bd ON t ((b::decimal))", "42P17") // the scalar form, for comparison
	// A CHECK has no volatility gate: a versioned VOLATILE function is admitted.
	run(t, s, "ALTER TABLE t ADD CONSTRAINT c CHECK ((ba::decimal[])[1] = 1)")

	s = dbExt(t, unversioned, setup)
	wantErr(t, s, "CREATE INDEX t_bd ON t ((ba::decimal[]))", "42P17")
	wantErr(t, s, "ALTER TABLE t ADD CONSTRAINT c CHECK ((ba::decimal[])[1] = 1)", "42P17")

	s = dbExt(t, builtinCastEnv(t, true, 1), setup)
	wantErr(t, s, "ALTER TABLE t ADD COLUMN g decimal[] GENERATED ALWAYS AS (ba::decimal[]) STORED", "0A000")
	wantErr(t, s, "ALTER TABLE t ADD COLUMN g decimal GENERATED ALWAYS AS (b::decimal) STORED", "0A000")
}

// TestBuiltinCastArrayElementAttempt: an uncorrelated subquery whose body casts through a registered
// cast's function — element by element or as the scalar cast — is attempt-safe exactly when that
// function is not volatile (cost.md §6.1, builtin-registration.md §3.3 item 4): a volatile
// function's effect could not be taken back by a discarded columnar attempt; a non-volatile one's
// is only wasted work.
func TestBuiltinCastArrayElementAttempt(t *testing.T) {
	t.Parallel()
	volatile := NewEnvironmentBuilder()
	if err := volatile.RegisterFunction(NewHostFunction("bool_to_decimal", []string{"bool"}, "decimal", func(_ *HostContext, a []Value) (Value, error) {
		return DecimalValue(Decimal{}), nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := volatile.RegisterCast("boolean", "decimal", "bool_to_decimal", CastExplicit); err != nil {
		t.Fatal(err)
	}
	for _, env := range []struct {
		env      *Environment
		volatile bool
	}{{builtinCastEnv(t, true, 1), false}, {volatile.Build(), true}} {
		s := dbExt(t, env.env,
			"CREATE TABLE t (id i64 PRIMARY KEY, b boolean, ba boolean[])",
			"INSERT INTO t VALUES (1, true, '{t,f}')")
		for _, c := range []struct {
			sql  string
			safe bool
		}{
			{"SELECT (SELECT ba FROM t WHERE id = 1)", true},
			{"SELECT (SELECT b::decimal FROM t WHERE id = 1)", !env.volatile},
			{"SELECT (SELECT ba::decimal[] FROM t WHERE id = 1)", !env.volatile},
			{"SELECT (SELECT ba::text[] FROM t WHERE id = 1)", true},
		} {
			stmt, err := parseSQL(c.sql)
			if err != nil {
				t.Fatal(err)
			}
			qp, err := s.engine.planExplainInner(&stmt)
			if err != nil {
				t.Fatalf("%s: %v", c.sql, err)
			}
			var sub *rExpr
			var find func(e *rExpr)
			find = func(e *rExpr) {
				if e == nil || sub != nil {
					return
				}
				if e.kind == reSubquery {
					sub = e
					return
				}
				for _, child := range rexprChildren(e) {
					find(child)
				}
			}
			for _, p := range qp.sel.projections {
				find(p)
			}
			if sub == nil {
				t.Fatalf("%s: no subquery node in the plan", c.sql)
			}
			if sub.attemptSafe != c.safe {
				t.Errorf("%s (volatile %v): attemptSafe = %v, want %v", c.sql, env.volatile, sub.attemptSafe, c.safe)
			}
		}
	}
}

// TestProbeRewindRestoresResolutionState pins the probe invariant (probeMark): a probe that does not
// apply leaves the parameter state exactly as it found it — every field resolution writes, including
// the slices it writes in place — and a mark rewound twice restores the same state both times.
func TestProbeRewindRestoresResolutionState(t *testing.T) {
	t.Parallel()
	i32 := scalarColType(scalarInt32)
	frame := &planFrame{}
	p := &paramTypes{frame: frame}
	if err := p.noteCol(0, &i32); err != nil {
		t.Fatal(err)
	}
	p.castOperands = []castOperandSlot{{depth: 2}}
	p.timezoneDeps = timeZoneDeps{Zones: []timeZoneDep{{Name: "b"}}}
	type snapshot struct {
		Types      []colType
		Cast       []castOperandSlot
		Flags      [4]bool
		Zones      timeZoneDeps
		FrameTypes []colType
		FrameFlags [2]bool
	}
	deref := func(ts []*colType) []colType {
		var out []colType
		for _, t := range ts {
			if t == nil {
				out = append(out, colType{Name: "<nil>"})
				continue
			}
			out = append(out, *t)
		}
		return out
	}
	snap := func() snapshot {
		return snapshot{
			Types: deref(p.types), Cast: append([]castOperandSlot(nil), p.castOperands...),
			Flags:      [4]bool{p.uncacheable, p.nonimmutable, p.attemptUnsafe, p.lastSubqueryAttemptSafe},
			Zones:      timeZoneDeps{Dynamic: p.timezoneDeps.Dynamic, Zones: append([]timeZoneDep(nil), p.timezoneDeps.Zones...)},
			FrameTypes: deref(frame.types), FrameFlags: [2]bool{frame.sensitive, frame.nullRead},
		}
	}
	before := snap()
	m := markProbe(nil, p)
	for round := 0; round < 2; round++ {
		// What a probe's resolution may write: a widened and a new parameter type (in place), the
		// enclosing CAST's operand slot (in place), the plan flags, a zone dependency (sorted in place)
		// and the frame's observations.
		i64 := scalarColType(scalarInt64)
		if err := p.noteCol(0, &i64); err != nil {
			t.Fatal(err)
		}
		if err := p.noteCol(2, &i64); err != nil {
			t.Fatal(err)
		}
		p.castOperands[0].ty, p.castOperands[0].seen = resolvedTypeOf(scalarInt64), true
		p.uncacheable, p.nonimmutable, p.attemptUnsafe, p.lastSubqueryAttemptSafe = true, true, true, true
		p.timezoneDeps.merge(timeZoneDeps{Dynamic: true, Zones: []timeZoneDep{{Name: "a"}}})
		frame.value(0)
		frame.isNull(0)
		rewindProbe(nil, p, m)
		if got := snap(); !reflect.DeepEqual(got, before) {
			t.Fatalf("rewind %d:\n got %+v\nwant %+v", round+1, got, before)
		}
	}
}

// TestHostJSONFamilySignatures: json, jsonb and jsonpath are preloaded types, so a host function may
// return one and a host operator or aggregate may take one (host-types.md §2.2): the corpus's
// layouts functions (types/host_json_args_jed.test) take them as arguments; here the other sites.
func TestHostJSONFamilySignatures(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		NewHostFunction("mk_jsonb", []string{"i64"}, "jsonb", func(_ *HostContext, a []Value) (Value, error) {
			n, err := jsonbIn(`{"a": 1, "b": [1, 2]}`)
			return JSONBValue(n), err
		}),
		NewHostFunction("mk_json", []string{"i64"}, "json", func(_ *HostContext, a []Value) (Value, error) {
			return JSONValue(`{"a":  1}`), nil
		}),
		NewHostFunction("mk_path", []string{"i64"}, "jsonpath", func(_ *HostContext, a []Value) (Value, error) {
			return JSONPathValue(`$."a"`), nil
		}),
		NewHostFunction("jb_plus", []string{"jsonb", "i64"}, "i64", func(_ *HostContext, a []Value) (Value, error) {
			var n JSONNode
			if err := a[0].Scan(&n); err != nil {
				return Value{}, err
			}
			return IntValue(int64(len(n.Arr)) + a[1].num), nil
		}),
	} {
		if err := b.RegisterFunction(f.WithVolatility(VolatilityImmutable)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.RegisterOperator(NewHostOperator("+", "jb_plus", "jsonb", "i64")); err != nil {
		t.Fatal(err)
	}
	agg := NewHostAggregate("jb_count", []string{"jsonb"}, "i64", "i64", func(_ *HostContext, st Value, _ []Value) (Value, error) {
		return IntValue(st.num + 1), nil
	}).WithInitial(IntValue(0))
	if err := b.RegisterAggregate(agg); err != nil {
		t.Fatal(err)
	}
	s := dbExt(t, b.Build(), "CREATE TABLE j (id i64 PRIMARY KEY, b jsonb, a json)",
		"INSERT INTO j VALUES (1, '[1, 2]', '[3]'), (2, '{}', NULL)")
	for _, c := range []struct{ sql, want string }{
		{"SELECT mk_jsonb(1) -> 'b', jsonb_typeof(mk_jsonb(1))", "[[[1, 2] object]]"},
		{"SELECT mk_json(1), mk_json(1) -> 'a'", `[[{"a":  1} 1]]`},
		{`SELECT jsonb_path_query_first('{"a": 2}', mk_path(1))`, "[[2]]"},
		{"SELECT b + 1 FROM j ORDER BY id", "[[3] [1]]"},
		{"SELECT '[7]' + 1, '[7]'::jsonb + 2", "[[2 3]]"},
		{"SELECT jb_count(b), jb_count(a::jsonb), jb_count('[1]') FROM j", "[[2 1 2]]"},
	} {
		o, err := queryOutcome(s, c.sql, nil)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		if got := fmt.Sprint(o.Rows); got != c.want {
			t.Errorf("%s = %s, want %s", c.sql, got, c.want)
		}
	}
	run(t, s, "INSERT INTO j SELECT 3, mk_jsonb(1), mk_json(1)")
	if o, err := queryOutcome(s, "SELECT b, a FROM j WHERE id = 3", nil); err != nil || fmt.Sprint(o.Rows) != `[[{"a": 1, "b": [1, 2]} {"a":  1}]]` {
		t.Errorf("stored host results = %v, %v", o.Rows, err)
	}
}
