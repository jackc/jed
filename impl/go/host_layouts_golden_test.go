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

const hostLayoutsGoldenPageSize = 1024

// hostLayoutsTableDB builds host_layouts_table.jed (format v70, spec/design/host-types.md §8) with
// the layouts example extension: integer- and bytes(n)-class host columns, keys, arrays, a composite
// field, a domain, B-tree and GiST indexes, a bytes(3) primary key, a custom-key (icase) index
// beside a non-comparable (opaque) column, and columns with typmods (bounded(3), step64(10),
// bounded(2)[]). Must match
// spec/fileformat/verify.rb's HOST_LAYOUTS_TABLE.
func hostLayoutsTableDB(t *testing.T) *jed.Database {
	t.Helper()
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(hostLayoutsGoldenPageSize, b.Build())
	for _, sql := range hostLayoutsGoldenSQL {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return db
}

var hostLayoutsGoldenSQL = []string{
	"CREATE TYPE pair AS (x ord32, y hex3)",
	"CREATE DOMAIN pos AS ord32",
	"CREATE TABLE t (id ord64 PRIMARY KEY, a ord16, b ord32, c hex3, d hex8, e hex16, xs ord64[], ys hex3[], p pair, g pos)",
	"INSERT INTO t VALUES " +
		"('#1', '#10', '#100', '000001', '0000000000000001', '00000000000000000000000000000001', '{#1,#2}', '{010203}', ROW('#7', 'aabbcc'), '#3'), " +
		"('#2', '#20', '#200', '000002', '0000000000000002', '00000000000000000000000000000002', NULL, NULL, NULL, NULL), " +
		"('#3', '#30', '#300', '000003', '0000000000000003', '00000000000000000000000000000003', '{}', '{}', NULL, '#-1'), " +
		"('#-4', NULL, NULL, NULL, NULL, NULL, '{NULL}', '{NULL,ffffff}', ROW(NULL, NULL), NULL), " +
		"('#5', '#-50', '#-500', 'ffffff', 'ffffffffffffffff', 'ffffffffffffffffffffffffffffffff', '{#5,#-6}', '{aabbcc,ddeeff}', ROW('#-1', '000000'), '#50'), " +
		"('#6', '#32767', '#2147483647', '800000', '8000000000000000', '80000000000000000000000000000000', '{#9223372036854775807}', '{800000}', NULL, '#-2147483648'), " +
		"('#7', '#-32768', '#-2147483648', '7fffff', '7fffffffffffffff', '7fffffffffffffffffffffffffffffff', '{#-9223372036854775808}', NULL, NULL, '#0'), " +
		"('#8', '#0', '#0', '000000', '0000000000000000', '00000000000000000000000000000000', '{#0,#0,#0}', '{000000}', ROW('#0', '000001'), '#1')",
	"CREATE UNIQUE INDEX t_c ON t (c)",
	"CREATE INDEX t_d ON t (d)",
	"CREATE INDEX t_e ON t USING gist (e)",
	"CREATE TABLE k (k hex3 PRIMARY KEY, v ord16 DEFAULT '#9', w hex8 DEFAULT NULL, x hex3 DEFAULT 'abcdef')",
	"INSERT INTO k (k, v) VALUES ('0a0000', '#1'), ('000a00', '#2'), ('00000a', '#3')",
	"CREATE TABLE s (id i32 PRIMARY KEY, v icase, w opaque)",
	"INSERT INTO s VALUES (1, 'Bb', 'x'), (2, 'a', NULL), (3, 'C', 'Y'), (4, NULL, 'z')",
	"CREATE UNIQUE INDEX s_v ON s (v)",
	"CREATE TABLE m (id i32 PRIMARY KEY, b bounded(3), s step64(10), bs bounded(2)[])",
	"INSERT INTO m VALUES (1, 'abc', '#17', '{ab,c}'), (2, NULL, '#-25', NULL), (3, 'x', NULL, '{NULL,xy}')",
}

func hostLayoutsFixturePath(t *testing.T) string {
	return filepath.Join(filepath.Dir(hostInetFixturePath(t)), "host_layouts_table.jed")
}

// TestHostLayoutsGoldenWrite: the Go core writes host_layouts_table.jed byte-identically.
// JED_WRITE_GOLDEN names a path to write Go's image to instead (for diffing against the reference).
func TestHostLayoutsGoldenWrite(t *testing.T) {
	image, err := jed.ToImageForTest(hostLayoutsTableDB(t), hostLayoutsGoldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("JED_WRITE_GOLDEN"); out != "" {
		if err := os.WriteFile(out, image, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(hostLayoutsFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, want) {
		t.Fatalf("host_layouts_table.jed: Go's image differs from the golden (%d vs %d bytes)", len(image), len(want))
	}
}

// TestHostLayoutsGoldenRead: the golden opens with the extension and reads back its rows through its
// keys and indexes; without the extension the types are unavailable but the file opens.
func TestHostLayoutsGoldenRead(t *testing.T) {
	src, err := os.ReadFile(hostLayoutsFixturePath(t))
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
		{"SELECT id, a, b, c, d, e FROM t WHERE id = '#5'", "#5|#-50|#-500|ffffff|ffffffffffffffff|ffffffffffffffffffffffffffffffff"},
		{"SELECT id, xs, ys, p, g FROM t ORDER BY id", "#-4|{NULL}|{NULL,ffffff}|(,)|NULL; #1|{#1,#2}|{010203}|(#7,aabbcc)|#3; #2|NULL|NULL|NULL|NULL; #3|{}|{}|NULL|#-1; #5|{#5,#-6}|{aabbcc,ddeeff}|(#-1,000000)|#50; #6|{#9223372036854775807}|{800000}|NULL|#-2147483648; #7|{#-9223372036854775808}|NULL|NULL|#0; #8|{#0,#0,#0}|{000000}|(#0,000001)|#1"},
		{"SELECT id FROM t WHERE c = '7fffff'", "#7"},
		{"SELECT id FROM t WHERE d > '7000000000000000' ORDER BY d", "#7; #6; #5"},
		{"SELECT id FROM t WHERE e = '00000000000000000000000000000002'", "#2"},
		{"SELECT k, v FROM k ORDER BY k", "00000a|#3; 000a00|#2; 0a0000|#1"},
		{"SELECT id, b, s, bs FROM m ORDER BY id", "1|abc|#10|{ab,c}; 2|NULL|#-20|NULL; 3|x|NULL|{NULL,xy}"},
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
	_, err = db.Query(context.Background(), "SELECT id FROM t")
	var ee *jed.EngineError
	if !errors.As(err, &ee) || ee.State.Code() != "XX002" {
		t.Fatalf("SELECT over an unregistered host type: %v, want XX002", err)
	}
}

func queryJoined(t *testing.T, db *jed.Database, sql string) string {
	t.Helper()
	rows, err := db.Query(context.Background(), sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	defer rows.Close()
	got := ""
	for rows.Next() {
		if got != "" {
			got += "; "
		}
		for i, v := range rows.Row() {
			if i > 0 {
				got += "|"
			}
			if v.IsNull() {
				got += "NULL"
			} else {
				got += v.String()
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return got
}
