package jed

import (
	"context"
	"testing"
)

// seededEnv returns an environment on the provided deterministic random source (seed) + a manual
// clock — the test / reproducible path (spec/design/entropy.md §6).
func seededEnv(seed uint64, clock int64) *Environment {
	b := NewEnvironmentBuilder()
	b.SetRandomSource(NewSeededRandom(seed))
	b.SetClockSource(NewManualClock(clock))
	return b.Build()
}

func TestSplitmix64PinnedVectors(t *testing.T) {
	t.Parallel()
	// The provided seeded source must fill bytes from the spec'd byte-exact stream (entropy.md §2).
	// seed 1 → 910a2dec89025cc1, beeb8da1658eec67, f893a2eefb32555e (big-endian).
	src := NewSeededRandom(1)
	buf := make([]byte, 24)
	if err := src.Fill(buf); err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x91, 0x0a, 0x2d, 0xec, 0x89, 0x02, 0x5c, 0xc1,
		0xbe, 0xeb, 0x8d, 0xa1, 0x65, 0x8e, 0xec, 0x67,
		0xf8, 0x93, 0xa2, 0xee, 0xfb, 0x32, 0x55, 0x5e,
	}
	if string(buf) != string(want) {
		t.Fatalf("seeded source bytes = %x, want %x", buf, want)
	}
	// Reseed restarts the stream exactly as a fresh source.
	src.Reseed(1)
	again := make([]byte, 24)
	if err := src.Fill(again); err != nil {
		t.Fatal(err)
	}
	if string(again) != string(want) {
		t.Fatalf("reseeded source bytes = %x, want %x", again, want)
	}
}

func TestUUIDv4DeterministicAndWellFormed(t *testing.T) {
	t.Parallel()
	env := seededEnv(1, 0)
	r := newStmtRng(nil)
	b, err := r.uuidV4(env)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := parseUUID("910a2dec-8902-4cc1-beeb-8da1658eec67")
	if string(b) != string(want) {
		t.Fatalf("uuidv4 = %x, want %x", b, want)
	}
	if v, ok := uuidExtractVersion(b); !ok || v != 4 {
		t.Fatalf("version = %d (%v), want 4", v, ok)
	}
}

func TestUUIDv7EmbedsClockAndIsMonotonic(t *testing.T) {
	t.Parallel()
	clock := int64(1_721_056_591_872_000)
	env := seededEnv(42, clock)
	r := newStmtRng(nil)
	a, err := r.uuidV7(env, clock)
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.uuidV7(env, clock)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := uuidExtractVersion(a); !ok || v != 7 {
		t.Fatalf("version = %d (%v), want 7", v, ok)
	}
	if mc, ok := uuidExtractTimestampMicros(a); !ok || mc != 1_721_056_591_872_000 {
		t.Fatalf("timestamp = %d (%v)", mc, ok)
	}
	if string(a) >= string(b) {
		t.Fatalf("uuidv7 must be monotonic within a statement-millisecond: %x !< %x", a, b)
	}
}

func TestUnseededPathUsesOSEntropyAndWallClock(t *testing.T) {
	t.Parallel()
	// The PRODUCTION path: the empty environment's default sources → crypto/rand per draw + the wall
	// clock. Assert only STRUCTURAL invariants so the outcome is deterministic.
	env := NewEnvironment()
	r := newStmtRng(nil)
	v4, err := r.uuidV4(env)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := uuidExtractVersion(v4); !ok || v != 4 {
		t.Fatalf("version = %d (%v), want 4", v, ok)
	}
	v7, err := r.uuidV7(env, r.statementClockMicros(env))
	if err != nil {
		t.Fatal(err)
	}
	if mc, ok := uuidExtractTimestampMicros(v7); !ok || mc <= 1_577_836_800_000_000 {
		t.Fatalf("v7 timestamp = %d (%v), want a plausible wall-clock instant", mc, ok)
	}
}

func TestUUIDv7RejectsOutOfRange(t *testing.T) {
	t.Parallel()
	env := seededEnv(1, 0)
	r := newStmtRng(nil)
	if _, err := r.uuidV7(env, -1000000); err == nil {
		t.Fatal("expected 22008 for a pre-epoch clock")
	}
}

