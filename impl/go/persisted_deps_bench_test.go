package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// Persisted host-dependency benchmarks (builtin-registration.md §7 step 7a): a write that computes a
// stored generated column or applies a domain check resolves its expression and, from format v84,
// verifies the host functions it recorded. Each lane updates a table of 200 rows (every row's column
// recomputed or domain applied) or one row (the per-statement resolution and verification), with a
// built-in expression and with a host function naming the int64_add kernel.

func persistedBenchDB(b *testing.B, ddl string) *jed.Database {
	b.Helper()
	must := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	eb := jed.NewEnvironmentBuilder()
	must(eb.RegisterFunction(jed.NewEngineKernelFunction("pb_plus", []string{"i64", "i64"}, "i64", "int64_add").
		WithComponentID("com.example/pb_plus").WithSemanticVersion(1)))
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: eb.Build()})
	must(err)
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE DOMAIN pos_builtin AS i64 CHECK (VALUE > 0)",
		"CREATE DOMAIN pos_host AS i64 CHECK (pb_plus(VALUE, 1) > 0)",
		ddl,
		"INSERT INTO t (id, a) SELECT g, g FROM generate_series(1, 200) AS g",
	} {
		_, err = db.Exec(ctx, sql)
		must(err)
	}
	return db
}

func benchPersistedUpdate(b *testing.B, ddl, sql string) {
	db := persistedBenchDB(b, ddl)
	defer db.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := db.Exec(ctx, sql); err != nil {
			b.Fatal(err)
		}
	}
}

const (
	persistedGenBuiltin = "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (a + 1) STORED)"
	persistedGenHost    = "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (pb_plus(a, 1)) STORED)"
	persistedDomBuiltin = "CREATE TABLE t (id i64 PRIMARY KEY, a pos_builtin)"
	persistedDomHost    = "CREATE TABLE t (id i64 PRIMARY KEY, a pos_host)"
)

func BenchmarkPersistedGeneratedBuiltin(b *testing.B) {
	benchPersistedUpdate(b, persistedGenBuiltin, "UPDATE t SET a = a + 1")
}

func BenchmarkPersistedGeneratedHost(b *testing.B) {
	benchPersistedUpdate(b, persistedGenHost, "UPDATE t SET a = a + 1")
}

func BenchmarkPersistedGeneratedBuiltinOne(b *testing.B) {
	benchPersistedUpdate(b, persistedGenBuiltin, "UPDATE t SET a = a + 1 WHERE id = 7")
}

func BenchmarkPersistedGeneratedHostOne(b *testing.B) {
	benchPersistedUpdate(b, persistedGenHost, "UPDATE t SET a = a + 1 WHERE id = 7")
}

func BenchmarkPersistedDomainBuiltin(b *testing.B) {
	benchPersistedUpdate(b, persistedDomBuiltin, "UPDATE t SET a = a + 1")
}

func BenchmarkPersistedDomainHost(b *testing.B) {
	benchPersistedUpdate(b, persistedDomHost, "UPDATE t SET a = a + 1")
}

func BenchmarkPersistedDomainBuiltinOne(b *testing.B) {
	benchPersistedUpdate(b, persistedDomBuiltin, "UPDATE t SET a = a + 1 WHERE id = 7")
}

func BenchmarkPersistedDomainHostOne(b *testing.B) {
	benchPersistedUpdate(b, persistedDomHost, "UPDATE t SET a = a + 1 WHERE id = 7")
}
