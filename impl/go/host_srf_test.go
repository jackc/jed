package jed

// Set-returning host functions and definitions (builtin-registration.md §3.4 item 1; extensibility.md
// §4.2.9) on the surface the corpus cannot express (CLAUDE.md §7): that a stream is pulled lazily and
// closed once (a LIMIT, a consumer that stops, a failure), cancellation between rows, a buffered call's
// rows charged to the query's memory, the registration errors, the v79 function entry's bytes and
// corruption checks, and a file opened without a set definition's kernel. Behavior is the corpus's
// (types/host_set_returning_jed.test, types/create_function_set_jed.test).

import (
	"bytes"
	"context"
	"sync"
	"testing"
)

// countingRows is a stream of the integers 1 … n that counts its Next and Close calls; onNext, when
// set, runs before each row (it may cancel the statement).
type countingRows struct {
	n, i   int64
	nexts  *int
	closes *int
	onNext func(i int64)
}

func (r *countingRows) Next(*HostContext) ([]Value, bool, error) {
	*r.nexts++
	if r.i >= r.n {
		return nil, false, nil
	}
	r.i++
	if r.onNext != nil {
		r.onNext(r.i)
	}
	return []Value{IntValue(r.i)}, true, nil
}

func (r *countingRows) Close() { *r.closes++ }

// countingEnv registers count_up(i64) SETOF i64, whose streams count into nexts and closes.
func countingEnv(t *testing.T, nexts, closes *int, onNext func(int64)) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	f := NewHostSetFunction("count_up", []string{"i64"}, "i64", func(_ *HostContext, a []Value) (HostRows, error) {
		var n int64
		_ = a[0].Scan(&n)
		return &countingRows{n: n, nexts: nexts, closes: closes, onNext: onNext}, nil
	})
	if err := b.RegisterFunction(f); err != nil {
		t.Fatal(err)
	}
	return b.Build()
}

