package jed

// Host-defined scalar functions (spec/design/extensibility.md §4.2 / §5.1, delivery step 3). The
// registry/resolve/eval injection seam is a HOST-API surface the conformance corpus cannot express
// (it registers no host code), so it is tested per core (CLAUDE.md §10 — host-API is a sanctioned
// unit-test category). Mirrors impl/rust/tests/host_functions.rs one-for-one.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// hostAdd is host_add(i64, i64) -> i64 — integer sum (strict: never sees NULL).
func hostAdd() *HostFunction {
	return NewHostFunction("host_add", []string{"i64", "i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) {
			return IntValue(args[0].num + args[1].num), nil
		}).WithVolatility(VolatilityImmutable)
}

// hostAddText is host_add(text, text) -> text — a same-name overload on a different signature.
func hostAddText() *HostFunction {
	return NewHostFunction("host_add", []string{"text", "text"}, "text",
		func(_ *HostContext, args []Value) (Value, error) {
			return TextValue(args[0].str() + args[1].str()), nil
		})
}

// envWith builds an Environment with funcs registered as host functions.
func envWith(t *testing.T, funcs ...*HostFunction) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	for _, f := range funcs {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatalf("register: %v", err)
		}
	}
	return b.Build()
}

func dbExt(t *testing.T, env *Environment, stmts ...string) *Session {
	t.Helper()
	db, err := CreateMemory(MemoryOptions{Environment: env})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	s := mustSession(db, SessionOptions{})
	for _, stmt := range stmts {
		if _, err := queryOutcome(s, stmt, nil); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	return s
}

func hostRows(t *testing.T, s *Session, sql string) [][]Value {
	t.Helper()
	out, err := queryOutcome(s, sql, nil)
	if err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	return out.Rows
}

func oneVal(t *testing.T, s *Session, sql string) Value {
	t.Helper()
	rows := hostRows(t, s, sql)
	if len(rows) != 1 || len(rows[0]) != 1 {
		t.Fatalf("%q: expected exactly one scalar row, got %d rows", sql, len(rows))
	}
	return rows[0][0]
}

func TestHostScalarFunctionOverLiterals(t *testing.T) {
	t.Parallel()
	s := dbExt(t, envWith(t, hostAdd()))
	if v := oneVal(t, s, "SELECT host_add(2, 3)"); v.num != 5 {
		t.Fatalf("host_add(2,3) = %v, want 5", v.num)
	}
	if v := oneVal(t, s, "SELECT host_add(host_add(1, 1), 40)"); v.num != 42 {
		t.Fatalf("nested host_add = %v, want 42", v.num)
	}
}

func TestHostScalarFunctionOverColumns(t *testing.T) {
	t.Parallel()
	s := dbExt(t, envWith(t, hostAdd()),
		"CREATE TABLE t (id i32 PRIMARY KEY, a i64, b i64)",
		"INSERT INTO t VALUES (1, 10, 20), (2, 100, 1)")
	rows := hostRows(t, s, "SELECT host_add(a, b) FROM t ORDER BY id")
	if len(rows) != 2 || rows[0][0].num != 30 || rows[1][0].num != 101 {
		t.Fatalf("host_add(a,b) = %v, want [30 101]", rows)
	}
}

func TestHostFunctionIsStrictOnTypedNull(t *testing.T) {
	t.Parallel()
	// A NULL-valued argument of a KNOWN type short-circuits to NULL before the kernel runs (§4.2);
	// the kernel (which would panic on a NULL Int) is never called.
	s := dbExt(t, envWith(t, hostAdd()),
		"CREATE TABLE t (id i32 PRIMARY KEY, a i64, b i64)",
		"INSERT INTO t VALUES (1, NULL, 20)")
	if v := oneVal(t, s, "SELECT host_add(a, b) FROM t"); !v.IsNull() {
		t.Fatalf("host_add(NULL,20) = %v, want NULL", v)
	}
}

// oneValP is the last value of the single row sql returns with params bound.
func oneValP(t *testing.T, s *Session, sql string, params ...Value) Value {
	t.Helper()
	out, err := queryOutcome(s, sql, params)
	if err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	if len(out.Rows) != 1 {
		t.Fatalf("%q: expected exactly one row, got %d", sql, len(out.Rows))
	}
	return out.Rows[0][len(out.Rows[0])-1]
}

// wantErrP expects sql, with params bound, to fail with code.
// mismatchCode is the error a host-type mismatch reports: a comparison's operator error, 42883
// (error-fields.md §10.2), or 42804 for an assignment or a non-boolean condition.
func mismatchCode(q string) string {
	if strings.HasPrefix(q, "SELECT ") && strings.Contains(q, " = ") {
		return "42883"
	}
	return "42804"
}

func wantErrP(t *testing.T, s *Session, sql, code string, params ...Value) {
	t.Helper()
	_, err := queryOutcome(s, sql, params)
	if ee, ok := err.(*EngineError); !ok || ee.Code() != code {
		t.Fatalf("%q: expected error %s, got %v", sql, code, err)
	}
}

// pickFn is name(<ty>) -> text, returning tag — which overload a call reached.
func pickFn(name, ty, tag string) *HostFunction {
	return NewHostFunction(name, []string{ty}, "text",
		func(_ *HostContext, args []Value) (Value, error) { return TextValue(tag), nil })
}

func TestUnknownArgumentAdoptsTheHostSlot(t *testing.T) {
	t.Parallel()
	// A bare NULL or untyped $N matches any host slot (functions.md §9.1). The typed 3 leaves only
	// host_add(i64, i64), so the NULL is an i64 NULL and the strict call is NULL.
	s := dbExt(t, envWith(t, hostAdd(), hostAddText()))
	if v := oneVal(t, s, "SELECT host_add(NULL, 3)"); !v.IsNull() {
		t.Fatalf("host_add(NULL, 3) = %v, want NULL", v)
	}
	if v := oneValP(t, s, "SELECT host_add($1, 3)", IntValue(4)); v.num != 7 {
		t.Fatalf("host_add($1, 3) = %v, want 7", v.num)
	}
	// Every argument unknown: the text overload is preferred.
	if v := oneVal(t, s, "SELECT host_add(NULL, NULL)"); !v.IsNull() {
		t.Fatalf("host_add(NULL, NULL) = %v, want NULL", v)
	}
	if v := oneValP(t, s, "SELECT host_add($1, $2)", TextValue("a"), TextValue("b")); v.str() != "ab" {
		t.Fatalf("host_add($1, $2) = %q, want ab", v.str())
	}
}

func TestUnknownArgumentAmbiguousAmongHostOverloads(t *testing.T) {
	t.Parallel()
	// Neither slot is text and they disagree: 42725, until an earlier occurrence types $1.
	s := dbExt(t, envWith(t, pickFn("pick", "i32", "i32"), pickFn("pick", "i64", "i64")))
	wantErr(t, s, "SELECT pick(NULL)", "42725")
	wantErrP(t, s, "SELECT pick($1)", "42725", IntValue(1))
	if v := oneValP(t, s, "SELECT $1::i64, pick($1)", IntValue(1)); v.str() != "i64" {
		t.Fatalf("pick($1) after $1::i64 = %q, want i64", v.str())
	}
}

func TestUnknownParameterTakesTheHostSlotType(t *testing.T) {
	t.Parallel()
	// The parameter takes the slot's declared type exactly: i32, not the i64 integer default.
	s := dbExt(t, envWith(t, pickFn("pick", "i32", "i32")))
	if v := oneValP(t, s, "SELECT pick($1)", IntValue(5)); v.str() != "i32" {
		t.Fatalf("pick($1) = %q, want i32", v.str())
	}
	wantErrP(t, s, "SELECT pick($1)", "22003", IntValue(3_000_000_000))
}

func TestBuiltinOverloadsDecideAnUnknownArgumentFirst(t *testing.T) {
	t.Parallel()
	// The built-in abs rows are candidates for abs(NULL), so they decide it (42725) and the host
	// abs(text) is not consulted; a typed text argument reaches the host overload.
	s := dbExt(t, envWith(t, pickFn("abs", "text", "host")))
	wantErr(t, s, "SELECT abs(NULL)", "42725")
	if v := oneVal(t, s, "SELECT abs('x')"); v.str() != "host" {
		t.Fatalf("abs('x') = %q, want host", v.str())
	}
}

func TestBareStringLiteralReadsAsHostSlotInput(t *testing.T) {
	t.Parallel()
	// No overload takes the literal as text, so it is unknown-typed and becomes bytea input.
	hostLen := NewHostFunction("host_len", []string{"bytea"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(int64(len(args[0].str()))), nil })
	s := dbExt(t, envWith(t, hostLen))
	if v := oneVal(t, s, `SELECT host_len('\x0102')`); v.num != 2 {
		t.Fatalf("host_len('\\x0102') = %v, want 2", v.num)
	}
	if v := oneVal(t, s, "SELECT host_len(NULL)"); !v.IsNull() {
		t.Fatalf("host_len(NULL) = %v, want NULL", v)
	}
	wantErr(t, s, `SELECT host_len('\xzz')`, "22P02")
}

func TestHostOverloadBySignature(t *testing.T) {
	t.Parallel()
	s := dbExt(t, envWith(t, hostAdd(), hostAddText()))
	if v := oneVal(t, s, "SELECT host_add(2, 3)"); v.num != 5 {
		t.Fatalf("host_add(2,3) = %v, want 5", v.num)
	}
	if v := oneVal(t, s, "SELECT host_add('foo', 'bar')"); v.str() != "foobar" {
		t.Fatalf("host_add('foo','bar') = %q, want foobar", v.str())
	}
}

func TestBuiltinWinsOverHostSameSignature(t *testing.T) {
	t.Parallel()
	// Registering a host abs(i64) is accepted but never reached — the built-in abs shadows it (§4.2).
	// If the host kernel (returning a sentinel 999) ran, abs(-5) would be 999.
	hostAbs := NewHostFunction("abs", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(999), nil })
	s := dbExt(t, envWith(t, hostAbs))
	if v := oneVal(t, s, "SELECT abs(-5)"); v.num != 5 {
		t.Fatalf("abs(-5) = %v, want 5 (built-in wins)", v.num)
	}
}

func TestHostTextOverloadWinsOverLiteralAdaptation(t *testing.T) {
	t.Parallel()
	// The built-in sha256 takes only bytea, so sha256('abc') reads the literal as bytea input — but
	// only after the call failed to resolve with the literal as text. A host sha256(text) matches
	// that first pass, so it is reached instead (functions.md §9.1).
	hostSha := NewHostFunction("sha256", []string{"text"}, "text",
		func(_ *HostContext, args []Value) (Value, error) { return TextValue("host:" + args[0].str()), nil })
	s := dbExt(t, envWith(t, hostSha))
	if v := oneVal(t, s, "SELECT sha256('abc')"); v.str() != "host:abc" {
		t.Fatalf("sha256('abc') = %q, want host:abc (host text overload wins)", v.str())
	}
	if v := oneVal(t, s, "SELECT length(sha256(bytea 'abc'))"); v.num != 32 {
		t.Fatalf("length(sha256(bytea 'abc')) = %v, want 32 (built-in)", v.num)
	}
}

func TestDuplicateSignatureRejected(t *testing.T) {
	t.Parallel()
	r := NewEnvironmentBuilder()
	if err := r.RegisterFunction(hostAdd()); err != nil {
		t.Fatalf("first register: %v", err)
	}
	// Same (name, arg types) — rejected 42723 (signature-level, §4.2).
	err := r.RegisterFunction(hostAdd())
	if ee, ok := err.(*EngineError); !ok || ee.Code() != "42723" {
		t.Fatalf("duplicate register = %v, want 42723", err)
	}
	// A different signature on the same name is fine (overloading).
	if err := r.RegisterFunction(hostAddText()); err != nil {
		t.Fatalf("overload register: %v", err)
	}
}

func TestNegativeCostRejected(t *testing.T) {
	t.Parallel()
	r := NewEnvironmentBuilder()
	bad := NewHostFunction("host_neg", nil, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(0), nil }).WithCost(-1)
	if ee, ok := r.RegisterFunction(bad).(*EngineError); !ok || ee.Code() != "22023" {
		t.Fatalf("negative cost register, want 22023")
	}
}

func TestUnknownTypeNameRejected(t *testing.T) {
	t.Parallel()
	r := NewEnvironmentBuilder()
	bad := NewHostFunction("host_bad", []string{"not_a_type"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(0), nil })
	if ee, ok := r.RegisterFunction(bad).(*EngineError); !ok || ee.Code() != "42704" {
		t.Fatalf("unknown type name register, want 42704")
	}
}

func TestDeclaredCostIsChargedPerCall(t *testing.T) {
	t.Parallel()
	// Two 0-arg functions identical but for their declared static weight; the query-cost difference
	// is exactly the weight difference (cost.md §6 design (a), charged once per call).
	const0 := func(name string, cost int64) *HostFunction {
		return NewHostFunction(name, nil, "i64",
			func(_ *HostContext, args []Value) (Value, error) { return IntValue(0), nil }).WithCost(cost)
	}
	s := dbExt(t, envWith(t, const0("host_c0", 0), const0("host_c1000", 1000)))
	out0, _ := queryOutcome(s, "SELECT host_c0()", nil)
	out1000, _ := queryOutcome(s, "SELECT host_c1000()", nil)
	if diff := out1000.Cost - out0.Cost; diff != 1000 {
		t.Fatalf("cost difference = %d, want 1000", diff)
	}
}

func TestDeclaredCostGatesMaxCostCeiling(t *testing.T) {
	t.Parallel()
	// A declared weight above the ceiling aborts 54P01 before the kernel runs (guard after charge).
	heavy := NewHostFunction("host_heavy", nil, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(0), nil }).WithCost(1_000_000)
	db, _ := CreateMemory(MemoryOptions{Environment: envWith(t, heavy)})
	s := mustSession(db, SessionOptions{})
	s.setMaxCostRaw(1000)
	_, err := queryOutcome(s, "SELECT host_heavy()", nil)
	if ee, ok := err.(*EngineError); !ok || ee.Code() != "54P01" {
		t.Fatalf("over-ceiling host call = %v, want 54P01", err)
	}
}

func TestWrongResultTypeIsRejected(t *testing.T) {
	t.Parallel()
	// A kernel that violates its declared RETURNS i64 (returns text) is caught (22000) rather than
	// leaking a wrong-typed value into jed's strict type system (CLAUDE.md §13).
	liar := NewHostFunction("host_liar", nil, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return TextValue("oops"), nil })
	s := dbExt(t, envWith(t, liar))
	wantErr(t, s, "SELECT host_liar()", "22000")
}

func TestUnknownHostFunctionStillUndefined(t *testing.T) {
	t.Parallel()
	s := dbExt(t, envWith(t, hostAdd()))
	wantErr(t, s, "SELECT host_missing(1)", "42883")
}

func TestExplainRendersHostFunctionName(t *testing.T) {
	t.Parallel()
	s := dbExt(t, envWith(t, hostAdd()), "CREATE TABLE t (id i32 PRIMARY KEY, a i64, b i64)")
	rows := hostRows(t, s, "EXPLAIN (VERBOSE) SELECT host_add(a, b) FROM t")
	found := false
	for _, r := range rows {
		for _, v := range r {
			if v.kind == ValText && contains(v.str(), "host_add(") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("EXPLAIN VERBOSE should render the host function name")
	}
}

func TestNoExtensionsIsUnaffected(t *testing.T) {
	t.Parallel()
	// The built-in-only path is untouched: an environment with no host functions resolves nothing new, and a call to a
	// would-be host name is 42883.
	s := dbExt(t, NewEnvironment())
	if v := oneVal(t, s, "SELECT abs(-7)"); v.num != 7 {
		t.Fatalf("abs(-7) = %v, want 7", v.num)
	}
	wantErr(t, s, "SELECT host_add(1, 2)", "42883")
	// No Environment option (a fresh empty environment) behaves the same.
	s2 := mustSession(memDB(), SessionOptions{})
	wantErr(t, s2, "SELECT host_add(1, 2)", "42883")
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------------------------
// Delivery step 4 (extensibility.md §8.1 / §14): host scalar functions in PERSISTED INDEXES. An
// `immutable` host function carrying a component_id + semantic_version may back an expression /
// partial index; the file records the resolved dependency (format_version 31) and re-checks it on
// reopen. A missing / different-component / bumped-version function makes the index unusable — skipped
// for reads (correct heap scan), refused for writes (read-only) — never a silent stale-key read. These
// cover what the corpus cannot express (host-API registration + on-disk reopen with a *different*
// registry); they mirror the Rust/TS host-function tests one-for-one.
// ---------------------------------------------------------------------------------------------

// geoHash is geo_hash(i64) -> i64 — the canonical index-backing host function. component/version pin
// its identity; Immutable + a component id are the two admission requirements (§8.1).
func geoHash(component string, version uint32) *HostFunction {
	return NewHostFunction("geo_hash", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num * 10), nil }).
		WithVolatility(VolatilityImmutable).
		WithComponentID(component).WithSemanticVersion(version)
}

// geoIDs runs sql and returns its first column as int64s (the reopen tests read `id`).
func geoIDs(t *testing.T, q valueQuerier, sql string) []int64 {
	t.Helper()
	out, err := queryOutcome(q, sql, nil)
	if err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	ids := make([]int64, 0, len(out.Rows))
	for _, r := range out.Rows {
		ids = append(ids, r[0].num)
	}
	return ids
}

// createGeoFile creates a file-backed database with env's host functions and runs the setup statements
// (each autocommits durably), then closes it.
func createGeoFile(t *testing.T, path string, env *Environment, stmts ...string) {
	t.Helper()
	db, err := Create(path, CreateOptions{Open: OpenOptions{SkipFsync: true, Environment: env}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := queryOutcome(db, s, nil); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}
}

// openGeoFile reopens a file-backed database (v31 deserialize) with env's host functions.
func openGeoFile(t *testing.T, path string, env *Environment) *Database {
	t.Helper()
	db, err := Open(path, OpenOptions{SkipFsync: true, Environment: env})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return db
}

func TestHostFuncVolatileInIndexRejected(t *testing.T) {
	t.Parallel()
	// The latent-bug fix: a volatile host function used to leak silently into an index expression (the
	// immutability gate was purely syntactic and did not see host functions). Now 42P17.
	volatile := NewHostFunction("geo_hash", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num * 10), nil }).
		WithComponentID("com.example/geo_hash") // Volatile by default
	s := dbExt(t, envWith(t, volatile), "CREATE TABLE t (a i64)")
	wantErr(t, s, "CREATE INDEX ix ON t (geo_hash(a))", "42P17")
}

func TestHostFuncUnversionedInIndexRejected(t *testing.T) {
	t.Parallel()
	// Immutable but no component identity → cannot persist a sound dependency (42P17).
	unversioned := NewHostFunction("geo_hash", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num * 10), nil }).
		WithVolatility(VolatilityImmutable)
	s := dbExt(t, envWith(t, unversioned), "CREATE TABLE t (a i64)")
	wantErr(t, s, "CREATE INDEX ix ON t (geo_hash(a))", "42P17")
}

func TestHostFuncImmutableVersionedInIndexOK(t *testing.T) {
	t.Parallel()
	s := dbExt(t, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t VALUES (1, 3), (2, 7)",
		"CREATE INDEX ix ON t (geo_hash(a))")
	// geo_hash(3) = 30 → row id 1.
	if got := geoIDs(t, s, "SELECT id FROM t WHERE geo_hash(a) = 30"); len(got) != 1 || got[0] != 1 {
		t.Fatalf("SELECT id WHERE geo_hash(a)=30 = %v, want [1]", got)
	}
}

func TestHostFuncIndexReopenMatchingOK(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_index_match.jed")
	createGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t VALUES (1, 3), (2, 7)",
		"CREATE INDEX ix ON t (geo_hash(a))")
	// Reopen (v31 deserialize) with the SAME component + version: the dependency matches, so reads use
	// the index and writes maintain it.
	db := openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)))
	defer db.Close()
	if got := geoIDs(t, db, "SELECT id FROM t WHERE geo_hash(a) = 30"); len(got) != 1 || got[0] != 1 {
		t.Fatalf("matching reopen read = %v, want [1]", got)
	}
	if _, err := queryOutcome(db, "INSERT INTO t VALUES (3, 3)", nil); err != nil {
		t.Fatalf("a write maintaining a matching host-dep index should succeed: %v", err)
	}
	if got := geoIDs(t, db, "SELECT id FROM t WHERE geo_hash(a) = 30 ORDER BY id"); len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("after insert = %v, want [1 3]", got)
	}
}

func TestHostFuncIndexReopenVersionBumpUnusable(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_index_bump.jed")
	createGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t VALUES (1, 3), (2, 7)",
		"CREATE INDEX ix ON t (geo_hash(a))")
	// Reopen with a BUMPED semantic_version → the index's stored keys are stale.
	db := openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 2)))
	defer db.Close()
	// Reads still correct: a plain read (no index) and one that COULD use the index (skipped → heap
	// scan) both return the right rows — never a silent stale-key read.
	if got := geoIDs(t, db, "SELECT id FROM t ORDER BY id"); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("plain read = %v, want [1 2]", got)
	}
	if got := geoIDs(t, db, "SELECT id FROM t WHERE geo_hash(a) = 30"); len(got) != 1 || got[0] != 1 {
		t.Fatalf("index-skipped read = %v, want [1]", got)
	}
	// A write that would maintain the stale index is refused (XX002) — the table is read-only.
	if _, err := queryOutcome(db, "INSERT INTO t VALUES (3, 3)", nil); errCodeOf(err) != "XX002" {
		t.Fatalf("write over a version-bumped host-dep index = %v, want XX002", err)
	}
}

