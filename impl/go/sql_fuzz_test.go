package jed

// Coverage-guided fuzzing of SQL text (spec/design/conformance.md §9). Two targets:
//
//   - FuzzSQLParse feeds arbitrary text to the parser.
//   - FuzzSQLScript runs a script — statements separated by NUL bytes — against a fresh in-memory
//     database through the parser, planner and executor, then checks the database's storage and
//     declared constraints with the integrity check.
//
// The oracle is intrinsic, so no second engine is needed: the engine must never panic or hang, every
// error it returns must be a structured *EngineError whose SQLSTATE is in the registry
// (spec/errors/registry.toml) and is not an internal one (class XX), and every statement that
// succeeded must leave storage and constraints intact. Each statement runs under a cost ceiling and a
// query-memory limit, so a script's work is bounded (CLAUDE.md §13).
//
// Seeds. A plain `go test` (and so `mise run ci`) runs only the few seeds below plus any crash input
// recorded under testdata/fuzz/<target>/. With JED_FUZZ_CORPUS=1, which `mise run fuzz:sql` sets, each
// target also seeds from the conformance corpus: every statement for FuzzSQLParse, and each corpus
// file's statement sequence (cut to fuzzScriptMaxStatements) for FuzzSQLScript. A crash the fuzzer
// finds is reduced to a corpus `.test` entry and fixed in every core.

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const (
	// fuzzScriptMaxStatements bounds the statements one FuzzSQLScript input runs.
	fuzzScriptMaxStatements = 48
	// fuzzMaxCost is each statement's cost ceiling (54P01 beyond it).
	fuzzMaxCost = 200_000
	// fuzzMaxQueryMemory is each statement's query-memory limit in bytes (54P05/54P06 beyond it).
	fuzzMaxQueryMemory = 16 << 20
	// fuzzMaxScalarBytes bounds one value (54000 beyond it).
	fuzzMaxScalarBytes = 1 << 20
	// fuzzMaxSQLLength bounds one statement's text (54000 beyond it).
	fuzzMaxSQLLength = 1 << 16
)

// fuzzSeedScripts are the seeds a plain `go test` runs: small scripts over the shapes the corpus
// seeds widen.
var fuzzSeedScripts = []string{
	"SELECT 1",
	"CREATE TABLE t (id i32 PRIMARY KEY, v text, n numeric(6,2) CHECK (n > 0))\x00" +
		"INSERT INTO t VALUES (1, 'a', 1.5), (2, NULL, 2)\x00" +
		"CREATE INDEX t_v ON t (v)\x00" +
		"UPDATE t SET v = v || 'x' WHERE id > 1\x00" +
		"SELECT v, count(*) FROM t GROUP BY v ORDER BY v",
	"CREATE TABLE p (id serial PRIMARY KEY, tags text[], r i32range)\x00" +
		"INSERT INTO p (tags, r) VALUES (ARRAY['a', 'b'], '[1,5)')\x00" +
		"CREATE VIEW pv AS SELECT id, tags FROM p WHERE id > 0\x00" +
		"INSERT INTO pv (id, tags) VALUES (1, NULL) ON CONFLICT (id) DO UPDATE SET tags = excluded.tags\x00" +
		"SELECT * FROM pv",
	"WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 5) SELECT sum(n) FROM r",
	"SELECT jsonb_build_object('a', 1) -> 'a', '{1,2}'::i32[] @> '{1}', 'abc' ~ 'b+'",
}

func FuzzSQLParse(f *testing.F) {
	for _, script := range fuzzSeedScripts {
		for _, stmt := range strings.Split(script, "\x00") {
			f.Add(stmt)
		}
	}
	if os.Getenv("JED_FUZZ_CORPUS") != "" {
		for _, file := range fuzzCorpusScripts(f) {
			for _, stmt := range file {
				f.Add(stmt)
			}
		}
	}
	f.Fuzz(func(t *testing.T, sql string) {
		if len(sql) > fuzzMaxSQLLength {
			return
		}
		_, err := parseSQL(sql)
		if err != nil {
			checkFuzzError(t, sql, err)
		}
	})
}

func FuzzSQLScript(f *testing.F) {
	for _, script := range fuzzSeedScripts {
		f.Add(script)
	}
	if os.Getenv("JED_FUZZ_CORPUS") != "" {
		for _, file := range fuzzCorpusScripts(f) {
			if len(file) > fuzzScriptMaxStatements {
				file = file[:fuzzScriptMaxStatements]
			}
			f.Add(strings.Join(file, "\x00"))
		}
	}
	f.Fuzz(func(t *testing.T, script string) {
		runFuzzScript(t, script)
	})
}

