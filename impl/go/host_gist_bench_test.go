package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
)

// Host GiST benchmarks (builtin-registration.md §7 step 7c): from format v86 a GiST index keying a
// host opclass records it, and each statement that reads or maintains the index verifies the record
// against the registry. The lanes read and write an inet_ops index over 2000 rows, and read a
// range_ops one (a built-in opclass, which records nothing) for reference.

func hostGistBenchDB(b *testing.B) *jed.Database {
	b.Helper()
	eb := jed.NewEnvironmentBuilder()
	if err := inet.Register(eb); err != nil {
		b.Fatal(err)
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: eb.Build()})
	if err != nil {
		b.Fatal(err)
	}
	for _, s := range []string{
		"CREATE TABLE t (id i64 PRIMARY KEY, a inet, r i64range)",
		"INSERT INTO t SELECT g, ('10.' || (g / 256 % 256)::text || '.' || (g % 256)::text || '.1/24')::inet, " +
			"i64range(g, g + 10) FROM generate_series(1, 2000) AS s(g)",
		"CREATE INDEX t_a ON t USING gist (a)",
		"CREATE INDEX t_r ON t USING gist (r)",
	} {
		if _, err := db.Exec(context.Background(), s); err != nil {
			b.Fatal(s, err)
		}
	}
	return db
}

func benchHostGist(b *testing.B, sqls ...string) {
	db := hostGistBenchDB(b)
	defer db.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, s := range sqls {
			if _, err := db.Exec(ctx, s); err != nil {
				b.Fatal(s, err)
			}
		}
	}
}

func BenchmarkHostGistInetSelect(b *testing.B) {
	benchHostGist(b, "SELECT id FROM t WHERE a << '10.3.0.0/16'")
}

func BenchmarkHostGistInetWrite(b *testing.B) {
	benchHostGist(b, "INSERT INTO t (id, a) VALUES (0, '10.9.9.1/24')", "DELETE FROM t WHERE id = 0")
}

func BenchmarkHostGistRangeSelect(b *testing.B) {
	benchHostGist(b, "SELECT id FROM t WHERE r @> 1000::i64")
}
