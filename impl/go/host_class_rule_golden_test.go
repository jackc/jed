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

// hostClassRuleTableDB builds host_class_rule_table.jed (format v73, spec/design/host-types.md §2.5,
// §8; layout-classes.md §13.7 7i) with the layouts example extension's tag(n) and scaled(p), whose
// class rules make each use with a typmod store in its own class: primary-key members of bytes(3) and
// int16, an int32 column with a B-tree, the registered int64 and varbytes uses, a domain base, array
// elements, composite fields, and defaults. Must match spec/fileformat/verify.rb's
// HOST_CLASS_RULE_TABLE.
func hostClassRuleTableDB(t *testing.T) *jed.Database {
	t.Helper()
	b := jed.NewEnvironmentBuilder()
	if err := layouts.Register(b); err != nil {
		t.Fatal(err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(hostLayoutsGoldenPageSize, b.Build())
	for _, sql := range hostClassRuleGoldenSQL {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return db
}

var hostClassRuleGoldenSQL = []string{
	"CREATE TYPE tpair AS (a tag(2), b scaled(4))",
	"CREATE DOMAIN tdom AS scaled(9)",
	"CREATE TABLE t (k tag(3), s scaled(4), w scaled(9), v scaled(12), u tag, d tdom, xs tag(2)[], " +
		"ys scaled(4)[], p tpair, PRIMARY KEY (k, s))",
	"INSERT INTO t VALUES ('ab', '#1', '#100000', '#123456789012', 'free', '#-7', '{a,bc}', '{#1,#-9999}', " +
		"ROW('x', '#12')), ('ab', '#-2', NULL, NULL, NULL, NULL, NULL, NULL, NULL), " +
		"('zzz', '#9999', '#-999999999', '#-1', '', '#0', '{NULL}', '{}', ROW(NULL, NULL))",
	"CREATE INDEX t_u ON t (u)",
	"CREATE INDEX t_w ON t (w)",
	"CREATE TABLE d (id i32 PRIMARY KEY, t tag(3) DEFAULT 'x', s scaled(4) DEFAULT NULL, n scaled DEFAULT '#5')",
	"INSERT INTO d (id) VALUES (1), (2)",
}

func hostClassRuleFixturePath(t *testing.T) string {
	return filepath.Join(filepath.Dir(hostInetFixturePath(t)), "host_class_rule_table.jed")
}

// TestHostClassRuleGoldenWrite: the Go core writes host_class_rule_table.jed byte-identically.
// JED_WRITE_GOLDEN names a path to write Go's image to instead (for diffing against the reference).
func TestHostClassRuleGoldenWrite(t *testing.T) {
	image, err := jed.ToImageForTest(hostClassRuleTableDB(t), hostLayoutsGoldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("JED_WRITE_GOLDEN"); out != "" {
		if err := os.WriteFile(out, image, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(hostClassRuleFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, want) {
		t.Fatalf("host_class_rule_table.jed: Go's image differs from the golden (%d vs %d bytes)", len(image), len(want))
	}
}

// TestHostClassRuleGoldenRead: the golden opens with the extension and reads back its rows through
// its keys and indexes; without the extension the types are unavailable but the file opens.
func TestHostClassRuleGoldenRead(t *testing.T) {
	src, err := os.ReadFile(hostClassRuleFixturePath(t))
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
			"SELECT k, s, w, v, u, d, xs, ys, p FROM t ORDER BY k, s",
			`ab |#-2|NULL|NULL|NULL|NULL|NULL|NULL|NULL; ab |#1|#100000|#123456789012|free|#-7|{"a ",bc}|{#1,#-9999}|("x ",#12); zzz|#9999|#-999999999|#-1||#0|{NULL}|{}|(,)`,
		},
		{"SELECT s FROM t WHERE k = 'ab ' ORDER BY s", "#-2; #1"},
		{"SELECT k FROM t WHERE w = '#-999999999'", "zzz"},
		{"SELECT count(*) FROM t WHERE w = '#100000000000'", "0"},
		{"SELECT k FROM t WHERE u = 'free'", "ab "},
		{"SELECT id, t, s, n FROM d ORDER BY id", "1|x  |NULL|#5; 2|x  |NULL|#5"},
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
