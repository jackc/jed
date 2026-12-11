package jed

// The integrity check's host surface and cross-core contract (spec/design/integrity-check.md §6): the
// shared damaged fixtures reproduce their expected reports exactly, every golden that opens checks
// clean at both levels, every emitted kind is registered, and the host API behaves (42704, 57014,
// truncation, a check beside an open writer, live-only damage).

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// integrityFixtureRun is one configuration of a fixture's expected reports.
type integrityFixtureRun struct {
	Level       string `json:"level"`
	MaxFindings int    `json:"max_findings"`
	Constraints bool   `json:"constraints"`
	Report      struct {
		Findings []struct {
			Kind     string  `json:"kind"`
			Database string  `json:"database"`
			Object   *string `json:"object"`
			Page     *uint32 `json:"page"`
			Key      *string `json:"key"`
		} `json:"findings"`
		Truncated bool `json:"truncated"`
		Skipped   []struct {
			Object string `json:"object"`
			Reason string `json:"reason"`
		} `json:"skipped"`
		Pages uint64 `json:"pages"`
		Rows  uint64 `json:"rows"`
	} `json:"report"`
}

// integrityContract renders a report's contract part (everything but detail) as JSON-shaped text.
func integrityContract(r IntegrityReport) string {
	type finding struct {
		Kind     string  `json:"kind"`
		Database string  `json:"database"`
		Object   *string `json:"object"`
		Page     *uint32 `json:"page"`
		Key      *string `json:"key"`
	}
	type skip struct {
		Object string `json:"object"`
		Reason string `json:"reason"`
	}
	out := struct {
		Findings  []finding `json:"findings"`
		Truncated bool      `json:"truncated"`
		Skipped   []skip    `json:"skipped"`
		Pages     uint64    `json:"pages"`
		Rows      uint64    `json:"rows"`
	}{Findings: []finding{}, Truncated: r.Truncated, Skipped: []skip{}, Pages: r.Pages, Rows: r.Rows}
	for _, f := range r.Findings {
		g := finding{Kind: string(f.Kind), Database: f.Database, Page: f.Page}
		if f.Object != "" {
			o := f.Object
			g.Object = &o
		}
		if f.Key != nil {
			h := hex.EncodeToString(f.Key)
			g.Key = &h
		}
		out.Findings = append(out.Findings, g)
	}
	for _, s := range r.Skipped {
		out.Skipped = append(out.Skipped, skip{Object: s.Object, Reason: string(s.Reason)})
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return string(b)
}

// openIntegrityCopy opens a copy of the file at src read-only, as the CLI would (§7).
func openIntegrityCopy(t *testing.T, src string, cred *Credential) (*Database, error) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	path := filepath.Join(t.TempDir(), filepath.Base(src))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return Open(path, OpenOptions{ReadOnly: true, Environment: goldenEnv(), Credential: cred, Locking: LockingExclusive})
}

// Open rejects these images, so install each under a live handle to exercise both walks.
func TestIntegrityGistFanout(t *testing.T) {
	dir := specPath(t, "fileformat/fixtures")
	path := filepath.Join(t.TempDir(), "gist.jed")
	install := func(name string) {
		image, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, image, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	install("gist_range_table.jed")
	db, err := Open(path, OpenOptions{ReadOnly: true, Locking: LockingExclusive})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"malformed_gist_empty.jed", "malformed_gist_overfull.jed"} {
		install(name)
		for _, level := range []IntegrityLevel{IntegrityQuick, IntegrityFull} {
			r, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: level})
			if err != nil || !slices.Equal(integrityKinds(r), []IntegrityKind{IntegrityPageCorrupt}) || r.Findings[0].Object != "t_r_gist" {
				t.Fatalf("%s level %d: got %+v, %v", name, level, r.Findings, err)
			}
		}
	}
}

func TestIntegrityFixtures(t *testing.T) {
	dir := specPath(t, "fileformat/integrity")
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no integrity fixtures in %s (%v)", dir, err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var spec struct {
				Fixture string                `json:"fixture"`
				Runs    []integrityFixtureRun `json:"runs"`
			}
			if err := json.Unmarshal(raw, &spec); err != nil {
				t.Fatal(err)
			}
			db, err := openIntegrityCopy(t, filepath.Join(dir, spec.Fixture), nil)
			if err != nil {
				t.Fatalf("open %s: %v", spec.Fixture, err)
			}
			defer db.Close()
			for _, run := range spec.Runs {
				opts := IntegrityCheckOptions{MaxFindings: run.MaxFindings, Constraints: run.Constraints}
				if run.MaxFindings == 0 {
					opts.MaxFindings = Unlimited
				}
				if run.Level == "quick" {
					opts.Level = IntegrityQuick
				}
				got, err := db.IntegrityCheck(context.Background(), "main", opts)
				if err != nil {
					t.Fatalf("%s/%d: %v", run.Level, run.MaxFindings, err)
				}
				var want IntegrityReport
				want.Truncated, want.Pages, want.Rows = run.Report.Truncated, run.Report.Pages, run.Report.Rows
				for _, f := range run.Report.Findings {
					g := IntegrityFinding{Kind: IntegrityKind(f.Kind), Database: f.Database, Page: f.Page}
					if f.Object != nil {
						g.Object = *f.Object
					}
					if f.Key != nil {
						g.Key, _ = hex.DecodeString(*f.Key)
					}
					want.Findings = append(want.Findings, g)
				}
				for _, s := range run.Report.Skipped {
					want.Skipped = append(want.Skipped, IntegritySkip{Object: s.Object, Reason: IntegritySkipReason(s.Reason)})
				}
				if g, w := integrityContract(got), integrityContract(want); g != w {
					t.Errorf("%s/%d:\n got: %s\nwant: %s", run.Level, run.MaxFindings, g, w)
				}
			}
		})
	}
}

