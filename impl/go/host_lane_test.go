package jed

// Lane kernels (spec/design/extensibility.md §4.2.1 "Lane kernels", layout-classes.md §13.6) — the
// host seams the corpus cannot see: which rows a lane kernel is called with, that its rows, cost and
// errors equal a single-row kernel's at the in-hand and pulled sites, how a failure that names no row
// (a plain error, an out-of-range LaneError.Row) is raised, the 22023 registration refusal, and the
// round trip of every lane form, with the carrier values a lane holds.

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
)

// twiceLane is host_twice(i64) -> i64 as a LANE kernel: doubles each row; fails at the row whose value
// is failAt with a LaneError naming it. failAt < 0 never fails.
func twiceLane(calls *hostCalls, failAt int64) *HostFunction {
	return NewHostLaneFunction("host_twice", []string{"i64"}, "i64",
		func(_ *HostContext, args []Lane, out *LaneOut) error {
			calls.record(len(args[0].Int64))
			for i, v := range args[0].Int64 {
				if v == failAt {
					return &LaneError{Row: i, Err: newError(InvalidParameterValue, fmt.Sprintf("host_twice refuses %d", v))}
				}
				out.Int64[i] = v * 2
			}
			return nil
		}).WithVolatility(VolatilityImmutable).WithCost(5)
}

// The path counters cannot tell if a typed fold called the lane once
// per row. Only the positive half of the 64 hits reaches the callback.
func TestComputedLaneInputs(t *testing.T) {
	t.Parallel()
	calls := &hostCalls{}
	s := dbExt(t, envWith(t, twiceLane(calls, -1)),
		"CREATE TABLE t(id i32 PRIMARY KEY,k i32 NOT NULL,a i64 NOT NULL)",
		"INSERT INTO t SELECT g,g%256,(g-2048)::i64 FROM generate_series(1,4096) g")
	s.setMaxCostRaw(1_000_000)
	s.setLifetimeMaxCostRaw(2_000_000)
	const fold = "SELECT k%2,sum(host_twice(a*2+k)) FILTER (WHERE a>0),count(*) FROM "
	check := func(sql string) {
		t.Helper()
		start := len(calls.get())
		rows := hostRows(t, s, sql)
		sizes := calls.get()[start:]
		total := 0
		for _, n := range sizes {
			total += n
		}
		if len(rows) != 2 || total != 32 || largest(sizes) <= 1 {
			t.Fatalf("%s: %d groups, callback sizes %v", sql, len(rows), sizes)
		}
	}
	const direct = fold + "t WHERE k>=252 GROUP BY k%2"
	check(direct)
	check("WITH p AS MATERIALIZED (SELECT a,k FROM t WHERE k>=252) " + fold + "p GROUP BY k%2")
	for _, ddl := range []string{"CREATE INDEX by_k ON t(k)", "CREATE INDEX by_ka ON t(k,a)"} {
		mustExec(t, s, ddl)
		mustExec(t, s, "ANALYZE t")
		check(direct)
	}
}

// laneSiteQueries put host_twice at the in-hand sites (the buffered projection, aggregate operands,
// the WHERE over rows in hand, the mutation sites) and the pulled ones (the streaming key scan's
// projection and WHERE, the streaming sort), each with a follow-up reading the table.
var laneSiteQueries = append([]struct{ name, sql, after string }{
	{"buffered projection", "SELECT id, host_twice(a), host_twice(id) FROM t WHERE id > 7", ""},
	{"sorted projection", "SELECT a, host_twice(a) FROM t ORDER BY a LIMIT 9 OFFSET 3", ""},
	{"key scan", "SELECT id, host_twice(a) FROM t ORDER BY id", ""},
	{"key scan where", "SELECT id, host_twice(a) + 1 FROM t WHERE host_twice(a) > 100 ORDER BY id DESC", ""},
	{"key scan limit", "SELECT host_twice(a) FROM t ORDER BY id LIMIT 7 OFFSET 90", ""},
}, batchSiteStatements...)

