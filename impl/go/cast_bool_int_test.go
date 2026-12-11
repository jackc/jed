package jed

// boolean ⇄ i32 casts (spec/types/casts.toml, spec/design/types.md §9). The behavior is
// oracle-checked in suites/cast/bool_int.test, and the pairs with no cast (bool ⇄ i16 / i64, a
// literal beyond i32, 42846 as PostgreSQL) in suites/cast/missing_cast.test; this file keeps a
// per-core smoke check of the headline directions.
//
// Mirrors impl/rust/tests/cast_bool_int.rs.

import "testing"

func castErrCode(t *testing.T, db dbHandle, sql string) string {
	t.Helper()
	_, err := queryOutcome(db, sql, nil)
	if err == nil {
		t.Fatalf("expected an error from %q", sql)
	}
	return err.(*EngineError).Code()
}

func castOne(t *testing.T, db dbHandle, sql string) Value {
	t.Helper()
	out, err := queryOutcome(db, sql, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Rows) != 1 {
		t.Fatalf("%q: want 1 row, got %d", sql, len(out.Rows))
	}
	return out.Rows[0][0]
}

// The headline directions still work here (a quick per-core smoke check alongside the divergences;
// the exhaustive behavior is in the corpus). true→1, false→0, 0→false, nonzero→true, NULL→NULL.
func TestBoolI32RoundTripSmoke(t *testing.T) {
	t.Parallel()
	db := mustSession(memDB(), SessionOptions{})
	if v := castOne(t, db, "SELECT CAST(TRUE AS i32)"); v.kind != ValInt || v.num != 1 {
		t.Fatalf("CAST(TRUE AS i32) = %v, want 1", v)
	}
	if v := castOne(t, db, "SELECT FALSE::int"); v.kind != ValInt || v.num != 0 {
		t.Fatalf("FALSE::int = %v, want 0", v)
	}
	if v := castOne(t, db, "SELECT CAST(0 AS boolean)"); v.kind != ValBool || v.boolVal() {
		t.Fatalf("CAST(0 AS boolean) = %v, want false", v)
	}
	if v := castOne(t, db, "SELECT (-7)::boolean"); v.kind != ValBool || !v.boolVal() {
		t.Fatalf("(-7)::boolean = %v, want true", v)
	}
	if v := castOne(t, db, "SELECT CAST(NULL AS boolean)"); v.kind != ValNull {
		t.Fatalf("CAST(NULL AS boolean) = %v, want NULL", v)
	}
	if v := castOne(t, db, "SELECT 7::boolean::int"); v.kind != ValInt || v.num != 1 {
		t.Fatalf("7::boolean::int = %v, want 1", v)
	}
}
