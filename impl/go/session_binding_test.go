package jed

import (
	"context"
	"testing"
)

// The shared host_context and host_bindings suites exercise SQL calls and rollback.
// Here the host supplies keys and reuses options, statements and live cursors.
func TestSessionBindingIdentity(t *testing.T) {
	t.Parallel()
	a, b := NewSessionKey[int64](), NewSessionKey[int64]()
	copyA := a
	payload := NewSessionKey[any]()
	read := NewHostFunction("read_keys", nil, "i64", func(ctx *HostContext, _ []Value) (Value, error) {
		x, ok, err := copyA.Get(ctx)
		if err != nil || !ok {
			return NullValue(), err
		}
		y, ok, err := b.Get(ctx)
		if err != nil || !ok {
			return NullValue(), err
		}
		v, ok, err := payload.Get(ctx)
		if err != nil || !ok || v != nil {
			return NullValue(), err
		}
		return IntValue(x*10 + y), nil
	}).WithVolatility(VolatilityStable)
	db := memDBIn(envWith(t, read))
	defer db.Close()
	for _, bindings := range [][]SessionBinding{
		{a.Bind(0), copyA.Bind(1)}, {{}}, {SessionKey[int64]{}.Bind(0)},
	} {
		_, err := db.Session(SessionOptions{Bindings: bindings})
		wantCode(t, err, "22023")
	}
	opts := SessionOptions{Bindings: []SessionBinding{a.Bind(0), b.Bind(7), payload.Bind(nil)}}
	first := mustSession(db, opts)
	defer first.Close()
	opts.Bindings[0] = a.Bind(4)
	second := mustSession(db, opts)
	defer second.Close()
	// A stored view also reads the caller's bindings even if created by another session.
	sessExec(t, first, "CREATE VIEW caller AS SELECT read_keys() AS id")
	stmt, err := first.Prepare("SELECT id FROM caller")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		s    *Session
		want int64
	}{{first, 7}, {second, 47}, {first, 7}} {
		var got int64
		if err := c.s.QueryRowPrepared(context.Background(), stmt).Scan(&got); err != nil || got != c.want {
			t.Fatalf("got %d, %v, want %d", got, err, c.want)
		}
	}
	unbound := mustSession(db, SessionOptions{})
	defer unbound.Close()
	if !oneVal(t, unbound, "SELECT id FROM caller").IsNull() {
		t.Fatal("binding leaked to new session")
	}
}

func TestSessionBindingLazyCursors(t *testing.T) {
	t.Parallel()
	inits := 0
	key := NewSessionKeyWithInitializer(func() *int64 {
		inits++
		return new(int64)
	})
	f := NewHostFunction("bump", nil, "i64", func(ctx *HostContext, _ []Value) (Value, error) {
		v, _, err := key.Get(ctx)
		if err != nil {
			return Value{}, err
		}
		*v++
		return IntValue(*v), nil
	}).WithVolatility(VolatilityVolatile)
	db := memDBIn(envWith(t, f))
	defer db.Close()
	sessExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	sessExec(t, db, "INSERT INTO t VALUES (1), (2)")
	initial := int64(40)
	override := mustSession(db, SessionOptions{Bindings: []SessionBinding{key.Bind(&initial)}})
	defer override.Close()
	if v := oneVal(t, override, "SELECT bump()"); v.num != 41 || inits != 0 {
		t.Fatalf("override gave %v, %d initializations", v, inits)
	}
	opts := SessionOptions{Bindings: []SessionBinding{NewSessionKey[string]().Bind("shared options")}}
	a, b := mustSession(db, opts), mustSession(db, opts)
	defer b.Close()
	stmt, err := a.Prepare("SELECT bump() FROM t")
	if err != nil {
		t.Fatal(err)
	}
	open := func(s *Session) *Rows {
		t.Helper()
		rows, err := s.QueryPrepared(context.Background(), stmt)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rows.Close() })
		return rows
	}
	left, right := open(a), open(b)
	if inits != 0 {
		t.Fatalf("opening cursors initialized %d values", inits)
	}
	if v := oneVal(t, a, "SELECT bump()"); v.num != 1 {
		t.Fatalf("first bump gave %v", v)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		rows *Rows
		want int64
	}{{left, 2}, {right, 1}, {left, 3}, {right, 2}} {
		if !step.rows.Next() {
			t.Fatalf("cursor ended early: %v", step.rows.Err())
		}
		var got int64
		if err := step.rows.Scan(&got); err != nil || got != step.want {
			t.Fatalf("got %d, %v, want %d", got, err, step.want)
		}
	}
	if inits != 2 {
		t.Fatalf("initialized %d times, want 2", inits)
	}
}

func TestSessionBindingRefusedReads(t *testing.T) {
	t.Parallel()
	inits := 0
	key := NewSessionKeyWithInitializer(func() int64 { inits++; return 42 })
	ignore := func(ctx *HostContext, _ []Value) (Value, error) {
		_, _, _ = key.Get(ctx)
		return IntValue(0), nil
	}
	b := NewEnvironmentBuilder()
	if err := b.RegisterFunction(NewHostFunction("forbidden", nil, "i64", ignore).WithVolatility(VolatilityImmutable)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(NewHostFunction("prep", nil, "i64", ignore).
		WithVolatility(VolatilityStable).WithPrepare(func(ctx *HostContext) (any, error) {
		_, _, _ = key.Get(ctx)
		return nil, nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterType(NewHostType("probe", "test/probe", nil, func(v []byte) string { return string(v) }).
		WithSessionInput(func(ctx *HostContext, s string) ([]byte, error) {
			_, _, _ = key.Get(ctx)
			return []byte(s), nil
		})); err != nil {
		t.Fatal(err)
	}
	s := dbExt(t, b.Build())
	defer s.Close()
	for _, c := range []struct{ sql, code string }{
		{"SELECT forbidden()", "38004"},
		{"SELECT prep()", "0A000"},
		{"SELECT 'x'::probe", "0A000"},
	} {
		_, err := queryOutcome(s, c.sql, nil)
		wantCode(t, err, c.code)
	}
	if inits != 0 {
		t.Fatal("forbidden read ran the initializer")
	}
}

func TestSessionBindingSpeculativeRead(t *testing.T) {
	t.Parallel()
	inits, abandoned := 0, 0
	key := NewSessionKeyWithInitializer(func() int64 {
		inits++
		return 42
	})
	f := NewHostBatchFunction("reader", []string{"i64"}, "i64", func(ctx *HostContext, a [][]Value, out []Value) ([]Value, error) {
		x, _, err := key.Get(ctx)
		if err != nil {
			abandoned++
			return out, err
		}
		for range a[0] {
			out = append(out, IntValue(x))
		}
		return out, nil
	}).WithVolatility(VolatilityStable)
	s := batchDB(t, f, 200)
	defer s.Close()
	// The first prefetch must replay before it can initialize. The second can use the value.
	for range 2 {
		rows := hostRows(t, s, "SELECT reader(id) FROM t ORDER BY id")
		if len(rows) != 200 || rows[0][0].num != 42 || inits != 1 || abandoned != 1 {
			t.Fatalf("got %d rows, %d initializations, %d abandoned calls", len(rows), inits, abandoned)
		}
	}
}
