package jed

// Generic host functions in persisted expressions (spec/design/builtin-registration.md §7 step 7b,
// format v85): the parts the corpus cannot reach (CLAUDE.md §7) — a file reopened under another
// registry, where a dependency names a generic function's slots by spelling: the same registration
// matches; another version, another component, or the same name with other slots is stale (XX002 on
// a write, the index skipped by reads); a missing one is 42883 on a write. The SQL behavior is
// spec/conformance/suites/types/host_persisted_generic_jed.test.

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// genHash is gen_hash(family:integer) → same_as_input, n * 10, at component and version.
func genHash(component string, version uint32) *HostFunction {
	return NewHostFunction("gen_hash", []string{"family:integer"}, "same_as_input",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num * 10), nil }).
		WithVolatility(VolatilityImmutable).WithComponentID(component).WithSemanticVersion(version)
}

// genHashExact is gen_hash(i64) → i64 under the same identity as genHash: the same name with a
// concrete signature, which a call over an i64 column resolves to instead.
func genHashExact(component string, version uint32) *HostFunction {
	return NewHostFunction("gen_hash", []string{"i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num * 10), nil }).
		WithVolatility(VolatilityImmutable).WithComponentID(component).WithSemanticVersion(version)
}

// genFirst is gen_first(anyarray) → anyelement, the first element (NULL for an empty array).
func genFirst(component string, version uint32) *HostFunction {
	return NewHostFunction("gen_first", []string{"anyarray"}, "anyelement",
		func(_ *HostContext, args []Value) (Value, error) {
			var a ArrayVal
			if err := args[0].Scan(&a); err != nil || len(a.Elements) == 0 {
				return NullValue(), err
			}
			return a.Elements[0], nil
		}).
		WithVolatility(VolatilityImmutable).WithComponentID(component).WithSemanticVersion(version)
}

// genMix is gen_mix(family:integer, i64) → i64, a + b: a generic argument beside a concrete one.
func genMix(version uint32) *HostFunction {
	return NewHostFunction("gen_mix", []string{"family:integer", "i64"}, "i64",
		func(_ *HostContext, args []Value) (Value, error) { return IntValue(args[0].num + args[1].num), nil }).
		WithVolatility(VolatilityImmutable).WithComponentID(genComponent).WithSemanticVersion(version)
}

const genComponent = "com.example/gen"

// genEnv registers gen_hash and gen_first at version.
func genEnv(t *testing.T, version uint32) *Environment {
	return envWith(t, genHash(genComponent, version), genFirst(genComponent, version))
}

// createGenericFile writes a file whose table t has an index over each generic function, a CHECK, a
// stored generated column over gen_hash, and a column of a domain whose check calls gen_first: rows 1
// and 2, and filler rows 100 … 399.
func createGenericFile(t *testing.T, path string) {
	t.Helper()
	createGeoFile(t, path, genEnv(t, 1),
		"CREATE DOMAIN firsts AS i64[] CONSTRAINT firsts_check CHECK (gen_first(VALUE) > 0)",
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64, xs i64[], g i64 GENERATED ALWAYS AS (gen_hash(a)) STORED, "+
			"f firsts, CONSTRAINT t_small CHECK (gen_hash(a) < 100000))",
		"CREATE INDEX t_hash ON t (gen_hash(a))",
		"CREATE INDEX t_first ON t (gen_first(xs))",
		"INSERT INTO t (id, a, xs, f) VALUES (1, 3, '{7,8}', '{1}'), (2, 5, '{9}', '{2}')",
		// Filler rows, so the indexes span more than one leaf.
		"INSERT INTO t (id, a, xs, f) SELECT i, i, ARRAY[i], ARRAY[1] FROM generate_series(100, 399) AS s(i)")
}

func TestHostGenericDepsReopenMatching(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_generic_match.jed")
	createGenericFile(t, path)
	db := openGeoFile(t, path, genEnv(t, 1))
	defer db.Close()
	// The dependencies match the registration by its slots, so writes maintain the indexes and
	// compute the column and checks.
	wantHostOK(t, db, "INSERT INTO t (id, a, xs, f) VALUES (3, 3, '{4}', '{5}')")
	wantHostCode(t, db, "INSERT INTO t (id, a, xs, f) VALUES (4, 3, '{4}', '{0}')", "23514")
	wantHostCode(t, db, "INSERT INTO t (id, a, xs, f) VALUES (4, 10000, '{4}', '{1}')", "23514")
	if got := geoIDs(t, db, "SELECT id FROM t WHERE gen_hash(a) = 30 ORDER BY id"); !slices.Equal(got, []int64{1, 3}) {
		t.Fatalf("gen_hash(a) = 30: %v, want [1 3]", got)
	}
	if got := geoIDs(t, db, "SELECT id FROM t WHERE gen_first(xs) = 9"); !slices.Equal(got, []int64{2}) {
		t.Fatalf("gen_first(xs) = 9: %v, want [2]", got)
	}
	if got := geoIDs(t, db, "SELECT g FROM t WHERE id < 100 ORDER BY id"); !slices.Equal(got, []int64{30, 50, 30}) {
		t.Fatalf("g = %v, want [30 50 30]", got)
	}
	// A retype keeps the stored values: the recorded generic dependency resolves, so it proceeds.
	wantHostOK(t, db, "ALTER TABLE t ALTER COLUMN g TYPE decimal")
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited, Constraints: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("integrity: findings %+v, skipped %+v", report.Findings, report.Skipped)
	}
}

func TestHostGenericDepsReopenWithExactOverload(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "overload.jed")
	createGenericFile(t, path)
	exact := NewHostFunction("gen_hash", []string{"i64"}, "i64",
		func(_ *HostContext, _ []Value) (Value, error) { return IntValue(-1), nil }).
		WithVolatility(VolatilityImmutable).WithComponentID("com.example/exact")
	db := openGeoFile(t, path, envWith(t, genFirst(genComponent, 1), exact, genHash(genComponent, 1)))
	defer db.Close()
	wantHostOK(t, db, "INSERT INTO t (id, a, xs) VALUES (3, 7, '{1}')")
	wantHostCode(t, db, "INSERT INTO t (id, a, xs) VALUES (4, 10000, '{1}')", "23514")
	if got := geoIDs(t, db, "SELECT g FROM t WHERE id = 3"); !slices.Equal(got, []int64{70}) {
		t.Fatalf("stored g = %v, want [70]", got)
	}
	if got := geoIDs(t, db, "SELECT gen_hash(a) FROM t WHERE id = 3"); !slices.Equal(got, []int64{-1}) {
		t.Fatalf("new call = %v, want [-1]", got)
	}
	wantHostOK(t, db, "REINDEX INDEX t_hash")
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited, Constraints: true})
	if err != nil || !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("integrity: %+v, err %v", report, err)
	}
}