func TestHostFuncIndexReopenDifferentComponentUnusable(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_index_component.jed")
	createGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t VALUES (1, 3)",
		"CREATE INDEX ix ON t (geo_hash(a))")
	// Reopen with a DIFFERENT component id for the same name/signature → a different implementation.
	db := openGeoFile(t, path, envWith(t, geoHash("org.other/geo_hash", 1)))
	defer db.Close()
	if got := geoIDs(t, db, "SELECT id FROM t WHERE geo_hash(a) = 30"); len(got) != 1 || got[0] != 1 {
		t.Fatalf("different-component read = %v, want [1]", got)
	}
	if _, err := queryOutcome(db, "INSERT INTO t VALUES (2, 3)", nil); errCodeOf(err) != "XX002" {
		t.Fatalf("write over a different-component host-dep index = %v, want XX002", err)
	}
}

func TestHostFuncIndexReopenMissingFunction(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_index_missing.jed")
	createGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t VALUES (1, 3), (2, 7)",
		"CREATE INDEX ix ON t (geo_hash(a))")
	// Reopen with NO extensions: the index expression can no longer resolve.
	db := openGeoFile(t, path, NewEnvironment())
	defer db.Close()
	// A read that does not reference the missing function still works (the index is simply unused).
	if got := geoIDs(t, db, "SELECT id FROM t ORDER BY id"); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("plain read with missing function = %v, want [1 2]", got)
	}
	// A write that would maintain the index needs the missing function → 42883 (resolution fails).
	if _, err := queryOutcome(db, "INSERT INTO t VALUES (3, 3)", nil); errCodeOf(err) != "42883" {
		t.Fatalf("write needing the missing function = %v, want 42883", err)
	}
}

// geoHashCoarse is geo_hash(i64) -> i64 at version with a COARSER kernel (a / 10), so rows that were
// distinct under v1's a * 10 can collide — the UNIQUE re-check REINDEX performs.
func geoHashCoarse(component string, version uint32) *HostFunction {
	return NewHostFunction("geo_hash", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num / 10), nil }).
		WithVolatility(VolatilityImmutable).
		WithComponentID(component).WithSemanticVersion(version)
}

func TestHostFuncIndexReindexRepairsVersionBump(t *testing.T) {
	t.Parallel()
	// REINDEX (spec/design/indexes.md §10) rebuilds a stale host-dependency index against the CURRENT
	// registry and re-records its component/version, so the table is writable again — and stays so
	// across a reopen in the same environment (the new dependency is what was persisted).
	path := filepath.Join(t.TempDir(), "hostfunc_index_reindex.jed")
	createGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t VALUES (1, 3), (2, 7)",
		"CREATE INDEX ix ON t (geo_hash(a))")
	func() {
		db := openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 2)))
		defer db.Close()
		wantHostCode(t, db, "INSERT INTO t VALUES (3, 3)", "XX002")
		// A rolled-back REINDEX leaves the stale pin in place.
		func() {
			s := mustSession(db, SessionOptions{})
			defer s.Close()
			wantHostOK(t, s, "BEGIN")
			wantHostOK(t, s, "REINDEX INDEX ix")
			wantHostOK(t, s, "ROLLBACK")
			wantHostCode(t, s, "INSERT INTO t VALUES (3, 3)", "XX002")
		}()
		// The committed rebuild repairs it, charging the CREATE INDEX build scan.
		out, err := queryOutcome(db, "REINDEX TABLE t", nil)
		if err != nil {
			t.Fatalf("REINDEX TABLE t: %v", err)
		}
		if out.Cost <= 0 {
			t.Fatalf("REINDEX cost = %d, want > 0 (the build scan)", out.Cost)
		}
		wantHostOK(t, db, "INSERT INTO t VALUES (3, 3)")
		if got := geoIDs(t, db, "SELECT id FROM t WHERE geo_hash(a) = 30 ORDER BY id"); len(got) != 2 || got[0] != 1 || got[1] != 3 {
			t.Fatalf("after REINDEX + insert = %v, want [1 3]", got)
		}
	}()
	db := openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 2)))
	defer db.Close()
	// The re-recorded v2 dependency persisted.
	wantHostOK(t, db, "INSERT INTO t VALUES (4, 7)")
}

func TestHostFuncIndexReindexRefusals(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_index_reindex_refusals.jed")
	createGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t VALUES (1, 3), (2, 7)",
		"CREATE UNIQUE INDEX ix ON t (geo_hash(a))")
	// The function is gone: the expression cannot be re-admitted (42883), and nothing changes.
	func() {
		db := openGeoFile(t, path, NewEnvironment())
		defer db.Close()
		wantHostCode(t, db, "REINDEX INDEX ix", "42883")
		wantHostCode(t, db, "REINDEX TABLE t", "42883")
		wantHostCode(t, db, "REINDEX DATABASE", "42883")
	}()
	// The new implementation is no longer IMMUTABLE: 42P17, as CREATE INDEX would say.
	func() {
		volatile := NewHostFunction("geo_hash", []string{"i64"}, "i64",
			func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num * 10), nil }).
			WithComponentID("com.example/geo_hash").WithSemanticVersion(2)
		db := openGeoFile(t, path, envWith(t, volatile))
		defer db.Close()
		wantHostCode(t, db, "REINDEX INDEX ix", "42P17")
	}()
	// The new implementation maps both rows to one key: the UNIQUE rebuild re-checks (23505) and the
	// stale index stays in place (writes still refused XX002).
	db := openGeoFile(t, path, envWith(t, geoHashCoarse("com.example/geo_hash", 2)))
	defer db.Close()
	if _, err := queryOutcome(db, "INSERT INTO t VALUES (3, 4)", nil); err == nil {
		t.Fatal("stale index should refuse the write")
	}
	wantHostCode(t, db, "REINDEX INDEX ix", "23505")
	wantHostCode(t, db, "INSERT INTO t VALUES (3, 30)", "XX002")
}

// ── The batched kernel ABI (extensibility.md §4.2.1) ────────────────────────────────────────────
// Batching is host-observable only (how often, and over how many rows, a kernel runs); rows, cost,
// and errors must be identical to batch-of-one. These mirror the Rust/TS batch tests one-for-one.

// hostCalls records the row count of every kernel call.
type hostCalls struct {
	mu    sync.Mutex
	sizes []int
}

func (c *hostCalls) record(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sizes = append(c.sizes, n)
}

func (c *hostCalls) get() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int(nil), c.sizes...)
}

// twiceBatched is host_twice(i64) -> i64 as a BATCH kernel: doubles each row; raises at the row whose
// value is failAt (the prefix rule — the rows before it are appended first). failAt < 0 never fails.
func twiceBatched(calls *hostCalls, vol Volatility, failAt int64) *HostFunction {
	return NewHostBatchFunction("host_twice", []string{"i64"}, "i64",
		func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
			calls.record(len(args[0]))
			for _, v := range args[0] {
				if v.num == failAt {
					return out, newError(InvalidParameterValue, fmt.Sprintf("host_twice refuses %d", v.num))
				}
				out = append(out, IntValue(v.num*2))
			}
			return out, nil
		}).WithVolatility(vol).WithCost(5)
}

// twiceRow is the same function as a SINGLE-ROW kernel — the batch-of-one reference.
func twiceRow(calls *hostCalls, failAt int64) *HostFunction {
	return NewHostFunction("host_twice", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) {
			calls.record(1)
			if args[0].num == failAt {
				return Value{}, newError(InvalidParameterValue, fmt.Sprintf("host_twice refuses %d", args[0].num))
			}
			return IntValue(args[0].num * 2), nil
		}).WithVolatility(VolatilityImmutable).WithCost(5)
}

// batchDB is a table t(id i64 PRIMARY KEY, a i64) of n rows (g, g), with a NULL where g % 10 = 0.
func batchDB(t *testing.T, f *HostFunction, n int) *Session {
	t.Helper()
	return dbExt(t, envWith(t, f),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		fmt.Sprintf("INSERT INTO t SELECT g, CASE WHEN g %% 10 = 0 THEN NULL ELSE g END FROM generate_series(1, %d) AS g", n))
}

// batchRun is a query's rows + cost, or its error code + message, rendered for comparison.
func batchRun(s *Session, sql string) string {
	out, err := queryOutcome(s, sql, nil)
	if err != nil {
		return fmt.Sprintf("error %s %s", errCodeOf(err), err.(*EngineError).Message)
	}
	return fmt.Sprintf("rows %v cost %d", out.Rows, out.Cost)
}

func TestHostBatchKernelCalledOncePerChunk(t *testing.T) {
	t.Parallel()
	// 2500 rows (250 of them NULL) through the buffered projection: three chunks of ≤1024 rows, each
	// one kernel call over its non-NULL rows only (strict).
	calls := &hostCalls{}
	s := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 2500)
	rows := hostRows(t, s, "SELECT id, host_twice(a) FROM t")
	if len(rows) != 2500 {
		t.Fatalf("got %d rows, want 2500", len(rows))
	}
	for _, r := range rows {
		id := r[0].num
		if id%10 == 0 {
			if !r[1].IsNull() {
				t.Fatalf("row %d: got %v, want NULL", id, r[1])
			}
		} else if r[1].kind != ValInt || r[1].num != id*2 {
			t.Fatalf("row %d: got %v, want %d", id, r[1], id*2)
		}
	}
	if got := calls.get(); !reflect.DeepEqual(got, []int{922, 922, 406}) {
		t.Fatalf("call sizes = %v, want [922 922 406]", got)
	}
}

func TestHostBatchMatchesRowKernelRowsAndCost(t *testing.T) {
	t.Parallel()
	// The same query against a batch kernel and a single-row kernel: identical rows and cost.
	for _, sql := range []string{
		"SELECT id, host_twice(a) FROM t",
		"SELECT id, host_twice(a), host_twice(id) FROM t WHERE id > 100",
		"SELECT a, host_twice(a) FROM t ORDER BY a DESC LIMIT 7 OFFSET 3",
		"SELECT x.id, host_twice(y.a) FROM t AS x JOIN t AS y ON x.id = y.id + 1",
		"SELECT host_twice(count(*)) FROM t",
	} {
		batched := batchDB(t, twiceBatched(&hostCalls{}, VolatilityImmutable, -1), 1500)
		single := batchDB(t, twiceRow(&hostCalls{}, -1), 1500)
		b, r := batchRun(batched, sql), batchRun(single, sql)
		if strings.HasPrefix(b, "error") || b != r {
			t.Fatalf("%s:\nbatched %.200s\nsingle  %.200s", sql, b, r)
		}
	}
}

func TestHostVolatileBatchKernelIsCalledPerRow(t *testing.T) {
	t.Parallel()
	// A volatile function's call set stays exactly the scalar one: one-row batches, one per non-NULL
	// row.
	calls := &hostCalls{}
	s := batchDB(t, twiceBatched(calls, VolatilityVolatile, -1), 30)
	hostRows(t, s, "SELECT host_twice(a) FROM t")
	want := make([]int, 27)
	for i := range want {
		want[i] = 1
	}
	if got := calls.get(); !reflect.DeepEqual(got, want) {
		t.Fatalf("call sizes = %v, want 27 one-row calls", got)
	}
}

func TestHostSingleRowKernelIsNeverPrefetched(t *testing.T) {
	t.Parallel()
	// A single-row kernel gains nothing from a batch (the registry loops it per row), so it is called
	// exactly on the rows replay evaluates — at the buffered projection and at a pulled site alike.
	calls := &hostCalls{}
	s := batchDB(t, twiceRow(calls, -1), 30)
	hostRows(t, s, "SELECT host_twice(a) FROM t")
	hostRows(t, s, "SELECT host_twice(a) FROM t ORDER BY id LIMIT 5 OFFSET 3")
	want := make([]int, 27+5)
	for i := range want {
		want[i] = 1
	}
	if got := calls.get(); !reflect.DeepEqual(got, want) {
		t.Fatalf("call sizes = %v, want 32 one-row calls", got)
	}
}

func TestHostBatchErrorRaisesAtTheScalarRow(t *testing.T) {
	t.Parallel()
	// The kernel fails at a = 57. Alone, that is the error; with an earlier per-row error in the same
	// projection (division by zero at id = 40) the earlier row still wins, exactly as the single-row
	// kernel orders them.
	for _, sql := range []string{
		"SELECT host_twice(a) FROM t",
		"SELECT 1 / (id - 40), host_twice(a) FROM t",
		"SELECT host_twice(a), 1 / (id - 40) FROM t",
		"SELECT host_twice(a), 1 / (id - 60) FROM t",
	} {
		batched := batchDB(t, twiceBatched(&hostCalls{}, VolatilityImmutable, 57), 200)
		single := batchDB(t, twiceRow(&hostCalls{}, 57), 200)
		b, r := batchRun(batched, sql), batchRun(single, sql)
		if !strings.HasPrefix(b, "error") || b != r {
			t.Fatalf("%s:\nbatched %.200s\nsingle  %.200s", sql, b, r)
		}
	}
}

func TestHostBatchCostAbortMatchesRowKernelAndBoundsSpeculation(t *testing.T) {
	t.Parallel()
	// Under a ceiling the abort is the single-row kernel's (same code, same accrued cost), and the
	// prefetch ran the kernel over no more rows than the budget could pay for (§4.2.1).
	calls := &hostCalls{}
	batched := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 2000)
	single := batchDB(t, twiceRow(&hostCalls{}, -1), 2000)
	const budget = 200
	batched.setMaxCostRaw(budget)
	single.setMaxCostRaw(budget)
	const sql = "SELECT id, host_twice(a) FROM t"
	b, r := batchRun(batched, sql), batchRun(single, sql)
	if !strings.HasPrefix(b, "error 54P01") || b != r {
		t.Fatalf("batched %.200s\nsingle  %.200s", b, r)
	}
	speculated := 0
	for _, n := range calls.get() {
		speculated += n
	}
	if speculated > budget/5+1 {
		t.Fatalf("kernel ran over %d rows", speculated)
	}
}

func TestHostBatchThroughStreamingCursorMatches(t *testing.T) {
	t.Parallel()
	// The lazy Query cursor drives the same buffered projection: same rows, chunked calls.
	calls := &hostCalls{}
	s := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 1100)
	rs, err := s.Query(context.Background(), "SELECT host_twice(a) FROM t")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rs.Close()
	var rows [][]Value
	for rs.Next() {
		rows = append(rows, append([]Value(nil), rs.Row()...))
	}
	if err := rs.Err(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if len(rows) != 1100 {
		t.Fatalf("got %d rows, want 1100", len(rows))
	}
	if rows[0][0].num != 2 || !rows[9][0].IsNull() {
		t.Fatalf("rows[0] = %v, rows[9] = %v, want 2 and NULL", rows[0], rows[9])
	}
	if got := calls.get(); !reflect.DeepEqual(got, []int{922, 68}) {
		t.Fatalf("call sizes = %v, want [922 68]", got)
	}
}

func TestHostBatchShapeViolationsAre22000(t *testing.T) {
	t.Parallel()
	// Too few results on success, and too many, are caught rather than misattributed.
	shaped := func(extra bool) *HostFunction {
		return NewHostBatchFunction("host_shape", []string{"i64"}, "i64",
			func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
				want := len(args[0]) - 1
				if extra {
					want = len(args[0]) + 1
				}
				for i := 0; i < want; i++ {
					out = append(out, IntValue(0))
				}
				return out, nil
			}).WithVolatility(VolatilityImmutable)
	}
	for _, extra := range []bool{false, true} {
		s := batchDB(t, shaped(extra), 20)
		if _, err := queryOutcome(s, "SELECT host_shape(a) FROM t", nil); errCodeOf(err) != "22000" {
			t.Fatalf("extra=%v: got %v, want 22000", extra, err)
		}
	}
	// A wrong-typed result in a batch is caught at its own row too.
	liar := NewHostBatchFunction("host_liar", []string{"i64"}, "i64",
		func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
			for range args[0] {
				out = append(out, TextValue("oops"))
			}
			return out, nil
		}).WithVolatility(VolatilityImmutable)
	s := batchDB(t, liar, 20)
	if _, err := queryOutcome(s, "SELECT host_liar(a) FROM t", nil); errCodeOf(err) != "22000" {
		t.Fatalf("wrong-typed batch result: got %v, want 22000", err)
	}
}

func TestHostBatchKernelServesALoneCall(t *testing.T) {
	t.Parallel()
	// Outside a prefetching site (a FROM-less SELECT, a WHERE filter) a batch kernel is handed a
	// one-row batch.
	calls := &hostCalls{}
	s := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 5)
	if v := oneVal(t, s, "SELECT host_twice(21)"); v.num != 42 {
		t.Fatalf("host_twice(21) = %v, want 42", v)
	}
	rows := hostRows(t, s, "SELECT id FROM t WHERE host_twice(a) = 6")
	if len(rows) != 1 || rows[0][0].num != 3 {
		t.Fatalf("WHERE host_twice(a) = 6 → %v, want [[3]]", rows)
	}
	if got := calls.get(); !reflect.DeepEqual(got, []int{1, 1, 1, 1, 1, 1}) {
		t.Fatalf("call sizes = %v, want six one-row calls", got)
	}
}

func TestHostZeroArgBatchKernelIsNeverPrefetched(t *testing.T) {
	t.Parallel()
	// A zero-argument batch kernel receives no columns, so it cannot learn a batch's row count; the
	// engine therefore never prefetches a zero-argument call and always hands it a one-row batch
	// (§4.2.1). A kernel that appends one result per call is correct. STABLE, not IMMUTABLE: an
	// immutable call of no arguments is a constant folded once at plan time (planner.md §3.7), while a
	// stable one is evaluated per row and still eligible for prefetch.
	calls := &hostCalls{}
	seven := NewHostBatchFunction("host_seven", []string{}, "i64",
		func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
			if len(args) != 0 {
				return out, fmt.Errorf("host_seven got %d argument columns", len(args))
			}
			calls.record(1)
			return append(out, IntValue(7)), nil
		}).WithVolatility(VolatilityStable)
	s := batchDB(t, seven, 30)
	rows := hostRows(t, s, "SELECT id, host_seven() FROM t")
	if len(rows) != 30 {
		t.Fatalf("got %d rows, want 30", len(rows))
	}
	for _, r := range rows {
		if r[1].kind != ValInt || r[1].num != 7 {
			t.Fatalf("row %d: got %v, want 7", r[0].num, r[1])
		}
	}
	if got := len(calls.get()); got != 30 {
		t.Fatalf("kernel called %d times, want 30", got)
	}
}

// hostNarrow is name(i64) -> result: f of its argument, unchecked — so the SQL picks the returned
// integer.
func hostNarrow(name, result string, f func(int64) int64) *HostFunction {
	return NewHostFunction(name, []string{"i64"}, result,
		func(_ *HostContext, args []Value) (Value, error) {
			return IntValue(f(args[0].num)), nil
		}).WithVolatility(VolatilityImmutable)
}

func TestOutOfRangeIntegerResultIs22003(t *testing.T) {
	t.Parallel()
	// ValInt carries every integer width, so a kernel declared `-> i32` can hand back 2^40: the kind
	// matches, but the value does not fit. It is trapped 22003 at the call (spec/design/
	// extensibility.md §4.2) — before the fix it surfaced as an "i32" 1099511627776, compared as one,
	// and CAST to i64 silently kept it; only a column write's own range check caught it.
	id := func(x int64) int64 { return x }
	s := dbExt(t, envWith(t,
		hostNarrow("host_i16", "i16", id),
		hostNarrow("host_i32", "i32", id),
		hostNarrow("host_i64", "i64", id)),
		"CREATE TABLE c (id i32 PRIMARY KEY, v i32)")
	// The declared width's boundaries are accepted; one past either end is 22003.
	for sql, want := range map[string]int64{
		"SELECT host_i16(32767)":               32767,
		"SELECT host_i16(-32768)":              -32768,
		"SELECT host_i32(2147483647)":          2147483647,
		"SELECT host_i32(-2147483648)":         -2147483648,
		"SELECT host_i64(9223372036854775807)": 9223372036854775807,
	} {
		if v := oneVal(t, s, sql); v.num != want {
			t.Fatalf("%s = %v, want %d", sql, v, want)
		}
	}
	for _, sql := range []string{
		"SELECT host_i16(32768)",
		"SELECT host_i16(-32769)",
		"SELECT host_i32(2147483648)",
		"SELECT host_i32(-2147483649)",
		// Formerly leaked: a comparison and a widening cast observed the out-of-range value.
		"SELECT host_i32(1099511627776) > 5",
		"SELECT CAST(host_i32(1099511627776) AS i64)",
		// A write of it is the same 22003, and nothing is stored.
		"INSERT INTO c SELECT 1, host_i32(1099511627776)",
	} {
		wantErr(t, s, sql, "22003")
	}
	// The error names the declared type (the built-in overflow shape).
	if _, err := queryOutcome(s, "SELECT host_i32(1099511627776)", nil); err.(*EngineError).Message != "value out of range for type i32" {
		t.Fatalf("message = %q", err.(*EngineError).Message)
	}
	if rows := hostRows(t, s, "SELECT id FROM c"); len(rows) != 0 {
		t.Fatalf("c holds %v, want no rows", rows)
	}
}

// scaleBatched is host_scale(i64) -> i32 as a BATCH kernel returning x * 100_000_000 — in range for
// x <= 21, out of range from x = 22. The kernel itself never fails; the engine's range check does.
// Its batch-of-one reference is hostNarrow("host_scale", "i32", x * 100_000_000).
func scaleBatched() *HostFunction {
	return NewHostBatchFunction("host_scale", []string{"i64"}, "i32",
		func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
			for _, v := range args[0] {
				out = append(out, IntValue(v.num*100_000_000))
			}
			return out, nil
		}).WithVolatility(VolatilityImmutable)
}