// integrityGoldenSkips is the full-level (constraints on) skip list of each golden that has one under
// goldenEnv (Unicode and time-zone data, no host functions; §3.5): geo_hash is not registered, stored
// text this binary cannot parse, and an index ordered for a collation version other than the loaded
// one (its agreement is skipped rather than reported as missing entries). Tables walk in name order;
// constraint skips follow every table's index skips.
var integrityGoldenSkips = map[string][]IntegritySkip{
	"collation_skew_corrupt.jed": {{Object: "t_name_idx", Reason: IntegritySkipMissingLoadedData}},
	"hostfunc_index_table.jed":   {{Object: "t_geo_idx", Reason: IntegritySkipMissingHostFunction}},
	// Opened without the layouts extension: icase's custom key is unknown (host-types.md §2.3).
	"host_layouts_table.jed": {{Object: "s_v", Reason: IntegritySkipMissingHostType}},
	// The constraint stage: a CHECK calling the unregistered geo_hash skips, though its table is empty
	// (decided before rows).
	"hostfunc_check_table.jed": {{Object: "t_a_check1", Reason: IntegritySkipMissingHostFunction}},
	// The column stage: the domain small's check calls the unregistered geo_hash (builtin-registration.md
	// §7 step 7a); the stored generated column g is read as stored.
	"hostfunc_generated_table.jed": {{Object: "t.b", Reason: IntegritySkipMissingHostFunction}},
	// Generic host functions recorded by their slots (§7 step 7b), none registered.
	"hostfunc_generic_index_table.jed": {
		{Object: "t_gen_idx", Reason: IntegritySkipMissingHostFunction},
		{Object: "t_mix_idx", Reason: IntegritySkipMissingHostFunction},
	},
	"unparsable_definitions.jed": {
		{Object: "e_r_excl", Reason: IntegritySkipUnparsableDefinition},
		{Object: "p_future_idx", Reason: IntegritySkipUnparsableDefinition},
		{Object: "x_future_idx", Reason: IntegritySkipUnparsableDefinition},
		// The constraint stage, after every table's indexes: a CHECK whose text does not parse, and
		// an exclusion whose backing index's predicate does not.
		{Object: "c_v_check", Reason: IntegritySkipUnparsableDefinition},
		{Object: "e_r_excl", Reason: IntegritySkipUnparsableDefinition},
	},
}

// Every golden that opens checks clean at both levels, skipping only what integrityGoldenSkips lists.
// The goldens the existing tests reject (malformed_*, the cow_* files no
// generation of which opens) fail to open here too and are skipped.
func TestIntegrityGoldensClean(t *testing.T) {
	dir := specPath(t, "fileformat/fixtures")
	files, err := filepath.Glob(filepath.Join(dir, "*.jed"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no goldens in %s (%v)", dir, err)
	}
	var skipped []string
	checked := 0
	for _, file := range files {
		name := filepath.Base(file)
		// The malformed_* goldens are deliberately damaged (each must report a finding instead).
		damaged := strings.HasPrefix(name, "malformed_")
		// host_inet_table needs the inet extension (an import cycle from this package);
		// TestHostInetGoldenRead checks it clean under that environment, host_gin_table likewise
		// (TestHostGinGoldenRead), and host_exclude_table likewise (TestHostExcludeGoldenRead).
		if name == "host_inet_table.jed" || name == "host_exclude_table.jed" || name == "host_gin_table.jed" {
			continue
		}
		var cred *Credential
		if strings.HasPrefix(name, "encrypted_") {
			cred = encGoldenKey()
		}
		db, err := openIntegrityCopy(t, file, cred)
		if err != nil {
			skipped = append(skipped, name)
			continue
		}
		for _, level := range []IntegrityLevel{IntegrityQuick, IntegrityFull} {
			// The full run also re-checks constraints (§6): a valid golden satisfies them all.
			report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Level: level, MaxFindings: Unlimited, Constraints: level == IntegrityFull})
			if err != nil {
				t.Errorf("%s (level %d): %v", name, level, err)
			} else if damaged {
				if report.OK() {
					t.Errorf("%s (level %d): a malformed golden checks clean", name, level)
				}
			} else {
				var want []IntegritySkip
				if level == IntegrityFull {
					want = integrityGoldenSkips[name]
				}
				if !report.OK() || len(report.Skipped)+len(want) > 0 && !slices.Equal(report.Skipped, want) {
					t.Errorf("%s (level %d): %+v skipped %+v", name, level, report.Findings, report.Skipped)
				}
			}
		}
		checked++
		db.Close()
	}
	for _, name := range skipped {
		if !strings.HasPrefix(name, "malformed_") && !strings.HasPrefix(name, "cow_") {
			t.Errorf("golden %s did not open", name)
		}
	}
	if checked < 80 {
		t.Errorf("only %d goldens checked", checked)
	}
	t.Logf("checked %d goldens; did not open: %v", checked, skipped)
}

