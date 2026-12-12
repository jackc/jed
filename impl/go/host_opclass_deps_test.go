package jed

// Host GiST opclass dependencies (spec/design/builtin-registration.md §7 step 7c, format v86): the
// parts the corpus cannot reach (CLAUDE.md §7) — a file reopened under another registry. A GiST index
// keying an integer-class type's opclass records the opclass's name, component and version; the same
// registration reads and writes through it, while another name, component or version makes the index
// stale: reads skip it (same rows, a full scan), a write that maintains it is XX002, integrityCheck
// skips it, and REINDEX rebuilds it under the current routines and records them. The SQL behavior is
// spec/conformance/suites/types/host_int_gist_opclass_jed.test.

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const bandComponent = "com.example/band"

// bandEnv registers band (an int64-class type, component bandComponent v1) with the operator
// `band ~= i64` (floor(v / 10) = q) and its GiST opclass name at opComponent/opVersion ("" and 0: the
// type's own identity).
func bandEnv(t *testing.T, name, opComponent string, opVersion uint32) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	in := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	out := func(v int64) string { return strconv.FormatInt(v, 10) }
	if err := b.RegisterType(NewHostIntType("band", bandComponent, HostInt64, in, out)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(NewHostFunction("band_has", []string{"band", "i64"}, "boolean",
		func(_ *HostContext, args []Value) (Value, error) {
			return BoolValue(bandFloor(args[0].num) == args[1].num), nil
		}).WithVolatility(VolatilityImmutable).WithComponentID(bandComponent)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterOperator(NewHostOperator("~=", "band_has", "band", "i64")); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterGistOpclass("band", bandClass(name, opComponent, opVersion)); err != nil {
		t.Fatal(err)
	}
	return b.Build()
}

func bandClass(name, opComponent string, opVersion uint32) *HostGistOpclass {
	key := func(k []byte) int64 { return int64(binary.BigEndian.Uint64(k) ^ (1 << 63)) }
	return &HostGistOpclass{
		Name:      name,
		Operators: []HostGistOperator{{Symbol: "~=", Right: "i64"}},
		LeafKey:   func(k []byte) []byte { return append(slices.Clone(k), k...) },
		Union: func(a, c []byte) []byte {
			lo, hi := a[:8], a[8:]
			if string(c[:8]) < string(lo) {
				lo = c[:8]
			}
			if string(c[8:]) > string(hi) {
				hi = c[8:]
			}
			return append(slices.Clone(lo), hi...)
		},
		Consistent: func(bound []byte, _ string, q Value) bool {
			return bandFloor(key(bound[:8])) <= q.num && q.num <= bandFloor(key(bound[8:]))
		},
		ComponentID: opComponent,
		Version:     opVersion,
	}
}

func bandFloor(v int64) int64 {
	q := v / 10
	if v%10 < 0 {
		q--
	}
	return q
}

func TestNamedGistRegistration(t *testing.T) {
	b := NewEnvironmentBuilder()
	if err := b.RegisterType(NewHostType("tile", "test/tile", func(s string) ([]byte, error) {
		return []byte(s), nil
	}, func(v []byte) string { return string(v) })); err != nil {
		t.Fatal(err)
	}
	op := HostGistOpclass{
		Name: "tile_ops", Union: func(_, _ []byte) []byte { return nil },
		Consistent: func([]byte, string, Value) bool { return true },
	}
	check := func(err error, code string) {
		t.Helper()
		if err == nil || errCodeOf(err) != code {
			t.Fatalf("got %v, want %s", err, code)
		}
	}
	check(b.RegisterNamedGistOpclass("tile", &op), "42704")
	if err := b.RegisterGistOpclass("tile", &op); err != nil {
		t.Fatal(err)
	}
	check(b.RegisterNamedGistOpclass("tile", &op), "42710")
	op.Name = "tile_alt"
	check(b.Component("other", func(b *EnvironmentBuilder) error {
		return b.RegisterNamedGistOpclass("tile", &op)
	}), "42501")
	if err := b.RegisterNamedGistOpclass("tile", &op); err != nil {
		t.Fatal(err)
	}
	check(b.Build().ToBuilder().RegisterNamedGistOpclass("tile", &op), "42710")
}

// A default selected implicitly is still pinned to its name across a registry change.
func TestNamedGistDefaultChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "default.jed")
	createBandFile(t, path)
	replacement := bandEnv(t, "new_ops", "", 0)
	db := openGeoFile(t, path, replacement)
	wantHostCode(t, db, "REINDEX INDEX b_v", "42704")
	db.Close()

	b := replacement.ToBuilder()
	if err := b.RegisterNamedGistOpclass("band", bandClass("band_ops", "", 0)); err != nil {
		t.Fatal(err)
	}
	db = openGeoFile(t, path, b.Build())
	if plan := bandPlan(t, db, bandQuery); !strings.Contains(plan, "using b_v") {
		t.Fatalf("existing index lost its class: %s", plan)
	}
	wantHostOK(t, db, "REINDEX INDEX b_v")
	db.Close()

	db = openGeoFile(t, path, bandEnv(t, "band_ops", "", 0))
	defer db.Close()
	if plan := bandPlan(t, db, bandQuery); !strings.Contains(plan, "using b_v") {
		t.Fatalf("REINDEX changed the class: %s", plan)
	}
}

