package jed

// The three lifecycle constructors' option handling (spec/design/api.md §2.1, §2.1.1): Create's
// path and read-only refusals, the created handle honouring its nested OpenOptions, and the
// CreateMemory round trip. Host-API surface the corpus cannot express (CLAUDE.md §7).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func requireMessage(t *testing.T, err error, code, message string) {
	t.Helper()
	var ee *EngineError
	if !errors.As(err, &ee) || ee.Code() != code || ee.Message != message {
		t.Fatalf("want %s %q, got %v", code, message, err)
	}
}

func TestCreateRejectsEmptyPath(t *testing.T) {
	t.Parallel()
	db, err := Create("", CreateOptions{})
	if db != nil {
		db.Close()
		t.Fatal("an empty path created a database")
	}
	requireMessage(t, err, "22023", "database path must not be empty")
	// The empty path is checked first, before the options.
	_, err = Create("", CreateOptions{PageSize: 1000, Open: OpenOptions{ReadOnly: true}})
	requireMessage(t, err, "22023", "database path must not be empty")
}

func TestCreateRejectsReadOnly(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ro.jed")
	db, err := Create(path, CreateOptions{Open: OpenOptions{ReadOnly: true}})
	if db != nil {
		db.Close()
		t.Fatal("a read-only create returned a database")
	}
	requireMessage(t, err, "22023", "a database cannot be created read-only")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only create touched path: %v", err)
	}
	// ReadOnly is checked before the page size.
	_, err = Create(path, CreateOptions{PageSize: 1000, Open: OpenOptions{ReadOnly: true}})
	requireMessage(t, err, "22023", "a database cannot be created read-only")
}

func TestCreateHonoursOpenCacheBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		locking Locking
		cache   int
		want    int
	}{
		{"exclusive", LockingExclusive, 4096, 4096},
		{"auto owner", LockingAuto, 8192, 8192},
		{"default", LockingNone, 0, defaultCacheBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "cache.jed")
			db, err := Create(path, CreateOptions{PageSize: 256, Open: OpenOptions{SkipFsync: true, Locking: tc.locking, CacheBytes: tc.cache}})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if got := db.core.storage.paging.capacity(); got != tc.want {
				t.Fatalf("created handle's cache budget %d, want %d", got, tc.want)
			}
			// The budget bounds the resident set once the table spans many leaves.
			if tc.cache != 0 {
				execDB(t, db, "CREATE TABLE t (id i64 PRIMARY KEY, v text)")
				for i := 0; i < 400; i += 50 {
					execDB(t, db, "INSERT INTO t SELECT g, repeat('x', 40) FROM generate_series("+itoaTest(i+1)+", "+itoaTest(i+50)+") g")
				}
				var n int64
				if err := db.QueryRow(context.Background(), "SELECT count(*) FROM t").Scan(&n); err != nil || n != 400 {
					t.Fatalf("count %d, %v", n, err)
				}
				if got, limit := db.core.storage.paging.residentLeaves(), tc.cache/256+1; got > limit {
					t.Fatalf("%d leaves resident under a %d-byte budget", got, tc.cache)
				}
			}
		})
	}
}

func TestCreateRejectsInvalidOpenLimit(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "limit.jed")
	_, err := Create(path, CreateOptions{Open: OpenOptions{CacheBytes: -3}})
	requireInvalidOption(t, err)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid create touched path: %v", err)
	}
}

func TestCreateMemoryRoundTrip(t *testing.T) {
	t.Parallel()
	db, err := CreateMemory(MemoryOptions{PageSize: 1024, MaxStorageBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.core.storage.path != "" {
		t.Fatalf("in-memory database has path %q", db.core.storage.path)
	}
	if got := db.core.pageSize(); got != 1024 {
		t.Fatalf("page size %d, want 1024", got)
	}
	execDB(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, name text)")
	execDB(t, db, "INSERT INTO t VALUES (1, 'a'), (2, 'b')")
	var name string
	if err := db.QueryRow(context.Background(), "SELECT name FROM t WHERE id = 2").Scan(&name); err != nil || name != "b" {
		t.Fatalf("got %q, %v", name, err)
	}
	if limit := db.core.storage.budget.limit; limit != 1<<20 {
		t.Fatalf("storage limit %d, want %d", limit, 1<<20)
	}
	if _, err := CreateMemory(MemoryOptions{MaxStorageBytes: -3}); err == nil {
		t.Fatal("a negative MaxStorageBytes was accepted")
	} else {
		requireInvalidOption(t, err)
	}
}
