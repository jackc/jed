package jed_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
)

// hostExcludeGoldenSQL builds host_exclude_table.jed (format v87, spec/design/builtin-registration.md
// §7 step 7d): an EXCLUDE over inet with inet_ops' `&&`, whose element persists the host operator and
// whose backing GiST index records its function. Must match spec/fileformat/verify.rb's
// HOST_EXCLUDE_TABLE.
var hostExcludeGoldenSQL = []string{
	"CREATE TABLE t (id i32 PRIMARY KEY, net inet, EXCLUDE USING gist (net inet_ops WITH &&))",
	"INSERT INTO t VALUES (1, '10.0.0.0/16'), (2, '192.168.1.0/24'), (3, '2001:db8::/48'), " +
		"(4, NULL), (5, '10.1.0.0/16'), (6, '172.16.0.0/12'), (7, '::1')",
}

func hostExcludeEnv(t *testing.T) *jed.Environment {
	t.Helper()
	b := jed.NewEnvironmentBuilder()
	if err := inet.Register(b); err != nil {
		t.Fatal(err)
	}
	return b.Build()
}

func hostExcludeFixturePath(t *testing.T) string {
	return filepath.Join(filepath.Dir(hostInetFixturePath(t)), "host_exclude_table.jed")
}

// TestHostExcludeGoldenWrite: the Go core writes host_exclude_table.jed byte-identically.
// JED_WRITE_GOLDEN names a path to write Go's image to instead.
func TestHostExcludeGoldenWrite(t *testing.T) {
	db := jed.NewInMemoryWithPageSizeForTest(hostInetGoldenPageSize, hostExcludeEnv(t))
	for _, sql := range hostExcludeGoldenSQL {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	image, err := jed.ToImageForTest(db, hostInetGoldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("JED_WRITE_GOLDEN"); out != "" {
		if err := os.WriteFile(out, image, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(hostExcludeFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, want) {
		t.Fatalf("host_exclude_table.jed: Go's image differs from the golden (%d vs %d bytes)", len(image), len(want))
	}
}

// TestHostExcludeGoldenRead: the golden opens with the extension, enforces its constraint, and checks
// clean.
func TestHostExcludeGoldenRead(t *testing.T) {
	src, err := os.ReadFile(hostExcludeFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "g.jed")
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := jed.Open(path, jed.OpenOptions{Environment: hostExcludeEnv(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(context.Background(), "INSERT INTO t VALUES (8, '10.0.3.0/24')")
	if ee := (*jed.EngineError)(nil); !errors.As(err, &ee) || ee.State.Code() != "23P01" {
		t.Fatalf("overlapping insert: %v, want 23P01", err)
	}
	if _, err := db.Exec(context.Background(), "INSERT INTO t VALUES (8, '10.2.0.0/16')"); err != nil {
		t.Fatal(err)
	}
	for _, level := range []jed.IntegrityLevel{jed.IntegrityQuick, jed.IntegrityFull} {
		report, err := db.IntegrityCheck(context.Background(), "main", jed.IntegrityCheckOptions{Level: level, MaxFindings: jed.Unlimited, Constraints: level == jed.IntegrityFull})
		if err != nil {
			t.Fatal(err)
		}
		if !report.OK() || len(report.Skipped) > 0 {
			t.Errorf("level %d: %+v skipped %+v", level, report.Findings, report.Skipped)
		}
	}
}
