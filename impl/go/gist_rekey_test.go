package jed_test

import (
	"path/filepath"
	"strings"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/layouts"
)

// Only the expression uses band64. Both rewrites must preserve the original
// named class's opaque bounds without passing them to its replacement.
func TestGistRekeyStaleNamedClass(t *testing.T) {
	env := func(version uint32) *jed.Environment {
		b := jed.NewEnvironmentBuilder()
		if err := layouts.Register(b); err != nil {
			t.Fatal(err)
		}
		if err := b.Component(layouts.ComponentID, func(b *jed.EnvironmentBuilder) error {
			return b.RegisterNamedGistOpclass("band64", &jed.HostGistOpclass{
				Name: "copy_ops", Version: version,
				Operators: []jed.HostGistOperator{{Symbol: "=", Right: "band64"}},
				Union: func(_, _ []byte) []byte {
					if version != 1 {
						t.Fatal("replacement class saw stored bounds")
					}
					return []byte{0}
				},
				Consistent: func([]byte, string, jed.Value) bool { return true },
			})
		}); err != nil {
			t.Fatal(err)
		}
		return b.Build()
	}
	path := filepath.Join(t.TempDir(), "gist.jed")
	original := jed.OpenOptions{SkipFsync: true, Environment: env(1)}
	db, err := jed.Create(path, jed.CreateOptions{PageSize: 1024, Open: original})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE TABLE items (id i32 PRIMARY KEY, v i32)",
		"INSERT INTO items SELECT i,i FROM generate_series(1,3000) s(i)",
		"CREATE INDEX projected ON items USING gist (band64(v) copy_ops)",
	} {
		if _, err := db.Exec(t.Context(), sql); err != nil {
			t.Fatal(sql, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = jed.Open(path, jed.OpenOptions{SkipFsync: true, Environment: env(2), ScratchEncryption: jed.ScratchEncryptionOn})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}
	original.Credential = jed.KeyCredential([32]byte{7})
	if err := db.Rekey(t.Context(), "main", original.Credential, jed.Argon2Params{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = jed.Open(path, original)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const probe = "SELECT id FROM items WHERE band64(v)='#12'::band64 ORDER BY id"
	if plan := queryJoined(t, db, "EXPLAIN "+probe); !strings.Contains(plan, "GiST bound: using projected") {
		t.Fatal(plan)
	}
	if got := queryJoined(t, db, probe); got != "12" {
		t.Fatal(got)
	}
	if _, err := db.Exec(t.Context(), "INSERT INTO items VALUES (3001,12)"); err != nil {
		t.Fatal(err)
	}
	if got := queryJoined(t, db, probe); got != "12; 3001" {
		t.Fatal(got)
	}
	report, err := db.IntegrityCheck(t.Context(), "main", jed.IntegrityCheckOptions{Level: jed.IntegrityFull})
	if err != nil || !report.OK() || len(report.Skipped) != 0 {
		t.Fatalf("integrity after rekey: %+v, %v", report, err)
	}
}