func TestHostLaneMatchesRowKernelAtEverySite(t *testing.T) {
	t.Parallel()
	for _, c := range laneSiteQueries {
		for _, materialized := range []bool{false, true} {
			if materialized && !strings.HasPrefix(c.sql, "SELECT") {
				continue
			}
			calls := &hostCalls{}
			lane := batchDB(t, twiceLane(calls, -1), 200)
			single := batchDB(t, twiceRow(&hostCalls{}, -1), 200)
			sql := c.sql
			if materialized {
				sql = "WITH c AS (" + sql + ") SELECT * FROM c"
			}
			l, r := siteRun(lane, sql, c.after), siteRun(single, sql, c.after)
			if strings.HasPrefix(l, "error") || l != r {
				t.Fatalf("%s:\nlane   %.300s\nsingle %.300s", sql, l, r)
			}
			if got := largest(calls.get()); got < 2 {
				t.Fatalf("%s: largest lane call %d, want a prefetched batch (calls %v)", sql, got, calls.get())
			}
		}
	}
}

func TestHostLaneErrorRaisesAtItsRow(t *testing.T) {
	t.Parallel()
	// The kernel fails at a = 57 with a LaneError: the rows before it stand, and an earlier per-row
	// error (division by zero at id = 40) still wins, as with the single-row kernel.
	for _, sql := range []string{
		"SELECT host_twice(a) FROM t",
		"SELECT 1 / (id - 40), host_twice(a) FROM t",
		"SELECT host_twice(a), 1 / (id - 40) FROM t",
		"SELECT host_twice(a), 1 / (id - 60) FROM t",
		"SELECT host_twice(a) FROM t ORDER BY id",
		"SELECT id FROM t WHERE host_twice(a) > 0 ORDER BY id",
		"SELECT host_twice(a), 1 / (id - 40) FROM t ORDER BY id",
		"SELECT host_twice(a), 1 / (id - 60) FROM t ORDER BY id",
		"UPDATE t SET a = host_twice(a) + 1 / (id - 60)",
		"SELECT sum(host_twice(a)) FROM t",
	} {
		lane := batchDB(t, twiceLane(&hostCalls{}, 57), 200)
		single := batchDB(t, twiceRow(&hostCalls{}, 57), 200)
		const after = "SELECT * FROM t ORDER BY id"
		l, r := siteRun(lane, sql, after), siteRun(single, sql, after)
		if !strings.HasPrefix(l, "error") || l != r {
			t.Fatalf("%s:\nlane   %.300s\nsingle %.300s", sql, l, r)
		}
	}
	// A failure past the rows the statement reaches is dropped, and a later chunk starts after it.
	calls := &hostCalls{}
	lane := batchDB(t, twiceLane(calls, 57), 300)
	single := batchDB(t, twiceRow(&hostCalls{}, 57), 300)
	const sql = "SELECT id, host_twice(a) FROM t WHERE id <> 57"
	if l, r := batchRun(lane, sql), batchRun(single, sql); strings.HasPrefix(l, "error") || l != r {
		t.Fatalf("%s:\nlane   %.300s\nsingle %.300s", sql, l, r)
	}
}

func TestHostLanePlainErrorRaisesAtTheBatchsFirstRow(t *testing.T) {
	t.Parallel()
	// A plain error names no row: it is raised at the batch's first row, so here (the batch spans rows
	// 1…) it beats the division by zero at id = 40 that a LaneError at a = 57 would lose to.
	plain := NewHostLaneFunction("host_twice", []string{"i64"}, "i64",
		func(_ *HostContext, args []Lane, out *LaneOut) error {
			for i, v := range args[0].Int64 {
				if v == 57 {
					return newError(InvalidParameterValue, "plain refusal")
				}
				out.Int64[i] = v * 2
			}
			return nil
		}).WithVolatility(VolatilityImmutable)
	for _, sql := range []string{
		"SELECT host_twice(a), 1 / (id - 40) FROM t",
		"SELECT host_twice(a), 1 / (id - 40) FROM t ORDER BY id",
	} {
		s := batchDB(t, plain, 200)
		if got := batchRun(s, sql); got != "error 22023 plain refusal" {
			t.Fatalf("%s: %s, want the plain error", sql, got)
		}
		named := batchDB(t, twiceLane(&hostCalls{}, 57), 200)
		if got := batchRun(named, sql); !strings.HasPrefix(got, "error 22012") {
			t.Fatalf("%s: LaneError form %s, want the division by zero", sql, got)
		}
	}
	// A lone call (no prefetch) raises the plain error as it is.
	s := batchDB(t, plain, 5)
	if _, err := queryOutcome(s, "SELECT host_twice(57)", nil); errCodeOf(err) != "22023" {
		t.Fatalf("lone call: %v, want 22023", err)
	}
}

