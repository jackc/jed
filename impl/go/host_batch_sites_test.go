package jed

// Host seams of layout-classes step 0 (second half, spec/design/layout-classes.md §13) that the
// corpus cannot see: which rows a kernel is called with at the batching sites of extensibility.md
// §4.2.1 (in-hand mutation sites, per-value cast loops, the WHERE over rows in hand, aggregate
// operands), the call path's floor, HostType.Value, and a registered assignment cast into a built-in
// target (host-types.md §5.2). Every batching test checks the batch kernel against the single-row
// kernel — rows, cost, errors and table state identical — and that the batch kernel was really
// called over more than one row.

import (
	"fmt"
	"strings"
	"testing"
)

// siteRun is a statement's outcome (rows + cost, or error code + message) followed by the table's
// contents afterwards, rendered for comparison.
func siteRun(s *Session, sql, after string) string {
	r := batchRun(s, sql)
	if after != "" {
		r += " | " + batchRun(s, after)
	}
	return r
}

// largest is the largest batch a kernel was called with.
func largest(sizes []int) int {
	m := 0
	for _, n := range sizes {
		m = max(m, n)
	}
	return m
}

// batchSiteStatements are statements whose host call sits at one of the new batching sites. Each runs
// against a fresh t of 200 rows; the follow-up query reads the resulting table state.
var batchSiteStatements = []struct{ name, sql, after string }{
	{"update set", "UPDATE t SET a = host_twice(a) WHERE id > 3", "SELECT * FROM t ORDER BY id"},
	{"update set two calls", "UPDATE t SET a = host_twice(a) + host_twice(id)", "SELECT * FROM t ORDER BY id"},
	{"update returning", "UPDATE t SET a = a + 1 WHERE id % 3 = 0 RETURNING id, host_twice(a), host_twice(old.a)", "SELECT * FROM t ORDER BY id"},
	{"delete returning", "DELETE FROM t WHERE id < 150 RETURNING host_twice(a)", "SELECT * FROM t ORDER BY id"},
	{"insert select returning", "INSERT INTO t SELECT g + 1000, g FROM generate_series(1, 120) AS g RETURNING host_twice(a)", "SELECT count(*) FROM t"},
	{"on conflict returning", "INSERT INTO t SELECT g, g FROM generate_series(150, 260) AS g ON CONFLICT (id) DO UPDATE SET a = 7 RETURNING host_twice(a)", "SELECT * FROM t ORDER BY id"},
	{"merge source", "MERGE INTO t USING (SELECT g AS id, g * 3 AS v FROM generate_series(1, 250) AS g) AS s ON t.id = s.id " +
		"WHEN MATCHED AND s.id % 7 <> 0 THEN UPDATE SET a = host_twice(s.v) WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.v)", "SELECT * FROM t ORDER BY id"},
	{"where over joined rows", "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 100", ""},
	{"single-relation where", "SELECT id, a + 1 FROM t WHERE host_twice(a) > 100", ""},
	{"aggregate operand", "SELECT sum(host_twice(a)), max(host_twice(id)) FROM t", ""},
	{"grouped operand", "SELECT id % 4, sum(host_twice(a)) FROM t GROUP BY id % 4 ORDER BY 1", ""},
	{"grouping sets", "SELECT id % 2, id % 3, count(host_twice(a)) FROM t GROUP BY ROLLUP (id % 2, id % 3) ORDER BY 1, 2", ""},
}

func TestHostBatchMutationAndBufferSitesMatchRowKernel(t *testing.T) {
	t.Parallel()
	for _, c := range batchSiteStatements {
		for _, budget := range []int64{0, 1_000_000} {
			calls := &hostCalls{}
			batched := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 200)
			single := batchDB(t, twiceRow(&hostCalls{}, -1), 200)
			if budget > 0 {
				batched.setMaxCostRaw(budget)
				single.setMaxCostRaw(budget)
			}
			b, r := siteRun(batched, c.sql, c.after), siteRun(single, c.sql, c.after)
			if strings.HasPrefix(b, "error") || b != r {
				t.Fatalf("%s (budget %d):\nbatched %.300s\nsingle  %.300s", c.name, budget, b, r)
			}
			if got := largest(calls.get()); got < 2 {
				t.Fatalf("%s (budget %d): largest kernel batch %d, want a prefetched batch (calls %v)", c.name, budget, got, calls.get())
			}
		}
	}
}