// Every kind and skip reason the check emits is registered (spec/integrity/findings.toml), and every
// registered kind the check can emit in this slice is one of the generated constants.
func TestIntegrityKindsRegistered(t *testing.T) {
	var text string
	for _, file := range []string{"integrity.go", "integrity_constraints.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text += string(src)
	}
	consts := map[string]string{
		string(IntegrityMetaInvalid): "IntegrityMetaInvalid", string(IntegrityManifestPageMismatch): "IntegrityManifestPageMismatch",
		string(IntegrityCatalogPageCorrupt): "IntegrityCatalogPageCorrupt", string(IntegrityCatalogMismatch): "IntegrityCatalogMismatch",
		string(IntegritySequenceOutOfRange): "IntegritySequenceOutOfRange", string(IntegrityPageOutOfRange): "IntegrityPageOutOfRange",
		string(IntegrityPageReachedTwice): "IntegrityPageReachedTwice", string(IntegrityPageCorrupt): "IntegrityPageCorrupt",
		string(IntegrityPageTypeWrong): "IntegrityPageTypeWrong", string(IntegrityTreeDepthUneven): "IntegrityTreeDepthUneven",
		string(IntegrityKeysUnordered): "IntegrityKeysUnordered", string(IntegritySeparatorViolation): "IntegritySeparatorViolation",
		string(IntegrityLeafNotCanonical):    "IntegrityLeafNotCanonical",
		string(IntegrityRowKeyNotPrimaryKey): "IntegrityRowKeyNotPrimaryKey", string(IntegrityValueUndecodable): "IntegrityValueUndecodable",
		string(IntegrityOverflowChainCorrupt): "IntegrityOverflowChainCorrupt", string(IntegrityRowCountMismatch): "IntegrityRowCountMismatch",
		string(IntegrityLiveCountMismatch): "IntegrityLiveCountMismatch", string(IntegrityFreeListCorrupt): "IntegrityFreeListCorrupt",
		string(IntegrityFreePageOutOfRange): "IntegrityFreePageOutOfRange", string(IntegrityFreePageDuplicate): "IntegrityFreePageDuplicate",
		string(IntegrityFreePageLive): "IntegrityFreePageLive", string(IntegrityFreePageManifestDependency): "IntegrityFreePageManifestDependency",
		string(IntegrityIndexEntryMissing): "IntegrityIndexEntryMissing", string(IntegrityIndexEntryCountMismatch): "IntegrityIndexEntryCountMismatch",
		string(IntegrityIndexEntryError): "IntegrityIndexEntryError", string(IntegrityGistBoundsViolation): "IntegrityGistBoundsViolation",
		string(IntegrityNotNullViolation): "IntegrityNotNullViolation", string(IntegrityTypmodViolation): "IntegrityTypmodViolation",
		string(IntegrityCheckViolation): "IntegrityCheckViolation", string(IntegrityCheckError): "IntegrityCheckError",
		string(IntegrityUniqueViolation): "IntegrityUniqueViolation", string(IntegrityForeignKeyViolation): "IntegrityForeignKeyViolation",
		string(IntegrityKeyBlockMismatch): "IntegrityKeyBlockMismatch", string(IntegrityDomainViolation): "IntegrityDomainViolation",
		string(IntegrityDomainCheckError): "IntegrityDomainCheckError", string(IntegrityExclusionViolation): "IntegrityExclusionViolation",
		string(IntegritySkipTableUnreadable): "IntegritySkipTableUnreadable", string(IntegritySkipIndexUnreadable): "IntegritySkipIndexUnreadable",
		string(IntegritySkipUnparsableDefinition): "IntegritySkipUnparsableDefinition",
		string(IntegritySkipMissingHostFunction):  "IntegritySkipMissingHostFunction",
		string(IntegritySkipMissingHostType):      "IntegritySkipMissingHostType",
		string(IntegritySkipMissingLoadedData):    "IntegritySkipMissingLoadedData",
	}
	for value, ident := range consts {
		if !strings.Contains(text, ident) {
			t.Errorf("integrity.go does not emit %s", ident)
		}
		if !slices.Contains(integrityFindingKinds, IntegrityKind(value)) && !slices.Contains(integritySkipReasons, IntegritySkipReason(value)) {
			t.Errorf("%s (%q) is not registered", ident, value)
		}
	}
	// No kind or reason is spelled as a literal: every one goes through a generated constant.
	var names []string
	for _, k := range integrityFindingKinds {
		names = append(names, string(k))
	}
	for _, r := range integritySkipReasons {
		names = append(names, string(r))
	}
	for _, kind := range names {
		if strings.Contains(text, `"`+kind+`"`) {
			t.Errorf("integrity.go spells %q as a literal", kind)
		}
	}
	// Every Integrity* identifier integrity.go references is one checked above (or the API).
	api := map[string]bool{
		"Integrity": true, "IntegrityLevel": true, "IntegrityFull": true, "IntegrityQuick": true, "Unlimited": true,
		"IntegrityCheckOptions": true, "IntegrityFinding": true, "IntegritySkip": true, "IntegrityReport": true, "IntegrityCheck": true,
		"IntegrityKind": true, "IntegritySkipReason": true,
	}
	known := map[string]bool{}
	for _, ident := range consts {
		known[ident] = true
	}
	var unknown []string
	for _, word := range strings.FieldsFunc(text, func(r rune) bool {
		return !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	}) {
		if strings.HasPrefix(word, "Integrity") && !api[word] && !known[word] && !slices.Contains(unknown, word) {
			unknown = append(unknown, word)
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		t.Errorf("integrity.go references unchecked identifiers %v", unknown)
	}
}

// integrityTestDB creates a file database with a table and an index spanning several pages.
func integrityTestDB(t *testing.T) (*Database, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "check.jed")
	db, err := Create(path, CreateOptions{PageSize: 512, Open: OpenOptions{SkipFsync: true, Locking: LockingExclusive}})
	if err != nil {
		t.Fatal(err)
	}
	s := mustSession(db, SessionOptions{})
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, v i32, note text)",
		"CREATE INDEX t_v ON t (v)",
		"INSERT INTO t SELECT g, g % 7, repeat('x', g % 50) FROM generate_series(1, 300) g",
	} {
		if _, err := s.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return db, path
}

