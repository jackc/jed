package jed

// EXCLUDE with a host operator (spec/design/builtin-registration.md §7 step 7d, format v87): the
// parts the corpus cannot reach (CLAUDE.md §7) — registration errors the example extensions do not
// provoke, a lossy Consistent the probe must recheck, a file reopened under another registry (the
// backing index records the operator's function: a changed one refuses writes until REINDEX), and
// ALTER COLUMN … TYPE re-resolving the operator. The SQL behavior is
// spec/conformance/suites/query/host_inet_exclude.test and types/host_gist_exclude_jed.test.

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

const zoneComponent = "com.example/zone"

// zoneEnv registers zone (an int64-class type) with `&&` (same tens band; its own commutator, its
// function at fnVersion — 0 leaves the function without a component identity when noID), `<->` (its
// own commutator, not in the opclass), `<<` (no commutator) and a GiST opclass zone_ops listing `&&`
// and the type's `=`, whose Consistent admits every bound (lossy: the probe must recheck).
func zoneEnv(t *testing.T, fnVersion uint32, noID bool) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	if err := b.RegisterType(NewHostIntType("zone", zoneComponent, HostInt64, in, out)); err != nil {
		t.Fatal(err)
	}
	same := NewHostFunction("zone_same", []string{"zone", "zone"}, "boolean",
		func(_ *HostContext, args []Value) (Value, error) {
			return BoolValue(bandFloor(args[0].num) == bandFloor(args[1].num)), nil
		}).WithVolatility(VolatilityImmutable)
	if !noID {
		same = same.WithComponentID(zoneComponent).WithSemanticVersion(fnVersion)
	}
	for _, f := range []*HostFunction{
		same,
		NewHostFunction("zone_dist", []string{"zone", "zone"}, "boolean",
			func(_ *HostContext, args []Value) (Value, error) { return BoolValue(args[0].num != args[1].num), nil }).
			WithVolatility(VolatilityImmutable).WithComponentID(zoneComponent),
		NewHostFunction("zone_below", []string{"zone", "zone"}, "boolean",
			func(_ *HostContext, args []Value) (Value, error) { return BoolValue(args[0].num < args[1].num), nil }).
			WithVolatility(VolatilityImmutable).WithComponentID(zoneComponent),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	for _, o := range []*HostOperator{
		NewHostOperator("&&", "zone_same", "zone", "zone").WithCommutator("&&"),
		NewHostOperator("<->", "zone_dist", "zone", "zone").WithCommutator("<->"),
		NewHostOperator("<<", "zone_below", "zone", "zone"),
	} {
		if err := b.RegisterOperator(o); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.RegisterGistOpclass("zone", &HostGistOpclass{
		Name:       "zone_ops",
		Operators:  []HostGistOperator{{Symbol: "&&", Right: "zone"}, {Symbol: "<<", Right: "zone"}, {Symbol: "=", Right: "zone"}},
		Union:      func(a, c []byte) []byte { return nil },
		LeafKey:    func([]byte) []byte { return nil },
		Consistent: func([]byte, string, Value) bool { return true },
	}); err != nil {
		t.Fatal(err)
	}
	return b.Build()
}

func zoneDB(t *testing.T, env *Environment) *Database {
	t.Helper()
	db, err := CreateMemory(MemoryOptions{Environment: env})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// The probe rechecks every candidate a lossy Consistent admits; the registration rules hold.
func TestHostExcludeRecheckAndRules(t *testing.T) {
	t.Parallel()
	db := zoneDB(t, zoneEnv(t, 1, false))
	defer db.Close()
	wantHostOK(t, db, "CREATE TABLE z (id i64 PRIMARY KEY, v zone, EXCLUDE USING gist (v WITH &&))")
	wantHostOK(t, db, "INSERT INTO z VALUES (1, '12'), (2, '25'), (3, '31'), (4, NULL)")
	wantHostCode(t, db, "INSERT INTO z VALUES (5, '19')", "23P01")
	wantHostOK(t, db, "INSERT INTO z VALUES (5, '40')")
	wantHostCode(t, db, "INSERT INTO z VALUES (6, '55'), (7, '51')", "23P01")
	wantHostCode(t, db, "UPDATE z SET v = '33' WHERE id = 1", "23P01")
	wantHostOK(t, db, "UPDATE z SET v = '18' WHERE id = 1")
	// The type's `=` through the opclass.
	wantHostOK(t, db, "CREATE TABLE e (v zone, EXCLUDE USING gist (v zone_ops WITH =))")
	wantHostOK(t, db, "INSERT INTO e VALUES ('12'), ('13')")
	wantHostCode(t, db, "INSERT INTO e VALUES ('13')", "23P01")
	if got := geoIDs(t, db, "SELECT count(*) FROM e WHERE v = '12'"); !slices.Equal(got, []int64{1}) {
		t.Fatalf("v = 12: %v, want [1]", got)
	}
	// Self-commutative but outside the opclass; listed but not its own commutator; no (zone, zone) form.
	wantHostCode(t, db, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH <->))", "42809")
	wantHostCode(t, db, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH <<))", "42809")
	wantHostCode(t, db, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH ~=))", "42883")
	wantHostCode(t, db, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v other_ops WITH &&))", "42704")

	// A function without a component identity cannot be recorded.
	nid := zoneDB(t, zoneEnv(t, 0, true))
	defer nid.Close()
	wantHostCode(t, nid, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH &&))", "42P17")
	wantHostOK(t, nid, "CREATE TABLE ok (v zone, EXCLUDE USING gist (v WITH =))")
}

