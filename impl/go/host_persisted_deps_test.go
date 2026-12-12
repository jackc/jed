package jed

// Host functions in stored generated columns and domain checks (spec/design/builtin-registration.md
// §7 step 7a, format v84): the parts the corpus cannot reach (CLAUDE.md §7) — admission without a
// component identity, and a file reopened under another registry (the function missing, or at
// another component or version), the rebuilds and integrityCheck's skip. The SQL behavior is
// spec/conformance/suites/types/host_persisted_deps_jed.test.

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Only the type changes. No column stores it, so the signature is the only
// place a dependency on the key's implementation can be detected.
func signatureTag(component string, version uint32) *HostType {
	return NewHostType("tag", component, func(s string) ([]byte, error) { return []byte(s), nil },
		func(b []byte) string { return string(b) }).WithVersion(version)
}

func signatureEnv(t *testing.T, tag *HostType) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	if err := b.RegisterType(tag); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*HostFunction{
		NewHostFunction("as_tag", []string{"text"}, "tag", func(_ *HostContext, args []Value) (Value, error) {
			return tag.Value([]byte(args[0].String())), nil
		}),
		NewHostFunction("tag_ok", []string{"tag"}, "boolean", func(_ *HostContext, args []Value) (Value, error) {
			return BoolValue(len(args[0].HostBody()) > 0), nil
		}),
		NewHostFunction("tagged", []string{"family:integer", "tag"}, "same_as_input", func(_ *HostContext, args []Value) (Value, error) {
			return args[0], nil
		}),
	} {
		if err := b.RegisterFunction(f.WithComponentID("test/" + f.name).WithSemanticVersion(1).WithVolatility(VolatilityImmutable)); err != nil {
			t.Fatal(err)
		}
	}
	return b.Build()
}

func TestHostSignatureResultReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "result.jed")
	createGeoFile(t, path, signatureEnv(t, signatureTag("test/tag", 1).WithKey(bytes.ToLower)),
		"CREATE TABLE t(id integer PRIMARY KEY, s text, bucket integer)",
		"INSERT INTO t VALUES (1, 'A', 1)",
		"INSERT INTO t SELECT i, i::text, i FROM generate_series(100,399) i",
		"CREATE UNIQUE INDEX by_tag ON t (bucket, as_tag(s))")
	// Even a lookup on just the ordinary prefix must skip an unusable index.
	const query = "SELECT id FROM t WHERE bucket = 1"
	current := signatureEnv(t, signatureTag("test/tag", 2).WithKey(bytes.Clone))
	db := openGeoFile(t, path, current)
	defer db.Close()
	wantHostOK(t, db, "CREATE TABLE unrelated (id integer)")
	if plan := bandPlan(t, db, query); strings.Contains(plan, "by_tag") {
		t.Fatalf("used stale index: %s", plan)
	}
	if ids := geoIDs(t, db, query); !slices.Equal(ids, []int64{1}) {
		t.Fatalf("read used stale keys: %v", ids)
	}
	wantHostCode(t, db, "UPDATE t SET s = 'B' WHERE id = 1", "XX002")
	report, err := db.IntegrityCheck(t.Context(), "main", IntegrityCheckOptions{Level: IntegrityFull, Constraints: true, MaxFindings: Unlimited})
	// Both agreement and uniqueness depend on the expression's key.
	skip := IntegritySkip{Object: "by_tag", Reason: IntegritySkipMissingHostType}
	if err != nil || !report.OK() || !slices.Equal(report.Skipped, []IntegritySkip{skip, skip}) {
		t.Fatalf("stale index: %+v, %v", report, err)
	}
	wantHostOK(t, db, "REINDEX INDEX by_tag")
	// Version 2 distinguishes A and a. A fresh reopen must keep that key.
	wantHostOK(t, db, "INSERT INTO t VALUES (2, 'a', 1)")
	db.Close()
	rebuilt := openGeoFile(t, path, current)
	defer rebuilt.Close()
	if plan := bandPlan(t, rebuilt, query); !strings.Contains(plan, "by_tag") {
		t.Fatalf("skipped rebuilt index: %s", plan)
	}
	wantHostCode(t, rebuilt, "INSERT INTO t VALUES (3, 'A', 1)", "23505")
	wantHostOK(t, rebuilt, "UPDATE t SET s = 'B' WHERE id = 2")
}

func TestHostSignatureArgumentReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "argument.jed")
	original := signatureEnv(t, signatureTag("test/tag", 1).WithKey(bytes.Clone))
	createGeoFile(t, path, original,
		"CREATE TABLE checked (s text CHECK (tag_ok(s::tag)))",
		"CREATE DOMAIN valid AS text CHECK (tag_ok(VALUE::tag))",
		"CREATE TABLE uses_domain (s valid)",
		"CREATE TABLE generated (n integer, g integer GENERATED ALWAYS AS (tagged(n, 'x'::tag)) STORED)",
		"INSERT INTO generated (n) VALUES (1)")
	for _, tag := range []*HostType{
		signatureTag("test/tag", 2).WithKey(bytes.Clone),
		signatureTag("other/tag", 1).WithKey(bytes.Clone),
		signatureTag("test/tag", 1), // same version but a different kind
	} {
		db := openGeoFile(t, path, signatureEnv(t, tag))
		wantHostCode(t, db, "INSERT INTO checked VALUES ('x')", "XX002")
		wantHostCode(t, db, "SELECT 'x'::valid", "XX002")
		wantHostCode(t, db, "UPDATE generated SET n = 2", "XX002")
		wantHostCode(t, db, "ALTER TABLE generated ALTER COLUMN g TYPE bigint", "XX002")
		report, err := db.IntegrityCheck(t.Context(), "main", IntegrityCheckOptions{Level: IntegrityFull, Constraints: true, MaxFindings: Unlimited})
		if err != nil || !report.OK() || len(report.Skipped) != 2 {
			t.Fatalf("stale checks: %+v, %v", report, err)
		}
		for _, skip := range report.Skipped {
			if skip.Reason != IntegritySkipMissingHostFunction {
				t.Fatalf("stale check: %+v", skip)
			}
		}
		if got := geoIDs(t, db, "SELECT g FROM generated"); !slices.Equal(got, []int64{1}) {
			t.Fatalf("stored value changed: %v", got)
		}
		db.Close()
	}
	db := openGeoFile(t, path, original)
	defer db.Close()
	wantHostOK(t, db, "INSERT INTO checked VALUES ('x')")
	wantHostOK(t, db, "SELECT 'x'::valid")
	wantHostOK(t, db, "UPDATE generated SET n = 2")
}

func TestHostSignatureLayoutReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "width.jed")
	env := func(width int) *Environment {
		return signatureEnv(t, NewHostBytesType("tag", "test/tag", width,
			func(s string) ([]byte, error) { return []byte(s), nil },
			func(b []byte) string { return string(b) }))
	}
	createGeoFile(t, path, env(1), "CREATE TABLE t (s text CHECK (tag_ok('x'::tag)))")
	db := openGeoFile(t, path, env(2))
	defer db.Close()
	// Check the stored width before trying to parse a one-byte literal again.
	wantHostCode(t, db, "INSERT INTO t VALUES ('a')", "XX002")
}

func TestHostFuncGeneratedAdmission(t *testing.T) {
	t.Parallel()
	// A stored column takes the index rule: an identity (42P17) and immutability (42P17).
	s := dbExt(t, envWith(t, unversionedGeo()), "CREATE TABLE u (id i64 PRIMARY KEY, a i64)")
	wantErr(t, s, "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)", "42P17")
	wantErr(t, s, "ALTER TABLE u ADD COLUMN g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED", "42P17")
	// A domain check takes the CHECK rule (an identity), a domain default the DEFAULT rule (none).
	wantErr(t, s, "CREATE DOMAIN d AS i64 CHECK (geo_hash(VALUE) < 100)", "42P17")
	run(t, s, "CREATE DOMAIN dd AS i64 DEFAULT geo_hash(5)")
	run(t, s, "CREATE TABLE w (id i64 PRIMARY KEY, b dd)")
	run(t, s, "INSERT INTO w (id) VALUES (1)")
	if got := oneVal(t, s, "SELECT b FROM w"); got.num != 50 {
		t.Fatalf("domain default = %v, want 50", got)
	}
	v := dbExt(t, envWith(t, scaledGeo("com.example/geo_hash", 1, 10)), "CREATE TABLE u (a i64)")
	wantErr(t, v, "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)", "42P17")
	// A volatile but versioned function backs a domain check: no volatility gate.
	run(t, v, "CREATE DOMAIN d AS i64 CHECK (geo_hash(VALUE) < 100)")
	wantErr(t, v, "SELECT 10::d", "23514")
	i := dbExt(t, envWith(t, geoHash("com.example/geo_hash", 1)), "CREATE TABLE u (a i64)")
	// A virtual column refuses a host function as PostgreSQL refuses an extension's (0A000).
	wantErr(t, i, "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) VIRTUAL)", "0A000")
	run(t, i, "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)")
	run(t, i, "INSERT INTO t (id, a) VALUES (1, 4)")
	if got := oneVal(t, i, "SELECT g FROM t"); got.num != 40 {
		t.Fatalf("generated = %v, want 40", got)
	}
}

