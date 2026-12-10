package jed

// The host kernel context, non-strict registration and size-scaled cost
// (spec/design/builtin-registration.md §3.2 items 1–2, §3.1 item 3; extensibility.md §4.2.4) — the
// host seams the corpus (types/host_context_jed.test) cannot see: the registration defaults, that a
// call allocates nothing for its context, every gating error, a failure the kernel ignores, how a
// NULL reaches each kernel form, that a registered cast stays strict, and that a speculative
// prefetch that uses its context is replayed row by row with a one-row call's rows and cost.

import (
	"strings"
	"testing"
)

func TestHostContextRegistrationDefaults(t *testing.T) {
	t.Parallel()
	row := NewHostFunction("f", []string{"i64"}, "i64", func(_ *HostContext, a []Value) (Value, error) { return a[0], nil })
	batch := NewHostBatchFunction("f", []string{"i64"}, "i64", func(_ *HostContext, a [][]Value, out []Value) ([]Value, error) {
		return append(out, a[0]...), nil
	})
	lane := NewHostLaneFunction("f", []string{"i64"}, "i64", func(_ *HostContext, a []Lane, out *LaneOut) error { return nil })
	for _, f := range []*HostFunction{row, batch, lane} {
		if !f.strict || f.perByte != 0 {
			t.Fatalf("defaults: strict %v perByte %d, want strict and no size cost", f.strict, f.perByte)
		}
	}
	e := envWith(t, NewHostFunction("g", []string{"i64"}, "i64", func(_ *HostContext, a []Value) (Value, error) { return a[0], nil }).
		WithStrict(false).WithSizeCost(3))
	if hf := e.hosts.function(0); hf.strict || hf.perByte != 3 {
		t.Fatalf("declared: strict %v perByte %d", hf.strict, hf.perByte)
	}
	b := NewEnvironmentBuilder()
	err := b.RegisterFunction(NewHostFunction("h", []string{"i64"}, "i64", func(_ *HostContext, a []Value) (Value, error) { return a[0], nil }).WithSizeCost(-1))
	wantCode(t, err, "22023")
}

func TestHostContextAllocatesNothingPerCall(t *testing.T) {
	// A batch-of-one call that charges, reserves and checks cancellation through its context: the
	// context lives in the call storage and is rebound per call, so a call allocates nothing.
	e := envWith(t, NewHostFunction("f", []string{"i64"}, "i64", func(ctx *HostContext, a []Value) (Value, error) {
		if err := ctx.Charge(2); err != nil {
			return Value{}, err
		}
		if err := ctx.ReserveScalar(8); err != nil {
			return Value{}, err
		}
		if err := ctx.CheckCancel(); err != nil {
			return Value{}, err
		}
		return a[0], nil
	}).WithVolatility(VolatilityImmutable))
	hf := e.hosts.function(0)
	m := newMeter()
	var sc hostCallScratch
	args := []Value{IntValue(7)}
	call := func() {
		sc.ctx.bindFunc(hf, nil, nil, m, nil, hf.static, false)
		if _, err := hf.callOneIn(&sc.ctx, &sc, args, hf.argTypes); err != nil {
			t.Fatal(err)
		}
	}
	call() // the storage grows once
	if allocs := testing.AllocsPerRun(200, call); allocs != 0 {
		t.Fatalf("%.1f allocations per call, want 0", allocs)
	}
	if m.Accrued != 201*2+2 {
		t.Fatalf("accrued %d", m.Accrued)
	}
}

