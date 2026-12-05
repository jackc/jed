package jed

// OpenOptions.WorkMem == 0 means "the default budget" (256 MiB), NOT "unlimited" — the zero value must
// stay a safe finite budget so a bare OpenOptions{} does not silently disable spill-to-disk. Unbounded
// / never-spill is reachable only at runtime via SetWorkMem(0). This pins the options→session boundary
// that once diverged across cores (Go remapped 0→default; Rust/TS passed 0 through as unlimited). Host-
// API config surface + a deliberate cross-core alignment the corpus cannot express → a per-core unit
// test (CLAUDE.md §10). Mirrors impl/rust/tests/work_mem_options.rs and
// impl/ts/tests/work_mem_options.test.ts.

import (
	"path/filepath"
	"testing"
)

func TestOpenOptionsWorkMemZeroIsDefaultBudget(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "wm.jed")
	seed, err := create(path, databaseOptions{PageSize: DefaultPageSize, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		opts OpenOptions
		want int
	}{
		{"unset", OpenOptions{}, defaultWorkMem},
		{"explicit-zero", OpenOptions{WorkMem: 0}, defaultWorkMem}, // the regression guard: 0 ≠ unlimited
		{"explicit-budget", OpenOptions{WorkMem: 1 << 20}, 1 << 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := openWithOptions(path, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if got := db.session.workMem; got != tc.want {
				t.Fatalf("OpenOptions %+v: session workMem = %d, want %d", tc.opts, got, tc.want)
			}
		})
	}

	// The unbounded/never-spill budget is still reachable — just at runtime, via the setter (0 ⇒
	// unlimited, the runtime convention its MaxCost/MaxTempStorageBytes siblings share), never as a
	// bare-options zero value. This is the boundary the remap draws: options 0 ⇒ default, runtime 0 ⇒
	// unlimited.
	db, err := openWithOptions(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	(&Session{engine: db}).setWorkMemRaw(0)
	if got := db.session.workMem; got != 0 {
		t.Fatalf("SetWorkMem(0): runtime workMem = %d, want 0 (unlimited)", got)
	}
}

// TestHandleWorkMemReachesSessions: OpenOptions.WorkMem is the handle's default (api.md §2.1), so a
// session minted with SessionOptions.WorkMem unset starts from it, an explicit session value wins,
// and SetWorkMem(0) returns to the handle's value — for Open and Create alike. It once reached only
// the engine that opened the file, so every Database session reported 256 MiB.
func TestHandleWorkMemReachesSessions(t *testing.T) {
	t.Parallel()
	const handle, explicit = 1 << 20, 2 << 20
	path := filepath.Join(t.TempDir(), "handle_wm.jed")
	created, err := Create(path, CreateOptions{Open: OpenOptions{SkipFsync: true, Locking: LockingNone, WorkMem: handle}})
	if err != nil {
		t.Fatal(err)
	}
	opened := func() *Database {
		if err := created.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := Open(path, OpenOptions{SkipFsync: true, Locking: LockingNone, WorkMem: handle})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	for _, tc := range []struct {
		name string
		db   func() *Database
	}{{"create", func() *Database { return created }}, {"open", opened}} {
		db := tc.db()
		s, err := db.Session(SessionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := s.WorkMem(); got != handle {
			t.Fatalf("%s: unset session WorkMem = %d, want the handle's %d", tc.name, got, handle)
		}
		if err := s.SetWorkMem(explicit); err != nil {
			t.Fatal(err)
		}
		if err := s.SetWorkMem(0); err != nil {
			t.Fatal(err)
		}
		if got := s.WorkMem(); got != handle {
			t.Fatalf("%s: SetWorkMem(0) = %d, want the handle's %d", tc.name, got, handle)
		}
		s.Close()
		s, err = db.Session(SessionOptions{WorkMem: explicit})
		if err != nil {
			t.Fatal(err)
		}
		if got := s.WorkMem(); got != explicit {
			t.Fatalf("%s: explicit session WorkMem = %d, want %d", tc.name, got, explicit)
		}
		s.Close()
		if tc.name == "open" {
			db.Close()
		}
	}

	// An Unlimited handle gives Unlimited sessions; an in-memory handle keeps the default.
	path2 := filepath.Join(t.TempDir(), "unl_wm.jed")
	db, err := Create(path2, CreateOptions{Open: OpenOptions{SkipFsync: true, Locking: LockingNone, WorkMem: Unlimited}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := db.Session(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.WorkMem(); got != Unlimited {
		t.Fatalf("Unlimited handle: session WorkMem = %d, want Unlimited", got)
	}
	mem := memDB()
	defer mem.Close()
	ms, err := mem.Session(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	if got := ms.WorkMem(); got != defaultWorkMem {
		t.Fatalf("in-memory session WorkMem = %d, want %d", got, defaultWorkMem)
	}
}