func TestHostLaneOutOfRangeRowIs22000(t *testing.T) {
	t.Parallel()
	for _, row := range []func(n int) int{
		func(n int) int { return n },
		func(int) int { return -1 },
	} {
		bad := NewHostLaneFunction("host_bad", []string{"i64"}, "i64",
			func(_ *HostContext, args []Lane, out *LaneOut) error {
				return &LaneError{Row: row(len(args[0].Int64)), Err: newError(InvalidParameterValue, "never raised")}
			}).WithVolatility(VolatilityImmutable)
		for _, sql := range []string{"SELECT host_bad(a) FROM t", "SELECT host_bad(a) FROM t ORDER BY id", "SELECT host_bad(3)"} {
			s := batchDB(t, bad, 20)
			_, err := queryOutcome(s, sql, nil)
			if errCodeOf(err) != "22000" || !strings.Contains(err.Error(), "reported a failure at row") {
				t.Fatalf("%s: %v, want the 22000 shape error", sql, err)
			}
		}
	}
	// A kernel that swaps its output lane for a shorter one is caught, not read past.
	short := NewHostLaneFunction("host_short", []string{"i64"}, "i64",
		func(_ *HostContext, args []Lane, out *LaneOut) error { out.Int64 = out.Int64[:0]; return nil }).WithVolatility(VolatilityImmutable)
	if _, err := queryOutcome(batchDB(t, short, 5), "SELECT host_short(a) FROM t", nil); errCodeOf(err) != "22000" {
		t.Fatalf("shortened output lane: %v, want 22000", err)
	}
	// A LaneError with no Err names nothing to raise either.
	empty := NewHostLaneFunction("host_empty", []string{"i64"}, "i64",
		func(_ *HostContext, args []Lane, out *LaneOut) error { return &LaneError{Row: 0} }).WithVolatility(VolatilityImmutable)
	s := batchDB(t, empty, 5)
	if _, err := queryOutcome(s, "SELECT host_empty(a) FROM t", nil); errCodeOf(err) != "22000" {
		t.Fatalf("LaneError without Err: %v, want 22000", err)
	}
}

func TestHostLaneRegistrationRefusesTypesWithoutALane(t *testing.T) {
	t.Parallel()
	noop := func(*HostContext, []Lane, *LaneOut) error { return nil }
	for _, c := range []struct {
		args   []string
		result string
		bad    string
	}{
		{[]string{"interval"}, "i64", "interval"},
		{[]string{"i64", "numeric"}, "i64", "decimal"},
		{[]string{"i64"}, "jsonb", "jsonb"},
		{[]string{"text"}, "interval", "interval"},
	} {
		err := NewEnvironmentBuilder().RegisterFunction(NewHostLaneFunction("f", c.args, c.result, noop))
		want := "host function f: a lane kernel cannot take type " + c.bad
		if errCodeOf(err) != "22023" || err.(*EngineError).Message != want {
			t.Fatalf("%v -> %s: %v, want 22023 %q", c.args, c.result, err, want)
		}
	}
	// An unknown type name is still 42704, before the lane check.
	err := NewEnvironmentBuilder().RegisterFunction(NewHostLaneFunction("f", []string{"nope"}, "i64", noop))
	if errCodeOf(err) != "42704" {
		t.Fatalf("unknown type: %v, want 42704", err)
	}
}

