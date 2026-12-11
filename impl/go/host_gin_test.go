package jed

// Host GIN opclasses (spec/design/builtin-registration.md §7 step 7e, format v88): the parts the
// corpus cannot reach (CLAUDE.md §7) — registration errors the example extensions do not provoke, a
// parameter query, the everything mode, long terms cut at 128 bytes, and a file reopened under
// another registry (the index records its opclass: a changed one is skipped by reads and refuses
// writes until REINDEX). The SQL behavior is spec/conformance/suites/types/host_gin_opclass_jed.test.

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const tagzComponent = "com.example/tagz"

// tagzEnv registers tagz (varbytes; space-separated words) with `@>` (every word), `&&` (a shared
// word) and `~~~` (always true), and a GIN opclass tagz_ops at opclassVersion listing all three: `@>`
// all, `&&` any, `~~~` everything. withOpclass false registers the type and operators only.
func tagzEnv(t *testing.T, opclassVersion uint32, withOpclass bool) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	tagz := NewHostType("tagz", tagzComponent, func(s string) ([]byte, error) { return []byte(s), nil },
		func(body []byte) string { return string(body) })
	if err := b.RegisterType(tagz); err != nil {
		t.Fatal(err)
	}
	words := func(v Value) []string { return strings.Fields(string(v.HostBody())) }
	fns := []*HostFunction{
		NewHostFunction("tagz_all", []string{"tagz", "tagz"}, "boolean", func(_ *HostContext, args []Value) (Value, error) {
			a := words(args[0])
			for _, w := range words(args[1]) {
				if !slices.Contains(a, w) {
					return BoolValue(false), nil
				}
			}
			return BoolValue(true), nil
		}),
		NewHostFunction("tagz_any", []string{"tagz", "tagz"}, "boolean", func(_ *HostContext, args []Value) (Value, error) {
			a := words(args[0])
			for _, w := range words(args[1]) {
				if slices.Contains(a, w) {
					return BoolValue(true), nil
				}
			}
			return BoolValue(false), nil
		}),
		NewHostFunction("tagz_true", []string{"tagz", "tagz"}, "boolean", func(_ *HostContext, args []Value) (Value, error) {
			return BoolValue(true), nil
		}),
	}
	for _, f := range fns {
		if err := b.RegisterFunction(f.WithVolatility(VolatilityImmutable).WithComponentID(tagzComponent)); err != nil {
			t.Fatal(err)
		}
	}
	for _, o := range []*HostOperator{
		NewHostOperator("@>", "tagz_all", "tagz", "tagz"),
		NewHostOperator("&&", "tagz_any", "tagz", "tagz").WithCommutator("&&"),
		NewHostOperator("~~~", "tagz_true", "tagz", "tagz"),
	} {
		if err := b.RegisterOperator(o); err != nil {
			t.Fatal(err)
		}
	}
	if withOpclass {
		split := func(body []byte) [][]byte { return bytes.Fields(body) }
		if err := b.RegisterGinOpclass("tagz", &HostGinOpclass{
			Name:         "tagz_ops",
			Operators:    []HostGistOperator{{Symbol: "@>", Right: "tagz"}, {Symbol: "&&", Right: "tagz"}, {Symbol: "~~~", Right: "tagz"}},
			ExtractValue: split,
			ExtractQuery: func(symbol string, q Value) ([][]byte, GinSearchMode) {
				switch symbol {
				case "@>":
					return split(q.HostBody()), GinSearchAll
				case "&&":
					return split(q.HostBody()), GinSearchAny
				}
				return nil, GinSearchEverything
			},
			Version: opclassVersion,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return b.Build()
}

func TestHostGinOpclassRegistration(t *testing.T) {
	t.Parallel()
	base := func() *EnvironmentBuilder {
		b := NewEnvironmentBuilder()
		if err := b.RegisterType(NewHostType("tg", "com.example/tg", func(s string) ([]byte, error) { return []byte(s), nil },
			func(body []byte) string { return string(body) })); err != nil {
			t.Fatal(err)
		}
		if err := b.RegisterType(NewHostFloatType("fz", "com.example/fz", HostFloat64, func(string) (float64, error) { return 0, nil }, func(float64) string { return "" })); err != nil {
			t.Fatal(err)
		}
		return b
	}
	ok := func([]byte) [][]byte { return nil }
	q := func(string, Value) ([][]byte, GinSearchMode) { return nil, GinSearchAny }
	for _, c := range []struct {
		name, typ, code string
		op              *HostGinOpclass
	}{
		{"unknown type", "nope", "42704", &HostGinOpclass{Name: "x", ExtractValue: ok, ExtractQuery: q}},
		{"empty name", "tg", "42602", &HostGinOpclass{ExtractValue: ok, ExtractQuery: q}},
		{"no routines", "tg", "22023", &HostGinOpclass{Name: "x", ExtractValue: ok}},
		{"unregistered operator", "tg", "42883", &HostGinOpclass{Name: "x", ExtractValue: ok, ExtractQuery: q, Operators: []HostGistOperator{{Symbol: "@>", Right: "tg"}}}},
		{"float class", "fz", "0A000", &HostGinOpclass{Name: "x", ExtractValue: ok, ExtractQuery: q}},
	} {
		err := base().RegisterGinOpclass(c.typ, c.op)
		if got := errCodeOf(err); got != c.code {
			t.Errorf("%s: %v, want %s", c.name, err, c.code)
		}
	}
	b := base()
	if err := b.RegisterGinOpclass("tg", &HostGinOpclass{Name: "x", ExtractValue: ok, ExtractQuery: q}); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterGinOpclass("tg", &HostGinOpclass{Name: "y", ExtractValue: ok, ExtractQuery: q}); errCodeOf(err) != "42710" {
		t.Errorf("duplicate: %v, want 42710", err)
	}
}

// A parameter query reads the index; the everything mode reads every row; a term past 128 bytes is
// cut, so two long words sharing their first 128 bytes share a term and the recheck tells them apart.
func TestHostGinOpclassQueries(t *testing.T) {
	t.Parallel()
	db, err := CreateMemory(MemoryOptions{Environment: tagzEnv(t, 0, true)})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	long := strings.Repeat("k", 130)
	wantHostOK(t, db, "CREATE TABLE g (id i64 PRIMARY KEY, v tagz)")
	wantHostOK(t, db, "INSERT INTO g VALUES (1, 'a b'), (2, 'b c'), (3, NULL), (4, '"+long+"x'), (5, '"+long+"y')")
	wantHostOK(t, db, "INSERT INTO g SELECT g, ('f' || g::text)::text::tagz FROM generate_series(10, 300) AS s(g)")
	wantHostOK(t, db, "CREATE INDEX g_v ON g USING gin (v)")
	out, err := queryOutcome(db, "SELECT id FROM g WHERE v @> $1::tagz ORDER BY id", []Value{TextValue("b")})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Rows) != 2 || out.Rows[0][0].num != 1 || out.Rows[1][0].num != 2 {
		t.Fatalf("param rows %v", out.Rows)
	}
	plan, err := queryOutcome(db, "EXPLAIN SELECT id FROM g WHERE v @> $1::tagz", []Value{TextValue("b")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(planText(plan), "GIN bound: using g_v") {
		t.Fatalf("param plan %v", plan.Rows)
	}
	if got := geoIDs(t, db, "SELECT id FROM g WHERE v ~~~ 'z' AND id < 10 ORDER BY id"); !slices.Equal(got, []int64{1, 2, 4, 5}) {
		t.Fatalf("everything rows %v", got)
	}
	if got := geoIDs(t, db, "SELECT id FROM g WHERE v && '"+long+"y' ORDER BY id"); !slices.Equal(got, []int64{5}) {
		t.Fatalf("long-term rows %v", got)
	}
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("integrity: findings %+v, skipped %+v", report.Findings, report.Skipped)
	}
}

// Reopened under another opclass version the index is skipped by reads (the rows stay right) and
// refuses writes (XX002) until REINDEX re-records it; with no opclass at all a write is XX002 too.
func TestHostGinOpclassReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gin_host.jed")
	createGeoFile(t, path, tagzEnv(t, 1, true),
		"CREATE TABLE g (id i64 PRIMARY KEY, v tagz)",
		"INSERT INTO g VALUES (1, 'a b'), (2, 'b c')",
		"CREATE INDEX g_v ON g USING gin (v tagz_ops)")
	db := openGeoFile(t, path, tagzEnv(t, 1, true))
	wantHostOK(t, db, "INSERT INTO g VALUES (3, 'c d')")
	db.Close()

	db = openGeoFile(t, path, tagzEnv(t, 2, true))
	if got := geoIDs(t, db, "SELECT id FROM g WHERE v && 'c' ORDER BY id"); !slices.Equal(got, []int64{2, 3}) {
		t.Fatalf("stale rows %v", got)
	}
	plan, err := queryOutcome(db, "EXPLAIN SELECT id FROM g WHERE v && 'c'", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(planText(plan), "GIN bound") {
		t.Fatalf("a stale index was read: %v", plan.Rows)
	}
	wantHostCode(t, db, "INSERT INTO g VALUES (4, 'e')", "XX002")
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(report.Skipped, IntegritySkip{Object: "g_v", Reason: IntegritySkipMissingHostType}) {
		t.Fatalf("integrity skipped %+v, want g_v missing_host_type", report.Skipped)
	}
	wantHostOK(t, db, "REINDEX INDEX g_v")
	wantHostOK(t, db, "INSERT INTO g VALUES (4, 'e c')")
	if got := geoIDs(t, db, "SELECT id FROM g WHERE v && 'c' ORDER BY id"); !slices.Equal(got, []int64{2, 3, 4}) {
		t.Fatalf("rebuilt rows %v", got)
	}
	db.Close()

	db = openGeoFile(t, path, tagzEnv(t, 2, false))
	defer db.Close()
	if got := geoIDs(t, db, "SELECT id FROM g WHERE v && 'e' ORDER BY id"); !slices.Equal(got, []int64{4}) {
		t.Fatalf("rows without the opclass %v", got)
	}
	wantHostCode(t, db, "INSERT INTO g VALUES (5, 'f')", "XX002")
}

// planText joins an EXPLAIN outcome's rows.
func planText(out outcome) string {
	var sb strings.Builder
	for _, r := range out.Rows {
		for _, v := range r {
			sb.WriteString(v.String())
			sb.WriteByte(' ')
		}
	}
	return sb.String()
}