// A class may change version or disappear on reopen.
func TestNamedGistReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "classes.jed")
	base := bandEnv(t, "band_ops", "", 0)
	withEQ := func(version uint32, supportsEQ bool) *Environment {
		b := base.ToBuilder()
		op := HostGistOpclass{
			Name: "band_eq", Version: version,
			Union:      func(_, _ []byte) []byte { return nil },
			Consistent: func([]byte, string, Value) bool { return true },
		}
		if supportsEQ {
			op.Operators = []HostGistOperator{{Symbol: "=", Right: "band"}}
		}
		if err := b.RegisterNamedGistOpclass("band", &op); err != nil {
			t.Fatal(err)
		}
		return b.Build().ToBuilder().Build()
	}
	env := withEQ(1, true)
	createGeoFile(t, path, env,
		"CREATE TABLE b (id i64 PRIMARY KEY, v band)",
		"INSERT INTO b SELECT i, i::text::band FROM generate_series(1,300) s(i)",
		"CREATE INDEX eq ON b USING gist (v band_eq)",
		"CREATE INDEX bands ON b USING gist (v)",
		"CREATE TABLE empty_t (n i32, v band)",
		"CREATE INDEX both ON empty_t USING gist (v, n, v band_eq)",
		"CREATE TABLE e (n i32, v band, CONSTRAINT ex EXCLUDE USING gist (n WITH =, v band_eq WITH =))")
	const sql = "SELECT id FROM b WHERE v = '12'::band"
	db := openGeoFile(t, path, base)
	if strings.Contains(bandPlan(t, db, sql), "GiST") || !strings.Contains(bandPlan(t, db, bandQuery), "using bands") {
		t.Fatal("only the index whose class is missing should be skipped")
	}
	if ids := geoIDs(t, db, sql); !slices.Equal(ids, []int64{12}) {
		t.Fatal(ids)
	}
	wantHostCode(t, db, "INSERT INTO b VALUES (301,'12')", "XX002")
	wantHostCode(t, db, "REINDEX INDEX both", "42704")
	wantHostCode(t, db, "ALTER TABLE empty_t ALTER COLUMN n TYPE i64", "42704")
	db.Close()

	db = openGeoFile(t, path, withEQ(2, false))
	wantHostCode(t, db, "REINDEX INDEX ex", "42809")
	wantHostCode(t, db, "ALTER TABLE e ALTER COLUMN n TYPE i64", "42809")
	db.Close()

	db = openGeoFile(t, path, withEQ(2, true))
	if strings.Contains(bandPlan(t, db, sql), "GiST") {
		t.Fatal("read stale named class")
	}
	wantHostOK(t, db, "REINDEX INDEX eq")
	wantHostOK(t, db, "REINDEX INDEX both")
	wantHostOK(t, db, "REINDEX INDEX ex")
	db.Close()

	db = openGeoFile(t, path, withEQ(2, true))
	defer db.Close()
	if !strings.Contains(bandPlan(t, db, sql), "using eq") {
		t.Fatal("rebuild did not preserve the selected class")
	}
	wantHostOK(t, db, "INSERT INTO b VALUES (301,'12')")
	wantHostOK(t, db, "INSERT INTO empty_t VALUES (1,'10')")
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
	if err != nil || !report.OK() || len(report.Skipped) > 0 {
		t.Fatalf("integrity: %+v, %v", report, err)
	}
}