// `=` in an opclass is the type's own equality: listed over another right type, or on a type
// without equality, it is 42883.
func TestHostGistOpclassEqualRegistration(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	if err := b.RegisterType(NewHostIntType("q", zoneComponent, HostInt64, in, func(v int64) string { return strconv.FormatInt(v, 10) })); err != nil {
		t.Fatal(err)
	}
	err := b.RegisterGistOpclass("q", &HostGistOpclass{
		Name:       "q_ops",
		Operators:  []HostGistOperator{{Symbol: "=", Right: "i64"}},
		Union:      func(a, c []byte) []byte { return nil },
		Consistent: func([]byte, string, Value) bool { return true },
	})
	if errCodeOf(err) != "42883" {
		t.Fatalf("= over (q, i64): %v, want 42883", err)
	}
}

func createZoneFile(t *testing.T, path string) {
	t.Helper()
	createGeoFile(t, path, zoneEnv(t, 1, false),
		"CREATE TABLE z (id i64 PRIMARY KEY, v zone, EXCLUDE USING gist (v WITH &&))",
		"INSERT INTO z VALUES (1, '12'), (2, '25')")
}

// Reopened under the same registration the constraint holds; under another version of the
// operator's function writes are XX002 while reads and integrityCheck's other parts go on, until
// REINDEX re-records it; with the opclass gone the type is unavailable (XX002 for a write).
func TestHostExcludeReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "exclude_host.jed")
	createZoneFile(t, path)
	db := openGeoFile(t, path, zoneEnv(t, 1, false))
	wantHostCode(t, db, "INSERT INTO z VALUES (3, '17')", "23P01")
	wantHostOK(t, db, "INSERT INTO z VALUES (3, '37')")
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("integrity: findings %+v, skipped %+v", report.Findings, report.Skipped)
	}
	db.Close()

	db = openGeoFile(t, path, zoneEnv(t, 2, false))
	if got := geoIDs(t, db, "SELECT id FROM z ORDER BY id"); !slices.Equal(got, []int64{1, 2, 3}) {
		t.Fatalf("rows %v", got)
	}
	wantHostCode(t, db, "INSERT INTO z VALUES (4, '47')", "XX002")
	wantHostCode(t, db, "UPDATE z SET v = '38' WHERE id = 3", "XX002")
	report, err = db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(report.Skipped, IntegritySkip{Object: "z_v_excl", Reason: IntegritySkipMissingHostFunction}) {
		t.Fatalf("integrity skipped %+v, want z_v_excl missing_host_function", report.Skipped)
	}
	wantHostOK(t, db, "REINDEX INDEX z_v_excl")
	wantHostOK(t, db, "INSERT INTO z VALUES (4, '47')")
	wantHostCode(t, db, "INSERT INTO z VALUES (5, '41')", "23P01")
	db.Close()

	db = openGeoFile(t, path, zoneEnv(t, 2, false))
	wantHostOK(t, db, "INSERT INTO z VALUES (5, '57')")
	db.Close()
	db = openGeoFile(t, path, zoneEnv(t, 1, false))
	wantHostCode(t, db, "INSERT INTO z VALUES (6, '67')", "XX002")
	db.Close()

	// The opclass and operators gone: the type is unavailable for a write (host-types.md §9).
	b := NewEnvironmentBuilder()
	if err := b.RegisterType(NewHostIntType("zone", zoneComponent, HostInt64,
		func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) },
		func(v int64) string { return strconv.FormatInt(v, 10) })); err != nil {
		t.Fatal(err)
	}
	db = openGeoFile(t, path, b.Build())
	defer db.Close()
	if got := geoIDs(t, db, "SELECT id FROM z WHERE id < 3 ORDER BY id"); !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("rows %v", got)
	}
	wantHostCode(t, db, "INSERT INTO z VALUES (6, '67')", "XX002")
}

// ALTER COLUMN … TYPE re-resolves the operator under the new type: an i64 `=` element becomes the
// zone opclass's `=`, recorded and reopened.
func TestHostExcludeRetype(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "exclude_retype.jed")
	createGeoFile(t, path, zoneEnv(t, 1, false),
		"CREATE TABLE z (id i64 PRIMARY KEY, v i64, EXCLUDE USING gist (v WITH =))",
		"INSERT INTO z VALUES (1, 12), (2, 25)",
		"ALTER TABLE z ALTER COLUMN v TYPE zone USING v::text::zone")
	db := openGeoFile(t, path, zoneEnv(t, 1, false))
	defer db.Close()
	wantHostCode(t, db, "INSERT INTO z VALUES (3, '12')", "23P01")
	wantHostOK(t, db, "INSERT INTO z VALUES (3, '13')")
	if got := geoIDs(t, db, "SELECT id FROM z WHERE v = '13'"); !slices.Equal(got, []int64{3}) {
		t.Fatalf("v = 13: %v, want [3]", got)
	}
}