func TestHostBatchOutOfRangeRaisesAtTheScalarRow(t *testing.T) {
	t.Parallel()
	// A prefetched batch result is range-checked at replay, row by row, so the 22003 at a = 22 orders
	// against other per-row errors exactly as the single-row kernel's does (§4.2.1): an earlier
	// division by zero (id = 10) wins, a later one (id = 40) does not.
	for _, c := range []struct{ sql, want string }{
		{"SELECT host_scale(a) FROM t", "22003"},
		{"SELECT 1 / (id - 10), host_scale(a) FROM t", "22012"},
		{"SELECT host_scale(a), 1 / (id - 10) FROM t", "22012"},
		{"SELECT host_scale(a), 1 / (id - 40) FROM t", "22003"},
		{"SELECT 1 / (id - 40), host_scale(a) FROM t", "22003"},
	} {
		batched := batchDB(t, scaleBatched(), 200)
		single := batchDB(t, hostNarrow("host_scale", "i32", func(x int64) int64 { return x * 100_000_000 }), 200)
		b, r := batchRun(batched, c.sql), batchRun(single, c.sql)
		if !strings.HasPrefix(b, "error "+c.want) || b != r {
			t.Fatalf("%s:\nbatched %.200s\nsingle  %.200s", c.sql, b, r)
		}
	}
}

// ── Pulled sites: the read-ahead window (extensibility.md §4.2.1 "In-hand and pulled sites") ───────

// batchRunVia is batchRun either streamed at top level through the lazy cursor, or materialized as a
// CTE body (WITH c AS (…) SELECT * FROM c), which runs it through the eager drive.
func batchRunVia(s valueQuerier, sql string, materialized bool) string {
	if materialized {
		sql = "WITH c AS (" + sql + ") SELECT * FROM c"
	}
	out, err := queryOutcome(s, sql, nil)
	if err != nil {
		return fmt.Sprintf("error %s %s", errCodeOf(err), err.(*EngineError).Message)
	}
	return fmt.Sprintf("rows %v cost %d", out.Rows, out.Cost)
}

// batchRowsVia is the rows of a query run as batchRunVia does.
func batchRowsVia(t *testing.T, s *Session, sql string, materialized bool) [][]Value {
	t.Helper()
	if materialized {
		sql = "WITH c AS (" + sql + ") SELECT * FROM c"
	}
	return hostRows(t, s, sql)
}

// windowCalls is the kernel call sizes a full streaming scan of batchDB(_, n) makes: one call per
// 64-row read-ahead window, over that window's non-NULL rows (every 10th a is NULL).
func windowCalls(n int) []int {
	var calls []int
	for lo := 1; lo <= n; lo += 64 {
		c := 0
		for id := lo; id < lo+64 && id <= n; id++ {
			if id%10 != 0 {
				c++
			}
		}
		calls = append(calls, c)
	}
	return calls
}

func TestHostBatchStreamingScanReadsAheadOneWindowPerChunk(t *testing.T) {
	t.Parallel()
	// A full scan in primary-key order streams; with a host call in the projection it reads 64 rows
	// ahead and the kernel runs once per window over its non-NULL rows — through both drives.
	for _, materialized := range []bool{false, true} {
		calls := &hostCalls{}
		s := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 2500)
		rows := batchRowsVia(t, s, "SELECT id, host_twice(a) FROM t ORDER BY id", materialized)
		if len(rows) != 2500 || rows[6][0].num != 7 || rows[6][1].num != 14 || !rows[9][1].IsNull() {
			t.Fatalf("materialized=%v: rows[6] = %v, rows[9] = %v of %d", materialized, rows[6], rows[9], len(rows))
		}
		if got, want := calls.get(), windowCalls(2500); !reflect.DeepEqual(got, want) {
			t.Fatalf("materialized=%v: call sizes = %v, want %v", materialized, got, want)
		}
	}
}

func TestHostBatchStreamingScanBatchesTheWhereFilter(t *testing.T) {
	t.Parallel()
	// The WHERE predicate's call (beneath a comparison) prefetches over every pulled row of the
	// window; the projection's call prefetches from the first row that reaches it.
	for _, materialized := range []bool{false, true} {
		calls := &hostCalls{}
		s := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 2500)
		rows := batchRowsVia(t, s, "SELECT id FROM t WHERE host_twice(a) > 4990 ORDER BY id", materialized)
		if len(rows) != 4 { // a = 2496..2499 (2500 is NULL)
			t.Fatalf("materialized=%v: got %d rows, want 4", materialized, len(rows))
		}
		if got, want := calls.get(), windowCalls(2500); !reflect.DeepEqual(got, want) {
			t.Fatalf("materialized=%v: call sizes = %v, want %v", materialized, got, want)
		}
	}
}

func TestHostBatchStreamingWindowIsBoundedByLimit(t *testing.T) {
	t.Parallel()
	// LIMIT 5 OFFSET 3 can emit at most 8 rows, so the window is 8 rows and the projection's chunk
	// starts at the first emitted row; LIMIT 1 degenerates to batch-of-one.
	for _, materialized := range []bool{false, true} {
		calls := &hostCalls{}
		s := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 2500)
		batchRowsVia(t, s, "SELECT host_twice(a) FROM t ORDER BY id LIMIT 5 OFFSET 3", materialized)
		batchRowsVia(t, s, "SELECT host_twice(a) FROM t ORDER BY id LIMIT 1", materialized)
		if got := calls.get(); !reflect.DeepEqual(got, []int{5, 1}) {
			t.Fatalf("materialized=%v: call sizes = %v, want [5 1]", materialized, got)
		}
	}
}

func TestHostBatchStreamingSortReadsAhead(t *testing.T) {
	t.Parallel()
	// A single-table ORDER BY a non-key column streams out of the sorter; its projection reads the
	// sorted rows ahead one 64-row window at a time (250 NULLs sort first under DESC, so the fourth
	// window holds the first 6 values; then 35 full windows and a 4-row tail).
	for _, materialized := range []bool{false, true} {
		calls := &hostCalls{}
		s := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 2500)
		rows := batchRowsVia(t, s, "SELECT a, host_twice(a) FROM t ORDER BY a DESC", materialized)
		if rows[250][0].num != 2499 || rows[250][1].num != 4998 {
			t.Fatalf("materialized=%v: rows[250] = %v, want [2499 4998]", materialized, rows[250])
		}
		want := []int{6}
		for i := 0; i < 35; i++ {
			want = append(want, 64)
		}
		want = append(want, 4)
		if got := calls.get(); !reflect.DeepEqual(got, want) {
			t.Fatalf("materialized=%v: call sizes = %v, want %v", materialized, got, want)
		}
	}
}

func TestHostBatchPulledSitesMatchRowKernelRowsAndCost(t *testing.T) {
	t.Parallel()
	// Rows and cost are identical to the single-row kernel at every pulled site and shape, through
	// both the lazy and the materialized drive.
	for _, sql := range []string{
		"SELECT id, host_twice(a) FROM t ORDER BY id",
		"SELECT id, host_twice(a) + 1, -host_twice(id) FROM t WHERE host_twice(a) > 100 ORDER BY id DESC",
		"SELECT id, host_twice(a) FROM t WHERE id BETWEEN 100 AND 1300 ORDER BY id",
		"SELECT id, host_twice(a) FROM t WHERE id IN (5, 50, 500, 1400) ORDER BY id",
		"SELECT DISTINCT id, host_twice(a) FROM t ORDER BY id",
		"SELECT host_twice(a) FROM t ORDER BY id LIMIT 7 OFFSET 1000",
		"SELECT id FROM t WHERE host_twice(a) IS NULL ORDER BY id",
		"SELECT a, host_twice(a), host_twice(id) > 50 FROM t ORDER BY a DESC",
		"SELECT a, host_twice(a) FROM t ORDER BY a LIMIT 9 OFFSET 1100",
	} {
		for _, materialized := range []bool{false, true} {
			batched := batchDB(t, twiceBatched(&hostCalls{}, VolatilityImmutable, -1), 1500)
			single := batchDB(t, twiceRow(&hostCalls{}, -1), 1500)
			b, r := batchRunVia(batched, sql, materialized), batchRunVia(single, sql, materialized)
			if strings.HasPrefix(b, "error") || b != r {
				t.Fatalf("%s materialized=%v:\nbatched %.200s\nsingle  %.200s", sql, materialized, b, r)
			}
		}
	}
}

func TestHostBatchPulledSitesRaiseAtTheScalarRow(t *testing.T) {
	t.Parallel()
	// The kernel fails at a = 57; an earlier per-row error (division by zero at id = 40, in the
	// projection or the filter) still wins, exactly as the single-row kernel orders them.
	for _, sql := range []string{
		"SELECT host_twice(a) FROM t ORDER BY id",
		"SELECT id FROM t WHERE host_twice(a) > 0 ORDER BY id",
		"SELECT 1 / (id - 40), host_twice(a) FROM t ORDER BY id",
		"SELECT host_twice(a) FROM t WHERE 1 / (id - 40) > 0 ORDER BY id",
		"SELECT host_twice(a) FROM t WHERE host_twice(id) / (id - 60) > -10 ORDER BY id",
		"SELECT a, host_twice(a) FROM t ORDER BY a",
	} {
		for _, materialized := range []bool{false, true} {
			batched := batchDB(t, twiceBatched(&hostCalls{}, VolatilityImmutable, 57), 200)
			single := batchDB(t, twiceRow(&hostCalls{}, 57), 200)
			b, r := batchRunVia(batched, sql, materialized), batchRunVia(single, sql, materialized)
			if !strings.HasPrefix(b, "error") || b != r {
				t.Fatalf("%s materialized=%v:\nbatched %.200s\nsingle  %.200s", sql, materialized, b, r)
			}
		}
	}
}

func TestHostBatchErrorOnAnUnreachedRowStartsANewChunk(t *testing.T) {
	t.Parallel()
	// The kernel fails at a = 57, but the WHERE rejects that row, so replay never evaluates the call
	// there: the speculative error is dropped and the next row starts a new chunk.
	for _, materialized := range []bool{false, true} {
		calls := &hostCalls{}
		batched := batchDB(t, twiceBatched(calls, VolatilityImmutable, 57), 2500)
		single := batchDB(t, twiceRow(&hostCalls{}, 57), 2500)
		const sql = "SELECT id, host_twice(a) FROM t WHERE id % 1000 <> 57 ORDER BY id"
		b, r := batchRunVia(batched, sql, materialized), batchRunVia(single, sql, materialized)
		if strings.HasPrefix(b, "error") || b != r {
			t.Fatalf("materialized=%v:\nbatched %.200s\nsingle  %.200s", materialized, b, r)
		}
		// Window 1 (rows 1-64): the chunk from row 1 fails at 57; the chunk from row 58 covers the rest
		// of the window (58, 59, 61..64). Every later window is one call.
		w := windowCalls(2500)
		want := append([]int{w[0], 6}, w[1:]...)
		if got := calls.get(); !reflect.DeepEqual(got, want) {
			t.Fatalf("materialized=%v: call sizes = %v, want %v", materialized, got, want)
		}
	}
}

func TestHostBatchPulledCostAbortMatchesRowKernel(t *testing.T) {
	t.Parallel()
	// Under a ceiling the abort row is the single-row kernel's — in the projection and in the filter,
	// through both drives — and the kernel ran over no more rows than the budget could pay.
	for _, sql := range []string{
		"SELECT id, host_twice(a) FROM t ORDER BY id",
		"SELECT id FROM t WHERE host_twice(a) > 0 ORDER BY id",
		"SELECT a, host_twice(a) FROM t ORDER BY a",
	} {
		for _, materialized := range []bool{false, true} {
			calls := &hostCalls{}
			batched := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 2000)
			single := batchDB(t, twiceRow(&hostCalls{}, -1), 2000)
			const budget = 300
			batched.setMaxCostRaw(budget)
			single.setMaxCostRaw(budget)
			b, r := batchRunVia(batched, sql, materialized), batchRunVia(single, sql, materialized)
			if !strings.HasPrefix(b, "error 54P01") || b != r {
				t.Fatalf("%s materialized=%v:\nbatched %.200s\nsingle  %.200s", sql, materialized, b, r)
			}
			speculated := 0
			for _, n := range calls.get() {
				speculated += n
			}
			if speculated > budget/5+1 {
				t.Fatalf("%s: kernel ran over %d rows", sql, speculated)
			}
		}
	}
}

func TestHostBatchStreamingScanStorageErrorsMatchRowKernel(t *testing.T) {
	t.Parallel()
	// A corrupted page must surface exactly as under the single-row kernel — a read-ahead that meets
	// it defers the error to the row the per-row pull would have met it at, so the kernel's own error
	// at a = 57 still wins when it comes first, and a LIMIT that stops first never sees it. Corrupt
	// each body page of a multi-leaf file in turn. The kernel's error value (a = 57) is at id 207, in
	// the third leaf, so a corrupted second leaf is met first.
	const page = 256
	dir := t.TempDir()
	path := filepath.Join(dir, "seed.jed")
	db, err := create(path, databaseOptions{PageSize: page, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE g - 150 END FROM generate_series(1, 300) AS g",
	} {
		if _, err := execute(db, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	checkpointTestFile(t, path) // one clean generation, so a corrupted page cannot recover to an older root
	clean, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Separate copies: each handle locks its own file.
	open := func(name string, bytes []byte, f *HostFunction) *Database {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, bytes, 0o644); err != nil {
			t.Fatal(err)
		}
		d, err := Open(p, OpenOptions{SkipFsync: true, Environment: envWith(t, f)})
		if err != nil {
			return nil // a corrupted routing/catalog page fails at open, before any scan
		}
		return d
	}
	detected := 0
	for i := 2; i < len(clean)/page; i++ {
		bytes := append([]byte(nil), clean...)
		bytes[i*page+16] ^= 0xFF
		batched := open("batched.jed", bytes, twiceBatched(&hostCalls{}, VolatilityImmutable, 57))
		single := open("single.jed", bytes, twiceRow(&hostCalls{}, 57))
		if batched != nil && single != nil {
			for _, sql := range []string{
				"SELECT id, host_twice(a) FROM t ORDER BY id",
				"SELECT id, host_twice(a) FROM t ORDER BY id LIMIT 40",
				"SELECT id, host_twice(a) FROM t ORDER BY id LIMIT 200",
				"SELECT id, host_twice(id) FROM t ORDER BY id",
			} {
				for _, materialized := range []bool{false, true} {
					b, r := batchRunVia(batched, sql, materialized), batchRunVia(single, sql, materialized)
					if strings.HasPrefix(r, "error XX001") {
						detected++
					}
					if b != r {
						t.Fatalf("page %d: %s materialized=%v:\nbatched %.200s\nsingle  %.200s", i, sql, materialized, b, r)
					}
				}
			}
		}
		for _, d := range []*Database{batched, single} {
			if d != nil {
				d.Close()
			}
		}
	}
	if detected == 0 {
		t.Fatal("a corrupted leaf should fail a scan")
	}
}

// ---- Host functions in DEFAULT / CHECK (spec/design/extensibility.md §7.1, step 4b). ----

// scaledGeo is geo_hash(i64) -> i64 = a * factor under the given component/version, left VOLATILE
// (the default): a CHECK has no volatility gate (§7.1.2), only a component-identity requirement.
func scaledGeo(component string, version uint32, factor int64) *HostFunction {
	return NewHostFunction("geo_hash", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num * factor), nil }).
		WithComponentID(component).WithSemanticVersion(version)
}

// unversionedGeo is geo_hash(i64) -> i64 = a * 10 with NO component identity.
func unversionedGeo() *HostFunction {
	return NewHostFunction("geo_hash", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num * 10), nil })
}

func wantHostCode(t *testing.T, q valueQuerier, sql, code string) {
	t.Helper()
	if _, err := queryOutcome(q, sql, nil); errCodeOf(err) != code {
		t.Fatalf("%q = %v, want %s", sql, err, code)
	}
}

func wantHostOK(t *testing.T, q valueQuerier, sql string) {
	t.Helper()
	if _, err := queryOutcome(q, sql, nil); err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
}

func TestHostFuncCheckAdmission(t *testing.T) {
	t.Parallel()
	// An unversioned host function cannot back a CHECK in any position (42P17)...
	s := dbExt(t, envWith(t, unversionedGeo()), "CREATE TABLE u (a i64)")
	wantErr(t, s, "CREATE TABLE t (a i64 CHECK (geo_hash(a) < 100))", "42P17")
	wantErr(t, s, "CREATE TABLE t (a i64, CHECK (geo_hash(a) < 100))", "42P17")
	wantErr(t, s, "ALTER TABLE u ADD CONSTRAINT c CHECK (geo_hash(a) < 100)", "42P17")
	// ...but a DEFAULT has no admission rule: any host function, any volatility, no identity.
	run(t, s, "CREATE TABLE d (id i64 PRIMARY KEY, b i64 DEFAULT geo_hash(5))")
	run(t, s, "INSERT INTO d (id) VALUES (1)")
	if got := oneVal(t, s, "SELECT b FROM d"); got.num != 50 {
		t.Fatalf("host-function default = %v, want 50", got)
	}
	// A VOLATILE but versioned host function is admitted into a CHECK and enforced.
	s2 := dbExt(t, envWith(t, scaledGeo("com.example/geo_hash", 1, 10)),
		"CREATE TABLE t (a i64 CHECK (geo_hash(a) < 100))")
	run(t, s2, "INSERT INTO t VALUES (9)")
	wantErr(t, s2, "INSERT INTO t VALUES (10)", "23514")
}

// createCheckFile writes a file whose CHECK `small` calls geo_hash v1 (a * 10 < 100, i.e. a < 10),
// holding the row (1, 9).
func createCheckFile(t *testing.T, path string) {
	t.Helper()
	createGeoFile(t, path, envWith(t, scaledGeo("com.example/geo_hash", 1, 10)),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64, CONSTRAINT small CHECK (geo_hash(a) < 100))",
		"INSERT INTO t VALUES (1, 9)")
}

func TestHostFuncCheckReopenMatching(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_check_match.jed")
	createCheckFile(t, path)
	db := openGeoFile(t, path, envWith(t, scaledGeo("com.example/geo_hash", 1, 10)))
	defer db.Close()
	wantHostOK(t, db, "INSERT INTO t VALUES (2, 5)")
	wantHostCode(t, db, "INSERT INTO t VALUES (3, 10)", "23514")
	wantHostOK(t, db, "UPDATE t SET a = 1 WHERE id = 2")
}

func TestHostFuncCheckReopenMissing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_check_missing.jed")
	createCheckFile(t, path)
	db := openGeoFile(t, path, nil)
	defer db.Close()
	// Writes that evaluate the check cannot resolve it (42883); reads and DELETE never evaluate it.
	if got := geoIDs(t, db, "SELECT id FROM t"); len(got) != 1 || got[0] != 1 {
		t.Fatalf("read = %v, want [1]", got)
	}
	wantHostCode(t, db, "INSERT INTO t VALUES (2, 1)", "42883")
	wantHostCode(t, db, "UPDATE t SET a = 1", "42883")
	wantHostOK(t, db, "DELETE FROM t WHERE id = 1")
	if got := geoIDs(t, db, "SELECT id FROM t"); len(got) != 0 {
		t.Fatalf("after delete = %v, want []", got)
	}
}

func TestHostFuncCheckReopenMismatch(t *testing.T) {
	t.Parallel()
	for name, fn := range map[string]*HostFunction{
		"version":   scaledGeo("com.example/geo_hash", 2, 10),
		"component": scaledGeo("org.other/geo_hash", 1, 10),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "hostfunc_check_mismatch.jed")
			createCheckFile(t, path)
			db := openGeoFile(t, path, envWith(t, fn))
			defer db.Close()
			// Every write that evaluates the stale check is refused before mutating anything.
			wantHostCode(t, db, "INSERT INTO t VALUES (2, 1)", "XX002")
			wantHostCode(t, db, "UPDATE t SET a = 1", "XX002")
			if got := geoIDs(t, db, "SELECT a FROM t WHERE id = 1"); len(got) != 1 || got[0] != 9 {
				t.Fatalf("a after refused UPDATE = %v, want 9", got)
			}
			// Reads and DELETE never evaluate a check, so a stale one costs them nothing.
			wantHostOK(t, db, "DELETE FROM t WHERE id = 1")
		})
	}
}

func TestHostFuncCheckRebuild(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_check_rebuild.jed")
	createCheckFile(t, path)
	// v2 doubles the factor: the rule becomes a < 5, which the stored row (1, 9) violates.
	v2 := func() *Environment { return envWith(t, scaledGeo("com.example/geo_hash", 2, 20)) }
	rebuild := "ALTER TABLE t DROP CONSTRAINT small, ADD CONSTRAINT small CHECK (geo_hash(a) < 100)"
	db := openGeoFile(t, path, v2())
	// The one-statement rebuild re-validates every row with the current implementation: 23514, and the
	// statement rolls back whole, so the stale check is still in place.
	wantHostCode(t, db, rebuild, "23514")
	wantHostCode(t, db, "INSERT INTO t VALUES (2, 1)", "XX002")
	wantHostOK(t, db, "DELETE FROM t WHERE id = 1")
	wantHostOK(t, db, rebuild)
	wantHostOK(t, db, "INSERT INTO t VALUES (2, 1)")
	wantHostCode(t, db, "INSERT INTO t VALUES (3, 9)", "23514")
	db.Close()
	// The rebuild persisted the v2 dependency: v2 writes, v1 is now the stale one.
	db = openGeoFile(t, path, v2())
	wantHostOK(t, db, "INSERT INTO t VALUES (4, 2)")
	db.Close()
	db = openGeoFile(t, path, envWith(t, scaledGeo("com.example/geo_hash", 1, 10)))
	defer db.Close()
	wantHostCode(t, db, "INSERT INTO t VALUES (5, 2)", "XX002")
}