// createGeneratedFile writes a file whose stored column g is geo_hash(a) under v1 (a * 10) and whose
// domain small's check small_check is geo_hash(VALUE) < 100, holding the row (1, 3, 30, 4).
func createGeneratedFile(t *testing.T, path string) {
	t.Helper()
	createGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE DOMAIN small AS i64 CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)",
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED, b small)",
		"INSERT INTO t (id, a, b) VALUES (1, 3, 4)")
}

func TestHostFuncGeneratedReopenMatching(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_generated_match.jed")
	createGeneratedFile(t, path)
	db := openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)))
	defer db.Close()
	wantHostOK(t, db, "INSERT INTO t (id, a, b) VALUES (2, 5, 9)")
	wantHostCode(t, db, "INSERT INTO t (id, a, b) VALUES (3, 5, 10)", "23514")
	wantHostOK(t, db, "UPDATE t SET a = 6 WHERE id = 2")
	if got := geoIDs(t, db, "SELECT g FROM t ORDER BY id"); !slices.Equal(got, []int64{30, 60}) {
		t.Fatalf("g = %v, want [30 60]", got)
	}
}

func TestHostFuncGeneratedReopenMissing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_generated_missing.jed")
	createGeneratedFile(t, path)
	db := openGeoFile(t, path, nil)
	defer db.Close()
	// Reads never resolve the expression or the check: the stored value is read as stored.
	if got := geoIDs(t, db, "SELECT g FROM t"); !slices.Equal(got, []int64{30}) {
		t.Fatalf("read = %v, want [30]", got)
	}
	// A write computing g, or applying the domain, cannot resolve them (42883).
	wantHostCode(t, db, "INSERT INTO t (id, a) VALUES (2, 1)", "42883")
	wantHostCode(t, db, "UPDATE t SET a = 1", "42883")
	wantHostCode(t, db, "UPDATE t SET b = 1", "42883")
	wantHostCode(t, db, "SELECT 1::small", "42883")
	// An UPDATE assigning neither recomputes nothing and applies no domain.
	wantHostOK(t, db, "UPDATE t SET id = 5")
	wantHostOK(t, db, "DELETE FROM t")
}

func TestHostFuncGeneratedReopenMismatch(t *testing.T) {
	t.Parallel()
	for name, fn := range map[string]*HostFunction{
		"version":   geoHash("com.example/geo_hash", 2),
		"component": geoHash("org.other/geo_hash", 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "hostfunc_generated_mismatch.jed")
			createGeneratedFile(t, path)
			db := openGeoFile(t, path, envWith(t, fn))
			defer db.Close()
			// Every write that computes the stale column is refused before mutating anything.
			wantHostCode(t, db, "INSERT INTO t (id, a) VALUES (2, 1)", "XX002")
			wantHostCode(t, db, "UPDATE t SET a = 1", "XX002")
			wantHostCode(t, db, "INSERT INTO t (id, a) VALUES (1, 2) ON CONFLICT (id) DO UPDATE SET a = 9", "XX002")
			wantHostCode(t, db, "MERGE INTO t USING (SELECT 1 AS k) s ON t.id = s.k WHEN MATCHED THEN UPDATE SET a = 9", "XX002")
			if got := geoIDs(t, db, "SELECT a FROM t"); !slices.Equal(got, []int64{3}) {
				t.Fatalf("a after the refused UPDATE = %v, want [3]", got)
			}
			// Applying the stale domain check is refused too, in a write and in a cast.
			wantHostCode(t, db, "UPDATE t SET b = 1", "XX002")
			wantHostCode(t, db, "SELECT 1::small", "XX002")
			// Reads, an UPDATE touching neither, and DELETE cost nothing.
			if got := geoIDs(t, db, "SELECT g FROM t"); !slices.Equal(got, []int64{30}) {
				t.Fatalf("read = %v, want [30]", got)
			}
			wantHostOK(t, db, "UPDATE t SET id = 5")
			wantHostOK(t, db, "DELETE FROM t")
		})
	}
}