// The corpus checks the answer. Only the host can tell whether the
// direct fold retained batching under both limits.
func TestHostBatchDirectFold(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"SELECT sum(host_twice(a)) FROM t WHERE id <> 57",
		"SELECT count(*) FROM t WHERE id <> 57 GROUP BY host_twice(a) ORDER BY 1",
		"SELECT sum(host_twice(a) + 1) FROM t WHERE id <> 57 GROUP BY id % 4 ORDER BY 1",
	} {
		calls := &hostCalls{}
		batched := batchDB(t, twiceBatched(calls, VolatilityImmutable, 57), 1600)
		single := batchDB(t, twiceRow(&hostCalls{}, 57), 1600)
		for _, s := range []*Session{batched, single} {
			s.setMaxCostRaw(100_000)
			s.setLifetimeMaxCostRaw(200_000)
		}
		b, r := batchRun(batched, sql), batchRun(single, sql)
		if strings.HasPrefix(b, "error") || b != r {
			t.Fatalf("%s: batched %.200s, single %.200s", sql, b, r)
		}
		if n := largest(calls.get()); n <= 1 || n > typedBatchRows {
			t.Fatalf("%s: largest batch %d, want 2..%d", sql, n, typedBatchRows)
		}
	}
}

// Count the actual inputs seen by the kernel. Even an error at row 59
// cannot be observed by a callback when WHERE rejects it first.
func TestHostFoldSelectedRows(t *testing.T) {
	t.Parallel()
	for _, where := range []string{"keep", "k < 2", "k IS NOT NULL AND k < 2"} {
		for _, sql := range []string{
			"SELECT sum(host_twice(a)) FROM t WHERE " + where,
			"SELECT sum(host_twice(a)+id) FROM t WHERE " + where,
			"SELECT count(*) FROM t WHERE " + where + " GROUP BY host_twice(a) ORDER BY 1",
		} {
			db := func(f *HostFunction) *Session {
				s := dbExt(t, envWith(t, f),
					"CREATE TABLE t(id i64 PRIMARY KEY, a i64, k i32, keep bool)",
					"INSERT INTO t SELECT g, CASE WHEN g%5<>0 THEN g END, g%4, CASE WHEN g%4<>3 THEN g%4<2 END FROM generate_series(1,1600) g")
				s.setMaxCostRaw(1_000_000)
				s.setLifetimeMaxCostRaw(2_000_000)
				return s
			}
			want := batchRun(db(twiceRow(&hostCalls{}, 59)), sql)
			for _, lane := range []bool{true, false} {
				calls := &hostCalls{}
				f := twiceBatched(calls, VolatilityImmutable, 59)
				if lane {
					f = twiceLane(calls, 59)
				}
				got := batchRun(db(f), sql)
				var submitted int
				for _, n := range calls.get() {
					submitted += n
				}
				if got != want || strings.HasPrefix(got, "error") || submitted != 640 || largest(calls.get()) < 2 {
					t.Fatalf("%s (lane %t): submitted %d, want 640; got %s, want %s", sql, lane, submitted, got, want)
				}
			}
		}
	}
}

func TestHostBatchMutationSitesRaiseAtTheScalarRow(t *testing.T) {
	t.Parallel()
	// The kernel refuses a = 57 (row 57). With an earlier per-row error in the same evaluation
	// (division by zero at id = 40) the earlier row still wins, exactly as the single-row kernel
	// orders them.
	for _, sql := range []string{
		"UPDATE t SET a = host_twice(a)",
		"UPDATE t SET a = 1 / (id - 40) + host_twice(a)",
		"UPDATE t SET a = host_twice(a) + 1 / (id - 60)",
		"UPDATE t SET a = a + 0 RETURNING host_twice(a)",
		"DELETE FROM t RETURNING 1 / (id - 40), host_twice(a)",
		"MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 200) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(s.v)",
		"SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 0",
		"SELECT sum(host_twice(a)) FROM t",
	} {
		batched := batchDB(t, twiceBatched(&hostCalls{}, VolatilityImmutable, 57), 200)
		single := batchDB(t, twiceRow(&hostCalls{}, 57), 200)
		const after = "SELECT * FROM t ORDER BY id"
		b, r := siteRun(batched, sql, after), siteRun(single, sql, after)
		if !strings.HasPrefix(b, "error") || b != r {
			t.Fatalf("%s:\nbatched %.300s\nsingle  %.300s", sql, b, r)
		}
	}
}