func TestAdvancingClockStepsPerReadAndNowCaches(t *testing.T) {
	t.Parallel()
	// The advancing clock yields start, start+step, … one increment per read (entropy.md §6).
	clk := NewAdvancingClock(1000, 1)
	for i, want := range []int64{1000, 1001, 1002} {
		if got := clk.NowMicros(); got != want {
			t.Fatalf("advancing read %d = %d, want %d", i, got, want)
		}
	}
	// Reset restarts it exactly as a fresh clock.
	clk.Reset(1000, 1)
	if got := clk.NowMicros(); got != 1000 {
		t.Fatalf("reset read = %d, want 1000", got)
	}
	// The statement clock (statementClockMicros, uuidv7's) and the transaction clock
	// (transactionClockMicros, now()'s) read ONCE and cache: the first read, 1000, resolves both, and
	// they stay 1000 even as clock_timestamp() (clockNowMicros) keeps advancing the SAME source — the
	// stable-vs-volatile distinction, made deterministic.
	b := NewEnvironmentBuilder()
	b.SetClockSource(NewAdvancingClock(1000, 1))
	env := b.Build()
	r := newStmtRng(nil)
	if got := r.statementClockMicros(env); got != 1000 {
		t.Fatalf("first statement clock = %d, want 1000", got)
	}
	if got := r.clockNowMicros(env); got != 1001 {
		t.Fatalf("first clock_timestamp = %d, want 1001", got)
	}
	if got := r.clockNowMicros(env); got != 1002 {
		t.Fatalf("second clock_timestamp = %d, want 1002", got)
	}
	if got := r.statementClockMicros(env); got != 1000 {
		t.Fatalf("statement clock after advances = %d, want cached 1000", got)
	}
	if got := r.transactionClockMicros(env); got != 1000 {
		t.Fatalf("transaction clock = %d, want the shared first read 1000", got)
	}
	// A clock_timestamp() read made first resolves the transaction clock but not the statement clock
	// (entropy.md §1): the next statement over the same transaction cell reads afresh for uuidv7.
	r = newStmtRng(nil)
	if got := r.clockNowMicros(env); got != 1003 {
		t.Fatalf("first-read clock_timestamp = %d, want 1003", got)
	}
	if got := r.transactionClockMicros(env); got != 1003 {
		t.Fatalf("transaction clock = %d, want clock_timestamp's read 1003", got)
	}
	if got := r.statementClockMicros(env); got != 1004 {
		t.Fatalf("statement clock = %d, want a fresh read 1004", got)
	}
	next := newStmtRng(r.tx)
	if got := next.transactionClockMicros(env); got != 1003 {
		t.Fatalf("next statement's transaction clock = %d, want the shared cell's 1003", got)
	}
	if got := next.statementClockMicros(env); got != 1005 {
		t.Fatalf("next statement clock = %d, want a fresh read 1005", got)
	}
}

func TestManualClockSetAndAdvance(t *testing.T) {
	t.Parallel()
	clk := NewManualClock(5)
	if got := clk.NowMicros(); got != 5 {
		t.Fatalf("manual clock = %d, want 5", got)
	}
	if got := clk.NowMicros(); got != 5 {
		t.Fatalf("manual clock must not move on read: %d", got)
	}
	clk.Advance(10)
	if got := clk.NowMicros(); got != 15 {
		t.Fatalf("advanced manual clock = %d, want 15", got)
	}
	clk.Set(-3)
	if got := clk.NowMicros(); got != -3 {
		t.Fatalf("set manual clock = %d, want -3", got)
	}
}

// A cursor's statement keeps its one StmtRng across fetches (entropy.md §5 "One StmtRng per
// statement"): a statement run on the same session between two fetches mints its own StmtRng and
// never moves the cursor's statement clock, and a deferred cursor resolves its clock once for all its
// arms. The corpus runs one record at a time, so interleaving a cursor with a later statement is
// host-API surface only this test reaches. An advancing clock makes every fresh read distinct.
func TestCursorKeepsItsStatementClock(t *testing.T) {
	t.Parallel()
	const start, step int64 = 1_721_056_591_872_000, 1_000_000
	clock := NewAdvancingClock(start, step)
	b := NewEnvironmentBuilder()
	b.SetClockSource(clock)
	s := mustSession(memDBIn(b.Build()), SessionOptions{})
	defer s.Close()
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY)",
		"INSERT INTO t VALUES (1), (2), (3)",
	} {
		if _, err := queryOutcome(s, sql, nil); err != nil {
			t.Fatalf("setup %q: %v", sql, err)
		}
	}
	micros := func(v Value) int64 {
		t.Helper()
		if v.kind != ValTimestamptz {
			t.Fatalf("expected timestamptz, got %v", v)
		}
		return v.num
	}

	// A streaming scan cursor: the first fetch resolves the statement clock (start); a statement run
	// before the next fetch reads its own (start + step); the remaining fetches keep start.
	clock.Reset(start, step)
	rows, err := s.queryValues("SELECT now() FROM t", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatalf("no first row: %v", rows.Err())
	}
	if got := micros(rows.Row()[0]); got != start {
		t.Fatalf("first fetch now() = %d, want %d", got, start)
	}
	if got := micros(castOne(t, s, "SELECT now()")); got != start+step {
		t.Fatalf("interleaved statement now() = %d, want %d", got, start+step)
	}
	n := 1
	for rows.Next() {
		n++
		if got := micros(rows.Row()[0]); got != start {
			t.Fatalf("fetch %d now() = %d, want the cursor's statement clock %d", n, got, start)
		}
	}
	if err := rows.Err(); err != nil || n != 3 {
		t.Fatalf("drain: %d rows, %v", n, err)
	}

	// A deferred set-operation cursor runs at its first fetch, after a later statement read the
	// clock: both arms share the cursor's own statement clock (start + step), not the later
	// statement's (start), and not one read per arm.
	clock.Reset(start, step)
	rows, err = s.queryValues("SELECT now() UNION ALL SELECT now()", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := micros(castOne(t, s, "SELECT now()")); got != start {
		t.Fatalf("interleaved statement now() = %d, want %d", got, start)
	}
	n = 0
	for rows.Next() {
		n++
		if got := micros(rows.Row()[0]); got != start+step {
			t.Fatalf("arm %d now() = %d, want %d", n, got, start+step)
		}
	}
	if err := rows.Err(); err != nil || n != 2 {
		t.Fatalf("drain: %d rows, %v", n, err)
	}
}