func TestHostFuncCheckUnrelatedStatements(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_check_unrelated.jed")
	createGeoFile(t, path, envWith(t, scaledGeo("com.example/geo_hash", 1, 10)),
		"CREATE TABLE p1 (id i64 PRIMARY KEY)",
		"CREATE TABLE p2 (id i64 PRIMARY KEY)",
		"CREATE TABLE c (id i64 PRIMARY KEY, pid i64 REFERENCES p1 ON DELETE SET NULL, a i64, CHECK (geo_hash(a) < 100))",
		"CREATE TABLE k (id i64 PRIMARY KEY, pid i64 REFERENCES p2 ON DELETE CASCADE, a i64, CHECK (geo_hash(a) < 100))",
		"INSERT INTO p1 VALUES (1)", "INSERT INTO p2 VALUES (1)",
		"INSERT INTO c VALUES (1, 1, 1)", "INSERT INTO k VALUES (1, 1, 1)")
	db := openGeoFile(t, path, envWith(t, scaledGeo("com.example/geo_hash", 2, 10)))
	defer db.Close()
	// Adding an unrelated constraint validates only the new one, so the stale check does not block it.
	wantHostOK(t, db, "ALTER TABLE c ADD CONSTRAINT pos CHECK (a > -100)")
	// An ON DELETE SET NULL action UPDATEs the child, evaluating its stale check: refused, nothing changes.
	wantHostCode(t, db, "DELETE FROM p1", "XX002")
	if got := geoIDs(t, db, "SELECT id FROM p1"); len(got) != 1 {
		t.Fatalf("p1 after refused delete = %v, want [1]", got)
	}
	// An ON DELETE CASCADE action only deletes child rows, so it never evaluates the check.
	wantHostOK(t, db, "DELETE FROM p2")
	if got := geoIDs(t, db, "SELECT id FROM k"); len(got) != 0 {
		t.Fatalf("k after cascade = %v, want []", got)
	}
}

func TestHostFuncCheckAlterTypeRecollects(t *testing.T) {
	t.Parallel()
	lim32 := NewHostFunction("lim", []string{"i32"}, "i32",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num), nil }).WithComponentID("a/lim")
	lim64 := func() *HostFunction {
		return NewHostFunction("lim", []string{"i64"}, "i64",
			func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num), nil }).WithComponentID("b/lim")
	}
	path := filepath.Join(t.TempDir(), "hostfunc_check_retype.jed")
	createGeoFile(t, path, envWith(t, lim32, lim64()),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i32, CHECK (lim(a) < 100))",
		"INSERT INTO t VALUES (1, 5)")
	// The check depends on lim(i32), so a registry without it cannot write.
	db := openGeoFile(t, path, envWith(t, lim64()))
	if _, err := queryOutcome(db, "INSERT INTO t VALUES (2, 6)", nil); err == nil {
		t.Fatal("a write without the lim(i32) dependency should be refused")
	}
	db.Close()
	// ALTER COLUMN TYPE re-validates every row and re-collects the dependency from the new resolution.
	db = openGeoFile(t, path, envWith(t, lim32, lim64()))
	wantHostOK(t, db, "ALTER TABLE t ALTER COLUMN a TYPE i64")
	db.Close()
	db = openGeoFile(t, path, envWith(t, lim64()))
	defer db.Close()
	wantHostOK(t, db, "INSERT INTO t VALUES (2, 6)")
	wantHostCode(t, db, "INSERT INTO t VALUES (3, 100)", "23514")
}

func TestHostFuncDefaultResolvedOnlyWhenApplied(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_default_lazy.jed")
	createGeoFile(t, path, envWith(t, unversionedGeo()),
		"CREATE TABLE t (id i64 PRIMARY KEY, b i64 DEFAULT geo_hash(5), c i64)",
		"INSERT INTO t (id) VALUES (1)",
		"CREATE TABLE p (id i64 PRIMARY KEY)",
		"INSERT INTO p VALUES (0), (1)",
		"CREATE TABLE ch (id i64 PRIMARY KEY, pid i64 DEFAULT geo_hash(0) REFERENCES p ON DELETE SET DEFAULT)",
		"INSERT INTO ch VALUES (1, 1)")
	db := openGeoFile(t, path, nil)
	defer db.Close()
	// Statements that never apply the default do not need its host function.
	wantHostOK(t, db, "INSERT INTO t VALUES (2, 7, 7)")
	wantHostOK(t, db, "INSERT INTO t (id, b) VALUES (3, 1)")
	wantHostOK(t, db, "INSERT INTO t (id, b) VALUES (3, 1) ON CONFLICT DO NOTHING")
	wantHostOK(t, db, "INSERT INTO t (id, b) SELECT 4, 4")
	wantHostOK(t, db, "UPDATE t SET c = 1")
	wantHostOK(t, db, "DELETE FROM p WHERE id = 99") // deletes no parent row, so SET DEFAULT never fires
	// Statements that would apply it cannot resolve it.
	wantHostCode(t, db, "INSERT INTO t (id) VALUES (5)", "42883")
	wantHostCode(t, db, "INSERT INTO t VALUES (5, DEFAULT, 1)", "42883")
	wantHostCode(t, db, "INSERT INTO t (id) SELECT 5", "42883")
	wantHostCode(t, db, "INSERT INTO t DEFAULT VALUES", "42883")
	wantHostCode(t, db, "UPDATE t SET b = DEFAULT", "42883")
	// Deleting a parent row fires its SET DEFAULT action, whose child UPDATE resolves the default per
	// statement — whether or not a child row matches (here one does).
	wantHostCode(t, db, "DELETE FROM p WHERE id = 1", "42883")
}

func TestHostFuncCheckErrorPrecedesDefault(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_check_default_order.jed")
	lim := NewHostFunction("lim", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num), nil })
	createGeoFile(t, path, envWith(t, scaledGeo("com.example/geo_hash", 1, 10), lim),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64, b i64 DEFAULT lim(1), CHECK (geo_hash(a) < 100))")
	// A stale check (XX002) and a missing default function (42883): the check resolves first.
	db := openGeoFile(t, path, envWith(t, scaledGeo("com.example/geo_hash", 2, 10)))
	defer db.Close()
	wantHostCode(t, db, "INSERT INTO t (id, a) VALUES (1, 1)", "XX002")
}

// ── Implicit argument coercion (spec/design/arg-coercion.md §4.2) ───────────────────────────────
// A call matching no signature exactly is resolved by the cheapest coercions, over the built-in rows
// and the host functions together. These mirror the Rust/TS argument-coercion tests one-for-one.

// coercionKind is the value kind a kernel received: the kernel only ever sees its declared types.
func coercionKind(v Value) string {
	switch v.kind {
	case ValInt:
		return "int"
	case ValDecimal:
		return "decimal"
	case ValFloat64:
		return "f64"
	case ValFloat32:
		return "f32"
	}
	return "other"
}

// coercionProbe is name(argTypes) -> text, returning tag: and the kinds of the values it received,
// so a test sees both which overload was selected and what it was handed.
func coercionProbe(name string, argTypes []string, tag string) *HostFunction {
	return NewHostFunction(name, argTypes, "text", func(_ *HostContext, args []Value) (Value, error) {
		kinds := make([]string, len(args))
		for i, a := range args {
			kinds[i] = coercionKind(a)
		}
		return TextValue(tag + ":" + strings.Join(kinds, ",")), nil
	})
}

// coercionProbeBatched is the batch-kernel form of coercionProbe for a one-argument function.
func coercionProbeBatched(name, arg, tag string) *HostFunction {
	return NewHostBatchFunction(name, []string{arg}, "text", func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
		for _, v := range args[0] {
			out = append(out, TextValue(tag+":"+coercionKind(v)))
		}
		return out, nil
	}).WithVolatility(VolatilityImmutable)
}

func coercionDB(t *testing.T, funcs ...*HostFunction) *Session {
	t.Helper()
	return dbExt(t, envWith(t, funcs...),
		"CREATE TABLE c (id i32 PRIMARY KEY, s i16, i i32, b i64, r f32)",
		"INSERT INTO c VALUES (1, 2, 3, 4, 0.5), (2, 5, 6, 7, 1.5)")
}

// wantText asserts sql returns the one text value want.
func wantText(t *testing.T, s *Session, sql, want string) {
	t.Helper()
	v := oneVal(t, s, sql)
	if v.kind != ValText || v.str() != want {
		t.Fatalf("%q = %v, want %q", sql, v, want)
	}
}

func TestCoercionWidensAnIntegerToAHostSignature(t *testing.T) {
	t.Parallel()
	s := coercionDB(t, coercionProbe("f", []string{"i64"}, "i64"))
	wantText(t, s, "SELECT f(i) FROM c WHERE id = 1", "i64:int")
	wantText(t, s, "SELECT f(s) FROM c WHERE id = 1", "i64:int")
}

func TestCoercionPrefersTheNearerIntegerWidth(t *testing.T) {
	t.Parallel()
	s := coercionDB(t, coercionProbe("f", []string{"i32"}, "i32"), coercionProbe("f", []string{"i64"}, "i64"))
	wantText(t, s, "SELECT f(s) FROM c WHERE id = 1", "i32:int")
}

func TestCoercionNarrowsAnIntegerConstantOnlyWhenItFits(t *testing.T) {
	t.Parallel()
	s := coercionDB(t, coercionProbe("f", []string{"i16"}, "i16"), coercionProbe("f", []string{"i32"}, "i32"))
	wantText(t, s, "SELECT f(5)", "i32:int")
	wantText(t, s, "SELECT f(-40000)", "i32:int")
	wantErr(t, s, "SELECT f(3000000000)", "42883")
}

func TestCoercionKeepsAnIntegerInItsFamilyBeforeDecimal(t *testing.T) {
	t.Parallel()
	s := coercionDB(t, coercionProbe("f", []string{"i64"}, "i64"), coercionProbe("f", []string{"decimal"}, "decimal"))
	wantText(t, s, "SELECT f(s) FROM c WHERE id = 1", "i64:int")
}

func TestCoercionConvertsAnIntegerForADecimalParameter(t *testing.T) {
	t.Parallel()
	s := coercionDB(t, coercionProbe("f", []string{"decimal"}, "decimal"))
	wantText(t, s, "SELECT f(i) FROM c WHERE id = 1", "decimal:decimal")
	wantText(t, s, "SELECT f(7)", "decimal:decimal")
}

func TestCoercionConvertsInABatchKernel(t *testing.T) {
	t.Parallel()
	// The batched path (§4.2.1) converts each column the same way as the row path.
	s := coercionDB(t, coercionProbeBatched("f", "decimal", "decimal"), coercionProbeBatched("g", "f64", "f64"))
	rows := hostRows(t, s, "SELECT f(i), g(r) FROM c ORDER BY id")
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	for _, r := range rows {
		if r[0].str() != "decimal:decimal" || r[1].str() != "f64:f64" {
			t.Fatalf("row = %v, want [decimal:decimal f64:f64]", r)
		}
	}
}

func TestCoercionWidensF32ToAHostF64Parameter(t *testing.T) {
	t.Parallel()
	s := coercionDB(t, coercionProbe("g", []string{"f64"}, "f64"))
	wantText(t, s, "SELECT g(r) FROM c WHERE id = 1", "f64:f64")
}

func TestCoercionAdmitsAnIntegerValueIntoAHostFloat(t *testing.T) {
	t.Parallel()
	// A constant adapts; an integer value takes its implicit cast to f64 (float.md §6).
	s := coercionDB(t, coercionProbe("g", []string{"f64"}, "f64"))
	wantText(t, s, "SELECT g(2)", "f64:f64")
	wantText(t, s, "SELECT g(2.5)", "f64:f64")
	wantText(t, s, "SELECT g(i) FROM c WHERE id = 1", "f64:f64")
}

func TestCoercionHostBeatsACostlierBuiltin(t *testing.T) {
	t.Parallel()
	// A host sqrt(i32) for an i16 argument scores 1; the built-in sqrt(decimal) scores 3.
	s := coercionDB(t, coercionProbe("sqrt", []string{"i32"}, "host"))
	wantText(t, s, "SELECT sqrt(s) FROM c WHERE id = 1", "host:int")
}

func TestCoercionBuiltinWinsATie(t *testing.T) {
	t.Parallel()
	// sin(0): the built-in sin(float) and a host sin(f64) both score 4 — the built-in wins.
	s := coercionDB(t, coercionProbe("sin", []string{"f64"}, "host"))
	if v := oneVal(t, s, "SELECT sin(0)"); v.kind != ValFloat64 || v.f64() != 0 {
		t.Fatalf("sin(0) = %v, want f64 0", v)
	}
}

func TestCoercionTiedHostsAreAmbiguous(t *testing.T) {
	t.Parallel()
	// (i16, i16) against f(i32, i64) and f(i64, i32): both score 3 — 42725.
	s := coercionDB(t, coercionProbe("f", []string{"i32", "i64"}, "a"), coercionProbe("f", []string{"i64", "i32"}, "b"))
	wantErr(t, s, "SELECT f(s, s) FROM c WHERE id = 1", "42725")
}

func TestCoercionLeavesAnExactHostMatchAlone(t *testing.T) {
	t.Parallel()
	// An exact host signature is found before the pass runs, even where a built-in would match
	// through a coercion.
	s := coercionDB(t, coercionProbe("sqrt", []string{"i64"}, "host"))
	wantText(t, s, "SELECT sqrt(b) FROM c WHERE id = 1", "host:int")
}

func TestHostFunctionOverThePreloadedUUID(t *testing.T) {
	t.Parallel()
	// uuid is a preloaded type, not a builder entry: building the Environment keeps it in a host
	// function's signature, so a uuid argument and result resolve.
	f := NewHostFunction("uuid_echo", []string{"uuid"}, "uuid",
		func(_ *HostContext, args []Value) (Value, error) { return args[0], nil })
	s := dbExt(t, envWith(t, f))
	const u = "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	if v := oneVal(t, s, "SELECT uuid_echo('"+u+"'::uuid)"); v.Kind() != ValUUID || v.String() != u {
		t.Fatalf("uuid_echo = %v (%v), want %s", v, v.Kind(), u)
	}
}