func integrityCode(err error) string {
	var ee *EngineError
	if errors.As(err, &ee) {
		return ee.Code()
	}
	return ""
}

func TestIntegrityHostSurface(t *testing.T) {
	db, _ := integrityTestDB(t)
	defer db.Close()
	ctx := context.Background()

	report, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
	if err != nil || !report.OK() {
		t.Fatalf("clean check: %v %+v", err, report.Findings)
	}
	if report.Rows != 300 || report.Pages == 0 {
		t.Errorf("counters: pages %d rows %d", report.Pages, report.Rows)
	}

	for _, name := range []string{"nope", "temp", "MAIN"} {
		if _, err := db.IntegrityCheck(ctx, name, IntegrityCheckOptions{}); integrityCode(err) != "42704" {
			t.Errorf("%s: want 42704, got %v", name, err)
		}
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := db.IntegrityCheck(canceled, "main", IntegrityCheckOptions{}); integrityCode(err) != "57014" {
		t.Errorf("canceled: want 57014, got %v", err)
	}

	// A check beside an open write transaction neither waits for it nor sees its writes.
	w := db.writeSession()
	if _, err := w.Exec(ctx, "INSERT INTO t VALUES (1000, 1, 'pending')"); err != nil {
		t.Fatal(err)
	}
	report, err = db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
	if err != nil || !report.OK() || report.Rows != 300 {
		t.Fatalf("beside a writer: %v %d %+v", err, report.Rows, report.Findings)
	}
	if err := w.commitBlock(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	report, err = db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{Level: IntegrityQuick})
	if err != nil || !report.OK() || report.Rows != 301 {
		t.Fatalf("after the commit: %v %d %+v", err, report.Rows, report.Findings)
	}

	// An in-memory attachment checks too.
	if err := db.Attach(context.Background(), "scratch", AttachMemory(), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	s := mustSession(db, SessionOptions{})
	if _, err := s.Exec(ctx, "CREATE TABLE scratch.u (id i64 PRIMARY KEY, v text)"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, "INSERT INTO scratch.u SELECT g, repeat('y', 40) FROM generate_series(1, 100) g"); err != nil {
		t.Fatal(err)
	}
	report, err = db.IntegrityCheck(ctx, "scratch", IntegrityCheckOptions{})
	if err != nil || !report.OK() || report.Rows != 100 {
		t.Fatalf("in-memory attachment: %v %d %+v", err, report.Rows, report.Findings)
	}
}

func TestIntegrityInMemory(t *testing.T) {
	db := newInMemoryWithPageSize(512, NewEnvironment())
	ctx := context.Background()
	report, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
	if err != nil || !report.OK() {
		t.Fatalf("empty: %v %+v", err, report.Findings)
	}
	s := mustSession(db, SessionOptions{})
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, v i32)",
		"CREATE INDEX t_v ON t (v)",
		"INSERT INTO t SELECT g, g % 5 FROM generate_series(1, 400) g",
		"DELETE FROM t WHERE id % 3 = 0",
	} {
		if _, err := s.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	report, err = db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
	if err != nil || !report.OK() || report.Rows != 267 {
		t.Fatalf("in memory: %v %d %+v", err, report.Rows, report.Findings)
	}
}

// damagePage flips one byte of page in the file at path, under the open handle.
func damagePage(t *testing.T, path string, pageSize int, page uint32, offset int) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	at := int64(page)*int64(pageSize) + int64(offset)
	b := make([]byte, 1)
	if _, err := f.ReadAt(b, at); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x01
	if _, err := f.WriteAt(b, at); err != nil {
		t.Fatal(err)
	}
}

func integrityKinds(r IntegrityReport) []IntegrityKind {
	var out []IntegrityKind
	for _, f := range r.Findings {
		out = append(out, f.Kind)
	}
	return out
}

