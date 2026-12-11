package jed

// Host functions in stored generated columns and domain checks (spec/design/builtin-registration.md
// §7 step 7a, format v84): the parts the corpus cannot reach (CLAUDE.md §7) — admission without a
// component identity, and a file reopened under another registry (the function missing, or at
// another component or version), the rebuilds and integrityCheck's skip. The SQL behavior is
// spec/conformance/suites/types/host_persisted_deps_jed.test.

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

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