// TestHostSetStreamsLazily: a lone set function under LIMIT asks its 10^15-row stream for only the rows
// the window needs, a consumer that stops reading stops the stream, and the stream is closed exactly
// once either way; a join over the call buffers its rows and still closes the stream once.
func TestHostSetStreamsLazily(t *testing.T) {
	t.Parallel()
	var nexts, closes int
	db := memDBIn(countingEnv(t, &nexts, &closes, nil))
	if got := queryJoinedInternal(t, db, "SELECT * FROM count_up(1000000000000000) LIMIT 3"); got != "1; 2; 3" {
		t.Fatalf("LIMIT 3: got %s", got)
	}
	if nexts != 3 || closes != 1 {
		t.Fatalf("LIMIT 3: %d Next calls and %d Close calls, want 3 and 1", nexts, closes)
	}
	nexts, closes = 0, 0
	if got := queryJoinedInternal(t, db, "SELECT * FROM count_up(1000000000000000) AS c WHERE c % 10 = 0 LIMIT 2 OFFSET 1"); got != "20; 30" {
		t.Fatalf("WHERE … LIMIT 2 OFFSET 1: got %s", got)
	}
	if nexts != 30 || closes != 1 {
		t.Fatalf("WHERE … LIMIT 2 OFFSET 1: %d Next calls and %d Close calls, want 30 and 1", nexts, closes)
	}

	// A consumer that stops after two rows.
	nexts, closes = 0, 0
	rows, err := db.Query(context.Background(), "SELECT * FROM count_up(1000000000000000)")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if !rows.Next() {
			t.Fatalf("row %d: %v", i+1, rows.Err())
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if nexts != 2 || closes != 1 {
		t.Fatalf("stopped consumer: %d Next calls and %d Close calls, want 2 and 1", nexts, closes)
	}

	// Exhausted: n rows and the final Next that ends the stream.
	nexts, closes = 0, 0
	if got := queryJoinedInternal(t, db, "SELECT count(*) FROM count_up(5)"); got != "5" {
		t.Fatalf("count(*): got %s", got)
	}
	if nexts != 6 || closes != 1 {
		t.Fatalf("count(*): %d Next calls and %d Close calls, want 6 and 1", nexts, closes)
	}
}

// TestHostSetCancelBetweenRows: a statement cancelled while its set function streams stops at the next
// row with 57014, and the stream is closed.
func TestHostSetCancelBetweenRows(t *testing.T) {
	t.Parallel()
	var nexts, closes int
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := memDBIn(countingEnv(t, &nexts, &closes, func(i int64) {
		if i == 5 {
			cancel()
		}
	}))
	_, err := db.Exec(ctx, "CREATE TABLE sink AS SELECT * FROM count_up(1000000)")
	if code := cancelCode(t, err); code != "57014" {
		t.Fatalf("want 57014, got %s", code)
	}
	if nexts != 5 || closes != 1 {
		t.Fatalf("%d Next calls and %d Close calls, want 5 and 1", nexts, closes)
	}
}

// TestHostSetBufferedRowsChargeMemory: a call a sort buffers admits each row to the query's memory, so
// a statement memory limit stops it (54P05); a streamed call holds no rows and runs under the same
// limit.
func TestHostSetBufferedRowsChargeMemory(t *testing.T) {
	t.Parallel()
	var nexts, closes int
	s := mustSession(memDBIn(countingEnv(t, &nexts, &closes, nil)), SessionOptions{MaxQueryMemoryBytes: 4096})
	if code := paramErrCode(t, s, "SELECT * FROM count_up(100000) AS c ORDER BY c DESC LIMIT 1"); code != "54P05" {
		t.Fatalf("buffered: got %s, want 54P05", code)
	}
	if closes != 1 {
		t.Fatalf("buffered: %d Close calls, want 1", closes)
	}
	rows, err := s.Query(context.Background(), "SELECT * FROM count_up(100000)")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Close(); err != nil || n != 100000 {
		t.Fatalf("streamed: %d rows, %v", n, err)
	}
}

// TestRegisterHostSetErrors: ROWS below 1 or on a scalar function is 22023; a TABLE function's columns
// are named, distinct and of known concrete types (42P13, 42704, 0A000); a scalar function and a set
// function never share a name (42723); a set kernel's ROWS is checked as a function's.
func TestRegisterHostSetErrors(t *testing.T) {
	t.Parallel()
	none := func(*HostContext, []Value) (HostRows, error) { return nil, nil }
	scalar := func(_ *HostContext, a []Value) (Value, error) { return a[0], nil }
	cases := []struct {
		what string
		f    *HostFunction
		code string
	}{
		{"ROWS 0", NewHostSetFunction("s", []string{"i64"}, "i64", none).WithRows(0), "22023"},
		{"ROWS on a scalar function", NewHostFunction("s", []string{"i64"}, "i64", scalar).WithRows(5), "22023"},
		{"no TABLE column", NewHostTableFunction("s", []string{"i64"}, []HostColumn{}, none), "42P13"},
		{"an unnamed TABLE column", NewHostTableFunction("s", []string{"i64"}, []HostColumn{{Type: "i64"}}, none), "42P13"},
		{"a repeated TABLE column", NewHostTableFunction("s", []string{"i64"}, []HostColumn{{"a", "i64"}, {"a", "text"}}, none), "42P13"},
		{"an unknown TABLE column type", NewHostTableFunction("s", []string{"i64"}, []HostColumn{{"a", "nosuch"}}, none), "42704"},
		{"a polymorphic TABLE column", NewHostTableFunction("s", []string{"anyelement"}, []HostColumn{{"a", "anyelement"}}, none), "0A000"},
		{"a set function", NewHostTableFunction("s", []string{"i64"}, []HostColumn{{"a", "i64"}, {"b", "text"}}, none).WithRows(3), ""},
	}
	for _, c := range cases {
		if got := errCodeOf(NewEnvironmentBuilder().RegisterFunction(c.f)); got != c.code {
			t.Errorf("%s: got %q, want %q", c.what, got, c.code)
		}
	}
	b := NewEnvironmentBuilder()
	if err := b.RegisterFunction(NewHostSetFunction("s", []string{"i64"}, "i64", none)); err != nil {
		t.Fatal(err)
	}
	if got := errCodeOf(b.RegisterFunction(NewHostFunction("s", []string{"text"}, "text", scalar))); got != "42723" {
		t.Errorf("a scalar function beside a set function: got %q, want 42723", got)
	}
	if got := errCodeOf(b.RegisterFunction(NewHostSetFunction("s", []string{"text"}, "text", none))); got != "" {
		t.Errorf("a second set function of the name: got %q", got)
	}
	for _, c := range []struct {
		what string
		k    *Kernel
		code string
	}{
		{"a set kernel ROWS 0", NewSetKernel("t.example/k.s", []KernelSlot{KernelType("i64")}, KernelType("i64"), none).WithRows(0), "22023"},
		{"ROWS on a scalar kernel", NewKernel("t.example/k.s", []KernelSlot{KernelType("i64")}, KernelType("i64"), scalar).WithRows(4), "22023"},
		{"a scalar record kernel", NewKernel("t.example/k.s", []KernelSlot{KernelType("i64")}, KernelType("record"), scalar), "42P13"},
		{"a record set kernel", NewSetKernel("t.example/k.s", []KernelSlot{KernelType("i64")}, KernelType("record"), none), ""},
	} {
		if got := errCodeOf(NewEnvironmentBuilder().RegisterKernel(c.k)); got != c.code {
			t.Errorf("%s: got %q, want %q", c.what, got, c.code)
		}
	}
}

// setKernel streams n rows of row(i) for i in 1 … n, n its first argument.
func setKernel(row func(i int64) []Value) HostSetKernel {
	return func(_ *HostContext, a []Value) (HostRows, error) {
		var n int64
		_ = a[0].Scan(&n)
		i := int64(0)
		return HostRowsFunc(func(*HostContext) ([]Value, bool, error) {
			if i >= n {
				return nil, false, nil
			}
			i++
			return row(i), true, nil
		}), nil
	}
}

var (
	setGoldenEnvOnce sync.Once
	setGoldenEnvVal  *Environment
)

// setGoldenEnv is goldenEnv's bundles plus the set-returning kernels set_function_table.jed's
// definitions bind: jed.test/k.series(i64, i64) SETOF i64 (its first argument … its second),
// jed.test/k.pairs(i64) TABLE(n i64, label text) and jed.test/k.recs(i64) SETOF record (the integer
// row number in every column).
func setGoldenEnv() *Environment {
	setGoldenEnvOnce.Do(func() {
		b := NewEnvironmentBuilder()
		if err := b.LoadUnicodeData(readSpecFixture("collation/fixtures/unicode.jucd")); err != nil {
			panic(err)
		}
		if err := b.LoadTimeZoneData(readSpecFixture("tz/fixtures/tzdata.jtz")); err != nil {
			panic(err)
		}
		series := func(_ *HostContext, a []Value) (HostRows, error) {
			var lo, hi int64
			_ = a[0].Scan(&lo)
			_ = a[1].Scan(&hi)
			return setKernel(func(i int64) []Value { return []Value{IntValue(lo + i - 1)} })(nil, []Value{IntValue(hi - lo + 1)})
		}
		for _, k := range []*Kernel{
			NewSetKernel("jed.test/k.series", []KernelSlot{KernelType("i64"), KernelType("i64")}, KernelType("i64"), series),
			NewSetKernel("jed.test/k.pairs", []KernelSlot{KernelType("i64")},
				KernelComposite(KernelField{Name: "n", Type: "i64"}, KernelField{Name: "label", Type: "text"}),
				setKernel(func(i int64) []Value { return []Value{IntValue(i), TextValue("#")} })),
			NewSetKernel("jed.test/k.recs", []KernelSlot{KernelType("i64")}, KernelType("record"),
				func(ctx *HostContext, a []Value) (HostRows, error) {
					width := ctx.ResultType().NumFields()
					return setKernel(func(i int64) []Value {
						row := make([]Value, width)
						for j := range row {
							row[j] = IntValue(i)
						}
						return row
					})(ctx, a)
				}),
		} {
			if err := b.RegisterKernel(k.WithVolatility(VolatilityImmutable)); err != nil {
				panic(err)
			}
		}
		setGoldenEnvVal = b.Build()
	})
	return setGoldenEnvVal
}

// setFunctionTableDB exercises set-returning function definitions (format v79, a function entry's
// returns byte, spec/fileformat/format.md *Function entry*): RETURNS SETOF i64, RETURNS TABLE of two
// columns and RETURNS SETOF record.
func setFunctionTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, setGoldenEnv()), SessionOptions{})
	run(t, db, "CREATE FUNCTION nums(a i64, b i64) RETURNS SETOF i64 LANGUAGE internal AS 'jed.test/k.series'")
	run(t, db, "CREATE FUNCTION labelled(i64) RETURNS TABLE(n i64, label text) LANGUAGE internal AS 'jed.test/k.pairs'")
	run(t, db, "CREATE FUNCTION recs(i64) RETURNS SETOF record LANGUAGE internal AS 'jed.test/k.recs'")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)")
	run(t, db, "INSERT INTO t VALUES (1, 2)")
	return db
}

