package jed_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/layouts"
)

// hostBoolTableDB builds host_bool_table.jed (format v71, spec/design/host-types.md §2.1, §8) with
// the layouts example extension's flag, a host type of the bool class: a leading primary-key member
// (elided from the leaf), a value column with a B-tree and a GiST index (the scalar `=` opclass), an
// array, a composite field, and constant defaults. Must match spec/fileformat/verify.rb's
// HOST_BOOL_TABLE.
func hostBoolTableDB(t *testing.T) *jed.Database {
	t.Helper()
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(hostLayoutsGoldenPageSize, b.Build())
	for _, sql := range hostBoolGoldenSQL {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return db
}

var hostBoolGoldenSQL = []string{
	"CREATE TYPE fpair AS (a flag, b i32)",
	"CREATE TABLE t (k flag, id i32, v flag, xs flag[], p fpair, PRIMARY KEY (k, id))",
	"INSERT INTO t VALUES ('no', 1, 'yes', '{yes,no}', ROW('yes', 7)), ('no', 2, NULL, NULL, NULL), " +
		"('yes', 1, 'no', '{NULL}', ROW(NULL, NULL)), ('yes', 3, 'yes', '{}', ROW('no', -1))",
	"CREATE INDEX t_v ON t (v)",
	"CREATE INDEX t_vg ON t USING gist (v)",
	"CREATE TABLE d (id i32 PRIMARY KEY, f flag DEFAULT 'yes', g flag DEFAULT NULL)",
	"INSERT INTO d (id) VALUES (1), (2)",
}

func hostBoolFixturePath(t *testing.T) string {
	return filepath.Join(filepath.Dir(hostInetFixturePath(t)), "host_bool_table.jed")
}

// TestHostBoolGoldenWrite: the Go core writes host_bool_table.jed byte-identically.
// JED_WRITE_GOLDEN names a path to write Go's image to instead (for diffing against the reference).
func TestHostBoolGoldenWrite(t *testing.T) {
	image, err := jed.ToImageForTest(hostBoolTableDB(t), hostLayoutsGoldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("JED_WRITE_GOLDEN"); out != "" {
		if err := os.WriteFile(out, image, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(hostBoolFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, want) {
		t.Fatalf("host_bool_table.jed: Go's image differs from the golden (%d vs %d bytes)", len(image), len(want))
	}
}

// TestHostBoolGoldenRead: the golden opens with the extension and reads back its rows through its
// keys and indexes; without the extension the type is unavailable but the file opens.
func TestHostBoolGoldenRead(t *testing.T) {
	src, err := os.ReadFile(hostBoolFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "g.jed")
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	db, err := jed.Open(path, jed.OpenOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT k, id, v, xs, p FROM t ORDER BY k, id", "no|1|yes|{yes,no}|(yes,7); no|2|NULL|NULL|NULL; yes|1|no|{NULL}|(,); yes|3|yes|{}|(no,-1)"},
		{"SELECT id FROM t WHERE k = 'yes' ORDER BY id", "1; 3"},
		{"SELECT k, id FROM t WHERE v = 'yes' ORDER BY k, id", "no|1; yes|3"},
		{"SELECT count(*) FROM t WHERE v = 'no'", "1"},
		{"SELECT id, f, g FROM d ORDER BY id", "1|yes|NULL; 2|yes|NULL"},
	} {
		if got := queryJoined(t, db, c.sql); got != c.want {
			t.Errorf("%s\n got: %s\nwant: %s", c.sql, got, c.want)
		}
	}
	db.Close()

	// Without the extension the database opens; a column of an unregistered type is XX002.
	db, err = jed.Open(path, jed.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Query(context.Background(), "SELECT k FROM t")
	var ee *jed.EngineError
	if !errors.As(err, &ee) || ee.State.Code() != "XX002" {
		t.Fatalf("SELECT over an unregistered host type: %v, want XX002", err)
	}
}