// Damage after open that only a live handle sees (fresh = false kinds, §4): the selected meta slot,
// a page the commit manifest lists, the catalog. Also max_findings truncation.
func TestIntegrityLiveDamage(t *testing.T) {
	ctx := context.Background()

	t.Run("meta", func(t *testing.T) {
		db, path := integrityTestDB(t)
		defer db.Close()
		pin, err := db.core.integrityPin(ctx, "main", nil)
		if err != nil {
			t.Fatal(err)
		}
		slot := uint32(2)
		for s := uint32(0); s < 2; s++ {
			if string(pin.slotRaw[s]) == string(pin.metaRaw) {
				slot = s
			}
		}
		pin.release()
		damagePage(t, path, 512, slot, 100)
		report, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Findings) == 0 || report.Findings[0].Kind != IntegrityMetaInvalid || *report.Findings[0].Page != slot {
			t.Fatalf("want meta_invalid at slot %d, got %+v", slot, report.Findings)
		}
	})

	t.Run("manifest and catalog", func(t *testing.T) {
		db, path := integrityTestDB(t)
		defer db.Close()
		pin, err := db.core.integrityPin(ctx, "main", nil)
		if err != nil {
			t.Fatal(err)
		}
		catalog := pin.gen.meta.rootPage
		pin.release()
		// The catalog root is rewritten by every commit, so the last commit's manifest lists it.
		damagePage(t, path, 512, catalog, 40)
		report, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
		if err != nil {
			t.Fatal(err)
		}
		kinds := integrityKinds(report)
		if len(kinds) < 2 || kinds[0] != IntegrityManifestPageMismatch || kinds[1] != IntegrityCatalogPageCorrupt {
			t.Fatalf("want manifest_page_mismatch then catalog_page_corrupt, got %v", kinds)
		}
		if *report.Findings[1].Page != catalog {
			t.Errorf("catalog_page_corrupt names page %d, want %d", *report.Findings[1].Page, catalog)
		}
	})

	t.Run("leaf and truncation", func(t *testing.T) {
		db, path := integrityTestDB(t)
		defer db.Close()
		table := db.core.roots.Load().committed.stores["t"]
		root := table.treeRoot()
		if root == nil || len(root.children) < 3 {
			t.Fatal("the table needs an interior root over several leaves")
		}
		var leaves []uint32
		for _, c := range root.children {
			leaves = append(leaves, c.ref().page)
		}
		// One more commit, which rewrites only the last leaf and the root, so the leaves damaged
		// below are not in the generation's manifest. Two damaged leaves: two page_corrupt
		// findings, then a table_unreadable skip of the index.
		if _, err := mustSession(db, SessionOptions{}).Exec(ctx, "INSERT INTO t VALUES (100000, 1, 'last')"); err != nil {
			t.Fatal(err)
		}
		damagePage(t, path, 512, leaves[0], 511)
		damagePage(t, path, 512, leaves[1], 511)
		report, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
		if err != nil {
			t.Fatal(err)
		}
		kinds := integrityKinds(report)
		if !slices.Equal(kinds, []IntegrityKind{IntegrityPageCorrupt, IntegrityPageCorrupt}) || len(report.Skipped) != 1 ||
			report.Skipped[0].Reason != IntegritySkipTableUnreadable {
			t.Fatalf("got %v %+v", kinds, report.Skipped)
		}
		one, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{MaxFindings: 1})
		if err != nil {
			t.Fatal(err)
		}
		if !one.Truncated || len(one.Findings) != 1 || one.Findings[0].Kind != IntegrityPageCorrupt || one.OK() {
			t.Fatalf("truncated: %+v", one)
		}
		if one.Pages >= report.Pages || one.Rows >= report.Rows {
			t.Errorf("a truncated report counts what it reached: %d/%d pages, %d/%d rows", one.Pages, report.Pages, one.Rows, report.Rows)
		}
	})
}

