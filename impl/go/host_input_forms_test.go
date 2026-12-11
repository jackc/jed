package jed_test

// A host type's typmod-aware and session-reading inputs (spec/design/host-types.md §2.5, §5.1;
// builtin-registration.md §7 step 6c item 6c): the registration surface and the context seams the
// corpus cannot reach. The SQL behavior is the corpus's (types/host_typmod_input_jed.test,
// types/host_session_input_jed.test, types/host_codec_timestamp_jed.test).

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

func TestHostInputFormRegistration(t *testing.T) {
	t.Parallel()
	in := func(s string) ([]byte, error) { return []byte(s), nil }
	out := func(b []byte) string { return string(b) }
	iin := func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	iout := func(v int64) string { return strconv.FormatInt(v, 10) }
	bin := func(s string) (bool, error) { return s == "t", nil }
	bout := func(v bool) string { return strconv.FormatBool(v) }
	tmIn := func([]int64) (int32, error) { return 1, nil }
	tmOut := func(int32) string { return "(1)" }
	apply := func(b []byte, _ int32, _ bool) ([]byte, error) { return b, nil }
	intApply := func(v int64, _ int32, _ bool) (int64, error) { return v, nil }
	tin := func(s string, _ int32) ([]byte, error) { return []byte(s), nil }
	itin := func(s string, _ int32) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	sin := func(_ *jed.HostContext, s string) ([]byte, error) { return []byte(s), nil }
	isin := func(_ *jed.HostContext, s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	stin := func(_ *jed.HostContext, s string, _ int32) ([]byte, error) { return []byte(s), nil }
	istin := func(_ *jed.HostContext, s string, _ int32) (int64, error) { return strconv.ParseInt(s, 10, 64) }
	for _, c := range []struct {
		ty   *jed.HostType
		want string
	}{
		{jed.NewHostType("m", "test/m", in, out).WithTypmodInput(tin), "a typmod input needs a type modifier"},
		{jed.NewHostIntType("m", "test/m", jed.HostInt64, iin, iout).WithIntSessionTypmodInput(istin), "a typmod input needs a type modifier"},
		{jed.NewHostType("m", "test/m", in, out).WithTypmod(tmIn, tmOut, apply).WithIntTypmodInput(itin), "WithTypmodInput"},
		{jed.NewHostIntType("m", "test/m", jed.HostInt32, iin, iout).WithIntTypmod(tmIn, tmOut, intApply).WithTypmodInput(tin), "WithIntTypmodInput"},
		{jed.NewHostIntType("m", "test/m", jed.HostInt32, iin, iout).WithIntTypmod(tmIn, tmOut, intApply).WithSessionTypmodInput(stin), "WithIntTypmodInput"},
		{jed.NewHostIntType("m", "test/m", jed.HostInt32, iin, iout).WithSessionInput(sin), "WithIntSessionInput"},
		{jed.NewHostType("m", "test/m", in, out).WithIntSessionInput(isin), "WithSessionInput"},
		{jed.NewHostBoolType("m", "test/m", bin, bout).WithSessionInput(sin), "a bool class takes no session input"},
		{jed.NewHostType("m", "test/m", nil, out), "input and output are required"},
		{jed.NewHostIntType("m", "test/m", jed.HostInt64, nil, iout), "input and output are required"},
		{jed.NewHostCodecType("m", "test/m", "timestamptz_io").WithIntSessionInput(isin), "takes its input from the codec"},
		{jed.NewHostCodecType("m", "test/m", "date_io").WithIntTypmod(tmIn, tmOut, intApply).WithIntTypmodInput(itin), "takes its input from the codec"},
		{jed.NewHostCodecType("m", "test/m", "timestamp_io").WithIntTypmod(tmIn, tmOut, intApply), "brings its own type modifier"},
	} {
		err := jed.NewEnvironmentBuilder().RegisterType(c.ty)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "22023" || !strings.Contains(ee.Message, c.want) {
			t.Errorf("got %v, want 22023 %q", err, c.want)
		}
	}
	// Each form registers on its own class; a session input replaces a nil input.
	for _, ty := range []*jed.HostType{
		jed.NewHostType("m", "test/m", in, out).WithTypmod(tmIn, tmOut, apply).WithTypmodInput(tin),
		jed.NewHostBytesType("m", "test/m", 2, in, out).WithTypmod(tmIn, tmOut, apply).WithSessionTypmodInput(stin),
		jed.NewHostIntType("m", "test/m", jed.HostInt16, iin, iout).WithIntTypmod(tmIn, tmOut, intApply).WithIntTypmodInput(itin),
		jed.NewHostIntType("m", "test/m", jed.HostInt64, iin, iout).WithIntTypmod(tmIn, tmOut, intApply).WithIntSessionTypmodInput(istin),
		jed.NewHostType("m", "test/m", nil, out).WithSessionInput(sin),
		jed.NewHostIntType("m", "test/m", jed.HostInt32, nil, iout).WithIntSessionInput(isin),
		jed.NewHostCodecType("m", "test/m", "timestamp_io"),
		jed.NewHostCodecType("m", "test/m", "timestamptz_io"),
	} {
		if err := jed.NewEnvironmentBuilder().RegisterType(ty); err != nil {
			t.Errorf("register: %v", err)
		}
	}
	// The codecs a host may name include the precision codecs, and from 6d time_io (with its stored
	// range) and interval_io (§7 step 6c item 6d); the length codecs and json_io stay unoffered.
	codecs := jed.EngineCodecs()
	for _, want := range []string{"timestamp_io", "timestamptz_io", "date_io", "time_io", "interval_io"} {
		if !slices.Contains(codecs, want) {
			t.Errorf("EngineCodecs() = %v, missing %s", codecs, want)
		}
	}
	if slices.Contains(codecs, "text_io") || slices.Contains(codecs, "json_io") {
		t.Errorf("EngineCodecs() = %v offers a codec 6d does not", codecs)
	}
}

// probeType is a varbytes type with a typmod whose session typmod input reads the context by its
// text: `zone` reads the time-zone offset (rendered after the text), `random` reads the random source,
// which an input may not (38004), and `ignore` reads the random source but drops its error, which
// still fails the read.
func probeType() *jed.HostType {
	read := func(ctx *jed.HostContext, s string, n int32) ([]byte, error) {
		switch s {
		case "zone":
			off, err := ctx.TimeZoneOffset(0)
			if err != nil {
				return nil, err
			}
			return []byte("z" + strconv.Itoa(int(off))), nil
		case "random":
			return nil, ctx.RandomFill(make([]byte, 1))
		case "ignore":
			_ = ctx.RandomFill(make([]byte, 1))
			return []byte("x"), nil
		case "clock":
			if _, err := ctx.TransactionTime(); err != nil {
				return nil, err
			}
			return []byte("c"), nil
		}
		if len(s) > int(n) {
			s = s[:n]
		}
		return []byte(s), nil
	}
	return jed.NewHostType("probe", "test/probe", func(s string) ([]byte, error) { return []byte(s), nil }, func(b []byte) string { return string(b) }).
		WithTypmod(
			func(m []int64) (int32, error) { return int32(m[0]), nil },
			func(n int32) string { return "(" + strconv.Itoa(int(n)) + ")" },
			func(b []byte, n int32, _ bool) ([]byte, error) {
				if len(b) > int(n) {
					b = b[:n]
				}
				return b, nil
			}).
		WithSessionTypmodInput(read)
}

func TestHostSessionTypmodInput(t *testing.T) {
	t.Parallel()
	b := jed.NewEnvironmentBuilder()
	if err := b.RegisterType(probeType()); err != nil {
		t.Fatal(err)
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	s, err := db.Session(jed.SessionOptions{TimeZone: "+05:00"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	text := func(sql string) string {
		t.Helper()
		var got string
		if err := s.QueryRow(ctx, sql).Scan(&got); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return got
	}
	if got := text("SELECT CAST('abcdef'::probe(3) AS text)"); got != "abc" {
		t.Errorf("typmod input: got %q", got)
	}
	// '+05:00' is POSIX's UTC-5: an offset of -18000 seconds east.
	if got := text("SELECT CAST('zone'::probe(9) AS text)"); got != "z-18000" {
		t.Errorf("zone read: got %q", got)
	}
	// A prepared statement whose literal read the zone is read again under the session's new zone.
	stmt, err := s.Prepare("SELECT CAST('zone'::probe(9) AS text)")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ zone, want string }{{"+05:00", "z-18000"}, {"-02:00", "z7200"}, {"UTC", "z0"}} {
		if err := s.SetTimeZone(c.zone); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := s.QueryRowPrepared(ctx, stmt).Scan(&got); err != nil || got != c.want {
			t.Errorf("prepared under %s: got %q %v, want %q", c.zone, got, err, c.want)
		}
	}
	if got := text("SELECT CAST('clock'::probe(9) AS text)"); got != "c" {
		t.Errorf("clock read: got %q", got)
	}
	// The random source is not an input's to read, whether or not the input returns the error.
	for _, sql := range []string{"SELECT 'random'::probe(9)", "SELECT 'ignore'::probe(9)"} {
		_, err := s.Exec(ctx, sql)
		var ee *jed.EngineError
		if !errors.As(err, &ee) || ee.State.Code() != "38004" || !strings.Contains(ee.Message, "the input of host type probe") {
			t.Errorf("%s: got %v, want 38004", sql, err)
		}
	}
	// A typmod input that reads the session makes the type's input STABLE, as PostgreSQL's one typinput
	// function has one volatility: a cast of runtime text is STABLE with or without a typmod, while a
	// literal whose read consulted nothing stays immutable.
	for _, c := range []struct{ sql, state string }{
		{"CREATE TABLE p (id i32 PRIMARY KEY, v probe, t text)", ""},
		{"CREATE INDEX p_cast ON p ((t::probe(3)))", "42P17"},
		{"CREATE INDEX p_lit ON p ((v = 'zone'::probe(9)))", "42P17"},
		{"CREATE INDEX p_plain ON p ((t::probe))", "42P17"},
		{"CREATE INDEX p_fixed ON p ((v = 'abc'::probe(9)))", ""},
	} {
		_, err := s.Exec(ctx, c.sql)
		if got := stateOf(err); got != c.state {
			t.Errorf("%s: got %q (%v), want %q", c.sql, got, err, c.state)
		}
	}
}

// A host type naming timestamptz_io renders in the session zone, and that render is STABLE as
// timestamptz_out is: a prepared statement's cached plan renders a constant of it again under the
// session's new zone, as it does a timestamptz constant (the corpus has no prepared statement).
func TestHostZoneOutputPrepared(t *testing.T) {
	t.Parallel()
	b := jed.NewEnvironmentBuilder()
	if err := b.RegisterType(jed.NewHostCodecType("isotstz", "test/isotstz", "timestamptz_io")); err != nil {
		t.Fatal(err)
	}
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: b.Build()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	s, err := db.Session(jed.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const lit = "'2024-07-01 12:00:00+00'"
	for _, ty := range []string{"isotstz", "timestamptz"} {
		c := ty + " " + lit
		sql := "SELECT CAST(" + c + " AS text) || ' ' || ('at ' || " + c + ") || ' ' || CAST(ARRAY[" + c + "] AS text) || ' ' || CAST(ROW(" + c + ", 1) AS text)"
		stmt, err := s.Prepare(sql)
		if err != nil {
			t.Fatal(err)
		}
		for _, z := range []struct{ zone, want string }{
			{"UTC", `2024-07-01 12:00:00+00 at 2024-07-01 12:00:00+00 {"2024-07-01 12:00:00+00"} ("2024-07-01 12:00:00+00",1)`},
			{"-02:00", `2024-07-01 14:00:00+02 at 2024-07-01 14:00:00+02 {"2024-07-01 14:00:00+02"} ("2024-07-01 14:00:00+02",1)`},
			{"UTC", `2024-07-01 12:00:00+00 at 2024-07-01 12:00:00+00 {"2024-07-01 12:00:00+00"} ("2024-07-01 12:00:00+00",1)`},
		} {
			if err := s.SetTimeZone(z.zone); err != nil {
				t.Fatal(err)
			}
			var got string
			if err := s.QueryRowPrepared(ctx, stmt).Scan(&got); err != nil || got != z.want {
				t.Errorf("%s prepared under %s: got %q %v, want %q", ty, z.zone, got, err, z.want)
			}
		}
	}
}