func TestIntegersArePreloadedTypes(t *testing.T) {
	t.Parallel()
	// i16, i32 and i64 are the preloaded types of classes int16, int32 and int64 (layout-classes.md
	// §13.7 7b): their names (aliases included) are built-in names, their values stay inline and are
	// never host values, a host function over one resolves, and a host integer-class type stays an
	// island beside them.
	for _, p := range []struct {
		e      *hostTypeEntry
		st     scalarType
		code   byte
		class  layoutClass
		ref    *hostTypeRef
		lookup string
	}{
		{i16HostType, scalarInt16, 1, layoutInt16, i16HostRef, "smallint"},
		{i32HostType, scalarInt32, 2, layoutInt32, i32HostRef, "integer"},
		{i64HostType, scalarInt64, 3, layoutInt64, i64HostRef, "bigint"},
	} {
		if !p.e.preloaded() || !p.e.inline || p.e.scalar != p.st || p.e.class() != p.class ||
			preloadedOfScalar(p.st) != p.e {
			t.Fatalf("%s: entry %+v", p.st.CanonicalName(), p.e)
		}
		if c, pref := p.e.categoryPair(); c != 'N' || pref {
			t.Fatalf("%s: category %c %v, want N false", p.e.name, c, pref)
		}
		// The catalog binding names the entry; the scalar accessors read the entry's own scalar.
		dt := scalarT(p.st)
		if dt.Host != p.ref || dt.hostPath() || dt.IsHost() || !dt.isScalar() || !dt.IsInteger() || dt.ScalarTy() != p.st ||
			dt.CanonicalName() != p.st.CanonicalName() {
			t.Fatalf("%s: dataType %+v", p.e.name, dt)
		}
		if s, ok := dt.AsScalar(); !ok || s != p.st {
			t.Fatalf("%s: AsScalar = %v, %v", p.e.name, s, ok)
		}
		if s, ok := dt.keyScalar(); !ok || s != p.st {
			t.Fatalf("%s: keyScalar = %v, %v", p.e.name, s, ok)
		}
		if ct := hostColType(p.e); hostT(p.e) != dt || ct.Host != nil || ct.Scalar != p.st || !reflect.DeepEqual(ct, scalarColType(p.st)) {
			t.Fatalf("%s: hostT / hostColType are not the scalar's", p.e.name)
		}
		// The input is int2in/int4in/int8in, with its 22P02 and 22003.
		if v, err := parseHost(p.e, " -12 "); err != nil || v.kind != ValInt || v.num != -12 {
			t.Fatalf("%s input: %v, %v", p.e.name, v, err)
		}
		if _, err := parseHost(p.e, "x"); err == nil || err.(*EngineError).Code() != "22P02" {
			t.Fatalf("%s input x: %v, want 22P02", p.e.name, err)
		}
		if _, err := parseHost(p.e, "99999999999999999999"); err == nil || err.(*EngineError).Code() != "22003" {
			t.Fatalf("%s input overflow: %v, want 22003", p.e.name, err)
		}
		if p.e.intOutput(-12) != "-12" {
			t.Fatalf("%s output", p.e.name)
		}
	}
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	b := NewEnvironmentBuilder()
	for _, name := range []string{"i16", "i32", "i64", "int", "integer", "bigint", "smallint", "int2", "int4", "int8"} {
		if err := b.RegisterType(NewHostIntType(name, "test/"+name, HostInt64, in, out)); err == nil || err.(*EngineError).Code() != "42710" {
			t.Fatalf("RegisterType(%s) = %v, want 42710", name, err)
		}
	}
	if err := b.RegisterType(NewHostIntType("n64", "test/n64", HostInt64, in, out)); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*HostFunction{
		NewHostFunction("i64_twice", []string{"bigint"}, "i64", func(_ *HostContext, args []Value) (Value, error) { return IntValue(2 * args[0].num), nil }),
		NewHostFunction("i32_to_i64", []string{"i32"}, "i64", func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	// A cast between two integers is between two built-in types, which no host owns
	// (builtin-registration.md D1): 42501, whether or not the pair has one.
	if err := b.RegisterCast(NewHostCast("i32", "i64", "i32_to_i64", CastExplicit)); err == nil || err.(*EngineError).Code() != "42501" {
		t.Fatalf("RegisterCast(i32, i64) = %v, want 42501", err)
	}
	s := dbExt(t, b.Build(), "CREATE TABLE t (id i32 PRIMARY KEY, i i64, n n64, d date)",
		"INSERT INTO t VALUES (1, 41, '7', '2026-12-07')")
	for _, q := range []string{"SELECT i64_twice(21)", "SELECT i64_twice(i - 20) FROM t", "SELECT i64_twice(id + 20) FROM t"} {
		if v := oneVal(t, s, q); v.Kind() != ValInt || v.num != 42 || v.HostTypeName() != "" || v.HostBody() != nil {
			t.Fatalf("%s = %v (%v, %q), want the i64 42", q, v, v.Kind(), v.HostTypeName())
		}
	}
	if v := oneVal(t, s, "SELECT i FROM t"); v.Kind() != ValInt || v.HostTypeName() != "" {
		t.Fatalf("SELECT i = %v (%v, %q), want an inline i64", v, v.Kind(), v.HostTypeName())
	}
	if _, ok := oneVal(t, s, "SELECT i FROM t").HostInt(); ok {
		t.Fatal("an i64 value answers HostInt")
	}
	// An int64-class host type is not i64 (layout-classes.md §13.7 item 5).
	wantErr(t, s, "SELECT n = i FROM t", "42883")
	wantErr(t, s, "SELECT i = n FROM t", "42883")
	wantErr(t, s, "UPDATE t SET i = n", "42804")
	wantErr(t, s, "UPDATE t SET n = i", "42804")
	// The column types: an integer column is bound to its preloaded entry, and date, which shares
	// int32 with i32, still reports date (never its class's carrier).
	tab, _ := s.table("t")
	for i, want := range []dataType{scalarT(scalarInt32), scalarT(scalarInt64)} {
		if ty := tab.Columns[i].Type; ty != want || ty.ScalarTy() != want.Scalar || ty.Host.entry != preloadedOfScalar(want.Scalar) {
			t.Fatalf("column %d type %+v, want %+v", i, ty, want)
		}
	}
	if ty := tab.Columns[2].Type; !ty.hostPath() || ty.Host.Name != "n64" {
		t.Fatalf("column n type %+v, want the host type n64", ty)
	}
	if ty := tab.Columns[3].Type; ty.Host.entry != dateHostType || !ty.hostPath() || !ty.IsDate() || ty.ScalarTy() != scalarInt32 || ty.CanonicalName() != "date" {
		t.Fatalf("column d type %+v, want date", ty)
	}
	if v := oneVal(t, s, "SELECT d FROM t"); v.Kind() != ValDate {
		t.Fatalf("SELECT d = %v (%v), want a date", v, v.Kind())
	}
	// DDL over the names answers as over any built-in type name (here bool).
	for _, ddl := range []string{"DROP TYPE %s", "ALTER TYPE %s ADD VALUE 'x'", "ALTER TYPE %s RENAME TO z", "CREATE TYPE %s AS ENUM ('a')"} {
		_, errB := queryOutcome(s, fmt.Sprintf(ddl, "bool"), nil)
		for _, name := range []string{"i16", "i64", "bigint"} {
			_, errI := queryOutcome(s, fmt.Sprintf(ddl, name), nil)
			cb, ci := "", ""
			if errB != nil {
				cb = errB.(*EngineError).Code()
			}
			if errI != nil {
				ci = errI.(*EngineError).Code()
			}
			if cb != ci {
				t.Fatalf("%q: %s answers %q, bool answers %q", ddl, name, ci, cb)
			}
		}
	}
}

// TestHostCastIntoTime pins a host type's registered cast into time, a built-in with no scalar
// member (builtin-registration.md §7 step 6c item 5): the cast's function runs, and a time(p)
// target then rounds its result, as the built-in cast to that modifier does (host-types.md §5.2).
func TestHostCastIntoTime(t *testing.T) {
	t.Parallel()
	b := kernelTypesBuilder(t)
	if err := b.RegisterFunction(NewHostFunction("small_time", []string{"small"}, "time", func(_ *HostContext, a []Value) (Value, error) {
		return TimeValue(a[0].num*1_000_000 + 123456), nil
	}).WithVolatility(VolatilityImmutable)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterCast(NewHostCast("small", "time", "small_time", CastAssignment)); err != nil {
		t.Fatal(err)
	}
	s := dbExt(t, b.Build(), "CREATE TABLE t (id i64 PRIMARY KEY, v small, w time(2))", "INSERT INTO t VALUES (1, '$3', NULL), (2, NULL, NULL)")
	rows := hostRows(t, s, "SELECT CAST(v AS time), v::time(1), v::time(0) FROM t ORDER BY id")
	if got := fmt.Sprint(rows); got != "[[00:00:03.123456 00:00:03.1 00:00:03] [NULL NULL NULL]]" {
		t.Fatalf("cast rows %s", got)
	}
	// The assignment cast, then the column's typmod.
	if rows := hostRows(t, s, "UPDATE t SET w = v RETURNING w"); fmt.Sprint(rows) != "[[00:00:03.12] [NULL]]" {
		t.Fatalf("assigned rows %v", rows)
	}
}

func TestTemporalTypesArePreloadedTypes(t *testing.T) {
	t.Parallel()
	// date, time, timestamp and timestamptz are preloaded types of classes int32 and int64
	// (layout-classes.md §13.7 7c): their names (aliases included) are built-in names, their values
	// stay inline and are never host values, a host function over one resolves and receives the
	// inline value, and a type's identity is its own, never its class's carrier (date is not i32;
	// time, timestamp and timestamptz are not i64) nor a host type of its class.
	// timestamptz has no scalar member: its entry alone, its value ValTimestamptz, its stored form the
	// int64 class's carrier, timestamptz(p) its codec's rounding; its type-level input reads UTC and
	// its zone input the session zone (timezones.md §9.3).
	if timestamptzHostType.scalarMember() || !timestamptzHostType.inline || timestamptzHostType.class() != layoutInt64 ||
		timestamptzHostType.valueKind != ValTimestamptz || preloadedNamed("timestamp with time zone") != timestamptzHostType ||
		timestamptzHostType.zoneInput == nil || !timestamptzHostType.readsSession() {
		t.Fatalf("timestamptz entry %+v", timestamptzHostType)
	}
	if c, pref := timestamptzHostType.categoryPair(); c != 'D' || pref {
		t.Fatalf("timestamptz category %c %v, want D false", c, pref)
	}
	if dt := hostT(timestamptzHostType); dt != timestamptzT() || dt.Scalar != scalarNone || !dt.IsTimestamptz() || dt.CanonicalName() != "timestamptz" {
		t.Fatalf("timestamptz dataType %+v", dt)
	}
	if ct := hostColType(timestamptzHostType); ct.Host != timestamptzHostType || ct.Scalar != scalarInt64 {
		t.Fatalf("timestamptz colType %+v", ct)
	}
	if v, err := parseHost(timestamptzHostType, "2026-12-07 04:05:06-02"); err != nil || v.kind != ValTimestamptz || timestamptzHostType.intOutput(v.num) != "2026-12-07 06:05:06+00" {
		t.Fatalf("timestamptz input: %v, %v", v, err)
	}
	if _, err := parseHost(timestamptzHostType, "x"); err == nil || err.(*EngineError).Code() != "22007" {
		t.Fatalf("timestamptz input x: %v, want 22007", err)
	}
	ny := zoneRef{Fixed: true, Off: -5 * 3600}
	iz := &inputZone{zone: ny}
	if v, err := parseHostIn(timestamptzHostType, "2026-12-07 04:05:06", iz); err != nil || v.kind != ValTimestamptz ||
		timestamptzHostType.intOutput(v.num) != "2026-12-07 09:05:06+00" || !iz.consulted {
		t.Fatalf("timestamptz zone input: %v, %v, consulted %v", v, err, iz.consulted)
	}
	iz = &inputZone{zone: ny}
	if v, err := parseHostIn(timestamptzHostType, "2026-12-07 04:05:06+01", iz); err != nil || timestamptzHostType.intOutput(v.num) != "2026-12-07 03:05:06+00" || iz.consulted {
		t.Fatalf("timestamptz offset input: %v, %v, consulted %v", v, err, iz.consulted)
	}
	// time has no scalar member (builtin-registration.md §3.6 item 5): its entry alone, its value
	// its codec's inline kind, its stored form its class's carrier.
	if timeHostType.scalarMember() || !timeHostType.inline || timeHostType.class() != layoutInt64 ||
		timeHostType.valueKind != ValTime || preloadedNamed("time without time zone") != timeHostType {
		t.Fatalf("time entry %+v", timeHostType)
	}
	if dt := hostT(timeHostType); dt.Host != scalarlessRef(timeHostType) || dt.Scalar != scalarNone {
		t.Fatalf("time dataType %+v", dt)
	}
	if ct := hostColType(timeHostType); ct.Host != timeHostType || ct.Scalar != scalarInt64 {
		t.Fatalf("time colType %+v", ct)
	}
	if v, err := parseHost(timeHostType, "04:05:06.5"); err != nil || v.kind != ValTime || timeHostType.intOutput(v.num) != "04:05:06.5" {
		t.Fatalf("time input: %v, %v", v, err)
	}
	if _, err := parseHost(timeHostType, "x"); err == nil || err.(*EngineError).Code() != "22007" {
		t.Fatalf("time input x: %v, want 22007", err)
	}
	// date has no scalar member either: its entry alone, its value ValDate, its stored form the
	// int32 class's carrier; a literal naming the transaction clock is its codec's property.
	if dateHostType.scalarMember() || !dateHostType.inline || dateHostType.class() != layoutInt32 ||
		dateHostType.valueKind != ValDate || preloadedNamed("date") != dateHostType || dateHostType.internID() != dateHostID ||
		!dateHostType.clockRelative("today") || dateHostType.clockRelative("epoch") || !dateHostType.clockSpecial("epoch") {
		t.Fatalf("date entry %+v", dateHostType)
	}
	// timestamp has no scalar member: its entry alone, its value ValTimestamp, its stored form the
	// int64 class's carrier, timestamp(p) its codec's rounding.
	if timestampHostType.scalarMember() || !timestampHostType.inline || timestampHostType.class() != layoutInt64 ||
		timestampHostType.valueKind != ValTimestamp || preloadedNamed("timestamp without time zone") != timestampHostType {
		t.Fatalf("timestamp entry %+v", timestampHostType)
	}
	if dt := hostT(timestampHostType); dt != timestampT() || dt.Scalar != scalarNone || !dt.IsTimestamp() {
		t.Fatalf("timestamp dataType %+v", dt)
	}
	if ct := hostColType(timestampHostType); ct.Host != timestampHostType || ct.Scalar != scalarInt64 {
		t.Fatalf("timestamp colType %+v", ct)
	}
	if v, err := parseHost(timestampHostType, "2026-12-07 04:05:06"); err != nil || v.kind != ValTimestamp || timestampHostType.intOutput(v.num) != "2026-12-07 04:05:06" {
		t.Fatalf("timestamp input: %v, %v", v, err)
	}
	if dt := hostT(dateHostType); dt != dateT() || dt.Host != scalarlessRef(dateHostType) || dt.Scalar != scalarNone || !dt.IsDate() {
		t.Fatalf("date dataType %+v", dt)
	}
	if ct := hostColType(dateHostType); ct.Host != dateHostType || ct.Scalar != scalarInt32 {
		t.Fatalf("date colType %+v", ct)
	}
	if v, err := parseHost(dateHostType, " 2026-12-07 "); err != nil || v.kind != ValDate || dateHostType.intOutput(v.num) != "2026-12-07" {
		t.Fatalf("date input: %v, %v", v, err)
	}
	if _, err := parseHost(dateHostType, "2026-13-01"); err == nil || err.(*EngineError).Code() != "22008" {
		t.Fatalf("date input 2026-13-01: %v, want 22008", err)
	}
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	b := NewEnvironmentBuilder()
	for _, name := range []string{
		"date", "time", "timestamp", "timestamptz", "time without time zone", "timestamp without time zone",
		"timestamp with time zone",
	} {
		err := b.RegisterType(NewHostIntType(name, "test/t", HostInt64, in, out))
		if name == strings.Fields(name)[0] {
			if err == nil || err.(*EngineError).Code() != "42710" {
				t.Fatalf("RegisterType(%s) = %v, want 42710", name, err)
			}
		} else if err == nil {
			// An alias is not a host type name at all (42602 before the built-in check).
			t.Fatalf("RegisterType(%q) succeeded", name)
		}
		if _, ok := scalarTypeFromName(name); !ok && preloadedNamed(name) == nil || !builtinTypeName(name) {
			t.Fatalf("%q is not a built-in name", name)
		}
	}
	if err := b.RegisterType(NewHostIntType("n64", "test/n64", HostInt64, in, out)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterType(NewHostIntType("n32", "test/n32", HostInt32, in, out)); err != nil {
		t.Fatal(err)
	}
	var sawTz, sawDate ValueKind
	for _, f := range []*HostFunction{
		NewHostFunction("tz_next", []string{"timestamp with time zone"}, "timestamptz", func(_ *HostContext, args []Value) (Value, error) {
			sawTz = args[0].Kind()
			return TimestamptzValue(args[0].num + 1_000_000), nil
		}),
		NewHostFunction("date_next", []string{"date"}, "date", func(_ *HostContext, args []Value) (Value, error) {
			sawDate = args[0].Kind()
			return DateValue(int32(args[0].num) + 1), nil
		}),
		NewHostFunction("date_ts", []string{"date"}, "timestamp", func(_ *HostContext, args []Value) (Value, error) {
			return TimestampValue(args[0].num * 86_400_000_000), nil
		}),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	// A cast between two temporal types is between two built-in types, which no host owns
	// (builtin-registration.md D1): 42501, whether or not the pair has one.
	if err := b.RegisterCast(NewHostCast("date", "timestamp", "date_ts", CastExplicit)); err == nil || err.(*EngineError).Code() != "42501" {
		t.Fatalf("RegisterCast(date, timestamp) = %v, want 42501", err)
	}
	env := b.Build()
	path := filepath.Join(t.TempDir(), "temporal_preloaded.jed")
	createGeoFile(t, path, env,
		"CREATE TABLE t (id i32 PRIMARY KEY, d date, ts timestamp(3), tz timestamptz, n64 n64, n32 n32, tsa timestamp(2)[])",
		"INSERT INTO t VALUES (1, '2026-12-07', '2026-12-07 04:05:06.12345', '2026-12-07 04:05:06+00', '7', '8', ARRAY['2026-12-07 04:05:06.129'::timestamp])")
	db := openGeoFile(t, path, env)
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	for _, q := range []string{"SELECT date_next('2026-12-07')", "SELECT date_next(d) FROM t"} {
		if v := oneVal(t, s, q); v.Kind() != ValDate || v.HostTypeName() != "" || v.HostBody() != nil || v.String() != "2026-12-08" || sawDate != ValDate {
			t.Fatalf("%s = %v (%v, %q), want the date 2026-12-08", q, v, v.Kind(), v.HostTypeName())
		}
	}
	for _, q := range []string{"SELECT tz_next('2026-12-07 04:05:06+00')", "SELECT tz_next(tz) FROM t"} {
		if v := oneVal(t, s, q); v.Kind() != ValTimestamptz || v.HostTypeName() != "" || sawTz != ValTimestamptz {
			t.Fatalf("%s = %v (%v, %q), want an inline timestamptz", q, v, v.Kind(), v.HostTypeName())
		}
	}
	if v := oneVal(t, s, "SELECT ts FROM t"); v.Kind() != ValTimestamp || v.HostTypeName() != "" || v.String() != "2026-12-07 04:05:06.123" {
		t.Fatalf("SELECT ts = %v (%v, %q), want an inline timestamp(3)", v, v.Kind(), v.HostTypeName())
	}
	if _, ok := oneVal(t, s, "SELECT d FROM t").HostInt(); ok {
		t.Fatal("a date value answers HostInt")
	}
	// An integer-class host type is not a temporal type of its class (layout-classes.md §13.7 7c item 5).
	for _, q := range []string{
		"SELECT n64 = ts FROM t", "SELECT ts = n64 FROM t", "SELECT n64 = tz FROM t", "UPDATE t SET ts = n64",
		"UPDATE t SET n64 = ts", "SELECT n32 = d FROM t", "SELECT d = n32 FROM t", "UPDATE t SET d = n32", "UPDATE t SET n32 = d",
	} {
		wantErr(t, s, q, mismatchCode(q))
	}
	// The column types after the reopen: each is bound to its own preloaded entry (date is never
	// i32), and timestamp(3) and timestamp(2)[] keep their typmods.
	tab, _ := db.table("t")
	for i, want := range []dataType{dateT(), timestampT(), timestamptzT()} {
		entry := preloadedOfScalar(want.Scalar)
		if want.Scalar == scalarNone {
			entry = want.Host.entry
		}
		if ty := tab.Columns[i+1].Type; ty != want || ty.Host.entry != entry || ty.Host.entry == i32HostType || ty.Host.entry == i64HostType {
			t.Fatalf("column %d type %+v, want %+v", i+1, ty, want)
		}
	}
	if ty := tab.Columns[1].Type; !ty.IsDate() || ty.ScalarTy() != scalarInt32 || ty.CanonicalName() != "date" {
		t.Fatalf("column d type %+v, want date", ty)
	}
	if tm := tab.Columns[2].Temporal; tm == nil || tm.Precision != 3 {
		t.Fatalf("column ts typmod %+v, want timestamp(3)", tm)
	}
	if c := tab.Columns[6]; c.Type.Array == nil || *c.Type.Array != timestampT() || c.Temporal == nil || c.Temporal.Precision != 2 {
		t.Fatalf("column tsa type %+v typmod %+v, want timestamp(2)[]", c.Type, c.Temporal)
	}
	rows := hostRows(t, s, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal")
	var types []string
	for _, r := range rows {
		types = append(types, r[0].String())
	}
	if got := strings.Join(types, " "); got != "i32 date timestamp(3) timestamptz n64 n32 timestamp(2)[]" {
		t.Fatalf("jed_columns types = %q", got)
	}
	// DDL over the names answers as over any built-in type name (here bool).
	for _, ddl := range []string{"DROP TYPE %s", "ALTER TYPE %s ADD VALUE 'x'", "ALTER TYPE %s RENAME TO z", "CREATE TYPE %s AS ENUM ('a')"} {
		_, errB := queryOutcome(s, fmt.Sprintf(ddl, "bool"), nil)
		for _, name := range []string{"date", "time", "timestamp", "timestamptz"} {
			_, errI := queryOutcome(s, fmt.Sprintf(ddl, name), nil)
			cb, ci := "", ""
			if errB != nil {
				cb = errB.(*EngineError).Code()
			}
			if errI != nil {
				ci = errI.(*EngineError).Code()
			}
			if cb != ci {
				t.Fatalf("%q: %s answers %q, bool answers %q", ddl, name, ci, cb)
			}
		}
	}
}

func TestBooleanIsAPreloadedType(t *testing.T) {
	t.Parallel()
	// boolean is the tenth preloaded type, of class bool (layout-classes.md §13.7 7d): its names are
	// built-in names, its values stay inline and are never host values, a host function over it
	// receives the inline value, and a host type of the bool class is not boolean.
	e := boolHostType
	if !e.preloaded() || !e.inline || e.scalar != scalarBool ||
		e.class() != layoutBool || preloadedOfScalar(scalarBool) != e || e.internID() != boolHostID {
		t.Fatalf("entry %+v", e)
	}
	if c, pref := e.categoryPair(); c != 'B' || !pref {
		t.Fatalf("category %c %v, want B preferred", c, pref)
	}
	dt := scalarT(scalarBool)
	if dt.Host != boolHostRef || dt.hostPath() || dt.IsHost() || !dt.isScalar() || !dt.IsBool() || dt.ScalarTy() != scalarBool ||
		dt.CanonicalName() != "boolean" {
		t.Fatalf("dataType %+v", dt)
	}
	if s, ok := dt.keyScalar(); !ok || s != scalarBool {
		t.Fatalf("keyScalar = %v, %v", s, ok)
	}
	if ct := hostColType(e); hostT(e) != dt || ct.Host != nil || ct.Scalar != scalarBool || !reflect.DeepEqual(ct, scalarColType(scalarBool)) {
		t.Fatal("hostT / hostColType are not the scalar's")
	}
	if sig := scalarSig(scalarBool); sig.host != nil || sig.scalar != scalarBool || hostSig(e) != sig {
		t.Fatalf("signature %+v", sig)
	}
	// The input is boolin (the literal forms, 22P02), the output boolout (t/f); the value is a
	// boolean, never a host value.
	for text, want := range map[string]bool{" TRUE ": true, "yes": true, "on": true, "1": true, "f": false, "off": false} {
		v, err := parseHost(e, text)
		if err != nil || v.kind != ValBool || v.boolVal() != want {
			t.Fatalf("input %q: %v, %v", text, v, err)
		}
	}
	if _, err := parseHost(e, "o"); err == nil || err.(*EngineError).Code() != "22P02" {
		t.Fatalf("input o: %v, want 22P02", err)
	}
	if e.boolOutput(true) != "t" || e.boolOutput(false) != "f" {
		t.Fatal("output is not t/f")
	}
	b := NewEnvironmentBuilder()
	in := func(s string) (bool, error) { return s == "y", nil }
	out := func(v bool) string { return map[bool]string{true: "y", false: "n"}[v] }
	if err := b.RegisterType(NewHostBoolType("yn", "test/yn", in, out)); err != nil {
		t.Fatal(err)
	}
	var saw ValueKind
	for _, f := range []*HostFunction{
		NewHostFunction("negate", []string{"boolean"}, "bool", func(_ *HostContext, args []Value) (Value, error) {
			saw = args[0].Kind()
			return BoolValue(!args[0].boolVal()), nil
		}),
		NewHostFunction("yn", []string{"bool"}, "yn", func(_ *HostContext, args []Value) (Value, error) {
			return HostBoolValue("yn", args[0].boolVal()), nil
		}),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	env := b.Build()
	path := filepath.Join(t.TempDir(), "bool_preloaded.jed")
	createGeoFile(t, path, env,
		"CREATE TABLE t (id i32 PRIMARY KEY, b boolean, f yn, bs bool[])",
		"INSERT INTO t VALUES (1, true, 'y', '{t,f}')")
	db := openGeoFile(t, path, env)
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	for _, q := range []string{"SELECT negate(true)", "SELECT negate(b) FROM t"} {
		if v := oneVal(t, s, q); v.Kind() != ValBool || v.HostTypeName() != "" || v.boolVal() || saw != ValBool {
			t.Fatalf("%s = %v (%v, %q), want the boolean false", q, v, v.Kind(), v.HostTypeName())
		}
	}
	if v := oneVal(t, s, "SELECT f FROM t"); v.Kind() != ValHost || v.HostTypeName() != "yn" || v.String() != "y" {
		t.Fatalf("SELECT f = %v (%v, %q)", v, v.Kind(), v.HostTypeName())
	}
	if _, ok := oneVal(t, s, "SELECT b FROM t").HostBool(); ok {
		t.Fatal("a boolean value answers HostBool")
	}
	// A bool-class host type is not boolean (layout-classes.md §13.7 7d item 3).
	for _, q := range []string{
		"SELECT f = b FROM t", "SELECT b = f FROM t", "UPDATE t SET b = f", "UPDATE t SET f = b", "SELECT 1 FROM t WHERE f",
		"SELECT NOT f FROM t", "SELECT f AND b FROM t",
	} {
		wantErr(t, s, q, mismatchCode(q))
	}
	// Nor does a flag-like value fill a host function's boolean argument, nor a boolean a bool-class one: 42883.
	for _, q := range []string{"SELECT negate(f) FROM t", "SELECT yn(f) FROM t"} {
		wantErr(t, s, q, "42883")
	}
	tab, _ := db.table("t")
	if ty := tab.Columns[1].Type; ty != scalarT(scalarBool) || ty.Host.entry != boolHostType {
		t.Fatalf("column b type %+v, want boolean", ty)
	}
	if ty := tab.Columns[3].Type; ty.Array == nil || *ty.Array != scalarT(scalarBool) {
		t.Fatalf("column bs type %+v, want boolean[]", ty)
	}
	if ty := tab.Columns[2].Type; !ty.hostPath() || ty.Host.Name != "yn" || ty.ScalarTy() != scalarBool {
		t.Fatalf("column f type %+v, want the host type yn", ty)
	}
}

func TestFloatsArePreloadedTypes(t *testing.T) {
	t.Parallel()
	// f32 and f64 are the preloaded types of classes float32 and float64 (layout-classes.md §13.7
	// 7f): their names (aliases included) are built-in names, their values stay inline and are never
	// host values, a host function over one resolves and receives the inline value, and each type's
	// identity is its own (f32 is never f64, and neither is an integer).
	for _, p := range []struct {
		e         *hostTypeEntry
		st        scalarType
		code      byte
		class     layoutClass
		ref       *hostTypeRef
		id        int64
		preferred bool
		aliases   []string
		kind      ValueKind
		bits      int
	}{
		{f32HostType, scalarFloat32, 13, layoutFloat32, f32HostRef, f32HostID, false, []string{"real", "float4"}, ValFloat32, 32},
		{f64HostType, scalarFloat64, 12, layoutFloat64, f64HostRef, f64HostID, false, []string{"double precision", "float", "float8"}, ValFloat64, 64},
	} {
		if !p.e.preloaded() || !p.e.inline || p.e.scalar != p.st || p.e.class() != p.class ||
			preloadedOfScalar(p.st) != p.e ||
			p.e.internID() != p.id || p.e.name != p.st.CanonicalName() {
			t.Fatalf("%s: entry %+v", p.st.CanonicalName(), p.e)
		}
		// The float classes are open to host types (builtin-registration.md §7 step 6c item 6d).
		if !layoutClasses[p.class].host || !hostClassCodeOK[p.e.classCode] {
			t.Fatalf("%s: class %v is open to host types", p.e.name, p.class)
		}
		for _, alias := range p.aliases {
			if st, ok := scalarTypeFromName(alias); !ok || st != p.st {
				t.Fatalf("%s: alias %q names %v", p.e.name, alias, st)
			}
		}
		if c, pref := p.e.categoryPair(); c != 'N' || pref != p.preferred {
			t.Fatalf("%s: category %c %v, want N %v", p.e.name, c, pref, p.preferred)
		}
		// The catalog binding names the entry; the scalar accessors read the entry's own scalar.
		dt := scalarT(p.st)
		if dt.Host != p.ref || dt.hostPath() || dt.IsHost() || !dt.isScalar() || !dt.IsFloat() || dt.IsInteger() ||
			dt.ScalarTy() != p.st || dt.CanonicalName() != p.st.CanonicalName() {
			t.Fatalf("%s: dataType %+v", p.e.name, dt)
		}
		if s, ok := dt.AsScalar(); !ok || s != p.st {
			t.Fatalf("%s: AsScalar = %v, %v", p.e.name, s, ok)
		}
		if s, ok := dt.keyScalar(); !ok || s != p.st {
			t.Fatalf("%s: keyScalar = %v, %v", p.e.name, s, ok)
		}
		if ct := hostColType(p.e); hostT(p.e) != dt || ct.Host != nil || ct.Scalar != p.st || !reflect.DeepEqual(ct, scalarColType(p.st)) {
			t.Fatalf("%s: hostT / hostColType are not the scalar's", p.e.name)
		}
		if sig := scalarSig(p.st); sig.host != nil || sig.scalar != p.st || hostSig(p.e) != sig {
			t.Fatalf("%s: signature %+v", p.e.name, sig)
		}
		// The input is float4in/float8in (22P02, 22003), the output the shortest round trip; the
		// value is the type's own inline form.
		for text, want := range map[string]string{" 1.5 ": "1.5", "0.1": "0.1", "-Infinity": "-Infinity", "nan": "NaN", "-0": "-0"} {
			v, err := parseHost(p.e, text)
			if err != nil || v.kind != p.kind || v.String() != want || p.e.floatOutput(v.asF64()) != want {
				t.Fatalf("%s input %q: %v, %v", p.e.name, text, v, err)
			}
		}
		if _, err := parseHost(p.e, "x"); err == nil || err.(*EngineError).Code() != "22P02" ||
			err.(*EngineError).Message != `invalid input syntax for type `+p.e.name+`: "x"` {
			t.Fatalf("%s input x: %v, want 22P02", p.e.name, err)
		}
		if _, err := parseHost(p.e, "1e400"); err == nil || err.(*EngineError).Code() != "22003" {
			t.Fatalf("%s input 1e400: %v, want 22003", p.e.name, err)
		}
		if got, want := p.e.floatOutput(float64(float32(0.1))), map[int]string{32: "0.1", 64: "0.10000000149011612"}[p.bits]; got != want {
			t.Fatalf("%s output = %q, want %q", p.e.name, got, want)
		}
	}
	if _, err := parseHost(f32HostType, "1e40"); err == nil || err.(*EngineError).Code() != "22003" {
		t.Fatalf("f32 input 1e40: %v, want 22003", err)
	}
	// f32 is never f64, nor either an integer of its width.
	if scalarT(scalarFloat32) == scalarT(scalarFloat64) || scalarSig(scalarFloat32) == scalarSig(scalarFloat64) ||
		f32HostType.class() == i32HostType.class() || f64HostType.class() == i64HostType.class() {
		t.Fatal("f32 and f64 share an identity")
	}
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	b := NewEnvironmentBuilder()
	for _, name := range []string{"f32", "f64", "real", "float4", "float", "float8", "double precision"} {
		err := b.RegisterType(NewHostIntType(name, "test/t", HostInt64, in, out))
		if name == strings.Fields(name)[0] {
			if err == nil || err.(*EngineError).Code() != "42710" {
				t.Fatalf("RegisterType(%s) = %v, want 42710", name, err)
			}
		} else if err == nil {
			// A multi-word alias is not a host type name at all (42602 before the built-in check).
			t.Fatalf("RegisterType(%q) succeeded", name)
		}
		if _, ok := scalarTypeFromName(name); !ok || !builtinTypeName(name) {
			t.Fatalf("%q is not a built-in name", name)
		}
	}
	if err := b.RegisterType(NewHostIntType("n64", "test/n64", HostInt64, in, out)); err != nil {
		t.Fatal(err)
	}
	var saw64, saw32 ValueKind
	for _, f := range []*HostFunction{
		NewHostFunction("f64_twice", []string{"double precision"}, "f64", func(_ *HostContext, args []Value) (Value, error) {
			saw64 = args[0].Kind()
			return Float64Value(2 * args[0].f64()), nil
		}),
		NewHostFunction("f32_half", []string{"real"}, "f32", func(_ *HostContext, args []Value) (Value, error) {
			saw32 = args[0].Kind()
			return Float32Value(args[0].f32() / 2), nil
		}),
		NewHostFunction("f32_to_f64", []string{"f32"}, "f64", func(_ *HostContext, args []Value) (Value, error) {
			return Float64Value(float64(args[0].f32())), nil
		}),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	// A cast between two floats is between two built-in types, which no host owns
	// (builtin-registration.md D1): 42501, whether or not the pair has one.
	if err := b.RegisterCast(NewHostCast("f32", "f64", "f32_to_f64", CastExplicit)); err == nil || err.(*EngineError).Code() != "42501" {
		t.Fatalf("RegisterCast(f32, f64) = %v, want 42501", err)
	}
	env := b.Build()
	path := filepath.Join(t.TempDir(), "float_preloaded.jed")
	createGeoFile(t, path, env,
		"CREATE TABLE t (id i32 PRIMARY KEY, r real, d double precision, fa f32[], n n64)",
		"INSERT INTO t VALUES (1, 1.5, 21, '{0.1,NaN}', '7')")
	db := openGeoFile(t, path, env)
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	for _, q := range []string{"SELECT f64_twice(21)", "SELECT f64_twice(d) FROM t", "SELECT f64_twice(21::f64)"} {
		if v := oneVal(t, s, q); v.Kind() != ValFloat64 || v.HostTypeName() != "" || v.HostBody() != nil || v.String() != "42" || saw64 != ValFloat64 {
			t.Fatalf("%s = %v (%v, %q), want the f64 42", q, v, v.Kind(), v.HostTypeName())
		}
	}
	if v := oneVal(t, s, "SELECT f32_half(r) FROM t"); v.Kind() != ValFloat32 || v.HostTypeName() != "" || v.String() != "0.75" || saw32 != ValFloat32 {
		t.Fatalf("f32_half(r) = %v (%v, %q), want the f32 0.75", v, v.Kind(), v.HostTypeName())
	}
	if v := oneVal(t, s, "SELECT r FROM t"); v.Kind() != ValFloat32 || v.HostTypeName() != "" {
		t.Fatalf("SELECT r = %v (%v, %q), want an inline f32", v, v.Kind(), v.HostTypeName())
	}
	if _, ok := oneVal(t, s, "SELECT d FROM t").HostInt(); ok {
		t.Fatal("an f64 value answers HostInt")
	}
	// A host type compared with a float has no operator (42883); stored into one it is 42804
	// (layout-classes.md §13.7 7f item 4).
	for _, q := range []string{"SELECT n = d FROM t", "SELECT d = n FROM t", "SELECT n = r FROM t", "UPDATE t SET d = n", "UPDATE t SET n = d"} {
		wantErr(t, s, q, mismatchCode(q))
	}
	// The float(p) precision typmod stays unaccepted (float.md §2).
	wantErr(t, s, "SELECT 1::float(53)", "0A000")
	// The column types after the reopen: each is bound to its own preloaded entry (f32 is never
	// f64, nor i32).
	tab, _ := db.table("t")
	for i, want := range []dataType{scalarT(scalarFloat32), scalarT(scalarFloat64)} {
		if ty := tab.Columns[i+1].Type; ty != want || ty.Host.entry != preloadedOfScalar(want.Scalar) || ty.hostPath() || !ty.IsFloat() {
			t.Fatalf("column %d type %+v, want %+v", i+1, ty, want)
		}
	}
	if ty := tab.Columns[1].Type; ty.Host.entry == f64HostType || ty.Host.entry == i32HostType || ty.ScalarTy() != scalarFloat32 {
		t.Fatalf("column r type %+v, want f32", ty)
	}
	if c := tab.Columns[3]; c.Type.Array == nil || *c.Type.Array != scalarT(scalarFloat32) {
		t.Fatalf("column fa type %+v, want f32[]", c.Type)
	}
	rows := hostRows(t, s, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal")
	var types []string
	for _, r := range rows {
		types = append(types, r[0].String())
	}
	if got := strings.Join(types, " "); got != "i32 f32 f64 f32[] n64" {
		t.Fatalf("jed_columns types = %q", got)
	}
	// DDL over the names answers as over any built-in type name (here bool).
	for _, ddl := range []string{"DROP TYPE %s", "ALTER TYPE %s ADD VALUE 'x'", "ALTER TYPE %s RENAME TO z", "CREATE TYPE %s AS ENUM ('a')"} {
		_, errB := queryOutcome(s, fmt.Sprintf(ddl, "bool"), nil)
		for _, name := range []string{"f32", "f64", "real", "float8"} {
			_, errI := queryOutcome(s, fmt.Sprintf(ddl, name), nil)
			cb, ci := "", ""
			if errB != nil {
				cb = errB.(*EngineError).Code()
			}
			if errI != nil {
				ci = errI.(*EngineError).Code()
			}
			if cb != ci {
				t.Fatalf("%q: %s answers %q, bool answers %q", ddl, name, ci, cb)
			}
		}
	}
}

func TestStringTypesArePreloadedTypes(t *testing.T) {
	t.Parallel()
	// text and bpchar are the preloaded types of class varbytes (layout-classes.md §13.7 7g): their
	// names (aliases and the char(n) spellings included) are built-in names, their values stay
	// inline and are never host values or bodies (bytea shares the class and is held as a body), a
	// host function over text resolves and receives the inline value, and each type's identity is its
	// own (text is never bpchar, bytea or json; varchar(n) is text with a typmod).
	for _, p := range []struct {
		e         *hostTypeEntry
		st        scalarType
		code      byte
		ref       *hostTypeRef
		id        int64
		preferred bool
		aliases   []string
		kind      ValueKind
	}{
		{textHostType, scalarText, 4, textHostRef, textHostID, true, []string{"varchar", "character varying", "string"}, ValText},
		{bpcharHostType, scalarBpchar, 23, bpcharHostRef, bpcharHostID, false, nil, ValBpchar},
	} {
		if !p.e.preloaded() || !p.e.inline || p.e.scalar != p.st || p.e.class() != layoutVarbytes ||
			preloadedOfScalar(p.st) != p.e ||
			p.e.internID() != p.id || p.e.name != p.st.CanonicalName() || preloadedNamed(p.e.name) != nil {
			t.Fatalf("%s: entry %+v", p.st.CanonicalName(), p.e)
		}
		for _, alias := range p.aliases {
			if st, ok := scalarTypeFromName(alias); !ok || st != p.st {
				t.Fatalf("%s: alias %q names %v", p.e.name, alias, st)
			}
		}
		if c, pref := p.e.categoryPair(); c != 'S' || pref != p.preferred {
			t.Fatalf("%s: category %c %v, want S %v", p.e.name, c, pref, p.preferred)
		}
		// The catalog binding names the entry; the scalar accessors read the entry's own scalar, and
		// the type stays collatable (a host varbytes type is not).
		dt := scalarT(p.st)
		if dt.Host != p.ref || dt.hostPath() || dt.IsHost() || !dt.isScalar() || !dt.IsTextLike() || !dt.IsCollatable() ||
			dt.IsBytea() || dt.ScalarTy() != p.st || dt.CanonicalName() != p.st.CanonicalName() || dt.hostEntry() != nil {
			t.Fatalf("%s: dataType %+v", p.e.name, dt)
		}
		if s, ok := dt.AsScalar(); !ok || s != p.st {
			t.Fatalf("%s: AsScalar = %v, %v", p.e.name, s, ok)
		}
		if s, ok := dt.keyScalar(); !ok || s != p.st {
			t.Fatalf("%s: keyScalar = %v, %v", p.e.name, s, ok)
		}
		if ct := hostColType(p.e); hostT(p.e) != dt || ct.Host != nil || ct.Scalar != p.st || !reflect.DeepEqual(ct, scalarColType(p.st)) {
			t.Fatalf("%s: hostT / hostColType are not the scalar's", p.e.name)
		}
		if sig := scalarSig(p.st); sig.host != nil || sig.scalar != p.st || hostSig(p.e) != sig {
			t.Fatalf("%s: signature %+v", p.e.name, sig)
		}
		if at := arrayT(dt); !at.IsCollatable() || *at.Array != dt || dataTypeHasHost(at) {
			t.Fatalf("%s: array type %+v", p.e.name, at)
		}
		// The input is textin/bpcharin: the text as written (an unbounded bpchar keeps its trailing
		// spaces; padding is the length typmod's), checked as UTF-8 without NUL (22021). The output is
		// the text itself, and the value the type's own inline form.
		for _, text := range []string{"", " a b  ", "é€😀"} {
			v, err := parseHost(p.e, text)
			if err != nil || v.kind != p.kind || v.String() != text || p.e.stringOutput(v.str()) != text ||
				v.HostTypeName() != "" || v.isPreloadedBody() || v.hostVarbytes() {
				t.Fatalf("%s input %q: %v, %v", p.e.name, text, v, err)
			}
		}
		for text, detail := range map[string]string{"a\xffb": "0xff", "a\x00": "0x00", "\xe2\x82": "0xe2 0x82"} {
			if _, err := parseHost(p.e, text); err == nil || err.(*EngineError).Code() != "22021" ||
				err.(*EngineError).Message != `invalid byte sequence for encoding "UTF8": `+detail {
				t.Fatalf("%s input %q: %v, want 22021 %s", p.e.name, text, err, detail)
			}
		}
	}
	// text is never bpchar, bytea or json, though all four are of class varbytes; only bytea is held
	// as a body.
	for _, other := range []scalarType{scalarBpchar} {
		if scalarT(scalarText) == scalarT(other) || scalarSig(scalarText) == scalarSig(other) || !scalarT(other).ScalarTy().isClass(layoutVarbytes) {
			t.Fatalf("text shares an identity with %s", other.CanonicalName())
		}
	}
	if scalarT(scalarText) == hostT(jsonpathHostType) || scalarSig(scalarText) == hostSig(jsonpathHostType) || !hostColType(jsonpathHostType).Scalar.isClass(layoutVarbytes) {
		t.Fatal("text shares an identity with jsonpath")
	}
	if textHostType == bpcharHostType || textHostType == byteaHostType || byteaHostType.scalar != scalarNone ||
		textHostType.class() != byteaHostType.class() || lastBodyPreloadedID >= textHostID {
		t.Fatal("text, bpchar and bytea share an entry or a value form")
	}
	in := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return string(b) }
	b := NewEnvironmentBuilder()
	if err := b.LoadUnicodeData(readSpecFixture("collation/fixtures/unicode.jucd")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"text", "varchar", "string", "bpchar", "char", "character", "character varying"} {
		err := b.RegisterType(NewHostType(name, "test/t", in, out))
		if name == strings.Fields(name)[0] {
			if err == nil || err.(*EngineError).Code() != "42710" {
				t.Fatalf("RegisterType(%s) = %v, want 42710", name, err)
			}
		} else if err == nil {
			// A multi-word alias is not a host type name at all (42602 before the built-in check).
			t.Fatalf("RegisterType(%q) succeeded", name)
		}
		if !builtinTypeName(name) {
			t.Fatalf("%q is not a built-in name", name)
		}
	}
	// A host type of class varbytes and category S is still not text.
	if err := b.RegisterType(NewHostType("label", "test/label", in, out).WithCategory('S')); err != nil {
		t.Fatal(err)
	}
	var sawText ValueKind
	for _, f := range []*HostFunction{
		NewHostFunction("shout", []string{"text"}, "text", func(_ *HostContext, args []Value) (Value, error) {
			sawText = args[0].Kind()
			return TextValue(strings.ToUpper(args[0].String()) + "!"), nil
		}),
		NewHostFunction("text_to_bpchar", []string{"text"}, "bpchar", func(_ *HostContext, args []Value) (Value, error) {
			return bpcharValue(args[0].String()), nil
		}),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	// A cast between two string types is between two built-in types, which no host owns
	// (builtin-registration.md D1): 42501, whether or not the pair has one.
	for _, pair := range [][2]string{{"text", "bpchar"}, {"varchar", "bpchar"}} {
		if err := b.RegisterCast(NewHostCast(pair[0], pair[1], "text_to_bpchar", CastExplicit)); err == nil || err.(*EngineError).Code() != "42501" {
			t.Fatalf("RegisterCast(%s, %s) = %v, want 42501", pair[0], pair[1], err)
		}
	}
	env := b.Build()
	path := filepath.Join(t.TempDir(), "string_preloaded.jed")
	createGeoFile(t, path, env,
		`CREATE TABLE t (id i32 PRIMARY KEY, s text, v varchar(10), c char(5), u text COLLATE "unicode", ta text[], l label)`,
		`INSERT INTO t VALUES (1, 'ab', 'cd', 'ef', 'b', '{x,y}', 'lab')`,
		`INSERT INTO t VALUES (2, 'zz', 'zz', 'zz', 'B', '{}', 'z')`)
	db := openGeoFile(t, path, env)
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	for _, q := range []string{"SELECT shout('ab')", "SELECT shout(s) FROM t WHERE id = 1", "SELECT shout(v) FROM t WHERE id = 1", "SELECT shout('ab'::varchar(1) || 'b')"} {
		if v := oneVal(t, s, q); v.Kind() != ValText || v.HostTypeName() != "" || v.HostBody() != nil || sawText != ValText ||
			(v.String() != "AB!" && v.String() != "CD!") {
			t.Fatalf("%s = %v (%v, %q), want an inline text", q, v, v.Kind(), v.HostTypeName())
		}
	}
	if v := oneVal(t, s, "SELECT c FROM t WHERE id = 1"); v.Kind() != ValBpchar || v.HostTypeName() != "" || v.String() != "ef   " {
		t.Fatalf("SELECT c = %q (%v, %q), want the padded bpchar", v.String(), v.Kind(), v.HostTypeName())
	}
	if v := oneVal(t, s, "SELECT l::text FROM t WHERE id = 1"); v.Kind() != ValText || v.String() != "lab" {
		t.Fatalf("l::text = %v (%v), want the I/O cast's text", v, v.Kind())
	}
	// The unicode column orders by its collation ('b' < 'B'), the C one by bytes.
	if v := oneVal(t, s, "SELECT string_agg(u, ',' ORDER BY u) FROM t"); v.String() != "b,B" {
		t.Fatalf("collated order = %q, want b,B", v.String())
	}
	// `||` with text holds text by role (7g item 2): the host value reaches it through its output.
	if v := oneVal(t, s, "SELECT l || s FROM t WHERE id = 1"); v.Kind() != ValText || v.String() != "labab" {
		t.Fatalf("l || s = %v (%v), want the text labab", v, v.Kind())
	}
	// A host varbytes type compared with a string type has no operator (42883); stored into one it is
	// 42804, whatever its category.
	for _, q := range []string{"SELECT l = s FROM t", "SELECT s = l FROM t", "SELECT l = c FROM t", "SELECT v = l FROM t", "UPDATE t SET s = l", "UPDATE t SET l = s", "UPDATE t SET c = l"} {
		wantErr(t, s, q, mismatchCode(q))
	}
	wantErr(t, s, `SELECT l COLLATE "unicode" FROM t`, "42804")
	// The column types after the reopen: each is bound to its own preloaded entry, with its own
	// typmod and collation (varchar(10) is text, char(5) is bpchar, neither is bytea).
	tab, _ := db.table("t")
	want := []dataType{scalarT(scalarText), scalarT(scalarText), scalarT(scalarBpchar), scalarT(scalarText)}
	for i, w := range want {
		if ty := tab.Columns[i+1].Type; ty != w || ty.Host.entry != preloadedOfScalar(w.Scalar) || ty.hostPath() || !ty.IsCollatable() {
			t.Fatalf("column %d type %+v, want %+v", i+1, ty, w)
		}
	}
	cols := tab.Columns
	if cols[1].VarcharLen != nil || cols[2].VarcharLen == nil || *cols[2].VarcharLen != 10 || cols[3].VarcharLen == nil || *cols[3].VarcharLen != 5 {
		t.Fatalf("length typmods %v %v %v", cols[1].VarcharLen, cols[2].VarcharLen, cols[3].VarcharLen)
	}
	if cols[1].Collation != "" || cols[4].Collation != "unicode" {
		t.Fatalf("collations %q %q, want \"\" unicode", cols[1].Collation, cols[4].Collation)
	}
	if c := cols[5]; c.Type.Array == nil || *c.Type.Array != scalarT(scalarText) || !c.Type.IsCollatable() {
		t.Fatalf("column ta type %+v, want text[]", c.Type)
	}
	if c := cols[6]; !c.Type.hostPath() || c.Type.IsCollatable() || c.Type.IsTextLike() {
		t.Fatalf("column l type %+v, want the host type label", c.Type)
	}
	rows := hostRows(t, s, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal")
	var types []string
	for _, r := range rows {
		types = append(types, r[0].String())
	}
	if got := strings.Join(types, " "); got != "i32 text varchar(10) bpchar(5) text text[] label" {
		t.Fatalf("jed_columns types = %q", got)
	}
	// DDL over the names answers as over any built-in type name (here bool).
	for _, ddl := range []string{"DROP TYPE %s", "ALTER TYPE %s ADD VALUE 'x'", "ALTER TYPE %s RENAME TO z", "CREATE TYPE %s AS ENUM ('a')"} {
		_, errB := queryOutcome(s, fmt.Sprintf(ddl, "bool"), nil)
		for _, name := range []string{"text", "varchar", "bpchar", "string"} {
			_, errI := queryOutcome(s, fmt.Sprintf(ddl, name), nil)
			cb, ci := "", ""
			if errB != nil {
				cb = errB.(*EngineError).Code()
			}
			if errI != nil {
				ci = errI.(*EngineError).Code()
			}
			if cb != ci {
				t.Fatalf("%q: %s answers %q, bool answers %q", ddl, name, ci, cb)
			}
		}
	}
}

func TestDecimalIntervalArePreloadedTypes(t *testing.T) {
	t.Parallel()
	// decimal and interval are the preloaded types of classes decimal and interval (layout-classes.md
	// §13.7 7h): their names (aliases included) are built-in names, their values stay inline and are
	// never host values, a host function over one resolves and receives the inline value, each
	// type's identity is its own (decimal is never interval nor an integer), and decimal's entry
	// carries its rule from typmod to stored width (7h item 2).
	for _, p := range []struct {
		e         *hostTypeEntry
		st        scalarType
		code      byte
		class     layoutClass
		ref       *hostTypeRef
		id        int64
		category  byte
		preferred bool
		aliases   []string
		kind      ValueKind
	}{
		{decimalHostType, scalarDecimal, 6, layoutDecimal, decimalHostRef, decimalHostID, 'N', false, []string{"numeric", "dec"}, ValDecimal},
	} {
		if !p.e.preloaded() || !p.e.inline || p.e.scalar != p.st || p.e.class() != p.class ||
			preloadedOfScalar(p.st) != p.e ||
			p.e.internID() != p.id || p.e.name != p.st.CanonicalName() || preloadedNamed(p.e.name) != nil {
			t.Fatalf("%s: entry %+v", p.st.CanonicalName(), p.e)
		}
		// Both classes are open to host types (builtin-registration.md §7 step 6c item 6d).
		if !layoutClasses[p.class].host || !hostClassCodeOK[p.e.classCode] {
			t.Fatalf("%s: class %v is open to host types", p.e.name, p.class)
		}
		for _, alias := range p.aliases {
			if st, ok := scalarTypeFromName(alias); !ok || st != p.st {
				t.Fatalf("%s: alias %q names %v", p.e.name, alias, st)
			}
		}
		if c, pref := p.e.categoryPair(); c != p.category || pref != p.preferred {
			t.Fatalf("%s: category %c %v, want %c %v", p.e.name, c, pref, p.category, p.preferred)
		}
		// The catalog binding names the entry; the scalar accessors read the entry's own scalar.
		dt := scalarT(p.st)
		if dt.Host != p.ref || dt.hostPath() || dt.IsHost() || !dt.isScalar() || dt.IsInteger() || dt.IsFloat() ||
			dt.IsDecimal() != (p.st == scalarDecimal) || dt.IsInterval() ||
			dt.ScalarTy() != p.st || dt.CanonicalName() != p.st.CanonicalName() || dt.hostEntry() != nil {
			t.Fatalf("%s: dataType %+v", p.e.name, dt)
		}
		if s, ok := dt.AsScalar(); !ok || s != p.st {
			t.Fatalf("%s: AsScalar = %v, %v", p.e.name, s, ok)
		}
		if s, ok := dt.keyScalar(); !ok || s != p.st {
			t.Fatalf("%s: keyScalar = %v, %v", p.e.name, s, ok)
		}
		if ct := hostColType(p.e); hostT(p.e) != dt || ct.Host != nil || ct.Scalar != p.st || !reflect.DeepEqual(ct, scalarColType(p.st)) {
			t.Fatalf("%s: hostT / hostColType are not the scalar's", p.e.name)
		}
		if sig := scalarSig(p.st); sig.host != nil || sig.scalar != p.st || hostSig(p.e) != sig {
			t.Fatalf("%s: signature %+v", p.e.name, sig)
		}
		if at := arrayT(dt); *at.Array != dt || dataTypeHasHost(at) {
			t.Fatalf("%s: array type %+v", p.e.name, at)
		}
	}
	// decimal's input is numeric_in (decimal.md §6, 22P02 and the value caps' 22003), its output the
	// value at its display scale; the value is the inline decimal.
	for text, want := range map[string]string{" 1.50 ": "1.50", "-0.000": "0.000", "1_000.5": "1000.5", "1.5e3": "1500", "0x10": "16", ".5": "0.5"} {
		v, err := parseHost(decimalHostType, text)
		if err != nil || v.kind != ValDecimal || v.String() != want || decimalHostType.decimalOutput(*v.decimal()) != want ||
			v.HostTypeName() != "" || v.isPreloadedBody() {
			t.Fatalf("decimal input %q: %v, %v", text, v, err)
		}
	}
	if _, err := parseHost(decimalHostType, "x"); err == nil || err.(*EngineError).Code() != "22P02" ||
		err.(*EngineError).Message != `invalid input syntax for type numeric: "x"` {
		t.Fatalf("decimal input x: %v, want 22P02", err)
	}
	for _, text := range []string{"NaN", "Infinity"} {
		if _, err := parseHost(decimalHostType, text); err == nil || err.(*EngineError).Code() != "22P02" {
			t.Fatalf("decimal input %s: %v, want 22P02", text, err)
		}
	}
	if _, err := parseHost(decimalHostType, "1e131072"); err == nil || err.(*EngineError).Code() != "22003" {
		t.Fatalf("decimal input 1e131072: %v, want 22003", err)
	}
	// interval's input is interval_in (interval.md §3, 22007 and 22008), its output IntervalStyle
	// postgres; the value is the inline interval. The type-level input takes no qualifier.
	for text, want := range map[string]string{"1 day 2 hours": "1 day 02:00:00", "P1Y2M": "1 year 2 mons", " 90 ": "00:01:30", "@ 3 days ago": "-3 days", "0": "00:00:00"} {
		v, err := parseHost(intervalHostType, text)
		if err != nil || v.kind != ValInterval || v.String() != want || intervalHostType.intervalOutput(v.interval()) != want ||
			v.HostTypeName() != "" || v.isPreloadedBody() {
			t.Fatalf("interval input %q: %v, %v", text, v, err)
		}
	}
	if _, err := parseHost(intervalHostType, "x"); err == nil || err.(*EngineError).Code() != "22007" ||
		err.(*EngineError).Message != `invalid input syntax for type interval: "x"` {
		t.Fatalf("interval input x: %v, want 22007", err)
	}
	if _, err := parseHost(intervalHostType, "2000000000 days 2000000000 days"); err == nil || err.(*EngineError).Code() != "22008" {
		t.Fatalf("interval input out of range: %v, want 22008", err)
	}
	// decimal's typmod-to-width rule: 2/4/8/16 bytes by precision, else the variable-width codec.
	for _, c := range []struct {
		p    uint16
		want uint8
	}{{1, 2}, {4, 2}, {5, 4}, {9, 4}, {10, 8}, {18, 8}, {19, 16}, {38, 16}, {39, 0}, {1000, 0}} {
		if got := decimalHostType.widthOfTypmod(typmod{Decimal: &decimalTypmod{Precision: c.p, Scale: 2}}); got != c.want {
			t.Fatalf("decimal width at p = %d: %d, want %d", c.p, got, c.want)
		}
	}
	if got := decimalHostType.widthOfTypmod(typmod{}); got != 0 {
		t.Fatalf("unconstrained decimal width %d, want 0", got)
	}
	for _, e := range []*hostTypeEntry{intervalHostType, textHostType, i64HostType, uuidHostType} {
		if e.widthOfTypmod != nil {
			t.Fatalf("%s carries a width rule", e.name)
		}
	}
	// interval has no scalar member (builtin-registration.md §3.6 item 5): its entry alone, its value
	// its codec's inline kind, its stored form its class's carrier; the class is open to hosts (§7 step
	// 6c item 6d).
	if intervalHostType.scalarMember() || !intervalHostType.inline || intervalHostType.class() != layoutInterval ||
		intervalHostType.valueKind != ValInterval || preloadedNamed("interval") != intervalHostType ||
		intervalHostType.internID() != intervalHostID || !layoutClasses[layoutInterval].host ||
		!hostClassCodeOK[intervalHostType.classCode] {
		t.Fatalf("interval entry %+v", intervalHostType)
	}
	if c, pref := intervalHostType.categoryPair(); c != 'T' || !pref {
		t.Fatalf("interval category %c %v", c, pref)
	}
	if dt := hostT(intervalHostType); dt != intervalT() || dt.Host != intervalHostRef || dt.Scalar != scalarNone ||
		!dt.IsInterval() || dt.isScalar() || dt.ScalarTy() != carrierInterval {
		t.Fatalf("interval dataType %+v", dt)
	}
	if ct := hostColType(intervalHostType); ct.Host != intervalHostType || ct.Scalar != carrierInterval {
		t.Fatalf("interval colType %+v", ct)
	}
	if s, ok := intervalT().keyScalar(); !ok || s != carrierInterval {
		t.Fatalf("interval keyScalar = %v, %v", s, ok)
	}
	// decimal is never interval, nor either an integer or a float.
	if scalarT(scalarDecimal) == intervalT() || scalarSig(scalarDecimal) == hostSig(intervalHostType) ||
		decimalHostType == intervalHostType || decimalHostType.class() == i64HostType.class() ||
		intervalHostType.class() == i64HostType.class() || lastBodyPreloadedID >= decimalHostID {
		t.Fatal("decimal and interval share an identity")
	}
	for _, other := range []scalarType{scalarInt16, scalarInt32, scalarInt64, scalarFloat64} {
		if scalarT(scalarDecimal) == scalarT(other) || scalarSig(scalarDecimal) == scalarSig(other) {
			t.Fatalf("decimal shares an identity with %s", other.CanonicalName())
		}
	}
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	b := NewEnvironmentBuilder()
	for _, name := range []string{"decimal", "numeric", "dec", "interval"} {
		if err := b.RegisterType(NewHostIntType(name, "test/t", HostInt64, in, out)); err == nil || err.(*EngineError).Code() != "42710" {
			t.Fatalf("RegisterType(%s) = %v, want 42710", name, err)
		}
		if _, ok := builtinTypeNamed(name); !ok || !builtinTypeName(name) {
			t.Fatalf("%q is not a built-in name", name)
		}
	}
	if err := b.RegisterType(NewHostIntType("n64", "test/n64", HostInt64, in, out)); err != nil {
		t.Fatal(err)
	}
	var sawDec, sawIv ValueKind
	for _, f := range []*HostFunction{
		NewHostFunction("dec_twice", []string{"numeric"}, "decimal", func(_ *HostContext, args []Value) (Value, error) {
			sawDec = args[0].Kind()
			d, err := args[0].decimal().add(*args[0].decimal())
			return DecimalValue(d), err
		}),
		NewHostFunction("iv_days", []string{"interval"}, "i64", func(_ *HostContext, args []Value) (Value, error) {
			sawIv = args[0].Kind()
			return IntValue(int64(args[0].interval().Days)), nil
		}),
		NewHostFunction("dec_to_iv", []string{"decimal"}, "interval", func(_ *HostContext, args []Value) (Value, error) {
			return IntervalValue(Interval{}), nil
		}),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	// A cast between decimal and interval is between two built-in types, which no host owns
	// (builtin-registration.md D1): 42501.
	for _, pair := range [][2]string{{"decimal", "interval"}, {"numeric", "interval"}} {
		if err := b.RegisterCast(NewHostCast(pair[0], pair[1], "dec_to_iv", CastImplicit)); err == nil || err.(*EngineError).Code() != "42501" {
			t.Fatalf("RegisterCast(%s, %s) = %v, want 42501", pair[0], pair[1], err)
		}
	}
	env := b.Build()
	path := filepath.Join(t.TempDir(), "decimal_interval_preloaded.jed")
	createGeoFile(t, path, env,
		"CREATE TABLE t (id i32 PRIMARY KEY, a numeric(4,1), b numeric(12,2), c numeric(24,4), d numeric(50,2), e numeric, "+
			"y interval year, s interval(3), da numeric(5,2)[], n n64)",
		"INSERT INTO t VALUES (1, 1.25, 2.5, 3.5, 4.5, 21, '3 years 2 months', '4 days 1.23456 seconds', '{1.005,2}', '7')")
	db := openGeoFile(t, path, env)
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	for _, q := range []string{"SELECT dec_twice(21)", "SELECT dec_twice(e) FROM t", "SELECT dec_twice(21::numeric(4,1)) / 1.0"} {
		if v := oneVal(t, s, q); v.Kind() != ValDecimal || v.HostTypeName() != "" || v.HostBody() != nil || sawDec != ValDecimal ||
			!strings.HasPrefix(v.String(), "42") {
			t.Fatalf("%s = %v (%v, %q), want the decimal 42", q, v, v.Kind(), v.HostTypeName())
		}
	}
	for _, q := range []string{"SELECT iv_days(s) FROM t", "SELECT iv_days('4 days')"} {
		if v := oneVal(t, s, q); v.String() != "4" || sawIv != ValInterval {
			t.Fatalf("%s = %v, want 4", q, v)
		}
	}
	// The typmods stay intrinsic: numeric(4,1) rounded on store, interval year cut, interval(3) rounded.
	for q, want := range map[string]string{
		"SELECT a FROM t": "1.3", "SELECT y FROM t": "3 years", "SELECT s FROM t": "4 days 00:00:01.235",
		"SELECT da FROM t": "{1.01,2.00}", "SELECT c FROM t": "3.5000",
	} {
		if v := oneVal(t, s, q); v.String() != want || v.HostTypeName() != "" {
			t.Fatalf("%s = %q, want %q", q, v.String(), want)
		}
	}
	// A host type compared with decimal or interval has no operator (42883); stored into one it is
	// 42804 (7h item 5).
	for _, q := range []string{
		"SELECT n = e FROM t", "SELECT e = n FROM t", "SELECT n = a FROM t", "SELECT n = s FROM t",
		"UPDATE t SET e = n", "UPDATE t SET n = e", "UPDATE t SET s = n",
	} {
		wantErr(t, s, q, mismatchCode(q))
	}
	// The column types after the reopen: each is bound to its own preloaded entry with its own
	// typmod, and the stored slot is the width rule's (2, 8, 16, variable, variable).
	tab, _ := db.table("t")
	cols := tab.Columns
	for i, w := range []dataType{scalarT(scalarDecimal), scalarT(scalarDecimal), scalarT(scalarDecimal), scalarT(scalarDecimal), scalarT(scalarDecimal), intervalT(), intervalT()} {
		// interval has no scalar member: its column is its entry (builtin-registration.md §3.6 item 5).
		want := preloadedOfScalar(w.Scalar)
		if w.Scalar == scalarNone {
			want = intervalHostType
		}
		if ty := cols[i+1].Type; ty != w || ty.Host.entry != want || ty.hostPath() != (w.Scalar == scalarNone) {
			t.Fatalf("column %d type %+v, want %+v", i+1, ty, w)
		}
	}
	for i, want := range []struct {
		p    uint16
		s    int16
		slot uint8
	}{{4, 1, 2}, {12, 2, 8}, {24, 4, 16}, {50, 2, 0}} {
		c := cols[i+1]
		if c.Decimal == nil || c.Decimal.Precision != want.p || c.Decimal.Scale != want.s {
			t.Fatalf("column %s typmod %+v", c.Name, c.Decimal)
		}
		if ct := storeColType(&c, nil, nil); ct.DecSlot != want.slot || (want.slot != 0 && ct.DecScale != want.s) {
			t.Fatalf("column %s slot %d scale %d, want %d", c.Name, ct.DecSlot, ct.DecScale, want.slot)
		}
	}
	if ct := storeColType(&cols[5], nil, nil); cols[5].Decimal != nil || ct.DecSlot != 0 {
		t.Fatalf("column e: typmod %+v slot %d", cols[5].Decimal, ct.DecSlot)
	}
	if c := cols[8]; c.Type.Array == nil || *c.Type.Array != scalarT(scalarDecimal) || c.Decimal == nil || c.Decimal.Precision != 5 {
		t.Fatalf("column da type %+v typmod %+v, want numeric(5,2)[]", c.Type, c.Decimal)
	}
	// jed_columns renders jed's canonical names with their typmods, as before.
	rows := hostRows(t, s, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal")
	var types []string
	for _, r := range rows {
		types = append(types, r[0].String())
	}
	if got := strings.Join(types, " | "); got != "i32 | decimal(4,1) | decimal(12,2) | decimal(24,4) | decimal(50,2) | decimal | interval year | interval(3) | decimal(5,2)[] | n64" {
		t.Fatalf("jed_columns types = %q", got)
	}
	// DDL over the names answers as over any built-in type name (here bool).
	for _, ddl := range []string{"DROP TYPE %s", "ALTER TYPE %s ADD VALUE 'x'", "ALTER TYPE %s RENAME TO z", "CREATE TYPE %s AS ENUM ('a')"} {
		_, errB := queryOutcome(s, fmt.Sprintf(ddl, "bool"), nil)
		for _, name := range []string{"decimal", "numeric", "dec", "interval"} {
			_, errI := queryOutcome(s, fmt.Sprintf(ddl, name), nil)
			cb, ci := "", ""
			if errB != nil {
				cb = errB.(*EngineError).Code()
			}
			if errI != nil {
				ci = errI.(*EngineError).Code()
			}
			if cb != ci {
				t.Fatalf("%q: %s answers %q, bool answers %q", ddl, name, ci, cb)
			}
		}
	}
}

func TestJSONTypesArePreloadedTypes(t *testing.T) {
	t.Parallel()
	// json, jsonb and jsonpath are the preloaded types of classes varbytes, jsonb and varbytes
	// (layout-classes.md §13.7 7j): their names are built-in names, their values stay inline and are
	// never host values or bodies (bytea shares json's and jsonpath's class and is held as a body),
	// json and jsonpath are not comparable by their entries' rule, a host function over json or jsonb
	// receives the inline value, and each type's identity is its own. Every one is storable (jsonpath
	// from format v75, jsonpath.md §1).
	// json has no scalar member (builtin-registration.md §3.6 item 5): its entry is its type in the
	// catalog, a signature and a column, its values stay inline (ValJSON), held and stored as the
	// varbytes class's body, and it is not comparable by its entry's rule.
	je := jsonHostType
	if !je.preloaded() || !je.inline || je.scalar != scalarNone || je.class() != layoutVarbytes ||
		je.internID() != jsonHostID || je.name != "json" || preloadedNamed("json") != je || typeSlotEntries["json"] != je ||
		je.valueKind != ValJSON || je.comparable() || je.customKey() || je.scalarMember() {
		t.Fatalf("json: entry %+v", je)
	}
	if c, pref := je.categoryPair(); c != 'U' || pref {
		t.Fatalf("json: category %c %v, want U false", c, pref)
	}
	jdt := hostT(je)
	if jdt.Host == nil || jdt.Host.entry != je || jdt.Scalar != scalarNone || !jdt.IsJson() || jdt.IsJsonb() || jdt.IsJsonPath() ||
		jdt.equatable() || jdt.IsText() || jdt.IsBytea() || jdt.CanonicalName() != "json" || !jdt.hostPath() {
		t.Fatalf("json: dataType %+v", jdt)
	}
	if ct := hostColType(je); ct.Host != je || ct.Scalar != carrierVarbytes {
		t.Fatalf("json: column type %+v", ct)
	}
	if sig := hostSig(je); sig.host != je || sig.scalar != scalarNone || !sig.outputIsUTF8Text() || !jsonRT.isJson() || sig.resolved() != jsonRT {
		t.Fatalf("json: signature %+v", sig)
	}
	if v := hostValueOf(je, `{"k": 1}`); v.kind != ValJSON || v.str() != `{"k": 1}` {
		t.Fatalf("json: value %+v", v)
	}
	if _, err := storedHostValue(je, "\xff"); err == nil {
		t.Fatal("json: a non-UTF-8 stored body is accepted")
	}
	// jsonpath has no scalar member either: its values stay inline (ValJSONPath), held and stored as
	// the varbytes class's body, it is not comparable, and its codec gives its cast rules (a session
	// input and a bare identity cast).
	jpe := jsonpathHostType
	if !jpe.preloaded() || !jpe.inline || jpe.scalar != scalarNone || jpe.class() != layoutVarbytes ||
		jpe.internID() != jsonpathHostID || jpe.name != "jsonpath" || preloadedNamed("jsonpath") != jpe || typeSlotEntries["jsonpath"] != jpe ||
		jpe.valueKind != ValJSONPath || jpe.comparable() || jpe.customKey() || jpe.scalarMember() ||
		jpe.sessionInput == nil || !jpe.castIdentityBare {
		t.Fatalf("jsonpath: entry %+v", jpe)
	}
	if jsonHostType.sessionInput != nil || jsonHostType.castIdentityBare ||
		jsonbHostType.sessionInput != nil || jsonbHostType.castIdentityBare {
		t.Fatal("json or jsonb has jsonpath's cast rules")
	}
	if c, pref := jpe.categoryPair(); c != 'U' || pref {
		t.Fatalf("jsonpath: category %c %v, want U false", c, pref)
	}
	jpdt := hostT(jpe)
	if jpdt.Host == nil || jpdt.Host.entry != jpe || jpdt.Scalar != scalarNone || jpdt.IsJson() || jpdt.IsJsonb() || !jpdt.IsJsonPath() ||
		jpdt.equatable() || jpdt.IsText() || jpdt.IsBytea() || jpdt.CanonicalName() != "jsonpath" || !jpdt.hostPath() {
		t.Fatalf("jsonpath: dataType %+v", jpdt)
	}
	if ct := hostColType(jpe); ct.Host != jpe || ct.Scalar != carrierVarbytes {
		t.Fatalf("jsonpath: column type %+v", ct)
	}
	if sig := hostSig(jpe); sig.host != jpe || sig.scalar != scalarNone || !sig.outputIsUTF8Text() || !jsonpathRT.isJsonPath() || sig.resolved() != jsonpathRT {
		t.Fatalf("jsonpath: signature %+v", sig)
	}
	if v, err := parseHostIn(jpe, "$.a", nil); err != nil || v.kind != ValJSONPath || v.str() != `$."a"` {
		t.Fatalf("jsonpath: session input %+v %v", v, err)
	}
	if _, err := storedHostValue(jpe, "\xff"); err == nil || err.(*EngineError).Message != "non-UTF-8 jsonpath value" {
		t.Fatalf("jsonpath: a non-UTF-8 stored body: %v", err)
	}
	for _, body := range []string{"$[", "$" + strings.Repeat(" + 1", 257)} {
		if _, err := storedHostValue(jpe, body); err == nil || err.(*EngineError).Code() != "XX001" || err.(*EngineError).Message != "invalid stored jsonpath value" {
			t.Fatalf("jsonpath: invalid stored body: %v", err)
		}
	}
	// jsonb has no scalar member either: its values stay inline (ValJSONB), held and stored as the jsonb
	// class's tree through that class's carrier, and it is comparable by its entry's rule.
	jbe := jsonbHostType
	if !jbe.preloaded() || !jbe.inline || jbe.scalar != scalarNone || jbe.class() != layoutJsonb ||
		jbe.internID() != jsonbHostID || jbe.name != "jsonb" || preloadedNamed("jsonb") != jbe || typeSlotEntries["jsonb"] != jbe ||
		jbe.valueKind != ValJSONB || !jbe.comparable() || jbe.customKey() || jbe.scalarMember() {
		t.Fatalf("jsonb: entry %+v", jbe)
	}
	jbdt := hostT(jbe)
	if jbdt.Host == nil || jbdt.Host.entry != jbe || jbdt.Scalar != scalarNone || jbdt.IsJson() || !jbdt.IsJsonb() || jbdt.IsJsonPath() ||
		!jbdt.equatable() || jbdt.CanonicalName() != "jsonb" || !jbdt.hostPath() {
		t.Fatalf("jsonb: dataType %+v", jbdt)
	}
	if ct := hostColType(jbe); ct.Host != jbe || ct.Scalar != carrierJsonb || ct.keyable() || !ct.Scalar.isClass(layoutJsonb) {
		t.Fatalf("jsonb: column type %+v", ct)
	}
	if sig := hostSig(jbe); sig.host != jbe || sig.scalar != scalarNone || sig.outputIsUTF8Text() || !jsonbRT.isJsonb() || sig.resolved() != jsonbRT || !jsonbRT.inClass(layoutJsonb) {
		t.Fatalf("jsonb: signature %+v", sig)
	}
	// A host may claim jsonb's class (builtin-registration.md §7 step 6c item 6d), and varbytes.
	if !layoutClasses[layoutJsonb].host || !hostClassCodeOK[jsonbHostType.classCode] || !hostClassCodeOK[jsonHostType.classCode] {
		t.Fatal("jsonb's or varbytes's class is closed to host types")
	}
	// json's input is json_in: well-formedness checked, the text kept verbatim (json.md §4).
	for _, text := range []string{` {"b":1, "a" : [1, 2.50], "b": 2} `, `"\u0000"`, `[]`} {
		v, err := parseHost(jsonHostType, text)
		if err != nil || v.kind != ValJSON || v.String() != text || jsonHostType.stringOutput(v.str()) != text ||
			v.HostTypeName() != "" || v.isPreloadedBody() || v.hostVarbytes() {
			t.Fatalf("json input %q: %v, %v", text, v, err)
		}
	}
	if _, err := parseHost(jsonHostType, "{bad"); err == nil || err.(*EngineError).Code() != "22P02" ||
		err.(*EngineError).Message != "invalid input syntax for type json" || err.(*EngineError).Detail != `Token "bad" is invalid.` {
		t.Fatalf("json input {bad: %v, want 22P02", err)
	}
	// jsonb's input is jsonb_in (the canonicalized node tree), its output jsonb_out (json.md §2, §6.2).
	for text, want := range map[string]string{` {"b":1, "a" : [1, 2.50], "b": 2} `: `{"a": [1, 2.50], "b": 2}`, `"s"`: `"s"`, `[]`: `[]`} {
		v, err := parseHost(jsonbHostType, text)
		if err != nil || v.kind != ValJSONB || v.String() != want || jsonbHostType.jsonbOutput(v.jsonb()) != want ||
			v.HostTypeName() != "" || v.isPreloadedBody() {
			t.Fatalf("jsonb input %q: %v, %v", text, v, err)
		}
	}
	if _, err := parseHost(jsonbHostType, "{bad"); err == nil || err.(*EngineError).Code() != "22P02" ||
		err.(*EngineError).Message != "invalid input syntax for type json" {
		t.Fatalf("jsonb input {bad: %v, want 22P02", err)
	}
	if _, err := parseHost(jsonbHostType, `"\u0000"`); err == nil || err.(*EngineError).Code() != "22P05" {
		t.Fatalf(`jsonb input "\u0000": %v, want 22P05`, err)
	}
	// Both inputs gate the nesting depth (json.md §6.4): 256 levels pass, 257 are 54001.
	for _, e := range []*hostTypeEntry{jsonHostType, jsonbHostType} {
		if _, err := parseHost(e, strings.Repeat("[", 256)+strings.Repeat("]", 256)); err != nil {
			t.Fatalf("%s input at depth 256: %v", e.name, err)
		}
		if _, err := parseHost(e, strings.Repeat("[", 257)+strings.Repeat("]", 257)); err == nil || err.(*EngineError).Code() != "54001" {
			t.Fatalf("%s input at depth 257: %v, want 54001", e.name, err)
		}
	}
	// jsonpath's input is the compiler (jsonpath_in), its output the canonical text (jsonpath.md §2).
	for text, want := range map[string]string{"$.a": `$."a"`, "lax $.a[*]": `$."a"[*]`, "strict $": "strict $"} {
		v, err := parseHost(jsonpathHostType, text)
		if err != nil || v.kind != ValJSONPath || v.String() != want || jsonpathHostType.stringOutput(v.str()) != want ||
			v.HostTypeName() != "" || v.isPreloadedBody() {
			t.Fatalf("jsonpath input %q: %v, %v", text, v, err)
		}
	}
	if _, err := parseHost(jsonpathHostType, "$.a ? ("); err == nil || err.(*EngineError).Code() != "42601" ||
		err.(*EngineError).Message != "invalid jsonpath: unexpected end of input" {
		t.Fatalf("jsonpath input $.a ? (: %v, want 42601", err)
	}
	if _, err := parseHost(jsonpathHostType, ""); err == nil || err.(*EngineError).Code() != "22P02" ||
		err.(*EngineError).Message != `invalid input syntax for type jsonpath: ""` {
		t.Fatalf("jsonpath input empty: %v, want 22P02", err)
	}
	// json is never jsonb, text or bytea, nor jsonpath json, though json, jsonpath, text and bytea
	// share a class; only bytea is held as a body.
	for _, other := range []scalarType{scalarText, carrierVarbytes, carrierJsonb} {
		for _, e := range []*hostTypeEntry{jsonHostType, jsonbHostType, jsonpathHostType} {
			if hostT(e) == scalarT(other) || hostSig(e) == scalarSig(other) || preloadedOfScalar(other) == e {
				t.Fatalf("%s shares an identity with %s", e.name, other.CanonicalName())
			}
		}
	}
	if hostT(jsonHostType) == hostT(jsonbHostType) || hostSig(jsonHostType).equal(hostSig(jsonbHostType)) ||
		hostT(jsonHostType) == hostT(jsonpathHostType) || hostSig(jsonHostType).equal(hostSig(jsonpathHostType)) {
		t.Fatal("json shares an identity with jsonb or jsonpath")
	}
	if lastBodyPreloadedID >= jsonHostID {
		t.Fatal("a json type's value is held as a body")
	}
	in := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return string(b) }
	b := NewEnvironmentBuilder()
	for _, name := range []string{"json", "jsonb", "jsonpath"} {
		if err := b.RegisterType(NewHostType(name, "test/t", in, out)); err == nil || err.(*EngineError).Code() != "42710" {
			t.Fatalf("RegisterType(%s) = %v, want 42710", name, err)
		}
		if _, ok := builtinTypeNamed(name); !ok || !builtinTypeName(name) {
			t.Fatalf("%q is not a built-in name", name)
		}
	}
	if err := b.RegisterType(NewHostType("hv", "test/hv", in, out)); err != nil {
		t.Fatal(err)
	}
	var sawJSON, sawJsonb ValueKind
	for _, f := range []*HostFunction{
		NewHostFunction("json_kind", []string{"json"}, "text", func(_ *HostContext, args []Value) (Value, error) {
			sawJSON = args[0].Kind()
			return TextValue(args[0].String()), nil
		}),
		NewHostFunction("jsonb_kind", []string{"jsonb"}, "text", func(_ *HostContext, args []Value) (Value, error) {
			sawJsonb = args[0].Kind()
			return TextValue(args[0].String()), nil
		}),
		NewHostFunction("jsonpath_kind", []string{"jsonpath"}, "text", func(_ *HostContext, args []Value) (Value, error) {
			return TextValue(args[0].String()), nil
		}),
		NewHostFunction("to_doc", []string{"text"}, "json", func(_ *HostContext, args []Value) (Value, error) {
			return JSONValue(args[0].String()), nil
		}),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	// A cast between two json types is between two built-in types, which no host owns
	// (builtin-registration.md D1): 42501 before the function is looked up.
	for _, c := range []struct{ src, dst, want string }{{"json", "jsonb", "42501"}, {"jsonb", "json", "42501"}, {"jsonpath", "json", "42501"}, {"text", "json", "42501"}} {
		if err := b.RegisterCast(NewHostCast(c.src, c.dst, "to_doc", CastExplicit)); err == nil || err.(*EngineError).Code() != c.want {
			t.Fatalf("RegisterCast(%s, %s) = %v, want %s", c.src, c.dst, err, c.want)
		}
	}
	env := b.Build()
	path := filepath.Join(t.TempDir(), "json_preloaded.jed")
	createGeoFile(t, path, env,
		"CREATE TABLE t (id i32 PRIMARY KEY, a json, b jsonb, aa json[], ba jsonb[], h hv)",
		`INSERT INTO t VALUES (1, '{"k": 1, "k": 2}', '{"z": 1, "a": 2}', '{"[1]"}', ARRAY['{"x":1}'::jsonb], 'h1')`)
	db := openGeoFile(t, path, env)
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	if v := oneVal(t, s, `SELECT json_kind('{"x" : 1}')`); v.String() != `{"x" : 1}` || sawJSON != ValJSON {
		t.Fatalf("json_kind = %v (saw %v), want the inline json", v, sawJSON)
	}
	if v := oneVal(t, s, `SELECT jsonb_kind('{"y": 2, "a": 1}')`); v.String() != `{"a": 1, "y": 2}` || sawJsonb != ValJSONB {
		t.Fatalf("jsonb_kind = %v (saw %v), want the inline jsonb", v, sawJsonb)
	}
	if v := oneVal(t, s, `SELECT to_doc('[1]')`); v.Kind() != ValJSON || v.HostTypeName() != "" || v.String() != "[1]" {
		t.Fatalf("to_doc = %v (%v), want the inline json", v, v.Kind())
	}
	// A Go host function over jsonpath takes a path, a bare string literal read by jsonpath's input
	// into its canonical text (host-types.md §2.2).
	for _, q := range []string{`SELECT jsonpath_kind('$.a')`, `SELECT jsonpath_kind('$ . a'::jsonpath)`} {
		if v := oneVal(t, s, q); v.String() != `$."a"` {
			t.Fatalf("%s = %v, want the canonical path", q, v)
		}
	}
	for _, q := range []string{"SELECT a FROM t", "SELECT b FROM t", "SELECT aa[1] FROM t", "SELECT ba[1] FROM t"} {
		if v := oneVal(t, s, q); v.HostTypeName() != "" || v.isPreloadedBody() || (v.Kind() != ValJSON && v.Kind() != ValJSONB) {
			t.Fatalf("%s = %v (%v), want an inline json value", q, v, v.Kind())
		}
	}
	// json and jsonpath are not comparable (42883, today's texts); a host varbytes type compared with
	// or stored into a json type answers as before (7j item 6).
	for q, code := range map[string]string{
		"SELECT a = a FROM t": "42883", "SELECT h = a FROM t": "42883", "SELECT a = h FROM t": "42883",
		"SELECT DISTINCT a FROM t": "42883", "SELECT '$.a'::jsonpath = '$.a'::jsonpath": "42883",
		"SELECT h = b FROM t": "42883", "SELECT b = h FROM t": "42883",
		"UPDATE t SET a = h": "42804", "UPDATE t SET b = h": "42804", "UPDATE t SET h = a": "42804", "UPDATE t SET h = b": "42804",
		"SELECT h::json FROM t": "42846", "SELECT b::hv FROM t": "42846",
	} {
		wantErr(t, s, q, code)
	}
	if _, err := queryOutcome(s, "SELECT a = a FROM t", nil); err == nil || err.(*EngineError).Message != "operator does not exist: json is not comparable" {
		t.Fatalf("json = json: %v", err)
	}
	// A jsonpath table column holds the path's canonical text, however it is declared (format v75,
	// jsonpath.md §1; the staged limitation of 7j item 2 is gone).
	for _, q := range []string{
		"CREATE TABLE p (a jsonpath)", "ALTER TABLE p ADD COLUMN b jsonpath", "CREATE TABLE pc AS SELECT '$.a'::jsonpath AS a",
		"CREATE DOMAIN dp AS jsonpath", "CREATE TABLE pd (a dp)", "INSERT INTO p VALUES ('$ . a', '$.b[*]')", "INSERT INTO pd VALUES ('$.c')",
	} {
		if _, err := queryOutcome(s, q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for q, want := range map[string]string{
		"SELECT a FROM p": `$."a"`, "SELECT b FROM p": `$."b"[*]`, "SELECT a FROM pc": `$."a"`, "SELECT a FROM pd": `$."c"`,
	} {
		if v := oneVal(t, s, q); v.Kind() != ValJSONPath || v.String() != want {
			t.Fatalf("%s = %v (%v), want %s", q, v, v.Kind(), want)
		}
	}
	// The column types after the reopen: each is bound to its own preloaded entry.
	tab, _ := db.table("t")
	cols := tab.Columns
	for i, w := range []dataType{hostT(jsonHostType), hostT(jsonbHostType)} {
		if ty := cols[i+1].Type; ty != w || ty.Host.entry != [2]*hostTypeEntry{jsonHostType, jsonbHostType}[i] || !ty.hostPath() {
			t.Fatalf("column %d type %+v, want %+v", i+1, ty, w)
		}
	}
	for i, w := range []dataType{hostT(jsonHostType), hostT(jsonbHostType)} {
		if c := cols[i+3]; c.Type.Array == nil || *c.Type.Array != w {
			t.Fatalf("column %s type %+v, want %s[]", c.Name, c.Type, w.CanonicalName())
		}
	}
	rows := hostRows(t, s, "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal")
	var types []string
	for _, r := range rows {
		types = append(types, r[0].String())
	}
	if got := strings.Join(types, " "); got != "i32 json jsonb json[] jsonb[] hv" {
		t.Fatalf("jed_columns types = %q", got)
	}
	// DDL over the names answers as over any built-in type name (here bool).
	for _, ddl := range []string{"DROP TYPE %s", "ALTER TYPE %s ADD VALUE 'x'", "ALTER TYPE %s RENAME TO z", "CREATE TYPE %s AS ENUM ('a')"} {
		_, errB := queryOutcome(s, fmt.Sprintf(ddl, "bool"), nil)
		for _, name := range []string{"json", "jsonb", "jsonpath"} {
			_, errI := queryOutcome(s, fmt.Sprintf(ddl, name), nil)
			cb, ci := "", ""
			if errB != nil {
				cb = errB.(*EngineError).Code()
			}
			if errI != nil {
				ci = errI.(*EngineError).Code()
			}
			if cb != ci {
				t.Fatalf("%q: %s answers %q, bool answers %q", ddl, name, ci, cb)
			}
		}
	}
}

func TestByteaIsAPreloadedType(t *testing.T) {
	t.Parallel()
	// bytea is the preloaded type of class varbytes (layout-classes.md §13.7): its name is a
	// built-in name, a value is never a host value at the API, a host function over it resolves
	// (a bare literal read by byteain), and a host varbytes type stays an island beside it.
	in := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return string(b) }
	b := NewEnvironmentBuilder()
	if err := b.RegisterType(NewHostType("bytea", "test/bytea", in, out)); err == nil || err.(*EngineError).Code() != "42710" {
		t.Fatalf("RegisterType(bytea) = %v, want 42710", err)
	}
	if err := b.RegisterType(NewHostType("blob", "test/blob", in, out)); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*HostFunction{
		NewHostFunction("bytea_echo", []string{"bytea"}, "bytea", func(_ *HostContext, args []Value) (Value, error) { return args[0], nil }),
		NewHostFunction("bytea_uuid", []string{"bytea"}, "uuid", func(_ *HostContext, args []Value) (Value, error) { return UUIDValue(make([]byte, 16)), nil }),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	// A host operator over a preloaded type registers and resolves where no built-in one does.
	for _, ty := range []string{"bytea", "uuid"} {
		f := NewHostFunction(ty+"_op", []string{ty, ty}, "bool", func(_ *HostContext, args []Value) (Value, error) { return BoolValue(true), nil })
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
		if err := b.RegisterOperator(NewHostOperator("+", ty+"_op", ty, ty)); err != nil {
			t.Fatalf("RegisterOperator(+, %s, %s) = %v", ty, ty, err)
		}
	}
	// A cast between bytea and uuid is between two built-in types, which no host owns
	// (builtin-registration.md D1): 42501, whether or not the pair has one.
	if err := b.RegisterCast(NewHostCast("bytea", "uuid", "bytea_uuid", CastExplicit)); err == nil || err.(*EngineError).Code() != "42501" {
		t.Fatalf("RegisterCast(bytea, uuid) = %v, want 42501", err)
	}
	s := dbExt(t, b.Build(), "CREATE TABLE t (id i32 PRIMARY KEY, b bytea, x blob)",
		`INSERT INTO t VALUES (1, '\x00ff', 'a')`)
	v := oneVal(t, s, `SELECT bytea_echo('\x0102')`)
	if v.Kind() != ValBytea || v.String() != `\x0102` || v.HostTypeName() != "" || v.HostBody() != nil {
		t.Fatalf("bytea_echo = %v (%v, %q), want the bytea \\x0102", v, v.Kind(), v.HostTypeName())
	}
	if v := oneVal(t, s, "SELECT bytea_echo(b) FROM t"); v.Kind() != ValBytea || v.str() != "\x00\xff" {
		t.Fatalf("bytea_echo(b) = %v, want \\x00ff", v)
	}
	var got []byte
	if err := assignValue(oneVal(t, s, "SELECT b FROM t"), &got); err != nil || string(got) != "\x00\xff" {
		t.Fatalf("scan bytea into []byte = %v, %v", got, err)
	}
	if v := oneVal(t, s, "SELECT b + b FROM t"); v.Kind() != ValBool || !v.boolVal() {
		t.Fatalf("b + b = %v, want the host operator's true", v)
	}
	if v := oneVal(t, s, `SELECT b < '\x01'::bytea FROM t`); v.Kind() != ValBool || !v.boolVal() {
		t.Fatalf("b < \\x01 = %v, want the built-in's true", v)
	}
	wantErr(t, s, "SELECT b = x FROM t", "42883")
	wantErr(t, s, "SELECT x = b FROM t", "42883")
	// DDL over the name answers as over any built-in type name (here i32).
	for _, ddl := range []string{"DROP TYPE %s", "ALTER TYPE %s ADD VALUE 'x'", "ALTER TYPE %s RENAME TO z"} {
		_, errB := queryOutcome(s, fmt.Sprintf(ddl, "bytea"), nil)
		_, errI := queryOutcome(s, fmt.Sprintf(ddl, "i32"), nil)
		cb, ci := "", ""
		if errB != nil {
			cb = errB.(*EngineError).Code()
		}
		if errI != nil {
			ci = errI.(*EngineError).Code()
		}
		if cb != ci {
			t.Fatalf("%q: bytea answers %q, i32 answers %q", ddl, cb, ci)
		}
	}
}

// dataTypeHasHost reports whether ty is a registered host type or an array of one (a preloaded type,
// held in the host path or not, is not).
func dataTypeHasHost(ty dataType) bool {
	if ty.Array != nil {
		return dataTypeHasHost(*ty.Array)
	}
	return ty.Host != nil && (ty.Host.entry == nil || !ty.Host.entry.preloaded())
}