// A page at depth integrityMaxTreeDepth or deeper is reached (counted) and then reported page_corrupt
// without being read; a page already reached is page_reached_twice first (§5.2).
func TestIntegrityDepthCap(t *testing.T) {
	db, _ := integrityTestDB(t)
	defer db.Close()
	pin, err := db.core.integrityPin(context.Background(), "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.release()
	k := newIntegrityChecker(context.Background(), "main", IntegrityCheckOptions{MaxFindings: Unlimited}, pin.snap, pin.paging, pin.remap, pin.gen)
	k.report.Findings = []IntegrityFinding{}
	root := pin.snap.stores["t"].treeRoot().ref()
	w := &integrityTree{k: k, object: "t", colTypes: pin.snap.stores["t"].colTypes, table: pin.snap.tables["t"], leafDepth: -1, readable: true}
	if err := w.visit(root, integrityMaxTreeDepth, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.visit(root, integrityMaxTreeDepth, nil, nil); err != nil {
		t.Fatal(err)
	}
	kinds := integrityKinds(k.report)
	if !slices.Equal(kinds, []IntegrityKind{IntegrityPageCorrupt, IntegrityPageReachedTwice}) || w.readable || k.reachedN != 1 || k.report.Rows != 0 {
		t.Fatalf("got %v readable %v reached %d rows %d", kinds, w.readable, k.reachedN, k.report.Rows)
	}
	g := &integrityGist{k: k, object: "g", leafDepth: -1, readable: true}
	other := root
	other.page = root.page + 1
	if err := g.visit(other, integrityMaxTreeDepth+3, nil); err != nil {
		t.Fatal(err)
	}
	if last := k.report.Findings[len(k.report.Findings)-1]; last.Kind != IntegrityPageCorrupt || g.readable || k.reachedN != 2 {
		t.Fatalf("GiST: got %+v readable %v reached %d", last, g.readable, k.reachedN)
	}
}

// The environment decides the definition skips (§3.5): an index pinning a host function is skipped
// missing_host_function when the function is not registered, and checked when it is registered at the
// pinned component and version; an index pinning time-zone data is skipped missing_loaded_data when
// that data is not loaded. Both goldens' tables are empty, so the skips are decided before any row.
// (unparsable_definition is covered by integrityGoldenSkips.)
func TestIntegrityEnvironmentSkips(t *testing.T) {
	dir := specPath(t, "fileformat/fixtures")
	check := func(file string, env *Environment) IntegrityReport {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), file)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		db, err := Open(path, OpenOptions{ReadOnly: true, Environment: env, Locking: LockingExclusive})
		if err != nil {
			t.Fatalf("open %s: %v", file, err)
		}
		defer db.Close()
		report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{MaxFindings: Unlimited})
		if err != nil {
			t.Fatalf("check %s: %v", file, err)
		}
		if !report.OK() {
			t.Fatalf("%s: findings %+v", file, report.Findings)
		}
		return report
	}
	skips := func(r IntegrityReport) []IntegritySkip { return r.Skipped }
	if got := skips(check("hostfunc_index_table.jed", NewEnvironment())); !slices.Equal(got, []IntegritySkip{{Object: "t_geo_idx", Reason: IntegritySkipMissingHostFunction}}) {
		t.Errorf("hostfunc without geo_hash: skipped %+v", got)
	}
	if got := skips(check("hostfunc_index_table.jed", envWith(t, geoHash("com.example/geo_hash", 1)))); len(got) != 0 {
		t.Errorf("hostfunc with geo_hash: skipped %+v", got)
	}
	if got := skips(check("hostfunc_index_table.jed", envWith(t, geoHash("com.example/geo_hash", 2)))); !slices.Equal(got, []IntegritySkip{{Object: "t_geo_idx", Reason: IntegritySkipMissingHostFunction}}) {
		t.Errorf("hostfunc with geo_hash at another version: skipped %+v", got)
	}
	// A generic function's dependency matches by its slots (builtin-registration.md §7 step 7b).
	gens := func(mixVersion uint32) *Environment {
		return envWith(t, genHash(genComponent, 1), genFirst(genComponent, 1), genMix(mixVersion))
	}
	if got := skips(check("hostfunc_generic_index_table.jed", gens(1))); len(got) != 0 {
		t.Errorf("generic hostfunc registered: skipped %+v", got)
	}
	if got := skips(check("hostfunc_generic_index_table.jed", gens(2))); !slices.Equal(got, []IntegritySkip{{Object: "t_mix_idx", Reason: IntegritySkipMissingHostFunction}}) {
		t.Errorf("generic hostfunc with gen_mix at another version: skipped %+v", got)
	}
	if got := skips(check("timezone_index_table.jed", testEnv("unicode"))); !slices.Equal(got, []IntegritySkip{{Object: "t_zone_idx", Reason: IntegritySkipMissingLoadedData}}) {
		t.Errorf("timezone without tz data: skipped %+v", got)
	}
	if got := skips(check("timezone_index_table.jed", goldenEnv())); len(got) != 0 {
		t.Errorf("timezone with tz data: skipped %+v", got)
	}
}

// A live database with every index kind several pages deep — expression, partial, multi-column GIN
// over an array and a jsonb, a multi-column GiST (scalar + range) behind a partial EXCLUDE — checks
// clean under full: each row's write-path entries are found through each index's own lookup.
func TestIntegrityEveryIndexKindClean(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kinds.jed")
	db, err := Create(path, CreateOptions{PageSize: 512, Open: OpenOptions{SkipFsync: true, Locking: LockingExclusive}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, v i32, tags i32[], doc jsonb, room i32, during i32range)",
		"CREATE INDEX t_expr ON t ((v * 2 + 1) DESC, lower('X' || v::text))",
		"CREATE INDEX t_part ON t (v) WHERE v % 3 = 0",
		"CREATE INDEX t_gin ON t USING gin (tags, doc)",
		"ALTER TABLE t ADD CONSTRAINT t_excl EXCLUDE USING gist (room WITH =, during WITH &&) WHERE (v IS NOT NULL)",
		"INSERT INTO t SELECT g, CASE WHEN g % 11 = 0 THEN NULL ELSE g % 17 END, ARRAY[g % 5, g % 7, NULL], " +
			"jsonb_build_object('k', g % 4, 'a', jsonb_build_array(g, 'x')), g % 9, " +
			"CASE WHEN g % 13 = 0 THEN NULL WHEN g % 10 = 0 THEN 'empty'::i32range ELSE i32range(g * 10, g * 10 + 5) END " +
			"FROM (SELECT g::i32 AS g FROM generate_series(1, 400) g) s",
		"DELETE FROM t WHERE id % 29 = 0",
		"UPDATE t SET v = v + 1, tags = tags || id, during = NULL WHERE id % 7 = 0",
	} {
		if _, err := s.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{MaxFindings: Unlimited})
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("findings %+v skipped %+v", report.Findings, report.Skipped)
	}
}