// No table column has type band. Opening and copying its index must work even
// when the host function which produced the bounds is no longer available.
func TestFunctionalGistReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "functional.jed")
	env := func(version uint32) *Environment {
		b := bandEnv(t, "band_ops", "", 0).ToBuilder()
		if err := b.RegisterNamedGistOpclass("band", bandClass("project_ops", "", 0)); err != nil {
			t.Fatal(err)
		}
		if version != 0 {
			project := NewHostFunction("project", []string{"i64"}, "band",
				func(_ *HostContext, args []Value) (Value, error) {
					return HostIntValue("band", args[0].num+int64(version-1)*10), nil
				}).WithComponentID(bandComponent).WithVolatility(VolatilityImmutable).WithSemanticVersion(version)
			if err := b.RegisterFunction(project); err != nil {
				t.Fatal(err)
			}
		}
		return b.Build()
	}
	createGeoFile(t, path, env(1),
		"CREATE TABLE b (id i64 PRIMARY KEY)",
		"INSERT INTO b SELECT i FROM generate_series(1,300) s(i)",
		"CREATE INDEX projected ON b USING gist (project(id) project_ops)")
	const sql = "SELECT id FROM b WHERE project(id) ~= 1 ORDER BY id"
	db := openGeoFile(t, path, NewEnvironment())
	if got := geoIDs(t, db, "SELECT id FROM b WHERE id = 12"); !slices.Equal(got, []int64{12}) {
		t.Fatal(got)
	}
	wantHostOK(t, db, "CREATE TABLE unrelated (id i32)")
	db.Close()

	db = openGeoFile(t, path, env(0))
	wantHostCode(t, db, "INSERT INTO b VALUES (301)", "42883")
	wantHostCode(t, db, "REINDEX INDEX projected", "42883")
	db.Close()

	db = openGeoFile(t, path, env(2))
	if plan := bandPlan(t, db, sql); strings.Contains(plan, "GiST") {
		t.Fatalf("read stale bounds: %s", plan)
	}
	want := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9}
	if got := geoIDs(t, db, sql); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	wantHostCode(t, db, "INSERT INTO b VALUES (301)", "XX002")
	wantHostOK(t, db, "REINDEX INDEX projected")
	db.Close()

	db = openGeoFile(t, path, env(2))
	defer db.Close()
	if plan := bandPlan(t, db, sql); !strings.Contains(plan, "using projected") {
		t.Fatalf("skipped rebuilt index: %s", plan)
	}
	if got := geoIDs(t, db, sql); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	wantHostOK(t, db, "INSERT INTO b VALUES (301)")
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
	if err != nil || !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("integrity: %+v, %v", report, err)
	}
}

