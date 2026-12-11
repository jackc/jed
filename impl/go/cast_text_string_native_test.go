package jed

// Runtime text → timestamp / timestamptz / interval / bytea casts — the parts the PG-clean oracle
// corpus cannot express (spec/types/casts.toml, spec/design/types.md §5). The accepted grammars
// AGREE with PostgreSQL and are oracle-checked in suites/cast/text_to_string_native.test (run on
// every core); this file covers only the DIVERGENCES: the jed-stricter input grammars (identical to
// the literal path), the SQLSTATE subcodes that differ from PG, the forbidden-pair convention
// (42804 where PG reports 42846), the int64 guard on the session-zone shift, and $1::interval.
// Every cast is on a NON-LITERAL text column, so it exercises the per-row eval path, not the
// resolve-time literal fold. Mirrors impl/rust/tests/cast_text_string_native.rs.

import "testing"

func TestRuntimeTextToStringNativeGrammarDivergences(t *testing.T) {
	t.Parallel()
	cases := []struct {
		s, expr, want string
	}{
		{"now", "s :: timestamp", "22007"},                      // PG: the statement time; jed: no clock specials
		{"today", "s :: timestamptz", "22007"},                  // PG: midnight today; jed: no clock specials
		{"epoch", "s :: timestamp", "22007"},                    // PG: 1970-01-01 00:00:00; jed: not accepted
		{"01/15/2024 12:00", "s :: timestamp", "22007"},         // PG (DateStyle MDY) accepts; jed: ISO only
		{"2024-01-01 12:00:00+16", "s :: timestamptz", "22008"}, // PG: 22009 time zone displacement
		{"2147483648 days", "s :: interval", "22008"},           // PG: 22015 interval field overflow
		{`\x0`, "s :: bytea", "22P02"},                          // PG: 22023 odd number of hex digits
		{`\xzz`, "s :: bytea", "22P02"},                         // PG: 22023 invalid hexadecimal digit
	}
	for _, c := range cases {
		db := seededText(t, c.s)
		if code := castErrAt(t, db, c.expr, 1); code != c.want {
			t.Fatalf("%q %s: got %s, want %s", c.s, c.expr, code, c.want)
		}
	}
}

func TestUnbuiltPostgreSQLCastIs0A000(t *testing.T) {
	t.Parallel()
	// A cast PostgreSQL has and jed has not built is a deferral (0A000), not a missing cast (42846,
	// suites/cast/missing_cast.test): PostgreSQL 18's integer ⇄ bytea, jsonb → boolean / a number,
	// runtime text → a range, and an element pair with a cast the element-wise cast does not run.
	db := dbWith(t, "CREATE TABLE t (id i32 PRIMARY KEY, s text, jb jsonb, by bytea)",
		`INSERT INTO t VALUES (1, '[1,2)', '1', '\x01')`)
	for _, sql := range []string{
		"SELECT 1::bytea",
		"SELECT id::i64::bytea FROM t",
		"SELECT by::i32 FROM t",
		"SELECT jb::boolean FROM t",
		"SELECT jb::i32 FROM t",
		"SELECT jb::decimal FROM t",
		"SELECT s::int4range FROM t",
		"SELECT ARRAY[by]::i64[] FROM t",
		"SELECT ARRAY[DATE '2024-01-01']::timestamp[]",
	} {
		if code := paramErrCode(t, db, sql); code != "0A000" {
			t.Fatalf("%s: got %s, want 0A000", sql, code)
		}
	}
}

func TestRuntimeTextToTimestamptzZoneShiftOverflowTraps(t *testing.T) {
	t.Parallel()
	// A wall clock just below jed's int64 ceiling, read in a UTC-5 session (the POSIX fixed-offset
	// spelling '+05:00' — positive is WEST), shifts past int64: 22008, never a wrapped instant.
	db := seededText(t, "294247-01-10 04:00:00")
	if err := db.SetTimeZone("+05:00"); err != nil {
		t.Fatal(err)
	}
	if code := castErrAt(t, db, "s :: timestamptz", 1); code != "22008" {
		t.Fatalf("got %s, want 22008", code)
	}
	// The same wall clock in UTC is representable.
	if err := db.SetTimeZone("UTC"); err != nil {
		t.Fatal(err)
	}
	if v := castAt(t, db, "s :: timestamptz", 1); v.kind != ValTimestamptz {
		t.Fatalf("UTC: got %v", v)
	}
}

func TestRuntimeTextToTimestamptzReadsFixedOffsetSessionZone(t *testing.T) {
	t.Parallel()
	// A fixed-offset session zone needs no tz data: '-02:00' is UTC+2, so 12:00 local is 10:00 UTC.
	db := seededText(t, "2024-07-15 12:00:00", "2024-07-15 12:00:00+00")
	if err := db.SetTimeZone("-02:00"); err != nil {
		t.Fatal(err)
	}
	if got := castAt(t, db, "(s :: timestamptz) AT TIME ZONE 'UTC'", 1).String(); got != "2024-07-15 10:00:00" {
		t.Fatalf("offset-less: got %s", got)
	}
	if got := castAt(t, db, "(s :: timestamptz) AT TIME ZONE 'UTC'", 2).String(); got != "2024-07-15 12:00:00" {
		t.Fatalf("explicit offset: got %s", got)
	}
}

func TestParamCastToIntervalTypesTheParameter(t *testing.T) {
	t.Parallel()
	db := dbWith(t, "CREATE TABLE t (id i32 PRIMARY KEY)")
	rows := queryRows(t, db, "SELECT $1::interval", IntervalValue(Interval{Days: 3}))
	if got := rows[0][0].String(); got != "3 days" {
		t.Fatalf("$1::interval = %s, want 3 days", got)
	}
}

func TestByteaHexErrorMessagesArePostgreSQLs(t *testing.T) {
	t.Parallel()
	// PostgreSQL's hex_decode_safe messages, shared by bytea hex input on the literal and per-row
	// paths (jed's code 22P02, PG's 22023) and decode(s, 'hex') (22023, as PG). The corpus checks
	// only the SQLSTATE, so the message — part of the cross-core contract — is pinned here.
	cases := []struct{ s, want string }{
		{`\x0 1`, `invalid hexadecimal digit: " "`},
		{`\x 0`, "invalid hexadecimal data: odd number of digits"},
		{`\xzz1`, `invalid hexadecimal digit: "z"`},
		{`\x0é`, `invalid hexadecimal digit: "é"`},
	}
	for _, c := range cases {
		db := seededText(t, c.s)
		for _, q := range []struct{ sql, code string }{
			{"SELECT '" + c.s + "' :: bytea", "22P02"},
			{"SELECT s :: bytea FROM t", "22P02"},
			{"SELECT decode('" + c.s[2:] + "', 'hex')", "22023"},
		} {
			_, err := queryOutcome(db, q.sql, nil)
			var ee *EngineError
			if !asEngineError(err, &ee) {
				t.Fatalf("%s: expected an EngineError, got %v", q.sql, err)
			}
			if ee.Code() != q.code || ee.Message != c.want {
				t.Fatalf("%s: got %s %q, want %s %q", q.sql, ee.Code(), ee.Message, q.code, c.want)
			}
		}
	}
}
