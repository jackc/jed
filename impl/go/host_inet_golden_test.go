package jed_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
)

// hostInetGoldenPageSize is host_inet_table.jed's page size: its IPv6 values make rows wider than a
// 256-byte page admits.
const hostInetGoldenPageSize = 1024

// hostInetTableDB builds host_inet_table.jed (format v67, spec/design/host-types.md §8) with the
// inet example extension: inet/cidr columns, a domain over cidr, an inet[] column, a composite with
// an inet field, a GiST index over inet (six rows, so a split and an interior union), an expression
// index whose host function takes inet (a host-typed dependency), and a cidr PRIMARY KEY. Must match
// spec/fileformat/verify.rb's HOST_INET_TABLE.
func hostInetTableDB(t *testing.T) *jed.Database {
	t.Helper()
	b := jed.NewEnvironmentBuilder()
	if err := inet.Register(b); err != nil {
		t.Fatal(err)
	}
	db := jed.NewInMemoryWithPageSizeForTest(hostInetGoldenPageSize, b.Build())
	for _, sql := range hostInetGoldenSQL {
		if _, err := db.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return db
}

var hostInetGoldenSQL = []string{
	"CREATE TYPE endpoint AS (addr inet, port i32)",
	"CREATE DOMAIN subnet AS cidr",
	"CREATE TABLE t (id i32 PRIMARY KEY, a inet NOT NULL, n subnet, tags inet[], e endpoint)",
	"INSERT INTO t VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{10.0.0.1,::1}', ROW('10.1.2.3', 80)), " +
		"(2, '10.1.2.3', '10.0.0.0/8', NULL, NULL), " +
		"(3, '::1', '::/0', '{}', ROW('2001:db8::1', 443)), " +
		"(4, '2001:db8::5/64', NULL, '{NULL}', NULL), " +
		"(5, '10.9.8.7/16', '10.9.0.0/16', NULL, NULL), " +
		"(6, '172.16.0.1/12', '172.16.0.0/12', NULL, NULL)",
	"CREATE INDEX t_a ON t USING gist (a inet_ops)",
	"CREATE INDEX t_masklen ON t (masklen(a))",
	"CREATE TABLE k (n cidr PRIMARY KEY)",
	"INSERT INTO k VALUES ('10.0.0.0/8'), ('10.1.0.0/16'), ('::/0')",
}

func hostInetFixturePath(t *testing.T) string {
	dir, _ := os.Getwd()
	for {
		p := filepath.Join(dir, "spec", "fileformat", "fixtures")
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return filepath.Join(p, "host_inet_table.jed")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("spec/fileformat/fixtures not found")
		}
		dir = parent
	}
}

// TestHostInetGoldenWrite: the Go core writes host_inet_table.jed byte-identically. JED_WRITE_GOLDEN
// names a path to write Go's image to instead (for diffing against the Ruby reference).
func TestHostInetGoldenWrite(t *testing.T) {
	image, err := jed.ToImageForTest(hostInetTableDB(t), hostInetGoldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("JED_WRITE_GOLDEN"); out != "" {
		if err := os.WriteFile(out, image, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(hostInetFixturePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, want) {
		t.Fatalf("host_inet_table.jed: Go's image differs from the golden (%d vs %d bytes)", len(image), len(want))
	}
}

// TestHostInetGoldenRead: the golden opens with the extension and reads back its rows through both
// indexes.
func TestHostInetGoldenRead(t *testing.T) {
	src, err := os.ReadFile(hostInetFixturePath(t))
	if err != nil {
		t.Skip("no golden yet")
	}
	path := filepath.Join(t.TempDir(), "g.jed")
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}
	b := jed.NewEnvironmentBuilder()
	if err := inet.Register(b); err != nil {
		t.Fatal(err)
	}
	db, err := jed.Open(path, jed.OpenOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range []struct{ sql, want string }{
		{"SELECT id, a, n, tags, e FROM t ORDER BY id", "1|192.168.1.5/24|192.168.1.0/24|{10.0.0.1,::1}|(10.1.2.3,80); 2|10.1.2.3|10.0.0.0/8|NULL|NULL; 3|::1|::/0|{}|(2001:db8::1,443); 4|2001:db8::5/64|NULL|{NULL}|NULL; 5|10.9.8.7/16|10.9.0.0/16|NULL|NULL; 6|172.16.0.1/12|172.16.0.0/12|NULL|NULL"},
		{"SELECT id FROM t WHERE a << '10.0.0.0/8' ORDER BY id", "2; 5"},
		{"SELECT id FROM t WHERE masklen(a) = 128 ORDER BY id", "3"},
		{"SELECT n FROM k ORDER BY n", "10.0.0.0/8; 10.1.0.0/16; ::/0"},
	} {
		rows, err := db.Query(context.Background(), c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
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
		rows.Close()
		if got != c.want {
			t.Errorf("%s\n got: %s\nwant: %s", c.sql, got, c.want)
		}
	}
	// Under the extension the golden checks clean at every level, its GiST and expression indexes
	// included (nothing skipped).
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
