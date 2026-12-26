// Array function/operator surface — AF4 (spec/design/array-functions.md §10): the containment /
// overlap operators `@>` (contains), `<@` (contained by), `&&` (overlaps). Every expected value is
// pinned against PostgreSQL 18 (the strict-element-equality NULL rule especially — §10.1 #1).
// Mirrors impl/rust/tests/array_containment.rs.
//
// A bare integer literal is i32 when it fits (types.md §6), so a bare ARRAY[…] constructor of them
// is i32[], and the tests pair bare arrays with i32[] casts.

import assert from "node:assert/strict";
import { test } from "node:test";
import { type Handle, errCode, query } from "./util.ts";
import { memDb } from "./mem_db.ts";

// val runs a one-column, one-row scalar query and returns the rendered value.
function val(db: Handle, sql: string): string {
  const rows = query(db, sql);
  assert.equal(rows.length, 1, sql);
  assert.equal(rows[0]!.length, 1, sql);
  return rows[0]![0]!;
}

test("@> — contains basics", () => {
  const db = memDb().session();
  const cases: [string, string][] = [
    ["SELECT ARRAY[1,2,3] @> ARRAY[2]", "true"],
    ["SELECT ARRAY[1,2,3] @> ARRAY[2,4]", "false"],
    ["SELECT ARRAY[1,2,3] @> ARRAY[3,2,1]", "true"], // order irrelevant
    ["SELECT ARRAY[1,2,2,3] @> ARRAY[2,2,2]", "true"], // duplicates irrelevant
    ["SELECT ARRAY[1,2,3] @> '{}'::i32[]", "true"], // empty contained by anything
    ["SELECT '{}'::i32[] @> ARRAY[1]", "false"],
    ["SELECT '{}'::i32[] @> '{}'::i32[]", "true"],
    ["SELECT ARRAY['a','b','c'] @> ARRAY['b']", "true"],
  ];
  for (const [sql, want] of cases) assert.equal(val(db, sql), want, sql);
});

test("<@ / && — contained-by and overlap", () => {
  const db = memDb().session();
  const cases: [string, string][] = [
    ["SELECT ARRAY[2] <@ ARRAY[1,2,3]", "true"],
    ["SELECT ARRAY[2,4] <@ ARRAY[1,2,3]", "false"],
    ["SELECT '{}'::i32[] <@ ARRAY[1]", "true"],
    ["SELECT ARRAY[1,2] && ARRAY[2,3]", "true"],
    ["SELECT ARRAY[1,2] && ARRAY[3,4]", "false"],
    ["SELECT ARRAY[1,2] && '{}'::i32[]", "false"], // empty overlaps nothing
  ];
  for (const [sql, want] of cases) assert.equal(val(db, sql), want, sql);
});

test("@> / && — STRICT element equality (a NULL element matches nothing)", () => {
  const db = memDb().session();
  const cases: [string, string][] = [
    ["SELECT ARRAY[1,2,NULL] @> ARRAY[2]", "true"],
    ["SELECT ARRAY[1,2,NULL] @> '{NULL}'::i32[]", "false"],
    ["SELECT ARRAY[1,2,3] @> '{NULL}'::i32[]", "false"],
    ["SELECT '{NULL,NULL}'::i32[] @> '{NULL}'::i32[]", "false"],
    ["SELECT ARRAY[1,NULL] && '{NULL}'::i32[]", "false"],
    ["SELECT ARRAY[1,NULL] && ARRAY[1]", "true"],
  ];
  for (const [sql, want] of cases) assert.equal(val(db, sql), want, sql);
});

test("@> / && — a NULL whole-array operand propagates to NULL", () => {
  const db = memDb().session();
  const cases: [string, string][] = [
    ["SELECT NULL::i32[] @> ARRAY[1]", "NULL"],
    ["SELECT ARRAY[1] @> NULL::i32[]", "NULL"],
    ["SELECT NULL::i32[] && ARRAY[1]", "NULL"],
    ["SELECT ARRAY[1] <@ NULL::i32[]", "NULL"],
  ];
  for (const [sql, want] of cases) assert.equal(val(db, sql), want, sql);
});

test("@> — precedence and literal adaptation", () => {
  const db = memDb().session();
  const cases: [string, string][] = [
    ["SELECT ARRAY[1,2] || ARRAY[3] @> ARRAY[3]", "true"], // (a||b) @> c — shares ||'s rung
    ["SELECT ARRAY[3] @> ARRAY[1 + 2]", "true"], // binds looser than +
    ["SELECT ARRAY[1,2] @> ARRAY[2] = true", "true"], // binds tighter than =
    ["SELECT '{1,2,3}'::i32[] @> ARRAY[2]", "true"], // the bare ARRAY is i32[], on either side
    ["SELECT ARRAY[2] <@ '{1,2,3}'::i32[]", "true"],
  ];
  for (const [sql, want] of cases) assert.equal(val(db, sql), want, sql);
});

test("@> / && — errors", () => {
  const db = memDb().session();
  const cases: [string, string][] = [
    ["SELECT 5 @> ARRAY[1]", "42883"], // non-array operand
    ["SELECT ARRAY[1] @> 5", "42883"],
    ["SELECT ARRAY[1,2] @> ARRAY['a','b']", "42883"], // element-type mismatch
    ["SELECT ARRAY[1] && 5", "42883"],
    ["SELECT 1 @ 2", "42883"], // lone @ — a generic operator nothing defines
    ["SELECT ARRAY[1] & 2", "42883"], // lone & — the integer bitwise operator
  ];
  for (const [sql, want] of cases)
    assert.equal(
      errCode(() => db.execute(sql)),
      want,
      sql,
    );
});