// Every unique index's entries split into key prefix and storage key, whatever its element types —
// scalars, DESC/NULLS FIRST orders, a collated text key, and the range, array and composite container
// keys — so the uniqueness pass reads each entry's key prefix exactly (§3.4). A valid database then
// checks clean with constraints on.
func TestIntegrityUniqueEntrySplit(t *testing.T) {
	db := memDBIn(goldenEnv())
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	for _, sql := range []string{
		"CREATE TYPE pair AS (a text, b i32)",
		`CREATE TABLE u (id i32 PRIMARY KEY, r i32range, a text[], c pair, d decimal, x text COLLATE "unicode", n numrange, ts timestamp)`,
		"CREATE UNIQUE INDEX u_r ON u (r DESC NULLS FIRST)",
		"CREATE UNIQUE INDEX u_a ON u (a)",
		"CREATE UNIQUE INDEX u_c ON u (c DESC)",
		"CREATE UNIQUE INDEX u_dx ON u (d, x DESC)",
		"CREATE UNIQUE INDEX u_n ON u (n, ts)",
		"CREATE UNIQUE INDEX u_expr ON u ((d * 2))",
		`INSERT INTO u SELECT g, int4range(g, g + g % 3 + 1), ARRAY['x' || g, NULL, ''], ROW('s' || g, CASE WHEN g % 2 = 0 THEN g END)::pair,
		    g * 1.25 - 40, 'é' || g, numrange(g * 0.5, NULL), '2026-01-01'::timestamp + g * interval '1 hour'
		 FROM generate_series(1, 60) g`,
		"INSERT INTO u (id) VALUES (100), (101)",
	} {
		mustExec(t, s, sql)
	}
	pin, err := db.core.integrityPin(context.Background(), "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.release()
	k := newIntegrityChecker(context.Background(), "main", IntegrityCheckOptions{}, pin.snap, pin.paging, pin.remap, pin.gen)
	table, store := pin.snap.tables["u"], pin.snap.stores["u"]
	for i := range table.Indexes {
		def := &table.Indexes[i]
		types, collated, reason, err := k.uniqueEntrySlots(table, store, def)
		if err != nil || reason != "" {
			t.Fatalf("%s: %v %q", def.Name, err, reason)
		}
		var root pageRef
		if r := pin.snap.indexStores[def.Name].treeRoot(); r != nil {
			root = r.ref()
		}
		entries := 0
		err = k.scanRows(root, nil, 0, func(entry []byte, _ storedRow) error {
			entries++
			n, _, ok := splitUniqueEntry(entry, def, types, collated)
			if !ok {
				t.Fatalf("%s: entry %x does not split", def.Name, entry)
			}
			if _, found, err := store.Get(entry[n:]); err != nil || !found {
				t.Fatalf("%s: entry %x splits at %d into no row's key (%v)", def.Name, entry, n, err)
			}
			return nil
		})
		if err != nil || entries != 62 {
			t.Fatalf("%s: %d entries, %v", def.Name, entries, err)
		}
	}
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Constraints: true, MaxFindings: Unlimited})
	if err != nil || !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("%v: %+v", err, report)
	}
}

// The live check's stamp window (manifest-crc32.md §2.1): a relaxed batch's cumulative manifest lists
// pages stamped by each of its commits, and the floor is the other meta slot. Moving that slot's txid
// up past the batch's first commit — a valid meta, untouched pages and entries — leaves a page that
// commit wrote outside the window, which only the stamp can report.
func TestIntegrityLiveStampWindow(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "window.jed")
	db := relaxedDB(t, path, 512, false)
	defer db.Close()
	mustExecDB(t, db, "CREATE TABLE a (id i32 PRIMARY KEY)")
	mustExecDB(t, db, "CREATE TABLE b (id i32 PRIMARY KEY)")
	floor := metaTxidAt(t, path, 1)
	mustExecDB(t, db, "INSERT INTO a VALUES (1)")
	first := db.txid() // a's leaf carries this commit's stamp and is listed by every later meta
	mustExecDB(t, db, "INSERT INTO b VALUES (1)")
	if report, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{}); err != nil || !report.OK() {
		t.Fatalf("the batch should check clean: %+v %v", report, err)
	}
	if first <= floor {
		t.Fatalf("the batch's first commit %d is not past the floor %d", first, floor)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	slot := make([]byte, 512)
	if _, err := f.ReadAt(slot, 512); err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint64(slot[12:20]) != floor {
		t.Fatal("slot 1 should hold the floor")
	}
	binary.BigEndian.PutUint64(slot[12:20], first)
	binary.BigEndian.PutUint32(slot[32:36], metaCRC(slot))
	if _, err := f.WriteAt(slot, 512); err != nil {
		t.Fatal(err)
	}
	f.Close()
	report, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if kinds := integrityKinds(report); len(kinds) == 0 || kinds[0] != IntegrityManifestPageMismatch {
		t.Fatalf("want manifest_page_mismatch from the stamp, got %v", kinds)
	}
}