func TestHostBatchMutationSitesCostAbortMatchesRowKernel(t *testing.T) {
	t.Parallel()
	// Under a ceiling the statement without its calls could just pay for plus 100 calls, the abort is
	// the single-row kernel's (same code, same message, same table).
	for _, c := range []struct{ sql, base string }{
		{"UPDATE t SET a = host_twice(a)", "UPDATE t SET a = (a)"},
		{"UPDATE t SET a = a + 0 RETURNING host_twice(a)", "UPDATE t SET a = a + 0 RETURNING (a)"},
		{
			"MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 2000) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(s.v)",
			"MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 2000) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = (s.v)",
		},
		{"SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 0", "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE x.a + 0 > 0"},
		{"SELECT id % 3, sum(host_twice(a)) FROM t GROUP BY id % 3", "SELECT id % 3, sum((a)) FROM t GROUP BY id % 3"},
	} {
		probe := batchDB(t, twiceRow(&hostCalls{}, -1), 2000)
		out, err := queryOutcome(probe, c.base, nil)
		if err != nil {
			t.Fatal(err)
		}
		budget := out.Cost + 100*5
		calls := &hostCalls{}
		batched := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 2000)
		single := batchDB(t, twiceRow(&hostCalls{}, -1), 2000)
		batched.setMaxCostRaw(budget)
		single.setMaxCostRaw(budget)
		b, r := batchRun(batched, c.sql), batchRun(single, c.sql)
		if !strings.HasPrefix(b, "error 54P01") || b != r {
			t.Fatalf("%s:\nbatched %.300s\nsingle  %.300s", c.sql, b, r)
		}
		batched.setMaxCostRaw(0)
		single.setMaxCostRaw(0)
		if a, s := batchRun(batched, "SELECT * FROM t ORDER BY id"), batchRun(single, "SELECT * FROM t ORDER BY id"); a != s {
			t.Fatalf("%s: table state differs after the abort", c.sql)
		}
		speculated := 0
		for _, n := range calls.get() {
			speculated += n
		}
		// The kernel ran (the abort fell inside the site), never over more rows than the whole budget
		// could pay for.
		if speculated == 0 || int64(speculated) > budget/5+1 {
			t.Fatalf("%s: kernel ran over %d rows (calls %v) under a budget of %d", c.sql, speculated, calls.get(), budget)
		}
	}
}

func TestHostBatchMergeTargetReadingCallStaysBatchOfOne(t *testing.T) {
	t.Parallel()
	// A MERGE SET call reading the target row is not prefetched: a source row's target rows are
	// found inside the matching loop.
	calls := &hostCalls{}
	s := batchDB(t, twiceBatched(calls, VolatilityImmutable, -1), 30)
	run(t, s, "MERGE INTO t USING (SELECT g AS id FROM generate_series(1, 30) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(t.a)")
	if got := largest(calls.get()); got != 1 {
		t.Fatalf("largest batch %d, want only one-row calls (%v)", got, calls.get())
	}
}

func TestHostBatchMutationSitesVolatileAndSingleRowNeverPrefetch(t *testing.T) {
	t.Parallel()
	for _, f := range []func(*hostCalls) *HostFunction{
		func(c *hostCalls) *HostFunction { return twiceBatched(c, VolatilityVolatile, -1) },
		func(c *hostCalls) *HostFunction { return twiceRow(c, -1) },
	} {
		calls := &hostCalls{}
		s := batchDB(t, f(calls), 40)
		run(t, s, "UPDATE t SET a = host_twice(a) WHERE id > 3")
		hostRows(t, s, "DELETE FROM t RETURNING host_twice(a)")
		if got := largest(calls.get()); got != 1 {
			t.Fatalf("largest batch %d, want only one-row calls", got)
		}
		// Every non-NULL row reached exactly once: 37 rows (4 NULL) updated, 40 (4 NULL) returned.
		if got := len(calls.get()); got != 33+36 {
			t.Fatalf("%d kernel calls, want %d", got, 33+36)
		}
	}
}

// ── The per-value cast loops ────────────────────────────────────────────────────────────────────

