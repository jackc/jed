package jed

// Host window functions and definitions (builtin-registration.md §3.4 item 5; extensibility.md
// §4.2.10) on the surface the corpus cannot express (CLAUDE.md §7): the accessor's bounds at extreme
// offsets and its partition state, cancellation between rows, the argument cache charged to the
// query's memory, the registration errors, the v80 function entry's bytes and corruption checks, and
// a file opened without a window definition's kernel. Behavior is the corpus's
// (types/host_window_jed.test, types/create_function_window_jed.test).

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
)

// TestRegisterHostWindowErrors: frame sensitivity belongs to a window function or kernel (22023); a
// window function or kernel takes no prepare hook or size-scaled cost (0A000) and no ROWS (22023);
// one kind per name (42723), a built-in window function's name aside.
func TestRegisterHostWindowErrors(t *testing.T) {
	t.Parallel()
	win := func(_ *HostContext, w *HostWindow) (Value, error) { return IntValue(w.CurrentPosition()), nil }
	scalar := func(_ *HostContext, a []Value) (Value, error) { return a[0], nil }
	prep := func(*HostContext) (any, error) { return nil, nil }
	cases := []struct {
		what string
		f    *HostFunction
		code string
	}{
		{"frame-sensitive scalar function", NewHostFunction("w", []string{"i64"}, "i64", scalar).WithFrameSensitive(false), "22023"},
		{"a prepare hook", NewHostWindowFunction("w", nil, "i64", win).WithPrepare(prep), "0A000"},
		{"a size-scaled cost", NewHostWindowFunction("w", []string{"text"}, "i64", win).WithSizeCost(1), "0A000"},
		{"ROWS", NewHostWindowFunction("w", nil, "i64", win).WithRows(5), "22023"},
		{"a built-in scalar name", NewHostWindowFunction("abs", []string{"i64"}, "i64", win), "42723"},
		{"a built-in aggregate name", NewHostWindowFunction("count", []string{"i64"}, "i64", win), "42723"},
		{"a built-in window name", NewHostWindowFunction("row_number", []string{"i64"}, "i64", win), ""},
		{"a window function", NewHostWindowFunction("w", []string{"i64"}, "i64", win).WithFrameSensitive(true).WithCost(4), ""},
	}
	for _, c := range cases {
		if got := errCodeOf(NewEnvironmentBuilder().RegisterFunction(c.f)); got != c.code {
			t.Errorf("%s: got %q, want %q", c.what, got, c.code)
		}
	}
	b := NewEnvironmentBuilder()
	if err := b.RegisterFunction(NewHostWindowFunction("w", nil, "i64", win)); err != nil {
		t.Fatal(err)
	}
	if got := errCodeOf(b.RegisterFunction(NewHostFunction("w", []string{"text"}, "text", scalar))); got != "42723" {
		t.Errorf("a scalar function beside a window function: got %q, want 42723", got)
	}
	if got := errCodeOf(b.RegisterFunction(NewHostWindowFunction("w", []string{"text"}, "i64", win))); got != "" {
		t.Errorf("a second window function of the name: got %q", got)
	}
	for _, c := range []struct {
		what string
		k    *Kernel
		code string
	}{
		{"frame-sensitive scalar kernel", NewKernel("t.example/k.w", nil, KernelType("i64"), scalar).WithFrameSensitive(true), "22023"},
		{"a window kernel prepare hook", NewWindowKernel("t.example/k.w", nil, KernelType("i64"), win).WithPrepare(prep), "0A000"},
		{"a window kernel size cost", NewWindowKernel("t.example/k.w", []KernelSlot{KernelType("text")}, KernelType("i64"), win).WithSizeCost(2), "0A000"},
		{"a window kernel ROWS", NewWindowKernel("t.example/k.w", nil, KernelType("i64"), win).WithRows(3), "22023"},
		{"a window kernel", NewWindowKernel("t.example/k.w", nil, KernelType("i64"), win).WithFrameSensitive(true), ""},
	} {
		if got := errCodeOf(NewEnvironmentBuilder().RegisterKernel(c.k)); got != c.code {
			t.Errorf("%s: got %q, want %q", c.what, got, c.code)
		}
	}
}

