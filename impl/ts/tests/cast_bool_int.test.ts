// boolean ⇄ i32 casts (spec/types/casts.toml, spec/design/types.md §9). The behavior is
// oracle-checked in suites/cast/bool_int.test, and the pairs with no cast (bool ⇄ i16 / i64, a
// literal beyond i32, 42846 as PostgreSQL) in suites/cast/missing_cast.test; this file keeps a
// per-core smoke check of the headline directions.
//
// Mirrors impl/rust/tests/cast_bool_int.rs.

import assert from "node:assert/strict";
import { test } from "node:test";
import { dbWith, query } from "./util.ts";

// The headline directions still work here (a quick per-core smoke check alongside the divergences;
// the exhaustive behavior is in the corpus). true→1, false→0, 0→false, nonzero→true, NULL→NULL.
test("bool ⇄ i32 round-trip smoke", () => {
  const db = dbWith([]);
  assert.deepEqual(query(db, "SELECT CAST(TRUE AS i32)"), [["1"]]);
  assert.deepEqual(query(db, "SELECT FALSE::int"), [["0"]]);
  assert.deepEqual(query(db, "SELECT CAST(0 AS boolean)"), [["false"]]);
  assert.deepEqual(query(db, "SELECT (-7)::boolean"), [["true"]]);
  assert.deepEqual(query(db, "SELECT CAST(NULL AS boolean)"), [["NULL"]]);
  assert.deepEqual(query(db, "SELECT 7::boolean::int"), [["1"]]);
});