// labelledEntry is the labelled(i64) function entry body in set_function_table.jed (format.md
// *Function entry*): name, one unnamed i64 parameter, an empty result, returns byte 2 and the columns
// n i64 and label text, kernel jed.test/k.pairs, version 0.
var labelledEntry = []byte("\x00\x08labelled\x00\x01\x00\x00\x03i64\x00\x00\x02\x00\x02\x00\x01n\x00\x03i64\x00\x05label\x00\x04text\x00\x10jed.test/k.pairs\x00\x00\x00\x00")

// A corrupt set function entry is XX001 at load: an unknown returns byte, a TABLE entry naming a
// result type or with no column, a column with an empty name.
func TestSetFunctionEntryCorruptionIsRejected(t *testing.T) {
	patched := func(patch map[int]byte) []byte {
		image := fixture(t, "set_function_table.jed")
		at := bytes.Index(image, labelledEntry)
		if at < 0 {
			t.Fatal("locate the labelled entry")
		}
		for offset, b := range patch {
			image[at+offset] = b
		}
		refreshGoldenPageCRC(image, at)
		return image
	}
	// Offsets in labelledEntry: the returns byte at 20, the column count at 21–22, the first
	// column's name length at 23–24.
	for _, c := range []struct {
		what  string
		patch map[int]byte
	}{
		{"an unknown returns byte", map[int]byte{20: 3}},
		{"a value entry with no result type", map[int]byte{20: 0}},
		{"a TABLE entry with no column", map[int]byte{22: 0}},
		{"a TABLE column with an empty name", map[int]byte{24: 0}},
	} {
		_, err := loadEngine(patched(c.patch), setGoldenEnv())
		var ee *EngineError
		if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
			t.Fatalf("%s: want XX001, got %v", c.what, err)
		}
	}
	e, err := loadEngine(patched(nil), setGoldenEnv())
	if err != nil {
		t.Fatalf("unpatched set_function_table.jed: %v", err)
	}
	got := queryJoinedInternal(t, e, "SELECT (SELECT sum(x) FROM nums(1, 4) AS x), (SELECT string_agg(label, ',') FROM labelled(2)), (SELECT sum(a + b) FROM recs(3) AS r(a i64, b i64))")
	if got != "10|#,#|12" {
		t.Fatalf("golden calls: got %s", got)
	}
}

// TestSetFunctionKernelMissingOnReopen: a file opens without a set definition's kernel; a call of it
// is XX002 when it runs, and the definition can be dropped.
func TestSetFunctionKernelMissingOnReopen(t *testing.T) {
	t.Parallel()
	e, err := loadEngine(fixture(t, "set_function_table.jed"), goldenEnv())
	if err != nil {
		t.Fatalf("the file must open: %v", err)
	}
	for _, sql := range []string{
		"SELECT * FROM nums(1, 2)",
		"SELECT * FROM labelled(1)",
		"SELECT * FROM recs(1) AS r(a i64)",
	} {
		if code := paramErrCode(t, e, sql); code != "XX002" {
			t.Fatalf("%s: got %s, want XX002", sql, code)
		}
	}
	run(t, e, "DROP FUNCTION labelled")
	if code := paramErrCode(t, e, "SELECT * FROM labelled(1)"); code != "42883" {
		t.Fatalf("after DROP: got %s, want 42883", code)
	}
}
