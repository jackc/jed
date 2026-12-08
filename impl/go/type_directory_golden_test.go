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

// typeDirectoryTableDB builds type_directory_table.jed (format v74, spec/fileformat/format.md *Type
// directory entry*; layout-classes.md §13.8): every kind of type reference in one catalog — a host type
// with a class-rule pair and one without a typmod, varchar(n), numeric(p,s), an interval qualifier with
// a precision, timestamp(p), an array of varchar(n), a range, a composite's fields and a domain's base.
// Must match spec/fileformat/verify.rb's TYPE_DIRECTORY_TABLE.
func typeDirectoryTableDB(t *testing.T) *jed.Database {
	t.Helper()
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(hostLayoutsGoldenPageSize, b.Build())
	for _, sql := range typeDirectoryGoldenSQL {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return db
}

var typeDirectoryGoldenSQL = []string{
	"CREATE TYPE tdpair AS (q numeric(6,2), h tag(2))",
	"CREATE DOMAIN tdcode AS char(3)",
	"CREATE TABLE t (id i32 PRIMARY KEY, name varchar(8), amt numeric(10,2), " +
		"iv interval day to second(2), ts timestamp(3), tz timestamptz, tags varchar(4)[], r tsrange, " +
		"p tdpair, c tdcode, k tag(3), sc scaled)",
	"INSERT INTO t VALUES (1, 'alpha', 12.5, '1 day 02:03:04.5', '2024-01-01 12:00:00.125', NULL, " +
		"'{ab,cd}', NULL, ROW(1.5, 'a'), 'xy', 'ab', NULL), " +
		"(2, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)",
}

func typeDirectoryFixturePath(t *testing.T) string {
	return filepath.Join(filepath.Dir(hostInetFixturePath(t)), "type_directory_table.jed")
}

// TestTypeDirectoryGoldenWrite: the Go core writes type_directory_table.jed byte-identically.
// JED_WRITE_GOLDEN names a path to write Go's image to instead (for diffing against the reference).
func TestTypeDirectoryGoldenWrite(t *testing.T) {
	image, err := jed.ToImageForTest(typeDirectoryTableDB(t), hostLayoutsGoldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("JED_WRITE_GOLDEN"); out != "" {
		if err := os.WriteFile(out, image, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(typeDirectoryFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, want) {
		t.Fatalf("type_directory_table.jed: Go's image differs from the golden (%d vs %d bytes)", len(image), len(want))
	}
}

// TestTypeDirectoryGoldenRead: the golden opens with the extension and reads back every column's type
// and typmod and its rows; without the extension it opens, the host-typed columns are XX002 and the
// rest read.
func TestTypeDirectoryGoldenRead(t *testing.T) {
	src, err := os.ReadFile(typeDirectoryFixturePath(t))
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
		{
			"SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal",
			"id|i32; name|varchar(8); amt|decimal(10,2); iv|interval day to second(2); ts|timestamp(3); " +
				"tz|timestamptz; tags|varchar(4)[]; r|tsrange; p|tdpair; c|tdcode; k|tag(3); sc|scaled",
		},
		{"SELECT name, type FROM jed_type_fields ORDER BY name", "h|tag(2); q|decimal(6,2)"},
		{
			"SELECT id, name, amt, iv, ts, tags, p, c, k FROM t ORDER BY id",
			`1|alpha|12.50|1 day 02:03:04.5|2024-01-01 12:00:00.125|{ab,cd}|(1.50,"a ")|xy |ab ; ` +
				`2|NULL|NULL|NULL|NULL|NULL|NULL|NULL|NULL`,
		},
	} {
		if got := queryJoined(t, db, c.sql); got != c.want {
			t.Errorf("%s\n got: %s\nwant: %s", c.sql, got, c.want)
		}
	}
	db.Close()

	// Without the extension the database opens: tag and scaled are unavailable (XX002), and the
	// columns of preloaded types read.
	db, err = jed.Open(path, jed.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sql := range []string{"SELECT k FROM t", "SELECT sc FROM t", "SELECT p FROM t"} {
		_, err = db.Query(context.Background(), sql)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "XX002" {
			t.Errorf("%s over an unregistered host type: %v, want XX002", sql, err)
		}
	}
	if got := queryJoined(t, db, "SELECT id, name, amt FROM t ORDER BY id"); got != "1|alpha|12.50; 2|NULL|NULL" {
		t.Errorf("preloaded columns: %s", got)
	}
}