// probeWindowEnv registers probe(i64) → text, frame-sensitive: at each row, the accessor's answers at
// extreme and edge offsets, and a count of its calls kept as partition state; reader(text) → i64 reads
// its argument at every row of the partition at the partition's first row; stopper() → i64 calls
// onRow before each row.
func probeWindowEnv(t *testing.T, onRow func(pos int64)) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	probe := func(_ *HostContext, w *HostWindow) (Value, error) {
		var parts []string
		in := func(arg int, off int64, seek WindowSeek) {
			v, ok, err := w.ArgInPartition(arg, off, seek)
			parts = append(parts, fmt.Sprintf("%v:%v:%v", v, ok, errCodeOf(err)))
		}
		fr := func(arg int, off int64, seek WindowSeek) {
			v, ok, err := w.ArgInFrame(arg, off, seek)
			parts = append(parts, fmt.Sprintf("%v:%v:%v", v, ok, errCodeOf(err)))
		}
		in(0, math.MaxInt64, WindowSeekCurrent)
		in(0, math.MinInt64, WindowSeekCurrent)
		in(0, math.MinInt64, WindowSeekTail)
		in(0, -1, WindowSeekHead)
		in(0, 1, WindowSeekTail)
		in(0, 0, WindowSeekTail)
		fr(0, math.MinInt64, WindowSeekTail)
		fr(0, math.MaxInt64, WindowSeekHead)
		fr(0, -1, WindowSeekHead)
		fr(0, 1, WindowSeekTail)
		fr(0, 0, WindowSeekHead)
		n, _ := w.PartitionState().(int)
		w.SetPartitionState(n + 1)
		parts = append(parts, fmt.Sprint(n+1))
		return TextValue(strings.Join(parts, " ")), nil
	}
	reader := func(_ *HostContext, w *HostWindow) (Value, error) {
		if w.CurrentPosition() == 0 {
			for p := range w.PartitionRowCount() {
				if _, _, err := w.ArgInPartition(0, p, WindowSeekHead); err != nil {
					return Value{}, err
				}
			}
		}
		return IntValue(w.CurrentPosition()), nil
	}
	stopper := func(_ *HostContext, w *HostWindow) (Value, error) {
		onRow(w.CurrentPosition())
		return IntValue(w.CurrentPosition()), nil
	}
	for _, f := range []*HostFunction{
		NewHostWindowFunction("probe", []string{"i64"}, "text", probe).WithFrameSensitive(true),
		NewHostWindowFunction("reader", []string{"text"}, "i64", reader),
		NewHostWindowFunction("stopper", nil, "i64", stopper),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	return b.Build()
}

// TestHostWindowAccessorBounds: offsets past either end — the extreme int64s included — read NULL and
// out of the partition or frame without overflowing; the frame's head and tail read inward only; the
// partition state starts empty in each partition.
func TestHostWindowAccessorBounds(t *testing.T) {
	t.Parallel()
	db := memDBIn(probeWindowEnv(t, func(int64) {}))
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, g i32, n i64)")
	run(t, db, "INSERT INTO t VALUES (1, 1, 10), (2, 1, 20), (3, 2, 30)")
	got := queryJoinedInternal(t, db, "SELECT probe(n) OVER (PARTITION BY g ORDER BY id ROWS BETWEEN CURRENT ROW AND 1 FOLLOWING) FROM t ORDER BY id")
	want := strings.Join([]string{
		"NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: NULL:false: NULL:false: NULL:false: NULL:false: 10:true: 1",
		"NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: 2",
		"NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 30:true: NULL:false: NULL:false: NULL:false: NULL:false: 30:true: 1",
	}, "; ")
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// TestHostWindowArgumentsChargeMemory: an argument value the kernel reads is kept for the partition and
// charged to the query's memory, so a statement memory limit stops a kernel that reads every row's
// large argument (54P05) while one that reads none runs under it.
func TestHostWindowArgumentsChargeMemory(t *testing.T) {
	t.Parallel()
	s := mustSession(memDBIn(probeWindowEnv(t, func(int64) {})), SessionOptions{MaxQueryMemoryBytes: 256 << 10})
	run(t, s, "CREATE TABLE t (id i32 PRIMARY KEY)")
	run(t, s, "INSERT INTO t SELECT g FROM generate_series(1, 100) AS g")
	if got := queryJoinedInternal(t, s, "SELECT max(r) FROM (SELECT stopper() OVER () AS r FROM t) AS q"); got != "99" {
		t.Fatalf("stopper: got %s", got)
	}
	if code := paramErrCode(t, s, "SELECT reader(repeat('x', 10000) || id::text) OVER () FROM t"); code != "54P05" {
		t.Fatalf("reader: got %s, want 54P05", code)
	}
}

// TestHostWindowCancelBetweenRows: a statement cancelled during a window kernel's call stops after it
// with 57014; the kernel is not called again.
func TestHostWindowCancelBetweenRows(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	db := memDBIn(probeWindowEnv(t, func(pos int64) {
		calls++
		if pos == 4 {
			cancel()
		}
	}))
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	run(t, db, "INSERT INTO t SELECT g FROM generate_series(1, 1000) AS g")
	_, err := db.Exec(ctx, "CREATE TABLE sink AS SELECT stopper() OVER () FROM t")
	if code := cancelCode(t, err); code != "57014" {
		t.Fatalf("want 57014, got %s", code)
	}
	if calls != 5 {
		t.Fatalf("%d kernel calls, want 5", calls)
	}
}

var (
	windowGoldenEnvOnce sync.Once
	windowGoldenEnvVal  *Environment
)

