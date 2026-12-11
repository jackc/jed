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

// hostClassLanesTableDB builds host_class_lanes_table.jed (format v83, spec/design/builtin-registration.md
// §7 step 6c item 6d; host-types.md §2.1, §8) with the layouts example extension's host types of the
// float, decimal, interval and jsonb classes and its time_io type, and (v89, step 7f) money2(8,2) and
// money2(20,4) columns in numeric(p,s)'s 4- and 16-byte slots. Must match
// spec/fileformat/verify.rb's HOST_CLASS_LANES_TABLE.
func hostClassLanesTableDB(t *testing.T) *jed.Database {
	t.Helper()
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(hostLayoutsGoldenPageSize, b.Build())
	for _, sql := range hostClassLanesGoldenSQL {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return db
}

var hostClassLanesGoldenSQL = []string{
	"CREATE TYPE lreading AS (t celsius, s lapse)",
	"CREATE TABLE t (c celsius PRIMARY KEY, k kelvin, m money2, s lapse(1), d doc, w tod, xs celsius[], r lreading, " +
		"p money2(8,2), pw money2(20,4))",
	"INSERT INTO t VALUES ('21.5', '300.25', '19.99', '1 day 1.26 seconds', '{\"a\": 1}', '08:00', '{1.5,NULL}', " +
		"ROW('-3', '2 hours'), '12.345', '1.23456'), ('-40', NULL, '-0.004', NULL, NULL, '24:00:00', '{}', NULL, '-999999.99', NULL)",
	"CREATE INDEX t_m ON t (m)",
	"CREATE INDEX t_p ON t (p)",
	"CREATE INDEX t_s ON t (s)",
	"CREATE TABLE d (id i32 PRIMARY KEY, c celsius DEFAULT '1.5', m money2 DEFAULT '2.50', " +
		"s lapse DEFAULT '1 day', j doc DEFAULT '[]')",
	"INSERT INTO d (id) VALUES (1), (2)",
}

func hostClassLanesFixturePath(t *testing.T) string {
	return filepath.Join(filepath.Dir(hostInetFixturePath(t)), "host_class_lanes_table.jed")
}

// TestHostClassLanesGoldenWrite: the Go core writes host_class_lanes_table.jed byte-identically.
// JED_WRITE_GOLDEN names a path to write Go's image to instead (for diffing against the reference).
func TestHostClassLanesGoldenWrite(t *testing.T) {
	image, err := jed.ToImageForTest(hostClassLanesTableDB(t), hostLayoutsGoldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("JED_WRITE_GOLDEN"); out != "" {
		if err := os.WriteFile(out, image, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(hostClassLanesFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, want) {
		t.Fatalf("host_class_lanes_table.jed: Go's image differs from the golden (%d vs %d bytes)", len(image), len(want))
	}
}

// TestHostClassLanesGoldenRead: the golden opens with the extension and reads back its rows through
// its keys and indexes; without the extension the types are unavailable but the file opens.
func TestHostClassLanesGoldenRead(t *testing.T) {
	src, err := os.ReadFile(hostClassLanesFixturePath(t))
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
			"SELECT c, k, m, s, d, w, xs, r FROM t ORDER BY c",
			`-40C|NULL|-0.004|NULL|NULL|24:00:00|{}|NULL; 21.5C|300.25|19.99|1 day 00:00:01.3|{"a": 1}|08:00:00|{1.5C,NULL}|(-3C,02:00:00)`,
		},
		{"SELECT w FROM t WHERE c = celsius '21.5'", "08:00:00"},
		{"SELECT c FROM t WHERE m = money2 '19.990'", "21.5C"},
		{"SELECT c, p, pw FROM t WHERE p < money2 '0'", "-40C|-999999.99|NULL"},
		{"SELECT p, pw FROM t ORDER BY p DESC", "12.35|1.2346; -999999.99|NULL"},
		{"SELECT c FROM t WHERE s = lapse '24 hours 1.3 seconds'", "21.5C"},
		{"SELECT id, c, m, s, j FROM d ORDER BY id", "1|1.5C|2.50|1 day|[]; 2|1.5C|2.50|1 day|[]"},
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
	for _, sql := range []string{"SELECT m FROM t", "SELECT d FROM t", "SELECT c FROM t", "SELECT p FROM t"} {
		_, err = db.Query(context.Background(), sql)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "XX002" {
			t.Fatalf("%s over an unregistered host type: %v, want XX002", sql, err)
		}
	}
}