// Every commit to an in-memory attachment advances its version (integrity-check.md §2), so a commit
// that lands between the check's pin and its capture is seen and the check pins again. The version is
// observable as the meta txid of the attachment's serialized image.
func TestIntegrityInMemoryAttachmentCommitsAdvanceItsVersion(t *testing.T) {
	ctx := context.Background()
	db, err := CreateMemory(MemoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Attach(ctx, "m", AttachMemory(), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	txidOf := func() uint64 {
		image, err := db.Serialize(ctx, "m")
		if err != nil {
			t.Fatal(err)
		}
		return binary.BigEndian.Uint64(image[12:20])
	}
	s := mustSession(db, SessionOptions{})
	exec := func(sql string) {
		t.Helper()
		if _, err := s.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	before := txidOf()
	exec("CREATE TABLE m.t (id i32 PRIMARY KEY, v i32)")
	exec("INSERT INTO m.t SELECT g, g FROM generate_series(1, 50) g")
	exec("UPDATE m.t SET v = v + 1 WHERE id % 2 = 0")
	if got := txidOf(); got != before+3 {
		t.Fatalf("txid %d after three commits, want %d", got, before+3)
	}
	r, err := db.IntegrityCheck(ctx, "m", IntegrityCheckOptions{Level: IntegrityFull, MaxFindings: Unlimited, Constraints: true})
	if err != nil || !r.OK() || r.Rows != 50 {
		t.Fatalf("check: %v %d %+v", err, r.Rows, r.Findings)
	}
	// A commit to main alone leaves the attachment's version where it was.
	exec("CREATE TABLE t (id i32 PRIMARY KEY)")
	if got := txidOf(); got != before+3 {
		t.Fatalf("txid %d after a main commit, want %d", got, before+3)
	}
}

// A key-block copy planted at rest under a running owner is key_block_mismatch (integrity-check.md
// §3.1); a credential change is not.
func TestIntegrityKeyBlockAlteredUnderALiveOwner(t *testing.T) {
	const keyPage = 4096
	ctx := context.Background()
	dir := t.TempDir()
	create := func(path string, key byte) *Database {
		t.Helper()
		db, err := Create(path, CreateOptions{PageSize: keyPage, Open: OpenOptions{SkipFsync: true, Credential: KeyCredential(filledKey(key))}})
		if err != nil {
			t.Fatalf("create encrypted db: %v", err)
		}
		return db
	}
	path := filepath.Join(dir, "integrity_key_block.jed")
	db := create(path, 1)
	defer db.Close()
	s := mustSession(db, SessionOptions{})
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY, v i32, note text)",
		"CREATE INDEX t_v ON t (v)",
		"INSERT INTO t SELECT g, g % 7, repeat('n', g % 300) FROM generate_series(1, 200) g",
		"CREATE SEQUENCE s",
	} {
		if _, err := s.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	check := func() IntegrityReport {
		t.Helper()
		r, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := check(); !r.OK() {
		t.Fatalf("fresh: %+v", r.Findings)
	}
	if err := db.ChangeCredential(ctx, "main", KeyCredential(filledKey(2)), Argon2Params{}); err != nil {
		t.Fatal(err)
	}
	if r := check(); !r.OK() {
		t.Fatalf("after a credential change: %+v", r.Findings)
	}

	// Another file's key blocks: generation 1, and generation 3 after two changes.
	page := func(image []byte, n int) []byte {
		return append([]byte(nil), image[n*keyPage:(n+1)*keyPage]...)
	}
	readFile := func(p string) []byte {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	otherPath := filepath.Join(dir, "integrity_key_block_other.jed")
	other := create(otherPath, 3)
	gen1 := page(readFile(otherPath), 2)
	for _, k := range []byte{4, 5} {
		if err := other.ChangeCredential(ctx, "main", KeyCredential(filledKey(k)), Argon2Params{}); err != nil {
			t.Fatal(err)
		}
	}
	gen3 := page(readFile(otherPath), 2)
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}

	original := readFile(path)
	type found struct {
		kind IntegrityKind
		page uint32
	}
	findings := func(p2, p3 []byte) []found {
		t.Helper()
		image := append([]byte(nil), original...)
		copy(image[2*keyPage:3*keyPage], p2)
		copy(image[3*keyPage:4*keyPage], p3)
		if err := os.WriteFile(path, image, 0o644); err != nil {
			t.Fatal(err)
		}
		out := []found{}
		for _, f := range check().Findings {
			g := found{kind: f.Kind}
			if f.Page != nil {
				g.page = *f.Page
			}
			out = append(out, g)
		}
		return out
	}
	want := func(name string, got []found, w ...found) {
		t.Helper()
		if w == nil {
			w = []found{}
		}
		if !slices.Equal(got, w) {
			t.Errorf("%s: got %+v, want %+v", name, got, w)
		}
	}
	held := page(original, 2)
	// Both copies replaced: the selected copy (page 2 on a tie) is not the held one.
	want("both replaced", findings(gen1, gen1), found{IntegrityKeyBlockMismatch, 2})
	// A newer valid copy at page 3 is the one open would select.
	want("newer at page 3", findings(held, gen3), found{IntegrityKeyBlockMismatch, 3})
	// Two copies of one generation that differ: no copy can be selected.
	twin := append([]byte(nil), held...)
	twin[40] ^= 1 // inside the KDF salt
	binary.BigEndian.PutUint32(twin[124:128], crc32IEEE(twin[:124]))
	want("twins", findings(held, twin), found{IntegrityKeyBlockMismatch, 2})
	// An older or damaged unselected copy is no finding: the held copy is still selected.
	damaged := append([]byte(nil), held...)
	damaged[0] ^= 1
	want("damaged unselected", findings(held, damaged))
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := check(); !r.OK() {
		t.Fatalf("restored: %+v", r.Findings)
	}
}