func TestHostFuncGeneratedRebuild(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_generated_rebuild.jed")
	createGeneratedFile(t, path)
	v2 := func() *Environment { return envWith(t, geoHashCoarse("com.example/geo_hash", 2)) }
	db := openGeoFile(t, path, v2())
	// SET EXPRESSION recomputes every row under the current implementation and records it.
	wantHostOK(t, db, "ALTER TABLE t ALTER COLUMN g SET EXPRESSION AS (geo_hash(a))")
	if got := geoIDs(t, db, "SELECT g FROM t"); !slices.Equal(got, []int64{0}) {
		t.Fatalf("recomputed g = %v, want [0] (3 / 10)", got)
	}
	// The domain check is re-added in one transaction: DROP, then ADD validating every value.
	wantHostCode(t, db, "UPDATE t SET b = 1", "XX002")
	wantHostOK(t, db, "BEGIN")
	wantHostOK(t, db, "ALTER DOMAIN small DROP CONSTRAINT small_check")
	wantHostOK(t, db, "ALTER DOMAIN small ADD CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)")
	wantHostOK(t, db, "COMMIT")
	wantHostOK(t, db, "INSERT INTO t (id, a, b) VALUES (2, 25, 999)")
	wantHostCode(t, db, "INSERT INTO t (id, a, b) VALUES (3, 25, 1000)", "23514")
	db.Close()
	// Both persisted the v2 dependency: v2 writes, and v1 is now the stale one.
	db = openGeoFile(t, path, v2())
	wantHostOK(t, db, "INSERT INTO t (id, a, b) VALUES (4, 40, 1)")
	db.Close()
	db = openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)))
	defer db.Close()
	wantHostCode(t, db, "INSERT INTO t (id, a) VALUES (5, 1)", "XX002")
	wantHostCode(t, db, "SELECT 1::small", "XX002")
}

func TestHostFuncDomainValidateRecollects(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_domain_validate.jed")
	createGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)),
		"CREATE DOMAIN small AS i64",
		"CREATE TABLE t (id i64 PRIMARY KEY, b small)",
		"INSERT INTO t VALUES (1, 4)",
		"ALTER DOMAIN small ADD CONSTRAINT c CHECK (geo_hash(VALUE) < 100) NOT VALID")
	db := openGeoFile(t, path, envWith(t, geoHashCoarse("com.example/geo_hash", 2)))
	wantHostCode(t, db, "SELECT 1::small", "XX002")
	// VALIDATE checks every value under the current implementation, so it records it.
	wantHostOK(t, db, "ALTER DOMAIN small VALIDATE CONSTRAINT c")
	wantHostOK(t, db, "INSERT INTO t VALUES (2, 999)")
	db.Close()
	db = openGeoFile(t, path, envWith(t, geoHashCoarse("com.example/geo_hash", 2)))
	defer db.Close()
	wantHostOK(t, db, "SELECT 1::small")
}

func TestHostFuncGeneratedRetype(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_generated_retype.jed")
	createGeneratedFile(t, path)
	// A retype keeps the stored values the recorded implementation computed: refused while stale.
	db := openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 2)))
	wantHostCode(t, db, "ALTER TABLE t ALTER COLUMN g TYPE decimal", "XX002")
	db.Close()
	// Current, it converts the values and records the dependency of the new resolution.
	db = openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)))
	wantHostOK(t, db, "ALTER TABLE t ALTER COLUMN g TYPE decimal")
	wantHostOK(t, db, "INSERT INTO t (id, a) VALUES (2, 7)")
	db.Close()
	db = openGeoFile(t, path, envWith(t, geoHash("com.example/geo_hash", 1)))
	defer db.Close()
	wantHostOK(t, db, "INSERT INTO t (id, a) VALUES (3, 8)")
}

func TestHostFuncDomainIntegritySkip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_domain_integrity.jed")
	createGeneratedFile(t, path)
	for name, env := range map[string]*Environment{
		"missing": nil,
		"stale":   envWith(t, geoHash("com.example/geo_hash", 2)),
	} {
		db := openGeoFile(t, path, env)
		report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited, Constraints: true})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := []IntegritySkip{{Object: "t.b", Reason: IntegritySkipMissingHostFunction}}
		if !report.OK() || !slices.Equal(report.Skipped, want) {
			t.Errorf("%s: findings %+v, skipped %+v, want %+v", name, report.Findings, report.Skipped, want)
		}
		db.Close()
	}
}
