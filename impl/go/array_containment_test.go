package jed

// Array function/operator surface — AF4 (spec/design/array-functions.md §10): the containment /
// overlap operators `@>` (contains), `<@` (contained by), `&&` (overlaps). Every expected value is
// pinned against PostgreSQL 18 (the strict-element-equality NULL rule especially — §10.1 #1).
// Mirrors impl/rust/tests/array_containment.rs.
//
// A bare integer literal is i32 when it fits (types.md §6), so a bare ARRAY[…] constructor of them
// is i32[], and the tests pair bare arrays with i32[] casts.

import "testing"

func TestContainsBasic(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	cases := map[string]string{
		"SELECT ARRAY[1,2,3] @> ARRAY[2]":         "true",
		"SELECT ARRAY[1,2,3] @> ARRAY[2,4]":       "false",
		"SELECT ARRAY[1,2,3] @> ARRAY[3,2,1]":     "true", // order irrelevant
		"SELECT ARRAY[1,2,2,3] @> ARRAY[2,2,2]":   "true", // duplicates irrelevant
		"SELECT ARRAY[1,2,3] @> '{}'::i32[]":      "true", // empty contained by anything
		"SELECT '{}'::i32[] @> ARRAY[1]":          "false",
		"SELECT '{}'::i32[] @> '{}'::i32[]":       "true",
		"SELECT ARRAY['a','b','c'] @> ARRAY['b']": "true",
	}
	for sql, want := range cases {
		if got := valArrayFunc(t, db, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}
}

func TestContainedByAndOverlaps(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	cases := map[string]string{
		"SELECT ARRAY[2] <@ ARRAY[1,2,3]":   "true",
		"SELECT ARRAY[2,4] <@ ARRAY[1,2,3]": "false",
		"SELECT '{}'::i32[] <@ ARRAY[1]":    "true",
		"SELECT ARRAY[1,2] && ARRAY[2,3]":   "true",
		"SELECT ARRAY[1,2] && ARRAY[3,4]":   "false",
		"SELECT ARRAY[1,2] && '{}'::i32[]":  "false", // empty overlaps nothing
	}
	for sql, want := range cases {
		if got := valArrayFunc(t, db, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}
}

func TestContainmentStrictNullElement(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	// STRICT equality — a NULL element matches NOTHING, including another NULL (the inverse of the
	// search/edit functions' NOT DISTINCT FROM). All of these are FALSE, never NULL.
	cases := map[string]string{
		"SELECT ARRAY[1,2,NULL] @> ARRAY[2]":             "true",
		"SELECT ARRAY[1,2,NULL] @> '{NULL}'::i32[]":      "false",
		"SELECT ARRAY[1,2,3] @> '{NULL}'::i32[]":         "false",
		"SELECT '{NULL,NULL}'::i32[] @> '{NULL}'::i32[]": "false",
		"SELECT ARRAY[1,NULL] && '{NULL}'::i32[]":        "false",
		"SELECT ARRAY[1,NULL] && ARRAY[1]":               "true",
	}
	for sql, want := range cases {
		if got := valArrayFunc(t, db, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}
}

func TestContainmentNullWholeArrayPropagates(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	cases := map[string]string{
		"SELECT NULL::i32[] @> ARRAY[1]": "NULL",
		"SELECT ARRAY[1] @> NULL::i32[]": "NULL",
		"SELECT NULL::i32[] && ARRAY[1]": "NULL",
		"SELECT ARRAY[1] <@ NULL::i32[]": "NULL",
	}
	for sql, want := range cases {
		if got := valArrayFunc(t, db, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}
}

func TestContainmentPrecedenceAndAdaptation(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	cases := map[string]string{
		// @> shares ||'s precedence rung (left-assoc): `a || b @> c` is `(a||b) @> c`.
		"SELECT ARRAY[1,2] || ARRAY[3] @> ARRAY[3]": "true",
		"SELECT ARRAY[3] @> ARRAY[1 + 2]":           "true", // binds looser than +
		"SELECT ARRAY[1,2] @> ARRAY[2] = true":      "true", // binds tighter than =
		// The bare ARRAY[…] is i32[], matching a typed i32[] array on either side.
		"SELECT '{1,2,3}'::i32[] @> ARRAY[2]": "true",
		"SELECT ARRAY[2] <@ '{1,2,3}'::i32[]": "true",
	}
	for sql, want := range cases {
		if got := valArrayFunc(t, db, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}
}

func TestContainmentErrors(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	errs := map[string]string{
		"SELECT 5 @> ARRAY[1]":                "42883", // non-array operand
		"SELECT ARRAY[1] @> 5":                "42883",
		"SELECT ARRAY[1,2] @> ARRAY['a','b']": "42883", // element-type mismatch
		"SELECT ARRAY[1] && 5":                "42883",
		"SELECT 1 @ 2":                        "42883", // lone @ — a generic operator nothing defines
		"SELECT 1 & 2":                        "42883", // lone & — no bitwise-and
	}
	for sql, want := range errs {
		if got := errArray(t, db, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}
}
