package inet_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// A host type persists by identity: reopening with the extension sees the data and uses the GiST
// index; reopening without it makes the type unavailable per object (host-types.md §9).
func TestReopenVerdict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inet.jed")
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: env(t)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE TABLE hosts (id i32 PRIMARY KEY, addr inet NOT NULL, net cidr, tags inet[], note text)",
		"INSERT INTO hosts VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{1.2.3.4}', 'a'), (2, '10.1.2.3', '10.0.0.0/8', NULL, 'b'), (3, '::1', NULL, NULL, 'c')",
		"CREATE INDEX hosts_addr ON hosts USING gist (addr inet_ops)",
		"CREATE TABLE other (id i32 PRIMARY KEY)",
		"INSERT INTO other VALUES (1), (2)",
	} {
		if got := run(db, sql); strings.HasPrefix(got, "ERR") {
			t.Fatalf("%s: %s", sql, got)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = jed.Open(path, jed.OpenOptions{Environment: env(t)})
	if err != nil {
		t.Fatal(err)
	}
	expect := func(db *jed.Database, sql, want string) {
		t.Helper()
		if got := run(db, sql); got != want {
			t.Errorf("%s\n got: %s\nwant: %s", sql, got, want)
		}
	}
	expect(db, "SELECT id, addr, net, tags FROM hosts ORDER BY addr", "2|10.1.2.3|10.0.0.0/8|NULL; 1|192.168.1.5/24|192.168.1.0/24|{1.2.3.4}; 3|::1|NULL|NULL")
	expect(db, "SELECT id FROM hosts WHERE addr << '10.0.0.0/8'", "2")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = jed.Open(path, jed.OpenOptions{Environment: jed.NewEnvironment()})
	if err != nil {
		t.Fatal(err)
	}
	unavailable := `ERROR XX002: type "inet" is not available: it is not registered`
	expect(db, "SELECT count(*) FROM hosts", "3")
	expect(db, "SELECT id, note FROM hosts ORDER BY id", "1|a; 2|b; 3|c")
	expect(db, "SELECT * FROM hosts", unavailable)
	expect(db, "SELECT addr FROM hosts", unavailable)
	expect(db, "INSERT INTO hosts (id, addr) VALUES (9, NULL)", unavailable)
	expect(db, "DELETE FROM hosts", unavailable)
	expect(db, "UPDATE hosts SET note = 'z'", unavailable)
	expect(db, "CREATE INDEX hosts_note ON hosts (note)", unavailable)
	expect(db, "ALTER TABLE hosts ADD COLUMN extra i32", unavailable)
	expect(db, "ALTER TABLE hosts RENAME TO h2", unavailable)
	expect(db, "REINDEX TABLE hosts", unavailable)
	expect(db, "SELECT * FROM (SELECT id FROM hosts) s ORDER BY id", "1; 2; 3")
	expect(db, "SELECT count(*) FROM other", "2")
	// A commit while the opclass is unknown rewrites the GiST tree from its unchanged leaves.
	expect(db, "INSERT INTO other VALUES (3)", "")
	expect(db, "SELECT count(*) FROM other", "3")
	checkIntegrity(t, db, jed.IntegritySkip{Object: "hosts_addr", Reason: jed.IntegritySkipMissingHostType})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// The extension is back: the index serves queries again, and the next commit restores the
	// tree's real interior bounds.
	db, err = jed.Open(path, jed.OpenOptions{Environment: env(t)})
	if err != nil {
		t.Fatal(err)
	}
	checkIntegrity(t, db)
	expect(db, "SELECT id FROM hosts WHERE addr && '192.168.0.0/16'", "1")
	expect(db, "INSERT INTO hosts VALUES (4, '192.168.7.7', NULL, NULL, 'd')", "")
	expect(db, "SELECT id FROM hosts WHERE addr && '192.168.0.0/16' ORDER BY id", "1; 4")
	checkIntegrity(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = jed.Open(path, jed.OpenOptions{Environment: jed.NewEnvironment()})
	if err != nil {
		t.Fatal(err)
	}
	// Dropping the unavailable columns is the one ALTER TABLE allowed; with them gone the table is
	// ordinary again.
	expect(db, "ALTER TABLE hosts DROP COLUMN note, DROP COLUMN addr", `ERROR XX002: type "inet" is not available: it is not registered`)
	expect(db, "ALTER TABLE hosts DROP COLUMN addr, DROP COLUMN net, DROP COLUMN tags", "")
	expect(db, "INSERT INTO hosts VALUES (9, 'n')", "")
	expect(db, "SELECT * FROM hosts ORDER BY id", "1|a; 2|b; 3|c; 4|d; 9|n")
	expect(db, "DROP TABLE hosts", "")
	expect(db, "SELECT count(*) FROM other", "3")
	checkIntegrity(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func checkIntegrity(t *testing.T, db *jed.Database, skips ...jed.IntegritySkip) {
	t.Helper()
	rep, err := db.IntegrityCheck(context.Background(), "main", jed.IntegrityCheckOptions{})
	if err != nil {
		t.Fatalf("integrity: %v", err)
	}
	if len(rep.Findings) != 0 {
		t.Fatalf("integrity findings: %+v", rep.Findings)
	}
	if !slices.Equal(rep.Skipped, skips) && !(len(skips) == 0 && len(rep.Skipped) == 0) {
		t.Fatalf("integrity skips: %+v, want %+v", rep.Skipped, skips)
	}
}

// A VIRTUAL generated host column stays virtual across a reopen: the flags byte carries bit0
// generated_virtual (format.md v62/v67), so the value is computed, not read from the NULL slot.
func TestReopenVirtualHostColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "virtual.jed")
	db, err := jed.Create(path, jed.CreateOptions{Open: jed.OpenOptions{Environment: env(t)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE TABLE vg (a text, b inet GENERATED ALWAYS AS (a::inet) VIRTUAL, c cidr GENERATED ALWAYS AS (a::cidr) STORED)",
		"INSERT INTO vg (a) VALUES ('10.1.0.0/16')",
	} {
		if got := run(db, sql); strings.HasPrefix(got, "ERR") {
			t.Fatalf("%s: %s", sql, got)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = jed.Open(path, jed.OpenOptions{Environment: env(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range []struct{ sql, want string }{
		{"SELECT b, c FROM vg", "10.1.0.0/16|10.1.0.0/16"},
		{"UPDATE vg SET a = '10.2.0.0/16'", ""},
		{"SELECT b, c FROM vg", "10.2.0.0/16|10.2.0.0/16"},
	} {
		if got := run(db, c.sql); got != c.want {
			t.Errorf("%s\n got: %s\nwant: %s", c.sql, got, c.want)
		}
	}
}
