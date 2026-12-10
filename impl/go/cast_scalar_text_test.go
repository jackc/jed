package jed

// Any built-in scalar → text (spec/types/casts.toml, spec/design/types.md §5) — only what the
// PG-clean oracle corpus cannot hold. The rendering of every type, the session-zone timestamptz form,
// the 42P17 index rejection, and element-wise T[] → text[] agree with PostgreSQL and live in
// suites/cast/scalar_to_text.test. Here: the casts are EXPLICIT only (an assignment or implicit use
// is 42804 where PG accepts it), range → text stays 0A000 (PG renders it), and the
// $1::text parameter declaration. Mirrors impl/rust/tests/cast_scalar_text.rs.

import "testing"

// Only the explicit spelling converts: storing a non-text value into text stays a 42804 datatype
// mismatch (PostgreSQL assignment-casts to text and would accept the INSERT), and comparing one with
// text has no operator (42883).
func TestTextCastIsExplicitOnly(t *testing.T) {
	t.Parallel()
	db := dbWith(t, "CREATE TABLE t (id i32 PRIMARY KEY, s text)")
	for _, sql := range []string{
		"INSERT INTO t VALUES (1, 42)",
		"INSERT INTO t VALUES (1, true)",
		"INSERT INTO t SELECT 1, date '2024-01-02'",
	} {
		if code := castErrCode(t, db, sql); code != "42804" {
			t.Fatalf("%q: got %s, want 42804", sql, code)
		}
	}
	if code := castErrCode(t, db, "SELECT id FROM t WHERE s = 42"); code != "42883" {
		t.Fatalf("text = integer: got %s, want 42883", code)
	}
	if _, err := queryOutcome(db, "INSERT INTO t SELECT 1, 42::text", nil); err != nil {
		t.Fatal(err)
	}
	if v := castOne(t, db, "SELECT s FROM t WHERE s = 42::text"); v.kind != ValText || v.str() != "42" {
		t.Fatalf("s = %v, want text 42", v)
	}
}

// A range value has no text cast yet (0A000), though PostgreSQL renders it (composite → text
// landed — cast/composite_casts.test).
func TestRangeToTextIs0A000(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	if code := castErrCode(t, db, "SELECT ('[1,5)'::i32range)::text"); code != "0A000" {
		t.Fatalf("got %s, want 0A000", code)
	}
}

// $1::text declares the parameter as text (the cast-target parameter typing, api.md §5); a
// varchar(n) target truncates the bound value.
func TestParamCastToTextDeclaresText(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	for _, c := range []struct {
		sql  string
		bind Value
		want Value
	}{
		{"SELECT $1::text", TextValue("abc"), TextValue("abc")},
		{"SELECT $1::varchar(2)", TextValue("abc"), TextValue("ab")},
		{"SELECT $1::text", NullValue(), NullValue()},
	} {
		out, err := queryOutcome(db, c.sql, []Value{c.bind})
		if err != nil {
			t.Fatalf("%q: %v", c.sql, err)
		}
		if got := out.Rows[0][0]; got.kind != c.want.kind || got.String() != c.want.String() {
			t.Fatalf("%q: got %v, want %v", c.sql, got, c.want)
		}
	}
}
