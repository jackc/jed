package jed_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/layouts"
)

// hostGinGoldenSQL builds host_gin_table.jed (format v88, spec/design/builtin-registration.md §7 step
// 7e): a GIN index over the layouts extension's wordset through its own wordset_ops, which the index
// records. Must match spec/fileformat/verify.rb's HOST_GIN_TABLE.
var hostGinGoldenSQL = []string{
	"CREATE TABLE t (id i32 PRIMARY KEY, s wordset)",
	"INSERT INTO t VALUES (1, 'red,green'), (2, 'blue'), (3, 'red,blue,red'), (4, ''), (5, NULL), (6, 'green,,yellow')",
	"CREATE INDEX t_s ON t USING gin (s)",
}

func hostGinEnv(t *testing.T) *jed.Environment {
	t.Helper()
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	return b.Build()
}

func hostGinFixturePath(t *testing.T) string {
	return filepath.Join(filepath.Dir(hostInetFixturePath(t)), "host_gin_table.jed")
}

// TestHostGinGoldenWrite: the Go core writes host_gin_table.jed byte-identically. JED_WRITE_GOLDEN
// names a path to write Go's image to instead.
func TestHostGinGoldenWrite(t *testing.T) {
	db := jed.NewInMemoryWithPageSizeForTest(hostInetGoldenPageSize, hostGinEnv(t))
	for _, sql := range hostGinGoldenSQL {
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
	want, err := os.ReadFile(hostGinFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, want) {
		t.Fatalf("host_gin_table.jed: Go's image differs from the golden (%d vs %d bytes)", len(image), len(want))
	}
}

// TestHostGinGoldenRead: the golden opens with the extension, reads through its index, and checks
// clean.
func TestHostGinGoldenRead(t *testing.T) {
	src, err := os.ReadFile(hostGinFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "g.jed")
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := jed.Open(path, jed.OpenOptions{Environment: hostGinEnv(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(context.Background(), "SELECT id FROM t WHERE s && 'yellow,blue' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int32
	for rows.Next() {
		var id int32
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []int32{2, 3, 6}) {
		t.Fatalf("ids %v", ids)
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