// laneTypes are host types of every class a host may claim, for the round trip.
func laneTypes() []*HostType {
	hexIn := func(text string) ([]byte, error) { return hex.DecodeString(text) }
	hexOut := func(body []byte) string { return hex.EncodeToString(body) }
	return []*HostType{
		NewHostIntType("lint", "test/lint", HostInt32,
			func(text string) (int64, error) {
				var n int64
				_, err := fmt.Sscan(text, &n)
				return n, err
			},
			func(v int64) string { return fmt.Sprint(v) }),
		NewHostBytesType("lfix", "test/lfix", 4, hexIn, hexOut),
		NewHostType("lvar", "test/lvar", func(text string) ([]byte, error) { return []byte(text), nil },
			func(body []byte) string { return string(body) }),
	}
}

// copyLane copies its one argument lane to the output, sharing varbytes storage with the argument
// (the engine copies a varbytes result after the call).
func copyLane(calls *hostCalls) HostLaneKernel {
	return func(_ *HostContext, args []Lane, out *LaneOut) error {
		in := args[0]
		n := copy(out.Bool, in.Bool) + copy(out.Int16, in.Int16) + copy(out.Int32, in.Int32) +
			copy(out.Int64, in.Int64) + copy(out.Float32, in.Float32) + copy(out.Float64, in.Float64)
		if out.Stride > 0 {
			if out.Stride != in.Stride {
				return fmt.Errorf("stride %d in, %d out", in.Stride, out.Stride)
			}
			n = copy(out.Bytes, in.Bytes) / out.Stride
		}
		start := uint32(0)
		for i, end := range in.Ends {
			out.Var[i] = in.Bytes[start:end]
			start = end
			n++
		}
		calls.record(n)
		return nil
	}
}

func TestHostLaneEveryFormRoundTrips(t *testing.T) {
	t.Parallel()
	cols := []struct{ name, typ, a, b, c string }{
		{"c_bool", "bool", "true", "false", "true"},
		{"c_i16", "i16", "-32768", "7", "32767"},
		{"c_i32", "i32", "-2147483648", "0", "2147483647"},
		{"c_i64", "i64", "-9223372036854775808", "42", "9223372036854775807"},
		{"c_f32", "f32", "'-1.5'", "'NaN'", "'Infinity'"},
		{"c_f64", "f64", "'-0'", "0.1", "'-Infinity'"},
		{"c_date", "date", "'1970-01-02'", "'2026-12-07'", "'infinity'"},
		{"c_ts", "timestamp", "'1970-01-01 00:00:01'", "'1999-12-31 23:59:59.999999'", "'-infinity'"},
		{"c_tstz", "timestamptz", "'2000-01-01 00:00:00+00'", "'1960-06-30 12:00:00+00'", "'infinity'"},
		{"c_time", "time", "'00:00:00'", "'12:34:56.789'", "'24:00:00'"},
		{"c_uuid", "uuid", "'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'", "'00000000-0000-0000-0000-000000000000'", "'ffffffff-ffff-ffff-ffff-ffffffffffff'"},
		{"c_text", "text", "''", "'héllo'", "'a longer text value'"},
		{"c_bpchar", "bpchar", "'ab  '", "'x'", "''"},
		{"c_bytea", "bytea", "'\\x'", "'\\x00ff'", "'\\xdeadbeef'"},
		{"c_lint", "lint", "'-5'", "'0'", "'2147483647'"},
		{"c_lfix", "lfix", "'00000000'", "'deadbeef'", "'ffffffff'"},
		{"c_lvar", "lvar", "''", "'any text'", "'é'"},
	}
	calls := &hostCalls{}
	b := NewEnvironmentBuilder()
	for _, ty := range laneTypes() {
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
	}
	defs := []string{"id i32 PRIMARY KEY", "v i32"}
	for _, c := range cols {
		f := NewHostLaneFunction("lane_id", []string{c.typ}, c.typ, copyLane(calls)).WithVolatility(VolatilityImmutable)
		if err := b.RegisterFunction(f); err != nil {
			t.Fatalf("register lane_id(%s): %v", c.typ, err)
		}
		defs = append(defs, c.name+" "+c.typ)
	}
	// A json or jsonpath argument resolves to no host function yet, so their lanes are checked as
	// results, from a text lane.
	for _, typ := range []string{"json", "jsonpath"} {
		if err := b.RegisterFunction(NewHostLaneFunction("lane_"+typ, []string{"text"}, typ, copyLane(calls))); err != nil {
			t.Fatal(err)
		}
	}
	stmts := []string{"CREATE TABLE r (" + strings.Join(defs, ", ") + ")"}
	for id, pick := range []func(a, b, c string) string{
		func(a, _, _ string) string { return a },
		func(_, b, _ string) string { return b },
		func(_, _, c string) string { return c },
		func(string, string, string) string { return "NULL" },
		func(a, _, _ string) string { return a },
	} {
		vals := []string{fmt.Sprint(id + 1), fmt.Sprint(100 - id)}
		for _, c := range cols {
			vals = append(vals, pick(c.a, c.b, c.c))
		}
		stmts = append(stmts, "INSERT INTO r VALUES ("+strings.Join(vals, ", ")+")")
	}
	s := dbExt(t, b.Build(), stmts...)
	for _, c := range cols {
		for _, order := range []string{"id", "v"} {
			sql := fmt.Sprintf("SELECT %s, lane_id(%s) FROM r ORDER BY %s", c.name, c.name, order)
			rows := hostRows(t, s, sql)
			if len(rows) != 5 {
				t.Fatalf("%s: %d rows", sql, len(rows))
			}
			for _, row := range rows {
				if row[0].Kind() != row[1].Kind() || row[0].String() != row[1].String() || row[0].HostTypeName() != row[1].HostTypeName() {
					t.Fatalf("%s: %v (%v) came back as %v (%v)", sql, row[0], row[0].Kind(), row[1], row[1].Kind())
				}
			}
		}
		// The same through a lone call.
		v := oneVal(t, s, fmt.Sprintf("SELECT lane_id(%s) FROM r WHERE id = 2", c.name))
		w := oneVal(t, s, fmt.Sprintf("SELECT %s FROM r WHERE id = 2", c.name))
		if v.String() != w.String() {
			t.Fatalf("%s: lone call %v, want %v", c.typ, v, w)
		}
	}
	for _, c := range []struct{ sql, want string }{
		{`SELECT lane_json('{"b": 1,  "a": [2]}')`, `{"b": 1,  "a": [2]}`},
		// A jsonpath result is read through jsonpath_in: its canonical text (extensibility.md §4.2).
		{"SELECT lane_jsonpath('$.a[*]')", `$."a"[*]`},
	} {
		if got := oneVal(t, s, c.sql); got.String() != c.want {
			t.Fatalf("%s = %v, want %s", c.sql, got, c.want)
		}
	}
	if got := largest(calls.get()); got < 2 {
		t.Fatalf("largest lane call %d, want prefetched batches", got)
	}
}