// castEnv registers up (body = its text) and lo (body = its text lowercased) with the implicit cast
// up → lo through to_lo, as a batch kernel (counting its calls, refusing the body failAt) or a
// single-row kernel.
func castEnv(t *testing.T, calls *hostCalls, batched bool, failAt string) *Environment {
	t.Helper()
	b := NewEnvironmentBuilder()
	ident := func(s string) ([]byte, error) { return []byte(s), nil }
	lower := func(s string) ([]byte, error) { return []byte(strings.ToLower(s)), nil }
	out := func(b []byte) string { return string(b) }
	lo := NewHostType("lo", "test/lo", lower, out)
	for _, ht := range []*HostType{NewHostType("up", "test/up", ident, out), lo} {
		if err := b.RegisterType(ht); err != nil {
			t.Fatal(err)
		}
	}
	conv := func(v Value) (Value, error) {
		body := string(v.HostBody())
		if body == failAt {
			return Value{}, newError(InvalidParameterValue, "to_lo refuses "+body)
		}
		return lo.Value([]byte(strings.ToLower(body))), nil
	}
	var f *HostFunction
	if batched {
		f = NewHostBatchFunction("to_lo", []string{"up"}, "lo", func(_ *HostContext, args [][]Value, out []Value) ([]Value, error) {
			calls.record(len(args[0]))
			for _, v := range args[0] {
				r, err := conv(v)
				if err != nil {
					return out, err
				}
				out = append(out, r)
			}
			return out, nil
		})
	} else {
		f = NewHostFunction("to_lo", []string{"up"}, "lo", func(_ *HostContext, args []Value) (Value, error) {
			calls.record(1)
			return conv(args[0])
		})
	}
	if err := b.RegisterFunction(f.WithVolatility(VolatilityImmutable).WithCost(5)); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterCast(NewHostCast("up", "lo", "to_lo", CastImplicit)); err != nil {
		t.Fatal(err)
	}
	return b.Build()
}

// castDB holds ups(id, v up) of n rows 'V<g>' (NULL every tenth), los(id, v lo) of the same values
// lowercased, and an empty sink(id, v lo).
func castDB(t *testing.T, env *Environment, n int) *Session {
	t.Helper()
	return dbExt(t, env,
		"CREATE TABLE ups (id i64 PRIMARY KEY, v up)",
		"CREATE TABLE los (id i64 PRIMARY KEY, v lo)",
		"CREATE TABLE sink (id i64 PRIMARY KEY, v lo)",
		fmt.Sprintf("INSERT INTO ups SELECT g, CASE WHEN g %% 10 = 0 THEN NULL ELSE CAST('V' || g AS up) END FROM generate_series(1, %d) AS g", n),
		fmt.Sprintf("INSERT INTO los SELECT g, CAST('v' || g AS lo) FROM generate_series(1, %d) AS g", n))
}

var castLoopStatements = []struct{ name, sql, after string }{
	{"insert select store cast", "INSERT INTO sink SELECT id, v FROM ups", "SELECT * FROM sink ORDER BY id"},
	{"array cast", "SELECT CAST(array_agg(v ORDER BY id) AS lo[]) FROM ups", ""},
	{"uncorrelated membership", "SELECT count(*) FROM los WHERE v IN (SELECT v FROM ups)", ""},
	{"correlated membership", "SELECT count(*) FROM los AS l WHERE l.id % 50 = 0 AND l.v = ANY (SELECT u.v FROM ups AS u WHERE u.id <= l.id)", ""},
}

func TestHostBatchCastLoopsMatchRowKernel(t *testing.T) {
	t.Parallel()
	for _, c := range castLoopStatements {
		for _, budget := range []int64{0, 10_000_000} {
			calls := &hostCalls{}
			batched := castDB(t, castEnv(t, calls, true, ""), 1500)
			single := castDB(t, castEnv(t, &hostCalls{}, false, ""), 1500)
			if budget > 0 {
				batched.setMaxCostRaw(budget)
				single.setMaxCostRaw(budget)
			}
			b, r := siteRun(batched, c.sql, c.after), siteRun(single, c.sql, c.after)
			if strings.HasPrefix(b, "error") || b != r {
				t.Fatalf("%s (budget %d):\nbatched %.300s\nsingle  %.300s", c.name, budget, b, r)
			}
			// Chunks of at most 1024 values, each one call over its non-NULL values.
			sizes := calls.get()
			if got := largest(sizes); got < 2 || got > hostBatchRows {
				t.Fatalf("%s (budget %d): batch sizes %v", c.name, budget, sizes)
			}
		}
	}
}

