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
	key := func(k []byte) int64 { return int64(binary.BigEndian.Uint64(k) ^ (1 << 63)) }
	if err := b.RegisterGistOpclass("band", &HostGistOpclass{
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
	}); err != nil {
		t.Fatal(err)
	}
	return b.Build()
}

func bandFloor(v int64) int64 {
	q := v / 10
	if v%10 < 0 {
		q--
	}
	return q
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