// contextReader is a host function (volatility v) whose kernel reads one session input: the time
// zone, the input collation, the transaction clock or the random source.
func contextReader(name string, v Volatility, input string) *HostFunction {
	args, result := []string{"i64"}, "i64"
	if input == "collation" {
		args, result = []string{"text"}, "text"
	}
	if input == "clock" {
		args, result = nil, "timestamptz"
	}
	return NewHostFunction(name, args, result, func(ctx *HostContext, a []Value) (Value, error) {
		switch input {
		case "zone":
			off, err := ctx.TimeZoneOffset(a[0].num)
			return IntValue(int64(off)), err
		case "collation":
			c, err := ctx.Collation()
			return TextValue(c), err
		case "clock":
			us, err := ctx.TransactionTime()
			return TimestamptzValue(us), err
		}
		var b [2]byte
		err := ctx.RandomFill(b[:])
		return IntValue(int64(b[0])<<8 | int64(b[1])), err
	}).WithVolatility(v)
}

func TestHostContextGatesSessionInputsByVolatility(t *testing.T) {
	t.Parallel()
	env := NewEnvironmentBuilder()
	for _, f := range []*HostFunction{
		contextReader("imm_zone", VolatilityImmutable, "zone"),
		contextReader("imm_coll", VolatilityImmutable, "collation"),
		contextReader("imm_clock", VolatilityImmutable, "clock"),
		contextReader("imm_rand", VolatilityImmutable, "random"),
		contextReader("stable_zone", VolatilityStable, "zone"),
		contextReader("stable_coll", VolatilityStable, "collation"),
		contextReader("stable_clock", VolatilityStable, "clock"),
		contextReader("stable_rand", VolatilityStable, "random"),
		contextReader("vol_rand", VolatilityVolatile, "random"),
		contextReader("vol_zone", VolatilityVolatile, "zone"),
	} {
		if err := env.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	// An aggregate declares no volatility, so it reads no session input.
	agg := NewHostAggregate("zone_agg", []string{"i64"}, "i64", "i64", func(ctx *HostContext, state Value, a []Value) (Value, error) {
		off, err := ctx.TimeZoneOffset(a[0].num)
		return IntValue(state.num + int64(off)), err
	}).WithInitial(IntValue(0))
	if err := env.RegisterAggregate(agg); err != nil {
		t.Fatal(err)
	}
	s := dbExt(t, env.Build(), "CREATE TABLE t (id i64 PRIMARY KEY, s text)", "INSERT INTO t VALUES (1, 'x'), (2, 'y')")
	for _, c := range []struct{ sql, code string }{
		{"SELECT imm_zone(id) FROM t", "38004"},
		{"SELECT imm_coll(s) FROM t", "38004"},
		{"SELECT imm_clock()", "38004"},
		{"SELECT imm_rand(id) FROM t", "38004"},
		{"SELECT stable_rand(id) FROM t", "38004"},
		{"SELECT zone_agg(id) FROM t", "38004"},
		// A constant call of an immutable reader is not folded (its read fails) and fails at run time.
		{"SELECT imm_zone(1)", "38004"},
	} {
		_, err := queryOutcome(s, c.sql, nil)
		wantCode(t, err, c.code)
		if !strings.Contains(err.Error(), "may read") {
			t.Fatalf("%s: message %q", c.sql, err.Error())
		}
	}
	for _, c := range []struct{ sql, want string }{
		{"SELECT stable_zone(id) FROM t ORDER BY id", "[[0] [0]]"},
		{"SELECT vol_zone(id) FROM t ORDER BY id", "[[0] [0]]"},
		{"SELECT stable_coll(s) FROM t ORDER BY id", "[[C] [C]]"},
		{`SELECT stable_coll(s COLLATE "C") FROM t ORDER BY id`, "[[C] [C]]"},
		{"SELECT stable_clock() = now()", "[[true]]"},
	} {
		out, err := queryOutcome(s, c.sql, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		if got := ctxRenderRows(out.Rows); got != c.want {
			t.Fatalf("%s: got %s, want %s", c.sql, got, c.want)
		}
	}
	// The random source is readable from a VOLATILE function.
	if _, err := queryOutcome(s, "SELECT vol_rand(id) FROM t", nil); err != nil {
		t.Fatal(err)
	}
}

// ctxRenderRows renders rows as [[v …] …] for comparison.
func ctxRenderRows(rows [][]Value) string {
	var b strings.Builder
	b.WriteString("[")
	for i, r := range rows {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString("[")
		for j, v := range r {
			if j > 0 {
				b.WriteString(" ")
			}
			b.WriteString(v.String())
		}
		b.WriteString("]")
	}
	b.WriteString("]")
	return b.String()
}

func TestHostContextFailureTheKernelIgnoresStillFails(t *testing.T) {
	t.Parallel()
	ignore := NewHostFunction("ignore", []string{"i64"}, "i64", func(ctx *HostContext, a []Value) (Value, error) {
		_ = ctx.Charge(a[0].num) // the error is dropped
		return a[0], nil
	}).WithVolatility(VolatilityImmutable)
	negative := NewHostFunction("negative", []string{"i64"}, "i64", func(ctx *HostContext, a []Value) (Value, error) {
		return a[0], ctx.Charge(-1)
	}).WithVolatility(VolatilityImmutable)
	ignoreZone := NewHostFunction("ignore_zone", []string{"i64"}, "i64", func(ctx *HostContext, a []Value) (Value, error) {
		_, _ = ctx.TimeZoneOffset(0)
		return a[0], nil
	}).WithVolatility(VolatilityImmutable)
	s := dbExt(t, envWith(t, ignore, negative, ignoreZone), "CREATE TABLE t (id i64 PRIMARY KEY)", "INSERT INTO t VALUES (1000)")
	if err := s.SetMaxCost(100); err != nil {
		t.Fatal(err)
	}
	_, err := queryOutcome(s, "SELECT ignore(id) FROM t", nil)
	wantCode(t, err, "54P01")
	_, err = queryOutcome(s, "SELECT negative(id) FROM t", nil)
	wantCode(t, err, "22023")
	_, err = queryOutcome(s, "SELECT ignore_zone(id) FROM t", nil)
	wantCode(t, err, "38004")
}

func TestHostNonStrictNullReachesEveryKernelForm(t *testing.T) {
	t.Parallel()
	// Each form returns -1 for a NULL argument and the argument otherwise; lane rows record whether
	// the lane marked any row NULL.
	var laneSawNulls bool
	row := NewHostFunction("nz", []string{"i64"}, "i64", func(_ *HostContext, a []Value) (Value, error) {
		if a[0].IsNull() {
			return IntValue(-1), nil
		}
		return a[0], nil
	})
	batch := NewHostBatchFunction("nz", []string{"i64"}, "i64", func(_ *HostContext, a [][]Value, out []Value) ([]Value, error) {
		for _, v := range a[0] {
			if v.IsNull() {
				v = IntValue(-1)
			}
			out = append(out, v)
		}
		return out, nil
	})
	lane := NewHostLaneFunction("nz", []string{"i64"}, "i64", func(_ *HostContext, a []Lane, out *LaneOut) error {
		for i, v := range a[0].Int64 {
			if a[0].Nulls != nil && a[0].Nulls[i] {
				if v != 0 {
					return &LaneError{Row: i, Err: newError(InvalidParameterValue, "a NULL lane row is not zero")}
				}
				laneSawNulls = true
				v = -1
			}
			out.Int64[i] = v
		}
		return nil
	})
	for name, f := range map[string]*HostFunction{"row": row, "batch": batch, "lane": lane} {
		f.WithVolatility(VolatilityImmutable).WithStrict(false)
		s := batchDB(t, f, 200)
		for _, sql := range []string{
			"SELECT id, nz(a) FROM t",             // in hand: prefetched
			"SELECT id, nz(a) FROM t ORDER BY id", // pulled
			"SELECT sum(nz(a)) FROM t",            // an aggregate operand
		} {
			rows := hostRows(t, s, sql)
			if strings.HasPrefix(sql, "SELECT sum") {
				// 1..200 less the multiples of ten (2100), and -1 for each of the 20 NULLs.
				if got := rows[0][0].String(); got != "17980" {
					t.Fatalf("%s %s: sum %s", name, sql, got)
				}
				continue
			}
			for _, r := range rows {
				want := r[0].num
				if want%10 == 0 {
					want = -1
				}
				if r[1].kind != ValInt || r[1].num != want {
					t.Fatalf("%s %s: row %d got %v, want %d", name, sql, r[0].num, r[1], want)
				}
			}
		}
	}
	if !laneSawNulls {
		t.Fatal("the lane kernel never saw a NULL row")
	}
}

func TestHostRegisteredCastStaysStrict(t *testing.T) {
	t.Parallel()
	calls := 0
	b := kernelTypesBuilder(t)
	if err := b.RegisterFunction(NewHostFunction("nz_bool", []string{"small"}, "bool", func(_ *HostContext, a []Value) (Value, error) {
		calls++
		return BoolValue(a[0].IsNull() || a[0].num != 0), nil
	}).WithVolatility(VolatilityImmutable).WithStrict(false)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterCast(NewHostCast("small", "bool", "nz_bool", CastExplicit)); err != nil {
		t.Fatal(err)
	}
	s := dbExt(t, b.Build(), "CREATE TABLE t (id i64 PRIMARY KEY, v small)", "INSERT INTO t VALUES (1, NULL), (2, '$3')")
	rows := hostRows(t, s, "SELECT CAST(v AS bool) FROM t ORDER BY id")
	if !rows[0][0].IsNull() || rows[1][0].String() != "true" {
		t.Fatalf("cast rows %v", rows)
	}
	if calls != 1 {
		t.Fatalf("the cast's function ran %d times, want 1 (never for NULL)", calls)
	}
	// Called directly, the function receives the NULL.
	if v := oneVal(t, s, "SELECT nz_bool(v) FROM t WHERE id = 1"); v.String() != "true" {
		t.Fatalf("direct call: %v", v)
	}
}

func TestHostSpeculativeContextUseReplaysRowByRow(t *testing.T) {
	t.Parallel()
	// A batch kernel that charges per row: the first prefetch is speculative and abandoned at its
	// first charge, and every later row is a one-row call, so rows and cost equal the row kernel's.
	charging := func(calls *hostCalls) *HostFunction {
		return NewHostBatchFunction("host_twice", []string{"i64"}, "i64", func(ctx *HostContext, a [][]Value, out []Value) ([]Value, error) {
			calls.record(len(a[0]))
			for _, v := range a[0] {
				if err := ctx.Charge(3); err != nil {
					return out, err
				}
				out = append(out, IntValue(v.num*2))
			}
			return out, nil
		}).WithVolatility(VolatilityImmutable)
	}
	chargingRow := NewHostFunction("host_twice", []string{"i64"}, "i64", func(ctx *HostContext, a []Value) (Value, error) {
		if err := ctx.Charge(3); err != nil {
			return Value{}, err
		}
		return IntValue(a[0].num * 2), nil
	}).WithVolatility(VolatilityImmutable)
	for _, c := range laneSiteQueries {
		for _, budget := range []int64{0, 400} {
			calls := &hostCalls{}
			batched := batchDB(t, charging(calls), 200)
			single := batchDB(t, chargingRow, 200)
			for _, s := range []*Session{batched, single} {
				if err := s.SetMaxCost(budget); err != nil {
					t.Fatal(err)
				}
			}
			l, r := siteRun(batched, c.sql, c.after), siteRun(single, c.sql, c.after)
			if l != r {
				t.Fatalf("%s (budget %d):\nbatched %.300s\nsingle  %.300s", c.sql, budget, l, r)
			}
			// Each call site speculates once at most: its first prefetch is abandoned and the site
			// is disabled for the rest of the statement.
			batches := 0
			for _, n := range calls.get() {
				if n > 1 {
					batches++
				}
			}
			if sites := strings.Count(c.sql, "host_twice"); batches > sites {
				t.Fatalf("%s: %d multi-row calls over %d call sites: %v", c.sql, batches, sites, calls.get())
			}
		}
	}
}