func TestHostBatchCastLoopsRaiseAtTheScalarValue(t *testing.T) {
	t.Parallel()
	for _, c := range castLoopStatements {
		batched := castDB(t, castEnv(t, &hostCalls{}, true, "V57"), 300)
		single := castDB(t, castEnv(t, &hostCalls{}, false, "V57"), 300)
		b, r := siteRun(batched, c.sql, c.after), siteRun(single, c.sql, c.after)
		if !strings.Contains(b, "to_lo refuses V57") || b != r {
			t.Fatalf("%s:\nbatched %.300s\nsingle  %.300s", c.name, b, r)
		}
	}
}

func TestHostBatchCastLoopsCostAbortMatchesRowKernel(t *testing.T) {
	t.Parallel()
	// The store cast and the array cast guard per value; the abort is the single-row kernel's, and
	// the kernel ran over no more values than the headroom left at each chunk could pay for.
	for _, c := range []struct{ sql, base string }{
		{"INSERT INTO sink SELECT id, v FROM ups", "SELECT id, v FROM ups"},
		{"SELECT CAST(array_agg(v ORDER BY id) AS lo[]) FROM ups", "SELECT array_agg(v ORDER BY id) FROM ups"},
	} {
		sql := c.sql
		single := castDB(t, castEnv(t, &hostCalls{}, false, ""), 1500)
		out, err := queryOutcome(single, c.base, nil)
		if err != nil {
			t.Fatal(err)
		}
		// A budget that runs out about 200 values into the cast loop.
		budget := out.Cost + 200*5
		calls := &hostCalls{}
		batched := castDB(t, castEnv(t, calls, true, ""), 1500)
		single = castDB(t, castEnv(t, &hostCalls{}, false, ""), 1500)
		batched.setMaxCostRaw(budget)
		single.setMaxCostRaw(budget)
		b, r := batchRun(batched, sql), batchRun(single, sql)
		if !strings.HasPrefix(b, "error 54P01") || b != r {
			t.Fatalf("%s:\nbatched %.300s\nsingle  %.300s", sql, b, r)
		}
		speculated := 0
		for _, n := range calls.get() {
			speculated += n
		}
		if speculated > 200+1 {
			t.Fatalf("%s: kernel ran over %d values", sql, speculated)
		}
	}
}

// ── The call path's floor and HostType.Value ──────────────────────────────────────────────────────

func TestHostCallPathAllocatesNothingPerCall(t *testing.T) {
	// A batch-of-one call through reusable storage: no allocation for the arguments, the batch
	// columns or the result, and none to bind a host result built from its HostType.
	ty := NewHostType("word", "test/word", func(s string) ([]byte, error) { return []byte(s), nil }, func(b []byte) string { return string(b) })
	reg := func(f *HostFunction) *hostFuncEntry {
		b := NewEnvironmentBuilder()
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
		return b.Build().hosts.function(0)
	}
	word := ty.Value([]byte("w"))
	for name, hf := range map[string]*hostFuncEntry{
		"row": reg(NewHostFunction("f", []string{"i64", "i64"}, "word", func(_ *HostContext, a []Value) (Value, error) { return word, nil })),
		"batch": reg(NewHostBatchFunction("f", []string{"i64", "i64"}, "word", func(_ *HostContext, a [][]Value, out []Value) ([]Value, error) {
			return append(out, word), nil
		})),
	} {
		var sc hostCallScratch
		args := []Value{IntValue(1), IntValue(2)}
		if _, err := hf.callOneIn(&sc.ctx, &sc, args, hf.argTypes); err != nil { // the storage grows once
			t.Fatal(err)
		}
		allocs := testing.AllocsPerRun(100, func() {
			out, err := hf.callOneIn(&sc.ctx, &sc, args, hf.argTypes)
			if err != nil {
				t.Fatal(err)
			}
			if out, err = hf.checkResult(out); err != nil || out.HostTypeName() != "word" {
				t.Fatalf("result %v, %v", out, err)
			}
		})
		if allocs != 0 {
			t.Errorf("%s kernel: %.1f allocations per call, want 0", name, allocs)
		}
	}
}