// A zero version omits the registration. Only the variable-width type can
// opt out of comparison, so its expression keys require host GiST bounds.
func labelEnv(t *testing.T, fixed bool, typ, fn, class uint32, tz bool) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	if tz {
		b = testEnv("tz").ToBuilder()
	}
	if typ == 0 {
		return b.Build()
	}
	input := func(s string) ([]byte, error) { return []byte(s), nil }
	output := func(v []byte) string { return string(v) }
	label := NewHostType("label", "test/label", input, output).NotComparable()
	if fixed {
		label = NewHostBytesType("label", "test/label", 1, input, output)
	}
	if err := b.RegisterType(label.WithVersion(typ)); err != nil {
		t.Fatal(err)
	}
	if fn != 0 {
		f := NewHostFunction("as_label", []string{"text"}, "label", func(_ *HostContext, a []Value) (Value, error) {
			return label.Value([]byte(a[0].String())), nil
		}).WithComponentID("test/as_label").WithVolatility(VolatilityImmutable).WithSemanticVersion(fn)
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	if class != 0 {
		err := b.RegisterGistOpclass("label", &HostGistOpclass{
			Name: "label_ops", Version: class,
			Union:      func(_, _ []byte) []byte { return nil },
			Consistent: func([]byte, string, Value) bool { return true },
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.Build()
}

func TestGistExpressionDependencies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dependencies.jed")
	original := labelEnv(t, false, 1, 1, 1, true)
	createGeoFile(t, path, original,
		"CREATE TABLE t(id i32 PRIMARY KEY, raw text, stamp timestamptz)",
		"INSERT INTO t SELECT i,i::text,NULL FROM generate_series(1,30) i",
		"CREATE INDEX projected ON t USING gist(id,as_label(raw),as_label(raw) label_ops) WHERE raw IS NOT NULL AND (stamp AT TIME ZONE 'America/New_York') IS NULL")
	check := func(db *Database, skips ...IntegritySkip) {
		t.Helper()
		r, err := db.IntegrityCheck(t.Context(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
		if err != nil || !r.OK() || !slices.Equal(r.Skipped, skips) {
			t.Fatalf("integrity: %+v, %v, want skips %v", r, err, skips)
		}
	}
	db := openGeoFile(t, path, original)
	check(db)
	db.Close()
	cases, err := os.ReadFile("../../spec/conformance/storage/gist_dependencies.tsv")
	if err != nil {
		t.Fatal(err)
	}
	const insert = "INSERT INTO t VALUES (31,'31',NULL)"
	for _, line := range strings.Split(string(cases), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		t.Log(line)
		var typ, fn, class uint32
		var tz bool
		var reason IntegritySkipReason
		var code string
		if _, err := fmt.Sscan(line, &typ, &fn, &class, &tz, &reason, &code); err != nil {
			t.Fatal(err)
		}
		db := openGeoFile(t, path, labelEnv(t, false, typ, fn, class, tz))
		if got := geoIDs(t, db, "SELECT count(*) FROM t"); !slices.Equal(got, []int64{30}) {
			t.Fatal(got)
		}
		check(db, IntegritySkip{Object: "projected", Reason: reason})
		wantHostCode(t, db, insert, code)
		db.Close()
	}
	current := labelEnv(t, false, 1, 2, 2, true)
	db = openGeoFile(t, path, current)
	wantHostOK(t, db, "REINDEX INDEX projected")
	wantHostOK(t, db, "UPDATE t SET raw=NULL WHERE id=2")
	wantHostOK(t, db, "DELETE FROM t WHERE id=3")
	wantHostOK(t, db, insert)
	check(db)
	db.Close()
	db = openGeoFile(t, path, current)
	check(db)
	wantHostOK(t, db, "DROP INDEX projected")
	db.Close()
	db = openGeoFile(t, path, NewEnvironment())
	defer db.Close()
	wantHostOK(t, db, "INSERT INTO t VALUES (32,'32',NULL)")
	check(db)
}

func TestGistClassIsPartOfTypeIdentity(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "labels.jed")
		original := labelEnv(t, fixed, 1, 1, 0, false)
		createGeoFile(t, path, original,
			"CREATE TABLE t(raw text, k label GENERATED ALWAYS AS (as_label(raw)) STORED)",
			"INSERT INTO t(raw) VALUES ('a')")
		db := openGeoFile(t, path, labelEnv(t, fixed, 1, 1, 1, false))
		wantHostCode(t, db, "SELECT k FROM t", "XX002")
		wantHostCode(t, db, "CREATE INDEX labels ON t USING gist(k)", "XX002")
		db.Close()
		db = openGeoFile(t, path, original)
		wantHostOK(t, db, "SELECT k FROM t")
		db.Close()
	}
}

// createBandFile writes a table b over band with a GiST index b_v, rows 1–3 and filler 100 … 399.
func createBandFile(t *testing.T, path string) {
	t.Helper()
	createGeoFile(t, path, bandEnv(t, "band_ops", "", 0),
		"CREATE TABLE b (id i64 PRIMARY KEY, v band)",
		"INSERT INTO b VALUES (1, '12'), (2, '-3'), (3, '19')",
		"INSERT INTO b SELECT i, (i * 7)::text::band FROM generate_series(100, 399) AS s(i)",
		"CREATE INDEX b_v ON b USING gist (v)")
}

// bandPlan is EXPLAIN's text for sql.
func bandPlan(t *testing.T, db *Database, sql string) string {
	t.Helper()
	out, err := queryOutcome(db, "EXPLAIN "+sql, nil)
	if err != nil {
		t.Fatalf("EXPLAIN %q: %v", sql, err)
	}
	var sb strings.Builder
	for _, r := range out.Rows {
		for _, v := range r {
			sb.WriteString(v.String() + " ")
		}
	}
	return sb.String()
}

const bandQuery = "SELECT id FROM b WHERE v ~= 1 ORDER BY id"

func TestHostOpclassDepsReopenMatching(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "opclass_match.jed")
	createBandFile(t, path)
	// The type's own identity, spelled out, is the same recorded opclass.
	db := openGeoFile(t, path, bandEnv(t, "band_ops", bandComponent, 0))
	defer db.Close()
	if plan := bandPlan(t, db, bandQuery); !strings.Contains(plan, "GiST bound: using b_v") {
		t.Fatalf("plan %q does not read b_v", plan)
	}
	wantHostOK(t, db, "INSERT INTO b VALUES (4, '15')")
	if got := geoIDs(t, db, bandQuery); !slices.Equal(got, []int64{1, 3, 4}) {
		t.Fatalf("v ~= 1: %v, want [1 3 4]", got)
	}
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("integrity: findings %+v, skipped %+v", report.Findings, report.Skipped)
	}
}

