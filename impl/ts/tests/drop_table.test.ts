// DROP TABLE — remove a table (its definition + all its rows) from the catalog. The
// inverse of CREATE TABLE: a missing table is 42P01 (or a no-op under IF EXISTS)
// (spec/design/grammar.md §13). These cover the single-table internals (catalog/row-store
// removal, re-create-after-drop, case-insensitivity); the IF EXISTS, multi-table
// (DROP TABLE a, b), and CASCADE/RESTRICT behaviors all agree with PostgreSQL and live in
// the corpus (suites/ddl/drop_table.test).

import assert from "node:assert/strict";
import { test } from "node:test";
import { dbWith, errCode, query, queryOutcome } from "./util.ts";

test("drop removes the table and its rows", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, v i16)",
    "INSERT INTO t VALUES (1, 10), (2, 20)",
  ]);
  const out = queryOutcome(db, "DROP TABLE t");
  assert.deepStrictEqual(out, { kind: "statement", cost: 0n, rowsAffected: null });
  assert.equal(db.table("t"), undefined);
  assert.deepStrictEqual(db.rowsInKeyOrder("t"), []);
});

test("the name is free to re-create after a drop", () => {
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, v i16)",
    "INSERT INTO t VALUES (1, 10)",
    "DROP TABLE t",
    "CREATE TABLE t (id i32 PRIMARY KEY, w i64)",
  ]);
  assert.deepStrictEqual(db.rowsInKeyOrder("t"), []);
  assert.equal(db.table("t")!.columns[1]!.name, "w");
});

test("drop is case-insensitive on the table name", () => {
  const db = dbWith(["create table T (id i32 primary key)", "DROP TABLE t"]);
  assert.equal(db.table("t"), undefined);
});

test("dropping one table leaves the others intact", () => {
  const db = dbWith([
    "CREATE TABLE a (id i32 PRIMARY KEY)",
    "CREATE TABLE b (id i32 PRIMARY KEY)",
    "INSERT INTO b VALUES (2)",
    "DROP TABLE a",
  ]);
  assert.equal(db.table("a"), undefined);
  assert.ok(db.table("b"));
  assert.deepStrictEqual(query(db, "SELECT id FROM b"), [["2"]]);
});

test("DROP TABLE syntax errors trap 42601", () => {
  const db = dbWith(["CREATE TABLE t (id i32 PRIMARY KEY)"]);
  assert.equal(
    errCode(() => db.execute("DROP TABLE")),
    "42601",
  ); // no table name
  assert.equal(
    errCode(() => db.execute("DROP TABLE t extra")),
    "42601",
  ); // trailing input
  // DROP INDEX is its own statement now (spec/design/indexes.md §2): a missing index is
  // 42704, not a syntax error; so is DROP VIEW (a missing view is 42P01, views.md §1). So is DROP
  // FUNCTION (builtin-registration.md D12a: a missing function is 42883). DROP of any other object
  // kind is still unparsed.
  assert.equal(
    errCode(() => db.execute("DROP INDEX x")),
    "42704",
  );
  assert.equal(
    errCode(() => db.execute("DROP VIEW v")),
    "42P01",
  );
  assert.equal(
    errCode(() => db.execute("DROP FUNCTION f")),
    "42883",
  );
  assert.equal(
    errCode(() => db.execute("DROP TRIGGER g ON t")),
    "42601",
  );
});