func TestHostGenericDepsReopenStale(t *testing.T) {
	t.Parallel()
	for name, env := range map[string]func(t *testing.T) *Environment{
		"version": func(t *testing.T) *Environment { return genEnv(t, 2) },
		"component": func(t *testing.T) *Environment {
			return envWith(t, genHash("org.other/gen", 1), genFirst("org.other/gen", 1))
		},
		// The same name, component and version with other slots is another function: a call over an
		// i64 now resolves to the concrete gen_hash(i64), which the family:integer dependency does
		// not name; gen_first(anyarray) is gen_first(i64[]).
		"slots": func(t *testing.T) *Environment {
			first := NewHostFunction("gen_first", []string{"i64[]"}, "i64", genFirst(genComponent, 1).kernel).
				WithVolatility(VolatilityImmutable).WithComponentID(genComponent).WithSemanticVersion(1)
			return envWith(t, genHashExact(genComponent, 1), first)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "hostfunc_generic_stale.jed")
			createGenericFile(t, path)
			db := openGeoFile(t, path, env(t))
			defer db.Close()
			// Reads never resolve the stale dependencies.
			if got := geoIDs(t, db, "SELECT id FROM t WHERE gen_first(xs) = 9"); !slices.Equal(got, []int64{2}) {
				t.Fatalf("read = %v, want [2]", got)
			}
			// Every write maintaining a stale index, generated column, CHECK or domain check is
			// refused before it mutates anything.
			wantHostCode(t, db, "INSERT INTO t (id, a, xs) VALUES (3, 1, '{1}')", "XX002")
			wantHostCode(t, db, "UPDATE t SET a = 4 WHERE id = 1", "XX002")
			wantHostCode(t, db, "SELECT '{1}'::firsts", "XX002")
			if got := geoIDs(t, db, "SELECT a FROM t WHERE id < 100 ORDER BY id"); !slices.Equal(got, []int64{3, 5}) {
				t.Fatalf("a after the refused writes = %v, want [3 5]", got)
			}
			wantHostCode(t, db, "ALTER TABLE t ALTER COLUMN g TYPE decimal", "XX002")
			if name == "slots" {
				wantHostCode(t, db, "REINDEX INDEX t_hash", "XX002")
			}
			// A DELETE maintains the indexes, so it is refused too (the index rule).
			wantHostCode(t, db, "DELETE FROM t WHERE id = 1", "XX002")
		})
	}
}