// The transaction clock (entropy.md §1): the host API's blocks — Session.Begin and Session.BeginFunc
// (the View/Update form) — share one clock across their statements, resolved by the block's first
// clock read, while uuidv7's statement clock takes a fresh read per statement. A cursor opened in a
// block keeps the block's transaction clock after COMMIT and after a later block resolves a different
// one. The corpus cannot express the host-API blocks or a cursor interleaved with later statements.
// An advancing clock makes every fresh read distinct.
func TestTransactionClockSpansHostBlocksAndCursors(t *testing.T) {
	t.Parallel()
	const start, step int64 = 1_721_056_591_872_000, 1_000_000
	ctx := context.Background()
	clock := NewAdvancingClock(start, step)
	b := NewEnvironmentBuilder()
	b.SetClockSource(clock)
	s := mustSession(memDBIn(b.Build()), SessionOptions{})
	defer s.Close()
	for _, sql := range []string{
		"CREATE TABLE t (id i32 PRIMARY KEY)",
		"INSERT INTO t VALUES (1), (2), (3)",
	} {
		if _, err := queryOutcome(s, sql, nil); err != nil {
			t.Fatalf("setup %q: %v", sql, err)
		}
	}
	micros := func(v Value) int64 {
		t.Helper()
		if v.kind != ValTimestamptz {
			t.Fatalf("expected timestamptz, got %v", v)
		}
		return v.num
	}
	one := func(q func(string, []Value) (*Rows, error), sql string) []Value {
		t.Helper()
		rows, err := q(sql, nil)
		if err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("%q: no row: %v", sql, rows.Err())
		}
		return rows.Row()
	}

	// Session.Begin: the first statement resolves the block's clock (start); later statements reuse it
	// while uuidv7 and clock_timestamp() each take a fresh read.
	clock.Reset(start, step)
	tx, err := s.Begin(ctx, TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := micros(one(tx.queryValues, "SELECT now()")[0]); got != start {
		t.Fatalf("block now() = %d, want %d", got, start)
	}
	row := one(tx.queryValues, "SELECT now(), uuid_extract_timestamp(uuidv7()), clock_timestamp(), CURRENT_DATE = 'today'::date")
	if got := micros(row[0]); got != start {
		t.Fatalf("second statement now() = %d, want %d", got, start)
	}
	if got := micros(row[1]); got != start+step {
		t.Fatalf("second statement uuidv7 instant = %d, want the statement clock %d", got, start+step)
	}
	if got := micros(row[2]); got != start+2*step {
		t.Fatalf("second statement clock_timestamp() = %d, want %d", got, start+2*step)
	}
	// A cursor opened in the block: its first fetch reads the block's clock.
	cur, err := tx.queryValues("SELECT now() FROM t", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cur.Next() {
		t.Fatalf("no first cursor row: %v", cur.Err())
	}
	if got := micros(cur.Row()[0]); got != start {
		t.Fatalf("cursor first fetch now() = %d, want %d", got, start)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// BeginFunc (read only): a new block resolves a new clock (the next read), shared by its
	// statements; the cursor still yields the committed block's clock.
	var blockClock int64
	err = s.BeginFunc(ctx, TxOptions{AccessMode: ReadOnly}, func(tx *Transaction) error {
		blockClock = micros(one(tx.queryValues, "SELECT clock_timestamp()")[0])
		if got := micros(one(tx.queryValues, "SELECT now()")[0]); got != blockClock {
			t.Fatalf("view block now() = %d, want its first read %d", got, blockClock)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if blockClock != start+3*step {
		t.Fatalf("view block clock = %d, want %d", blockClock, start+3*step)
	}
	n := 1
	for cur.Next() {
		n++
		if got := micros(cur.Row()[0]); got != start {
			t.Fatalf("cursor fetch %d now() = %d, want the committed block's clock %d", n, got, start)
		}
	}
	if err := cur.Err(); err != nil || n != 3 {
		t.Fatalf("drain: %d rows, %v", n, err)
	}

	// Outside a block each statement is its own transaction: a fresh read.
	if got := micros(castOne(t, s, "SELECT now()")); got != start+4*step {
		t.Fatalf("autocommit now() = %d, want %d", got, start+4*step)
	}
}