func TestHostLaneCarriesTheClassValue(t *testing.T) {
	t.Parallel()
	// A lane holds each value as its class carries it (§4.2.1 "Lane forms"): a date its days since
	// 1970-01-01, a timestamp and a time their microseconds, an integer host type its value, a uuid
	// its 16 bytes, text its UTF-8, a host type its body.
	toI64 := func(read func(l Lane, i int) int64) HostLaneKernel {
		return func(_ *HostContext, args []Lane, out *LaneOut) error {
			for i := range out.Int64 {
				out.Int64[i] = read(args[0], i)
			}
			return nil
		}
	}
	toBytea := func(_ *HostContext, args []Lane, out *LaneOut) error {
		in := args[0]
		for i := range out.Var {
			if in.Stride > 0 {
				out.Var[i] = in.Bytes[i*in.Stride : (i+1)*in.Stride]
				continue
			}
			start := uint32(0)
			if i > 0 {
				start = in.Ends[i-1]
			}
			out.Var[i] = in.Bytes[start:in.Ends[i]]
		}
		return nil
	}
	i32 := func(l Lane, i int) int64 { return int64(l.Int32[i]) }
	i64 := func(l Lane, i int) int64 { return l.Int64[i] }
	b := NewEnvironmentBuilder()
	for _, ty := range laneTypes() {
		if err := b.RegisterType(ty); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []*HostFunction{
		NewHostLaneFunction("carrier", []string{"date"}, "i64", toI64(i32)),
		NewHostLaneFunction("carrier", []string{"timestamp"}, "i64", toI64(i64)),
		NewHostLaneFunction("carrier", []string{"timestamptz"}, "i64", toI64(i64)),
		NewHostLaneFunction("carrier", []string{"time"}, "i64", toI64(i64)),
		NewHostLaneFunction("carrier", []string{"lint"}, "i64", toI64(i32)),
		NewHostLaneFunction("carrier", []string{"bool"}, "i64", toI64(func(l Lane, i int) int64 {
			if l.Bool[i] {
				return 1
			}
			return 0
		})),
		NewHostLaneFunction("carrier", []string{"uuid"}, "bytea", toBytea),
		NewHostLaneFunction("carrier", []string{"text"}, "bytea", toBytea),
		NewHostLaneFunction("carrier", []string{"lvar"}, "bytea", toBytea),
		NewHostLaneFunction("carrier", []string{"lfix"}, "bytea", toBytea),
	} {
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build())
	for _, c := range []struct{ sql, want string }{
		{"SELECT carrier('1970-01-11'::date)", "10"},
		{"SELECT carrier('1969-12-31'::date)", "-1"},
		{"SELECT carrier('1970-01-01 00:00:01.5'::timestamp)", "1500000"},
		{"SELECT carrier('1970-01-01 00:00:02+00'::timestamptz)", "2000000"},
		{"SELECT carrier('00:01:00'::time)", "60000000"},
		{"SELECT carrier('-7'::lint)", "-7"},
		{"SELECT carrier(true)", "1"},
		{"SELECT carrier('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid)", "\\xa0eebc999c0b4ef8bb6d6bb9bd380a11"},
		{"SELECT carrier('hé'::text)", "\\x68c3a9"},
		{"SELECT carrier('xy'::lvar)", "\\x7879"},
		{"SELECT carrier('01020304'::lfix)", "\\x01020304"},
	} {
		if got := oneVal(t, s, c.sql).String(); got != c.want {
			t.Fatalf("%s = %s, want %s", c.sql, got, c.want)
		}
	}
}

// TestHostLaneTextResultIsUTF8Checked: a text-family result lane is checked as convert_from checks its
// input (extensibility.md §4.2.1 "The output"), failing at the invalid row with 22021; a bytea result
// is not checked.
func TestHostLaneTextResultIsUTF8Checked(t *testing.T) {
	t.Parallel()
	bad := func(_ *HostContext, args []Lane, out *LaneOut) error {
		for i := range args[0].Int64 {
			switch args[0].Int64[i] {
			case 3:
				out.Var[i] = []byte{'a', 0xc3, 0x28}
			case 4:
				out.Var[i] = []byte{'a', 0, 'b'}
			default:
				// Valid text of every result type: a json or jsonpath result is then read through
				// its type's input after the UTF-8 check (extensibility.md §4.2).
				out.Var[i] = []byte("1")
			}
		}
		return nil
	}
	b := NewEnvironmentBuilder()
	for _, typ := range []string{"text", "bpchar", "json", "jsonpath", "bytea"} {
		f := NewHostLaneFunction("lane_bad_"+typ, []string{"i64"}, typ, bad).WithVolatility(VolatilityImmutable)
		if err := b.RegisterFunction(f); err != nil {
			t.Fatal(err)
		}
	}
	s := dbExt(t, b.Build(), "CREATE TABLE u (id i64 PRIMARY KEY)", "INSERT INTO u SELECT g FROM generate_series(1, 6) g")
	for _, typ := range []string{"text", "bpchar", "json", "jsonpath"} {
		for _, c := range []struct{ where, want string }{
			{"", `invalid byte sequence for encoding "UTF8": 0xc3 0x28`},
			{" WHERE id <> 3", `invalid byte sequence for encoding "UTF8": 0x00`},
		} {
			sql := "SELECT id, lane_bad_" + typ + "(id) FROM u" + c.where + " ORDER BY id"
			if got, want := batchRun(s, sql), "error 22021 "+c.want; got != want {
				t.Fatalf("%s:\ngot  %s\nwant %s", sql, got, want)
			}
		}
	}
	if rows := hostRows(t, s, "SELECT lane_bad_bytea(id) FROM u ORDER BY id"); len(rows) != 6 {
		t.Fatalf("bytea: %d rows", len(rows))
	}
}