// windowGoldenEnv is goldenEnv's bundles plus the window kernels window_function_table.jed's
// definitions bind: jed.test/k.rn() → i64 (the position + 1) and jed.test/k.lag(anyelement, i64) →
// anyelement (the value the second argument's rows before).
func windowGoldenEnv() *Environment {
	windowGoldenEnvOnce.Do(func() {
		b := NewEnvironmentBuilder()
		if err := b.LoadUnicodeData(readSpecFixture("collation/fixtures/unicode.jucd")); err != nil {
			panic(err)
		}
		if err := b.LoadTimeZoneData(readSpecFixture("tz/fixtures/tzdata.jtz")); err != nil {
			panic(err)
		}
		for _, k := range []*Kernel{
			NewWindowKernel("jed.test/k.rn", nil, KernelType("i64"), func(_ *HostContext, w *HostWindow) (Value, error) {
				return IntValue(w.CurrentPosition() + 1), nil
			}),
			NewWindowKernel("jed.test/k.lag", []KernelSlot{KernelType("anyelement"), KernelType("i64")}, KernelType("anyelement"),
				func(_ *HostContext, w *HostWindow) (Value, error) {
					off, err := w.ArgCurrent(1)
					if err != nil {
						return Value{}, err
					}
					var n int64
					_ = off.Scan(&n)
					v, _, err := w.ArgInPartition(0, -n, WindowSeekCurrent)
					return v, err
				}),
		} {
			if err := b.RegisterKernel(k.WithVolatility(VolatilityImmutable)); err != nil {
				panic(err)
			}
		}
		windowGoldenEnvVal = b.Build()
	})
	return windowGoldenEnvVal
}

// windowFunctionTableDB exercises window function definitions (format v80, a function entry's returns
// byte 3, spec/fileformat/format.md *Function entry*).
func windowFunctionTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, windowGoldenEnv()), SessionOptions{})
	run(t, db, "CREATE FUNCTION rn() RETURNS i64 WINDOW LANGUAGE internal AS 'jed.test/k.rn'")
	run(t, db, "CREATE FUNCTION prev(v anyelement, n i64 DEFAULT 1) RETURNS anyelement WINDOW LANGUAGE internal AS 'jed.test/k.lag'")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)")
	run(t, db, "INSERT INTO t VALUES (1, 2)")
	return db
}

// rnEntry is the rn() function entry body in window_function_table.jed (format.md *Function entry*):
// name, no parameter, result i64, returns byte 3, kernel jed.test/k.rn, version 0.
var rnEntry = []byte("\x00\x02rn\x00\x00\x00\x03i64\x03\x00\x0djed.test/k.rn\x00\x00\x00\x00")

// A corrupt window function entry is XX001 at load: an unknown returns byte. The unpatched file
// reads its definitions back and calls them.
func TestWindowFunctionEntryCorruptionIsRejected(t *testing.T) {
	t.Parallel()
	patched := func(patch map[int]byte) []byte {
		image := fixture(t, "window_function_table.jed")
		at := bytes.Index(image, rnEntry)
		if at < 0 {
			t.Fatal("locate the rn entry")
		}
		for offset, b := range patch {
			image[at+offset] = b
		}
		refreshGoldenPageCRC(image, at)
		return image
	}
	// The returns byte is at offset 11 of rnEntry.
	_, err := loadEngine(patched(map[int]byte{11: 4}), windowGoldenEnv())
	var ee *EngineError
	if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
		t.Fatalf("an unknown returns byte: want XX001, got %v", err)
	}
	e, err := loadEngine(patched(nil), windowGoldenEnv())
	if err != nil {
		t.Fatalf("unpatched window_function_table.jed: %v", err)
	}
	run(t, e, "INSERT INTO t VALUES (2, 5), (3, 7)")
	if got := queryJoinedInternal(t, e, "SELECT id, rn() OVER (ORDER BY id), prev(n) OVER (ORDER BY id), prev(n, 2) OVER (ORDER BY id) FROM t ORDER BY id"); got != "1|1|NULL|NULL; 2|2|2|NULL; 3|3|5|2" {
		t.Fatalf("golden calls: got %s", got)
	}
	if got := queryJoinedInternal(t, e, "SELECT definition FROM jed_functions WHERE name = 'rn'"); got != "CREATE FUNCTION rn() RETURNS i64 LANGUAGE internal WINDOW AS 'jed.test/k.rn'" {
		t.Fatalf("jed_functions: got %s", got)
	}
}

// TestWindowFunctionKernelMissingOnReopen: a file opens without a window definition's kernel; a call of
// it is XX002 when it runs, a call without OVER is still 42809, and the definition can be dropped.
func TestWindowFunctionKernelMissingOnReopen(t *testing.T) {
	t.Parallel()
	e, err := loadEngine(fixture(t, "window_function_table.jed"), goldenEnv())
	if err != nil {
		t.Fatalf("the file must open: %v", err)
	}
	if code := paramErrCode(t, e, "SELECT rn() OVER () FROM t"); code != "XX002" {
		t.Fatalf("call: got %s, want XX002", code)
	}
	if code := paramErrCode(t, e, "SELECT rn() FROM t"); code != "42809" {
		t.Fatalf("no OVER: got %s, want 42809", code)
	}
	run(t, e, "DROP FUNCTION rn")
	if code := paramErrCode(t, e, "SELECT rn() OVER () FROM t"); code != "42883" {
		t.Fatalf("after DROP: got %s, want 42883", code)
	}
}