func TestHostOpclassDepsReopenStale(t *testing.T) {
	t.Parallel()
	for name, env := range map[string]func(t *testing.T) *Environment{
		"version":   func(t *testing.T) *Environment { return bandEnv(t, "band_ops", "", 2) },
		"component": func(t *testing.T) *Environment { return bandEnv(t, "band_ops", "org.other/band", 0) },
		"name":      func(t *testing.T) *Environment { return bandEnv(t, "band_ops2", "", 0) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "opclass_stale.jed")
			createBandFile(t, path)
			db := openGeoFile(t, path, env(t))
			defer db.Close()
			// Reads skip the stale index and answer the same rows.
			if plan := bandPlan(t, db, bandQuery); strings.Contains(plan, "GiST") {
				t.Fatalf("plan %q reads the stale index", plan)
			}
			if got := geoIDs(t, db, bandQuery); !slices.Equal(got, []int64{1, 3}) {
				t.Fatalf("v ~= 1: %v, want [1 3]", got)
			}
			// Every write that maintains it is refused.
			wantHostCode(t, db, "INSERT INTO b VALUES (4, '15')", "XX002")
			wantHostCode(t, db, "UPDATE b SET v = '16' WHERE id = 1", "XX002")
			wantHostCode(t, db, "DELETE FROM b WHERE id = 1", "XX002")
			report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(report.Skipped, IntegritySkip{Object: "b_v", Reason: IntegritySkipMissingHostType}) {
				t.Fatalf("integrity skipped %+v, want b_v missing_host_type", report.Skipped)
			}
		})
	}
}