// runFuzzScript runs script's NUL-separated statements on a fresh in-memory database under the fuzz
// limits, failing t on a panic (by not recovering it), an unstructured or internal error, or an
// integrity finding afterwards.
func runFuzzScript(t *testing.T, script string) {
	stmts := strings.Split(script, "\x00")
	if len(stmts) > fuzzScriptMaxStatements {
		stmts = stmts[:fuzzScriptMaxStatements]
	}
	db := memDB()
	defer db.Close()
	s, err := db.Session(SessionOptions{
		MaxCost:             fuzzMaxCost,
		MaxQueryMemoryBytes: fuzzMaxQueryMemory,
		MaxScalarBytes:      fuzzMaxScalarBytes,
		MaxSQLLength:        fuzzMaxSQLLength,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range stmts {
		if strings.TrimSpace(sql) == "" {
			continue
		}
		if _, err := queryOutcome(s, sql, nil); err != nil {
			checkFuzzError(t, sql, err)
		}
	}
	// A transaction the script left open is rolled back, as closing the session would.
	if s.InTransaction() {
		if _, err := queryOutcome(s, "ROLLBACK", nil); err != nil {
			checkFuzzError(t, "ROLLBACK", err)
		}
	}
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Constraints: true})
	if err != nil {
		t.Fatalf("integrity check after the script failed: %v\nscript:\n%s", err, fuzzScriptText(stmts))
	}
	if len(report.Findings) > 0 {
		t.Fatalf("integrity findings after the script: %+v\nscript:\n%s", report.Findings, fuzzScriptText(stmts))
	}
}

// checkFuzzError fails t unless err is a structured engine error with a registered, non-internal
// SQLSTATE.
func checkFuzzError(t *testing.T, sql string, err error) {
	t.Helper()
	var ee *EngineError
	if !errors.As(err, &ee) {
		t.Fatalf("unstructured error %T %v\nSQL: %q", err, err, sql)
	}
	code := ee.Code()
	if strings.HasPrefix(code, "XX") {
		t.Fatalf("internal error %s: %v\nSQL: %q", code, err, sql)
	}
	for _, d := range errorDescs {
		if d.Code == code {
			return
		}
	}
	t.Fatalf("error code %s is not in the registry: %v\nSQL: %q", code, err, sql)
}

func fuzzScriptText(stmts []string) string {
	return strings.Join(stmts, ";\n") + ";"
}

// fuzzCorpusScripts reads every conformance-corpus file's statements in record order, one slice per
// file, files in path order. Files in another format (`# format: concurrency`) are skipped.
func fuzzCorpusScripts(tb testing.TB) [][]string {
	tb.Helper()
	root := filepath.Join("..", "..", "spec", "conformance", "suites")
	var paths []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".test") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		tb.Fatal(err)
	}
	sort.Strings(paths)
	var out [][]string
	for _, path := range paths {
		stmts, ok := corpusStatements(tb, path)
		if ok && len(stmts) > 0 {
			out = append(out, stmts)
		}
	}
	return out
}

// corpusStatements is the SQL of each `statement` and `query` record of one corpus file, in order:
// the lines after the record's header, up to a blank line or the `----` that starts its results.
func corpusStatements(tb testing.TB, path string) ([]string, bool) {
	tb.Helper()
	fh, err := os.Open(path)
	if err != nil {
		tb.Fatal(err)
	}
	defer fh.Close()
	var out []string
	var cur []string
	inSQL := false
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.Join(cur, "\n"))
		}
		cur = nil
		inSQL = false
	}
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "# format:"):
			return nil, false
		case inSQL && (strings.TrimSpace(line) == "" || line == "----"):
			flush()
		case inSQL:
			cur = append(cur, line)
		case strings.HasPrefix(line, "statement ") || strings.HasPrefix(line, "query "):
			inSQL = true
		}
	}
	flush()
	if err := sc.Err(); err != nil {
		tb.Fatal(err)
	}
	return out, true
}

// TestFuzzSeedScriptsSucceed keeps the plain-`go test` seeds meaningful: every statement of each
// succeeds, so the fuzzer starts from executing scripts rather than from errors.
func TestFuzzSeedScriptsSucceed(t *testing.T) {
	for _, script := range fuzzSeedScripts {
		s := mustSession(memDB(), SessionOptions{})
		for _, sql := range strings.Split(script, "\x00") {
			if _, err := queryOutcome(s, sql, nil); err != nil {
				t.Errorf("%s: %v", sql, err)
			}
		}
	}
}