func TestHostGenericDepsReopenMissing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_generic_missing.jed")
	createGenericFile(t, path)
	db := openGeoFile(t, path, nil)
	defer db.Close()
	if got := geoIDs(t, db, "SELECT g FROM t WHERE id < 100 ORDER BY id"); !slices.Equal(got, []int64{30, 50}) {
		t.Fatalf("read = %v, want [30 50]", got)
	}
	wantHostCode(t, db, "INSERT INTO t (id, a, xs) VALUES (3, 1, '{1}')", "42883")
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited, Constraints: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range []string{"t_hash", "t_first"} {
		if !slices.Contains(report.Skipped, IntegritySkip{Object: obj, Reason: IntegritySkipMissingHostFunction}) {
			t.Errorf("integrity skipped %+v, want %s missing_host_function", report.Skipped, obj)
		}
	}
	wantHostCode(t, db, "DELETE FROM t WHERE id = 1", "42883")
}

// REINDEX and the rebuilds re-record the current registration's slots, after which it is the current
// one and the old one stale.
func TestHostGenericDepsRebuild(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hostfunc_generic_rebuild.jed")
	createGenericFile(t, path)
	db := openGeoFile(t, path, genEnv(t, 2))
	wantHostOK(t, db, "REINDEX TABLE t")
	wantHostOK(t, db, "ALTER TABLE t ALTER COLUMN g SET EXPRESSION AS (gen_hash(a))")
	wantHostOK(t, db, "ALTER TABLE t DROP CONSTRAINT t_small")
	wantHostOK(t, db, "ALTER TABLE t ADD CONSTRAINT t_small CHECK (gen_hash(a) < 100000)")
	wantHostOK(t, db, "BEGIN")
	wantHostOK(t, db, "ALTER DOMAIN firsts DROP CONSTRAINT firsts_check")
	wantHostOK(t, db, "ALTER DOMAIN firsts ADD CONSTRAINT firsts_check CHECK (gen_first(VALUE) > 0)")
	wantHostOK(t, db, "COMMIT")
	wantHostOK(t, db, "INSERT INTO t (id, a, xs, f) VALUES (3, 1, '{1}', '{1}')")
	db.Close()
	db = openGeoFile(t, path, genEnv(t, 2))
	wantHostOK(t, db, "INSERT INTO t (id, a, xs, f) VALUES (4, 1, '{1}', '{1}')")
	db.Close()
	db = openGeoFile(t, path, genEnv(t, 1))
	defer db.Close()
	wantHostCode(t, db, "INSERT INTO t (id, a, xs) VALUES (5, 1, '{1}')", "XX002")
}