// REINDEX rebuilds the index under the current opclass and records it, after which the old
// registration is the stale one.
func TestHostOpclassDepsRebuild(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "opclass_rebuild.jed")
	createBandFile(t, path)
	db := openGeoFile(t, path, bandEnv(t, "band_ops", "", 2))
	wantHostOK(t, db, "REINDEX INDEX b_v")
	wantHostOK(t, db, "INSERT INTO b VALUES (4, '15')")
	if plan := bandPlan(t, db, bandQuery); !strings.Contains(plan, "GiST bound: using b_v") {
		t.Fatalf("plan %q does not read the rebuilt b_v", plan)
	}
	db.Close()
	db = openGeoFile(t, path, bandEnv(t, "band_ops", "", 2))
	wantHostOK(t, db, "INSERT INTO b VALUES (5, '11')")
	if got := geoIDs(t, db, bandQuery); !slices.Equal(got, []int64{1, 3, 4, 5}) {
		t.Fatalf("v ~= 1: %v, want [1 3 4 5]", got)
	}
	db.Close()
	db = openGeoFile(t, path, bandEnv(t, "band_ops", "", 0))
	defer db.Close()
	wantHostCode(t, db, "INSERT INTO b VALUES (6, '1')", "XX002")
}

// A bool-class type may register an opclass too: its routines see the one key byte.
func TestHostOpclassBoolClass(t *testing.T) {
	t.Parallel()
	b := NewEnvironmentBuilder()
	in := func(s string) (bool, error) { return strconv.ParseBool(s) }
	if err := b.RegisterType(NewHostBoolType("yes", "com.example/yes", in, strconv.FormatBool)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(NewHostFunction("yes_is", []string{"yes", "boolean"}, "boolean",
		func(_ *HostContext, args []Value) (Value, error) {
			return BoolValue(args[0].boolVal() == args[1].boolVal()), nil
		}).WithVolatility(VolatilityImmutable).WithComponentID("com.example/yes")); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterOperator(NewHostOperator("~=", "yes_is", "yes", "boolean")); err != nil {
		t.Fatal(err)
	}
	var seen [][]byte
	if err := b.RegisterGistOpclass("yes", &HostGistOpclass{
		Name:      "yes_ops",
		Operators: []HostGistOperator{{Symbol: "~=", Right: "boolean"}},
		// A bound is a bitset of the values under it: bit k for the key byte k (0 false, 1 true).
		LeafKey: func(k []byte) []byte { seen = append(seen, slices.Clone(k)); return []byte{1 << (k[0] & 1)} },
		Union:   func(a, c []byte) []byte { return []byte{a[0] | c[0]} },
		Consistent: func(bound []byte, _ string, q Value) bool {
			bit := byte(1)
			if q.boolVal() {
				bit = 2
			}
			return bound[0]&bit != 0
		},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "opclass_bool.jed")
	createGeoFile(t, path, b.Build(),
		"CREATE TABLE y (id i64 PRIMARY KEY, v yes)",
		"INSERT INTO y VALUES (1, 'true'), (2, 'false'), (3, 'true')",
		"CREATE INDEX y_v ON y USING gist (v)")
	db := openGeoFile(t, path, b.Build())
	defer db.Close()
	if got := geoIDs(t, db, "SELECT id FROM y WHERE v ~= true ORDER BY id"); !slices.Equal(got, []int64{1, 3}) {
		t.Fatalf("v ~= true: %v, want [1 3]", got)
	}
	if len(seen) == 0 {
		t.Fatal("leaf_key never called")
	}
	for _, k := range seen {
		if len(k) != 1 || k[0] > 1 {
			t.Fatalf("leaf_key saw %x, want one key byte 0 or 1", k)
		}
	}
}