func TestHostCallWidensDirectlyIntoPrivateScratch(t *testing.T) {
	// A narrower call can reuse a wider call's storage without exposing spare slots.
	sc := hostCallScratch{args: make([]Value, 3)}
	input := []Value{Float32Value(1.25)}
	sig := []hostSigType{scalarSig(scalarFloat64)}
	f := hostFuncEntry{kernel: func(_ *HostContext, args []Value) (Value, error) {
		if len(args) != 1 || cap(args) != 1 || args[0].kind != ValFloat64 || args[0].f64() != 1.25 {
			t.Fatalf("unexpected widened arguments %v (capacity %d)", args, cap(args))
		}
		args[0] = NullValue()
		return IntValue(1), nil
	}}
	allocs := testing.AllocsPerRun(100, func() {
		if _, err := f.callOneIn(&sc.ctx, &sc, input, sig); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 || input[0].kind != ValFloat32 || input[0].f32() != 1.25 {
		t.Fatalf("got %.1f allocations per call, caller input %v", allocs, input)
	}
}

func TestHostCallNestedInArgumentsSharesStorageSafely(t *testing.T) {
	t.Parallel()
	// A host call nested in another's arguments (and a wide call past the inline arity) evaluates
	// through the same per-evaluation storage without disturbing the outer call's arguments.
	add := NewHostFunction("hadd", []string{"i64", "i64"}, "i64", func(_ *HostContext, a []Value) (Value, error) {
		return IntValue(a[0].num + a[1].num), nil
	}).WithVolatility(VolatilityStable)
	wide := NewHostBatchFunction("hsum6", []string{"i64", "i64", "i64", "i64", "i64", "i64"}, "i64",
		func(_ *HostContext, a [][]Value, out []Value) ([]Value, error) {
			for i := range a[0] {
				var s int64
				for _, col := range a {
					s += col[i].num
				}
				out = append(out, IntValue(s))
			}
			return out, nil
		}).WithVolatility(VolatilityStable)
	s := dbExt(t, envWith(t, add, wide),
		"CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
		"INSERT INTO t SELECT g, g * 10 FROM generate_series(1, 50) AS g")
	rows := hostRows(t, s, "SELECT id, hadd(hadd(a, 1), hadd(id, hadd(2, a))), hsum6(id, hadd(a, a), 1, 2, hsum6(1, 1, 1, 1, 1, id), a) FROM t ORDER BY id")
	for _, r := range rows {
		id := r[0].num
		a := id * 10
		if r[1].num != (a+1)+(id+(2+a)) || r[2].num != id+2*a+1+2+(5+id)+a {
			t.Fatalf("row %d: %v", id, r)
		}
	}
}

func TestHostTypeValueBuildsTheBoundValue(t *testing.T) {
	t.Parallel()
	ident := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return "<" + string(b) + ">" }
	ty := NewHostType("tag", "test/tag", ident, out)
	v := ty.Value([]byte("abc"))
	if v.Kind() != ValHost || v.HostTypeName() != "tag" || string(v.HostBody()) != "abc" {
		t.Fatalf("Value = %v (%s, %q)", v, v.HostTypeName(), v.HostBody())
	}
	if w := HostValue("tag", []byte("abc")); w.num != v.num || w.str() != v.str() {
		t.Fatalf("Value and HostValue differ: %v / %v", v, w)
	}
	b := NewEnvironmentBuilder()
	if err := b.RegisterType(ty); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterFunction(NewHostFunction("mk", []string{"text"}, "tag", func(_ *HostContext, a []Value) (Value, error) {
		return ty.Value([]byte(a[0].String())), nil
	}).WithVolatility(VolatilityImmutable)); err != nil {
		t.Fatal(err)
	}
	s := dbExt(t, b.Build(),
		"CREATE TABLE t (id i32 PRIMARY KEY, v tag)",
		"INSERT INTO t VALUES (1, mk('x')), (2, 'y')")
	// The returned value is bound to the registered type: it stores, compares and renders as one.
	if got := stepText(t, s, "SELECT v FROM t WHERE v = mk('x')"); got != "<x>" {
		t.Fatalf("got %s, want <x>", got)
	}
	// A value built from the type binds as a parameter too.
	if got := oneValP(t, s, "SELECT id FROM t WHERE v = $1", ty.Value([]byte("y"))); got.num != 2 {
		t.Fatalf("parameter match: %v", got)
	}
}

// ── Assignment cast from a host type into a built-in target ─────────────────────────────────────

func TestHostAssignmentCastIntoBuiltinTarget(t *testing.T) {
	t.Parallel()
	// money2 → numeric is an assignment cast (stepEnv), so a money2 value stores into a numeric
	// column, field or domain — through the cast, then the target's type modifier.
	s := dbExt(t, stepEnv(t),
		"CREATE TABLE m (id i32 PRIMARY KEY, v money2)",
		"INSERT INTO m VALUES (1, '1.234'), (2, '2.345'), (3, NULL)",
		"CREATE DOMAIN pos AS numeric(6,2) CHECK (VALUE > 0)",
		"CREATE TYPE pair AS (x numeric(6,2), y i32)",
		"CREATE TABLE n (id i32 PRIMARY KEY, d numeric(6,2), p pos, c pair, e numeric(6,2) DEFAULT CAST('7.777' AS money2))")
	for _, stmt := range []string{
		"INSERT INTO n (id, d) SELECT id, v FROM m",
		"INSERT INTO n (id, d, p, c) VALUES (10, CAST('12.345' AS money2), CAST('1.111' AS money2), ROW(CAST('3.339' AS money2), 1))",
		"UPDATE n SET p = (SELECT v FROM m WHERE m.id = n.id) WHERE id < 10",
		"UPDATE n SET c = ROW(CAST('9.999' AS money2), 2) WHERE id = 2",
		"INSERT INTO n (id, d) VALUES (10, 0) ON CONFLICT (id) DO UPDATE SET d = CAST('4.444' AS money2)",
		"MERGE INTO n USING m ON n.id = m.id + 2 WHEN MATCHED THEN UPDATE SET e = m.v WHEN NOT MATCHED THEN INSERT (id, d) VALUES (m.id + 20, m.v)",
		"UPDATE n SET e = DEFAULT WHERE id = 1",
	} {
		run(t, s, stmt)
	}
	want := "[[1 1.23 1.23 NULL 7.78] [2 2.35 2.35 (10.00,2) 7.78] [3 NULL NULL NULL 1.23] [10 4.44 1.11 (3.34,1) 7.78] [22 2.35 NULL NULL 7.78] [23 NULL NULL NULL 7.78]]"
	if got := fmt.Sprint(textRows(t, s, "SELECT id, d::text, p::text, c::text, e::text FROM n ORDER BY id")); got != want {
		t.Fatalf("rows\n got %s\nwant %s", got, want)
	}
	// The type modifier and the domain apply after the cast.
	wantErr(t, s, "INSERT INTO n (id, d) VALUES (30, CAST('12345.678' AS money2))", "22003")
	wantErr(t, s, "INSERT INTO n (id, p) VALUES (30, CAST('-1' AS money2))", "23514")
	// An explicit-only cast (money2 → timestamp) never applies on assignment.
	run(t, s, "CREATE TABLE ts (id i32 PRIMARY KEY, t timestamp)")
	for _, stmt := range []string{
		"INSERT INTO ts VALUES (1, CAST('1' AS money2))",
		"INSERT INTO ts SELECT id, v FROM m",
		"UPDATE ts SET t = CAST('1' AS money2)",
		"CREATE TABLE td (id i32 PRIMARY KEY, t timestamp DEFAULT CAST('1' AS money2))",
	} {
		wantErr(t, s, stmt, "42804")
	}
	// A stored generation expression's host functions, the cast's included, declare a component
	// identity (builtin-registration.md §7 step 7a); m2_num does not (42P17).
	wantErr(t, s, "CREATE TABLE g (id i32 PRIMARY KEY, m money2, n numeric GENERATED ALWAYS AS (m) STORED)", "42P17")
}

// textRows renders a query's rows with NULL spelled out.
func textRows(t *testing.T, s *Session, sql string) [][]string {
	t.Helper()
	var out [][]string
	for _, r := range hostRows(t, s, sql) {
		row := make([]string, len(r))
		for i, v := range r {
			if v.IsNull() {
				row[i] = "NULL"
			} else {
				row[i] = v.String()
			}
		}
		out = append(out, row)
	}
	return out
}
